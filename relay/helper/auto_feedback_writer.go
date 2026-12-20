package helper

import (
	"bytes"
	"cmp"
	"fmt"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/QuantumNous/new-api/pkg/autorouter"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	feedbackWriterUndecided = iota
	feedbackWriterPassthrough
	feedbackWriterStream
	feedbackWriterWhole

	// 仅在回复首非空白字节像 JSON（{ 或 [）时缓存至多 256KB 做合法 JSON 判定，避免误伤未开 json_mode 的程序脚本。
	maxFeedbackJSONProbeBytes = 256 * 1024
	// 非流式回复超过 8MB 时直接透传，避免大响应占用额外内存。
	maxFeedbackWholeBodyBytes = 8 << 20
)

// AutoFeedbackWriter 在不阻塞流式 TTFT 的前提下，于终态自然语言回复末尾追加路由反馈双短链。
// 它位于 requestplugin.Reply 之外、ResponseHold 之内：审核拦截或拒答重跑不会把尾注泄露给客户端。
type AutoFeedbackWriter struct {
	gin.ResponseWriter
	format      types.RelayFormat
	issueFooter func() string

	mu        sync.Mutex
	mode      int
	status    int
	wroteHead bool
	injected  bool
	finished  bool

	// 非流式体缓冲或流式半帧缓冲
	buf []byte

	// 流式文本与工具调用追踪（仅首非空白字节像 JSON 时才缓存完整文本做合法性检查）
	hasText        bool
	firstNonWS     byte
	jsonProbe      strings.Builder
	jsonProbeOver  bool
	sawToolCall    bool
	sawFeedbackRef bool

	// OpenAI Chat 元数据，用于合成补充 delta chunk
	chatID          string
	chatModel       string
	chatCreated     int64
	chatFingerprint string

	// Claude Messages 状态：仅在 text block 结束瞬间暂扣单个 content_block_stop 等待下一帧 message_delta
	claudeBlockTypes map[int]string
	claudeLastText   int
	claudeStopBlock  []byte

	// OpenAI Responses 状态：仅暂扣最后 text 块的收尾事件（output_text.done / content_part.done / output_item.done）等待 response.completed
	respPending       [][]byte
	respLastItemID    string
	respLastOutIdx    int64
	respLastContentIx int64
	respHasSeq        bool
	respMaxSeq        int64
}

// InstallAutoFeedbackWriter 为当前尝试挂载终态反馈尾插包装器；调用方必须在尝试结束后调用返回的 finish 回调。
func InstallAutoFeedbackWriter(c *gin.Context, format types.RelayFormat, issueFooter func() string) (*AutoFeedbackWriter, func(hasErr bool)) {
	if c == nil || issueFooter == nil {
		return nil, func(bool) {}
	}
	switch format {
	case types.RelayFormatOpenAI, types.RelayFormatOpenAIResponses, types.RelayFormatClaude:
	default:
		return nil, func(bool) {}
	}
	orig := c.Writer
	w := &AutoFeedbackWriter{
		ResponseWriter:   orig,
		format:           format,
		issueFooter:      issueFooter,
		claudeBlockTypes: make(map[int]string),
		claudeLastText:   -1,
	}
	c.Writer = w
	return w, func(hasErr bool) {
		w.Finish(hasErr)
		if c.Writer == w {
			c.Writer = orig
		}
	}
}

// Injected 报告本次尝试是否实际追加了反馈链接。
func (w *AutoFeedbackWriter) Injected() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.injected
}

func (w *AutoFeedbackWriter) WriteHeader(code int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	// Gin 的 c.Render(-1, ...) 会先调 WriteHeader(-1)；gin 自己忽略非正状态码，
	// 这里也必须忽略，否则模式判定会把 -1 当成非 2xx 并锁定为透传，整条流都不再插尾注。
	if code <= 0 {
		return
	}
	if w.wroteHead {
		return
	}
	w.status = code
	if w.mode == feedbackWriterUndecided {
		w.decideModeLocked()
	}
	if w.mode != feedbackWriterWhole {
		w.wroteHead = true
		w.ResponseWriter.WriteHeader(code)
	}
}

func (w *AutoFeedbackWriter) WriteHeaderNow() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.mode == feedbackWriterUndecided {
		w.decideModeLocked()
	}
	if w.mode != feedbackWriterWhole && !w.wroteHead {
		w.wroteHead = true
		w.ResponseWriter.WriteHeaderNow()
	}
}

func (w *AutoFeedbackWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.mode != feedbackWriterWhole {
		w.ResponseWriter.Flush()
	}
}

func (w *AutoFeedbackWriter) WriteString(s string) (int, error) {
	return w.Write([]byte(s))
}

func (w *AutoFeedbackWriter) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.mode == feedbackWriterUndecided {
		w.decideModeLocked()
	}
	switch w.mode {
	case feedbackWriterPassthrough:
		w.ensureHeaderWrittenLocked()
		return w.ResponseWriter.Write(data)
	case feedbackWriterWhole:
		if len(w.buf)+len(data) > maxFeedbackWholeBodyBytes {
			w.ensureHeaderWrittenLocked()
			if len(w.buf) > 0 {
				_, _ = w.ResponseWriter.Write(w.buf)
				w.buf = nil
			}
			w.mode = feedbackWriterPassthrough
			return w.ResponseWriter.Write(data)
		}
		w.buf = append(w.buf, data...)
		return len(data), nil
	case feedbackWriterStream:
		w.ensureHeaderWrittenLocked()
		w.buf = append(w.buf, data...)
		w.processStreamEventsLocked()
		return len(data), nil
	}
	return w.ResponseWriter.Write(data)
}

// Finish 在尝试结束后冲刷任何剩余缓冲；非流式响应在此完成终态检查与尾插。
func (w *AutoFeedbackWriter) Finish(hasErr bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.finished {
		return
	}
	w.finished = true

	switch w.mode {
	case feedbackWriterWhole:
		body := w.buf
		w.buf = nil
		if !hasErr && len(body) > 0 {
			if patched, ok := w.maybeInjectWholeLocked(body); ok {
				body = patched
				w.injected = true
			}
		}
		if w.ResponseWriter.Header().Get("Content-Length") != "" {
			w.ResponseWriter.Header().Set("Content-Length", strconv.Itoa(len(body)))
		}
		w.ensureHeaderWrittenLocked()
		if len(body) > 0 {
			_, _ = w.ResponseWriter.Write(body)
		}
	case feedbackWriterStream:
		if len(w.claudeStopBlock) > 0 {
			_, _ = w.ResponseWriter.Write(w.claudeStopBlock)
			w.claudeStopBlock = nil
		}
		if len(w.respPending) > 0 {
			for _, frame := range w.respPending {
				_, _ = w.ResponseWriter.Write(frame)
			}
			w.respPending = nil
		}
		if len(w.buf) > 0 {
			_, _ = w.ResponseWriter.Write(w.buf)
			w.buf = nil
		}
	}
}

func (w *AutoFeedbackWriter) decideModeLocked() {
	status := cmp.Or(w.status, http.StatusOK)
	header := w.ResponseWriter.Header()
	mediaType, _, _ := mime.ParseMediaType(header.Get("Content-Type"))
	encoding := strings.ToLower(strings.TrimSpace(header.Get("Content-Encoding")))
	switch {
	case status < 200 || status > 299:
		w.mode = feedbackWriterPassthrough
	case encoding != "" && encoding != "identity":
		w.mode = feedbackWriterPassthrough
	case mediaType == "text/event-stream":
		w.mode = feedbackWriterStream
	case mediaType == "application/json" || strings.HasSuffix(mediaType, "+json"):
		w.mode = feedbackWriterWhole
	default:
		w.mode = feedbackWriterPassthrough
	}
}

func (w *AutoFeedbackWriter) ensureHeaderWrittenLocked() {
	if w.wroteHead {
		return
	}
	w.wroteHead = true
	if w.status != 0 {
		w.ResponseWriter.WriteHeader(w.status)
	}
}

func (w *AutoFeedbackWriter) observeTextLocked(text string) {
	if text == "" {
		return
	}
	if strings.Contains(text, autorouter.FeedbackPathPrefix) {
		w.sawFeedbackRef = true
	}
	if !w.hasText {
		trimmed := strings.TrimSpace(text)
		if trimmed != "" {
			w.hasText = true
			w.firstNonWS = trimmed[0]
		}
	}
	if w.firstNonWS == '{' || w.firstNonWS == '[' {
		if w.jsonProbe.Len()+len(text) <= maxFeedbackJSONProbeBytes {
			w.jsonProbe.WriteString(text)
		} else {
			w.jsonProbeOver = true
		}
	}
}

func (w *AutoFeedbackWriter) textEligibleLocked() bool {
	if !w.hasText || w.sawToolCall || w.sawFeedbackRef || w.injected {
		return false
	}
	if w.firstNonWS == '{' || w.firstNonWS == '[' {
		if w.jsonProbeOver {
			return false
		}
		trimmed := strings.TrimSpace(w.jsonProbe.String())
		if gjson.Valid(trimmed) {
			return false
		}
	}
	return true
}

func isLikelyJSONText(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false
	}
	first := trimmed[0]
	if first != '{' && first != '[' {
		return false
	}
	return gjson.Valid(trimmed)
}

func (w *AutoFeedbackWriter) maybeInjectWholeLocked(body []byte) ([]byte, bool) {
	root := gjson.ParseBytes(body)
	if !root.IsObject() {
		return body, false
	}
	switch w.format {
	case types.RelayFormatOpenAI:
		choice := root.Get("choices.0")
		if !choice.Exists() || choice.Get("finish_reason").Str != "stop" {
			return body, false
		}
		msg := choice.Get("message")
		if msg.Get("tool_calls").IsArray() && len(msg.Get("tool_calls").Array()) > 0 {
			return body, false
		}
		if msg.Get("function_call").Exists() && msg.Get("function_call").Type != gjson.Null {
			return body, false
		}
		content := msg.Get("content")
		if content.Type != gjson.String || strings.TrimSpace(content.Str) == "" {
			return body, false
		}
		if strings.Contains(content.Str, autorouter.FeedbackPathPrefix) || isLikelyJSONText(content.Str) {
			return body, false
		}
		footer := w.issueFooter()
		if footer == "" {
			return body, false
		}
		patched, err := sjson.SetBytes(body, "choices.0.message.content", content.Str+footer)
		if err != nil {
			return body, false
		}
		return patched, true

	case types.RelayFormatClaude:
		if root.Get("stop_reason").Str != "end_turn" {
			return body, false
		}
		blocks := root.Get("content")
		if !blocks.IsArray() {
			return body, false
		}
		lastIdx := -1
		lastText := ""
		var allText strings.Builder
		for i, block := range blocks.Array() {
			t := block.Get("type").Str
			if t == "tool_use" || t == "server_tool_use" {
				return body, false
			}
			if t == "text" {
				if txt := block.Get("text"); txt.Type == gjson.String {
					lastIdx = i
					lastText = txt.Str
					allText.WriteString(txt.Str)
				}
			}
		}
		combined := allText.String()
		if lastIdx < 0 || strings.TrimSpace(combined) == "" || strings.Contains(combined, autorouter.FeedbackPathPrefix) || isLikelyJSONText(combined) {
			return body, false
		}
		footer := w.issueFooter()
		if footer == "" {
			return body, false
		}
		patched, err := sjson.SetBytes(body, fmt.Sprintf("content.%d.text", lastIdx), lastText+footer)
		if err != nil {
			return body, false
		}
		return patched, true

	case types.RelayFormatOpenAIResponses:
		if st := root.Get("status").Str; st != "" && st != "completed" {
			return body, false
		}
		outputs := root.Get("output")
		if !outputs.IsArray() {
			return body, false
		}
		msgIdx, partIdx := -1, -1
		lastText := ""
		var allText strings.Builder
		for i, item := range outputs.Array() {
			t := item.Get("type").Str
			if isResponsesToolItemType(t) {
				return body, false
			}
			if t != "message" {
				continue
			}
			for k, part := range item.Get("content").Array() {
				if part.Get("type").Str == "output_text" {
					if txt := part.Get("text"); txt.Type == gjson.String {
						msgIdx, partIdx = i, k
						lastText = txt.Str
						allText.WriteString(txt.Str)
					}
				}
			}
		}
		combined := allText.String()
		if msgIdx < 0 || strings.TrimSpace(combined) == "" || strings.Contains(combined, autorouter.FeedbackPathPrefix) || isLikelyJSONText(combined) {
			return body, false
		}
		footer := w.issueFooter()
		if footer == "" {
			return body, false
		}
		patched, err := sjson.SetBytes(body, fmt.Sprintf("output.%d.content.%d.text", msgIdx, partIdx), lastText+footer)
		if err != nil {
			return body, false
		}
		return patched, true
	}
	return body, false
}

func isResponsesToolItemType(itemType string) bool {
	return itemType == "function_call" || strings.HasSuffix(itemType, "_call")
}

func (w *AutoFeedbackWriter) processStreamEventsLocked() {
	for {
		end, sepLen := bytes.Index(w.buf, []byte("\n\n")), 2
		if crlf := bytes.Index(w.buf, []byte("\r\n\r\n")); crlf >= 0 && (end < 0 || crlf < end) {
			end, sepLen = crlf, 4
		}
		if end < 0 {
			return
		}
		frame := bytes.Clone(w.buf[:end+sepLen])
		w.buf = w.buf[end+sepLen:]
		w.handleSSEFrameLocked(frame)
	}
}

func parseSSEData(frame []byte) (eventName string, payload string, hasData bool) {
	var dataLines []string
	trimmed := strings.TrimRight(string(frame), "\r\n")
	for line := range strings.SplitSeq(trimmed, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}
		field, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		val = strings.TrimPrefix(val, " ")
		switch field {
		case "event":
			eventName = val
		case "data":
			dataLines = append(dataLines, val)
		}
	}
	if len(dataLines) == 0 {
		return eventName, "", false
	}
	return eventName, strings.Join(dataLines, "\n"), true
}

func rebuildSSEFrame(eventName string, data []byte) []byte {
	var b strings.Builder
	if eventName != "" {
		b.WriteString("event: ")
		b.WriteString(eventName)
		b.WriteByte('\n')
	}
	b.WriteString("data: ")
	b.Write(data)
	b.WriteString("\n\n")
	return []byte(b.String())
}

// setJSON 用 sjson 写入一个字段并返回新 JSON。路径都是代码里的常量，实际不会失败；
// 失败时原样返回，由调用方照常写出该帧。
func setJSON(raw []byte, path string, value any) []byte {
	next, err := sjson.SetBytes(raw, path, value)
	if err != nil {
		return raw
	}
	return next
}

func (w *AutoFeedbackWriter) handleSSEFrameLocked(frame []byte) {
	eventName, payload, hasData := parseSSEData(frame)
	if !hasData || payload == "[DONE]" || !gjson.Valid(payload) {
		// 非数据心跳帧直接透传；[DONE] 直接透传。
		_, _ = w.ResponseWriter.Write(frame)
		return
	}
	parsed := gjson.Parse(payload)
	switch w.format {
	case types.RelayFormatOpenAI:
		w.handleOpenAIStreamFrameLocked(frame, eventName, payload, parsed)
	case types.RelayFormatClaude:
		w.handleClaudeStreamFrameLocked(frame, eventName, parsed)
	case types.RelayFormatOpenAIResponses:
		w.handleResponsesStreamFrameLocked(frame, eventName, payload, parsed)
	default:
		_, _ = w.ResponseWriter.Write(frame)
	}
}

func (w *AutoFeedbackWriter) handleOpenAIStreamFrameLocked(frame []byte, eventName, payload string, parsed gjson.Result) {
	if id := parsed.Get("id").Str; id != "" {
		w.chatID = id
	}
	if m := parsed.Get("model").Str; m != "" {
		w.chatModel = m
	}
	if cr := parsed.Get("created").Int(); cr != 0 {
		w.chatCreated = cr
	}
	if fp := parsed.Get("system_fingerprint").Str; fp != "" {
		w.chatFingerprint = fp
	}

	choice := parsed.Get("choices.0")
	if !choice.Exists() {
		_, _ = w.ResponseWriter.Write(frame)
		return
	}
	delta := choice.Get("delta")
	if delta.Get("tool_calls").IsArray() && len(delta.Get("tool_calls").Array()) > 0 {
		w.sawToolCall = true
	}
	if delta.Get("function_call").Exists() && delta.Get("function_call").Type != gjson.Null {
		w.sawToolCall = true
	}
	deltaContent := delta.Get("content")
	if deltaContent.Type == gjson.String {
		w.observeTextLocked(deltaContent.Str)
	}

	finishReason := choice.Get("finish_reason").Str
	if finishReason == "stop" && w.textEligibleLocked() {
		if footer := w.issueFooter(); footer != "" {
			w.injected = true
			if deltaContent.Type == gjson.String && deltaContent.Str != "" {
				if patched, err := sjson.SetBytes([]byte(payload), "choices.0.delta.content", deltaContent.Str+footer); err == nil {
					_, _ = w.ResponseWriter.Write(rebuildSSEFrame(eventName, patched))
					return
				}
			}
			// 合成一块与本条流同 id / created / model 的补充 delta，只带反馈尾注。
			synth := []byte(`{"object":"chat.completion.chunk"}`)
			synth = setJSON(synth, "id", w.chatID)
			synth = setJSON(synth, "created", w.chatCreated)
			synth = setJSON(synth, "model", w.chatModel)
			if w.chatFingerprint != "" {
				synth = setJSON(synth, "system_fingerprint", w.chatFingerprint)
			}
			synth = setJSON(synth, "choices.0.index", 0)
			synth = setJSON(synth, "choices.0.delta.content", footer)
			synth = setJSON(synth, "choices.0.finish_reason", nil)
			_, _ = w.ResponseWriter.Write(rebuildSSEFrame(eventName, synth))
		}
	}
	_, _ = w.ResponseWriter.Write(frame)
}

func (w *AutoFeedbackWriter) handleClaudeStreamFrameLocked(frame []byte, eventName string, parsed gjson.Result) {
	evType := parsed.Get("type").Str
	if evType == "" {
		evType = eventName
	}
	if evType == "ping" {
		_, _ = w.ResponseWriter.Write(frame)
		return
	}

	flushPendingStop := func() {
		if len(w.claudeStopBlock) > 0 {
			_, _ = w.ResponseWriter.Write(w.claudeStopBlock)
			w.claudeStopBlock = nil
		}
	}

	switch evType {
	case "content_block_start":
		flushPendingStop()
		idx := int(parsed.Get("index").Int())
		blockType := parsed.Get("content_block.type").Str
		w.claudeBlockTypes[idx] = blockType
		if blockType == "tool_use" || blockType == "server_tool_use" {
			w.sawToolCall = true
		} else if blockType == "text" {
			w.claudeLastText = idx
			if txt := parsed.Get("content_block.text"); txt.Type == gjson.String {
				w.observeTextLocked(txt.Str)
			}
		}
		_, _ = w.ResponseWriter.Write(frame)

	case "content_block_delta":
		flushPendingStop()
		if parsed.Get("delta.type").Str == "text_delta" {
			if txt := parsed.Get("delta.text"); txt.Type == gjson.String {
				w.observeTextLocked(txt.Str)
			}
		}
		_, _ = w.ResponseWriter.Write(frame)

	case "content_block_stop":
		flushPendingStop()
		idx := int(parsed.Get("index").Int())
		if w.claudeBlockTypes[idx] == "text" && idx == w.claudeLastText && !w.injected {
			// 仅暂扣单个 content_block_stop，等待紧随其后的 message_delta 确认是否为 end_turn。
			w.claudeStopBlock = frame
			return
		}
		_, _ = w.ResponseWriter.Write(frame)

	case "message_delta":
		stopReason := parsed.Get("delta.stop_reason").Str
		if len(w.claudeStopBlock) > 0 && stopReason == "end_turn" && w.textEligibleLocked() {
			if footer := w.issueFooter(); footer != "" {
				w.injected = true
				deltaEvt := []byte(`{"type":"content_block_delta"}`)
				deltaEvt = setJSON(deltaEvt, "index", w.claudeLastText)
				deltaEvt = setJSON(deltaEvt, "delta.type", "text_delta")
				deltaEvt = setJSON(deltaEvt, "delta.text", footer)
				_, _ = w.ResponseWriter.Write(rebuildSSEFrame("content_block_delta", deltaEvt))
			}
		}
		flushPendingStop()
		_, _ = w.ResponseWriter.Write(frame)

	default:
		flushPendingStop()
		_, _ = w.ResponseWriter.Write(frame)
	}
}

func (w *AutoFeedbackWriter) handleResponsesStreamFrameLocked(frame []byte, eventName, payload string, parsed gjson.Result) {
	evType := parsed.Get("type").Str
	if evType == "" {
		evType = eventName
	}
	if seq := parsed.Get("sequence_number"); seq.Type == gjson.Number {
		w.respHasSeq = true
		if v := seq.Int(); v > w.respMaxSeq {
			w.respMaxSeq = v
		}
	}

	flushPending := func() {
		for _, f := range w.respPending {
			_, _ = w.ResponseWriter.Write(f)
		}
		w.respPending = nil
	}

	switch evType {
	case "response.output_item.added":
		flushPending()
		if isResponsesToolItemType(parsed.Get("item.type").Str) {
			w.sawToolCall = true
		}
		_, _ = w.ResponseWriter.Write(frame)

	case "response.output_text.delta":
		flushPending()
		if d := parsed.Get("delta"); d.Type == gjson.String {
			w.observeTextLocked(d.Str)
		}
		if id := parsed.Get("item_id").Str; id != "" {
			w.respLastItemID = id
		}
		w.respLastOutIdx = parsed.Get("output_index").Int()
		w.respLastContentIx = parsed.Get("content_index").Int()
		_, _ = w.ResponseWriter.Write(frame)

	case "response.output_text.done":
		flushPending()
		if id := parsed.Get("item_id").Str; id != "" {
			w.respLastItemID = id
		}
		w.respLastOutIdx = parsed.Get("output_index").Int()
		w.respLastContentIx = parsed.Get("content_index").Int()
		if txt := parsed.Get("text"); txt.Type == gjson.String && !w.hasText {
			w.observeTextLocked(txt.Str)
		}
		w.respPending = append(w.respPending, frame)

	case "response.content_part.done", "response.output_item.done":
		if len(w.respPending) > 0 {
			w.respPending = append(w.respPending, frame)
			return
		}
		_, _ = w.ResponseWriter.Write(frame)

	case "response.completed":
		completedStatus := parsed.Get("response.status").Str
		hasToolInCompleted := false
		for _, item := range parsed.Get("response.output").Array() {
			if isResponsesToolItemType(item.Get("type").Str) {
				hasToolInCompleted = true
				break
			}
		}
		if len(w.respPending) > 0 && !hasToolInCompleted && (completedStatus == "" || completedStatus == "completed") && w.textEligibleLocked() {
			if footer := w.issueFooter(); footer != "" {
				w.injected = true
				// 1. 先补发增量 delta 给流式渲染端。
				deltaEvt := []byte(`{"type":"response.output_text.delta"}`)
				deltaEvt = setJSON(deltaEvt, "item_id", w.respLastItemID)
				deltaEvt = setJSON(deltaEvt, "output_index", w.respLastOutIdx)
				deltaEvt = setJSON(deltaEvt, "content_index", w.respLastContentIx)
				deltaEvt = setJSON(deltaEvt, "delta", footer)
				_, _ = w.ResponseWriter.Write(rebuildSSEFrame("response.output_text.delta", deltaEvt))
				// 2. 同步补齐暂扣的 done 事件中的累积全文，保证 SDK 与流式 UI 文本一致。
				for _, held := range w.respPending {
					_, _ = w.ResponseWriter.Write(patchResponsesDoneFrame(held, footer, w.respLastContentIx))
				}
				w.respPending = nil
				// 3. 同步补齐 response.completed 里的最终文本。
				_, _ = w.ResponseWriter.Write(patchResponsesCompletedFrame(eventName, payload, footer, w.respLastOutIdx, w.respLastContentIx))
				return
			}
		}
		flushPending()
		_, _ = w.ResponseWriter.Write(frame)

	default:
		flushPending()
		_, _ = w.ResponseWriter.Write(frame)
	}
}

func patchResponsesDoneFrame(frame []byte, footer string, contentIdx int64) []byte {
	eventName, payload, hasData := parseSSEData(frame)
	if !hasData || !gjson.Valid(payload) {
		return frame
	}
	parsed := gjson.Parse(payload)
	evType := parsed.Get("type").Str
	switch evType {
	case "response.output_text.done":
		if txt := parsed.Get("text"); txt.Type == gjson.String {
			if patched, err := sjson.SetBytes([]byte(payload), "text", txt.Str+footer); err == nil {
				return rebuildSSEFrame(eventName, patched)
			}
		}
	case "response.content_part.done":
		if txt := parsed.Get("part.text"); txt.Type == gjson.String {
			if patched, err := sjson.SetBytes([]byte(payload), "part.text", txt.Str+footer); err == nil {
				return rebuildSSEFrame(eventName, patched)
			}
		}
	case "response.output_item.done":
		path := fmt.Sprintf("item.content.%d.text", contentIdx)
		if txt := parsed.Get(path); txt.Type == gjson.String {
			if patched, err := sjson.SetBytes([]byte(payload), path, txt.Str+footer); err == nil {
				return rebuildSSEFrame(eventName, patched)
			}
		}
	}
	return frame
}

func patchResponsesCompletedFrame(eventName, payload, footer string, outputIdx, contentIdx int64) []byte {
	parsed := gjson.Parse(payload)
	path := fmt.Sprintf("response.output.%d.content.%d.text", outputIdx, contentIdx)
	if txt := parsed.Get(path); txt.Type == gjson.String {
		if patched, err := sjson.SetBytes([]byte(payload), path, txt.Str+footer); err == nil {
			return rebuildSSEFrame(eventName, patched)
		}
	}
	return rebuildSSEFrame(eventName, []byte(payload))
}
