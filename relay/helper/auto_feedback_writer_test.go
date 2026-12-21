package helper

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/pkg/autorouter"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// decodedSSEFrames 按客户端的方式解析 SSE 输出：逐帧取出 data 行并解析成 JSON，[DONE] 丢弃。
// 链接里的 & 在线上可能是 \u0026，比较解码后的文本才是用户实际看到的内容。
func decodedSSEFrames(t *testing.T, out string) []gjson.Result {
	t.Helper()
	var frames []gjson.Result
	for block := range strings.SplitSeq(out, "\n\n") {
		var data []string
		for line := range strings.SplitSeq(strings.TrimRight(block, "\r\n"), "\n") {
			if value, ok := strings.CutPrefix(line, "data:"); ok {
				data = append(data, strings.TrimPrefix(value, " "))
			}
		}
		payload := strings.Join(data, "\n")
		if payload == "" || payload == "[DONE]" {
			continue
		}
		require.Truef(t, gjson.Valid(payload), "invalid SSE data frame: %s", payload)
		frames = append(frames, gjson.Parse(payload))
	}
	return frames
}

func TestAutoFeedbackWriterWholeResponses(t *testing.T) {
	gin.SetMode(gin.TestMode)
	footer := autorouter.BuildFeedbackFooter("https://maas.example.com", "Ab12Cd34Ef56")

	t.Run("openai chat stop injects footer", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Header("Content-Type", "application/json")
		w, finish := InstallAutoFeedbackWriter(c, types.RelayFormatOpenAI, func() string { return footer })
		_, _ = c.Writer.Write([]byte(`{"id":"1","choices":[{"index":0,"message":{"role":"assistant","content":"已解决。"},"finish_reason":"stop"}]}`))
		finish(false)
		assert.True(t, w.Injected())
		assert.Equal(t, "已解决。"+footer, gjson.Get(rec.Body.String(), "choices.0.message.content").String())
	})

	t.Run("openai chat bare json answer skips footer", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Header("Content-Type", "application/json")
		w, finish := InstallAutoFeedbackWriter(c, types.RelayFormatOpenAI, func() string { return footer })
		_, _ = c.Writer.Write([]byte(`{"id":"1","choices":[{"index":0,"message":{"role":"assistant","content":"{\"ok\":true}"},"finish_reason":"stop"}]}`))
		finish(false)
		assert.False(t, w.Injected())
		assert.Equal(t, `{"ok":true}`, gjson.Get(rec.Body.String(), "choices.0.message.content").String())
	})

	t.Run("openai chat tool_calls and empty content skip footer", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Header("Content-Type", "application/json")
		w, finish := InstallAutoFeedbackWriter(c, types.RelayFormatOpenAI, func() string { return footer })
		_, _ = c.Writer.Write([]byte(`{"id":"1","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"Read","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`))
		finish(false)
		assert.False(t, w.Injected())
		assert.JSONEq(t, `{"id":"1","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"Read","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`, rec.Body.String())
	})

	t.Run("claude end_turn injects into last text block", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Header("Content-Type", "application/json")
		w, finish := InstallAutoFeedbackWriter(c, types.RelayFormatClaude, func() string { return footer })
		_, _ = c.Writer.Write([]byte(`{"id":"m1","stop_reason":"end_turn","content":[{"type":"thinking","thinking":"...","signature":"sig"},{"type":"text","text":"完成修改","cache_control":{"type":"ephemeral"}}]}`))
		finish(false)
		assert.True(t, w.Injected())
		assert.Equal(t, "完成修改"+footer, gjson.Get(rec.Body.String(), "content.1.text").String())
		assert.Equal(t, "ephemeral", gjson.Get(rec.Body.String(), "content.1.cache_control.type").String(), "只改文本，块上的其他字段保持不变")
		assert.Equal(t, "sig", gjson.Get(rec.Body.String(), "content.0.signature").String())
	})

	t.Run("claude tool_use turn skips footer", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Header("Content-Type", "application/json")
		w, finish := InstallAutoFeedbackWriter(c, types.RelayFormatClaude, func() string { return footer })
		_, _ = c.Writer.Write([]byte(`{"id":"m2","stop_reason":"tool_use","content":[{"type":"text","text":"我先读文件"},{"type":"tool_use","id":"t1","name":"Read","input":{}}]}`))
		finish(false)
		assert.False(t, w.Injected())
		assert.Equal(t, "我先读文件", gjson.Get(rec.Body.String(), "content.0.text").String())
	})

	t.Run("openai responses completed injects into output_text", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Header("Content-Type", "application/json")
		w, finish := InstallAutoFeedbackWriter(c, types.RelayFormatOpenAIResponses, func() string { return footer })
		_, _ = c.Writer.Write([]byte(`{"id":"r1","status":"completed","output":[{"type":"reasoning","summary":[]},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"好的，搞定了"}]}]}`))
		finish(false)
		assert.True(t, w.Injected())
		assert.Equal(t, "好的，搞定了"+footer, gjson.Get(rec.Body.String(), "output.1.content.0.text").String())
	})

	t.Run("failed attempt leaves the answer untouched", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Header("Content-Type", "application/json")
		w, finish := InstallAutoFeedbackWriter(c, types.RelayFormatOpenAI, func() string { return footer })
		_, _ = c.Writer.Write([]byte(`{"id":"1","choices":[{"index":0,"message":{"role":"assistant","content":"半截回答"},"finish_reason":"stop"}]}`))
		finish(true)
		assert.False(t, w.Injected())
		assert.Equal(t, "半截回答", gjson.Get(rec.Body.String(), "choices.0.message.content").String())
	})
}

// newStreamContext 建一个 SSE 响应的测试上下文；write 写进挂了尾插包装器的 writer。
func newStreamContext(t *testing.T, format types.RelayFormat, footer string) (rec *httptest.ResponseRecorder, w *AutoFeedbackWriter, write func(string), finish func(bool)) {
	t.Helper()
	rec = httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Header("Content-Type", "text/event-stream")
	w, finish = InstallAutoFeedbackWriter(c, format, func() string { return footer })
	return rec, w, func(frame string) { _, _ = c.Writer.Write([]byte(frame)) }, finish
}

func TestAutoFeedbackWriterStreamOpenAIChat(t *testing.T) {
	gin.SetMode(gin.TestMode)
	footer := autorouter.BuildFeedbackFooter("https://maas.example.com", "Xy98Zw76Uv54")

	t.Run("streams live and injects a separate delta before finish_reason stop", func(t *testing.T) {
		rec, w, write, finish := newStreamContext(t, types.RelayFormatOpenAI, footer)
		write(`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"content":"你好"},"finish_reason":null}]}` + "\n\n")
		assert.Contains(t, rec.Body.String(), "你好", "正文 delta 必须零缓冲立刻下发")

		write(`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n")
		write(`data: [DONE]` + "\n\n")
		finish(false)
		require.True(t, w.Injected())

		frames := decodedSSEFrames(t, rec.Body.String())
		require.Lenf(t, frames, 3, "实际输出：\n%s", rec.Body.String())
		assert.Equal(t, "你好", frames[0].Get("choices.0.delta.content").String())
		assert.Equal(t, footer, frames[1].Get("choices.0.delta.content").String(), "尾注作为单独的补充 delta 下发")
		assert.Equal(t, "c1", frames[1].Get("id").String(), "补充块沿用本条流的 id")
		assert.Equal(t, "m", frames[1].Get("model").String())
		assert.Equal(t, gjson.Null, frames[1].Get("choices.0.finish_reason").Type, "补充块不是结束帧")
		assert.Equal(t, "stop", frames[2].Get("choices.0.finish_reason").String(), "原始 finish 帧原样跟在尾注之后")
	})

	t.Run("appends footer when the final chunk itself carries content", func(t *testing.T) {
		rec, w, write, finish := newStreamContext(t, types.RelayFormatOpenAI, footer)
		write(`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"content":"完"},"finish_reason":"stop"}]}` + "\n\n")
		write(`data: [DONE]` + "\n\n")
		finish(false)
		require.True(t, w.Injected())

		frames := decodedSSEFrames(t, rec.Body.String())
		require.Len(t, frames, 1)
		assert.Equal(t, "完"+footer, frames[0].Get("choices.0.delta.content").String())
		assert.Equal(t, "stop", frames[0].Get("choices.0.finish_reason").String())
	})

	t.Run("ignores the negative status gin Render passes", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Header("Content-Type", "text/event-stream")
		w, finish := InstallAutoFeedbackWriter(c, types.RelayFormatOpenAI, func() string { return footer })
		// helper.StringData 走 c.Render(-1, ...)，会先调 WriteHeader(-1)。
		c.Writer.WriteHeader(-1)
		_, _ = c.Writer.Write([]byte(`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"content":"你好"},"finish_reason":null}]}` + "\n\n"))
		_, _ = c.Writer.Write([]byte(`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n"))
		_, _ = c.Writer.Write([]byte(`data: [DONE]` + "\n\n"))
		finish(false)
		require.True(t, w.Injected())
		frames := decodedSSEFrames(t, rec.Body.String())
		require.Len(t, frames, 3)
		assert.Equal(t, footer, frames[1].Get("choices.0.delta.content").String())
	})

	t.Run("tool call turn is passed through untouched", func(t *testing.T) {
		rec, w, write, finish := newStreamContext(t, types.RelayFormatOpenAI, footer)
		write(`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"content":"我来查一下"},"finish_reason":null}]}` + "\n\n")
		write(`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"Read","arguments":"{"}}]},"finish_reason":null}]}` + "\n\n")
		write(`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n")
		write(`data: [DONE]` + "\n\n")
		finish(false)
		assert.False(t, w.Injected())
		assert.Len(t, decodedSSEFrames(t, rec.Body.String()), 3)
	})
}

func TestAutoFeedbackWriterStreamClaude(t *testing.T) {
	gin.SetMode(gin.TestMode)
	footer := autorouter.BuildFeedbackFooter("https://maas.example.com", "Xy98Zw76Uv54")

	t.Run("injects text_delta before the text block stop on end_turn", func(t *testing.T) {
		rec, w, write, finish := newStreamContext(t, types.RelayFormatClaude, footer)
		write(`event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n")
		write(`event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"修复完毕"}}` + "\n\n")
		assert.Contains(t, rec.Body.String(), "修复完毕", "正文 delta 必须零缓冲立刻下发")

		write(`event: content_block_stop
data: {"type":"content_block_stop","index":0}` + "\n\n")
		write(`event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn","output_tokens":12}}` + "\n\n")
		write(`event: message_stop
data: {"type":"message_stop"}` + "\n\n")
		finish(false)
		require.True(t, w.Injected())

		frames := decodedSSEFrames(t, rec.Body.String())
		footerAt, stopAt := -1, -1
		for i, frame := range frames {
			switch {
			case frame.Get("type").String() == "content_block_delta" && frame.Get("delta.text").String() == footer:
				footerAt = i
			case frame.Get("type").String() == "content_block_stop" && frame.Get("index").Int() == 0:
				stopAt = i
			}
		}
		require.NotEqualf(t, -1, footerAt, "未找到反馈 text_delta，实际输出：\n%s", rec.Body.String())
		require.NotEqual(t, -1, stopAt)
		assert.Equal(t, int64(0), frames[footerAt].Get("index").Int(), "尾注写进最后一个文本块")
		assert.Less(t, footerAt, stopAt, "反馈 text_delta 必须落在同一个文本块的 content_block_stop 之前")
		assert.Equal(t, "end_turn", frames[len(frames)-2].Get("delta.stop_reason").String())
	})

	t.Run("tool_use turn releases the text block stop at once", func(t *testing.T) {
		rec, w, write, finish := newStreamContext(t, types.RelayFormatClaude, footer)
		write(`event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n")
		write(`event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"我先读文件"}}` + "\n\n")
		write(`event: content_block_stop
data: {"type":"content_block_stop","index":0}` + "\n\n")
		assert.Equal(t, 2, len(decodedSSEFrames(t, rec.Body.String())), "后面的工具块开始前，文本块的 stop 必须已经发出")

		write(`event: content_block_start
data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"t1","name":"Read","input":{}}}` + "\n\n")
		write(`event: content_block_stop
data: {"type":"content_block_stop","index":1}` + "\n\n")
		write(`event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"tool_use"}}` + "\n\n")
		write(`event: message_stop
data: {"type":"message_stop"}` + "\n\n")
		finish(false)
		assert.False(t, w.Injected())
		assert.Len(t, decodedSSEFrames(t, rec.Body.String()), 7, "所有帧按原顺序透传")
	})

	t.Run("max_tokens stop leaves the text block stop unheld", func(t *testing.T) {
		rec, w, write, finish := newStreamContext(t, types.RelayFormatClaude, footer)
		write(`event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n")
		write(`event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"被截断的"}}` + "\n\n")
		write(`event: content_block_stop
data: {"type":"content_block_stop","index":0}` + "\n\n")
		write(`event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"max_tokens"}}` + "\n\n")
		finish(false)
		assert.False(t, w.Injected())
		assert.Len(t, decodedSSEFrames(t, rec.Body.String()), 4)
	})
}

func TestAutoFeedbackWriterStreamResponses(t *testing.T) {
	gin.SetMode(gin.TestMode)
	footer := autorouter.BuildFeedbackFooter("https://maas.example.com", "Xy98Zw76Uv54")

	t.Run("emits a delta and patches every cumulative text on response.completed", func(t *testing.T) {
		rec, w, write, finish := newStreamContext(t, types.RelayFormatOpenAIResponses, footer)
		write(`event: response.output_item.added
data: {"type":"response.output_item.added","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[]}}` + "\n\n")
		write(`event: response.output_text.delta
data: {"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"完成"}` + "\n\n")
		assert.Contains(t, rec.Body.String(), "完成", "正文 delta 必须零缓冲立刻下发")

		write(`event: response.output_text.done
data: {"type":"response.output_text.done","item_id":"msg_1","output_index":0,"content_index":0,"text":"完成"}` + "\n\n")
		write(`event: response.content_part.done
data: {"type":"response.content_part.done","item_id":"msg_1","output_index":0,"content_index":0,"part":{"type":"output_text","text":"完成"}}` + "\n\n")
		write(`event: response.output_item.done
data: {"type":"response.output_item.done","output_index":0,"item":{"id":"msg_1","type":"message","content":[{"type":"output_text","text":"完成"}]}}` + "\n\n")
		write(`event: response.completed
data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[{"id":"msg_1","type":"message","content":[{"type":"output_text","text":"完成"}]}]}}` + "\n\n")
		finish(false)
		require.True(t, w.Injected())

		frames := decodedSSEFrames(t, rec.Body.String())
		require.Lenf(t, frames, 7, "一次补充 delta 加原有的 6 帧，实际输出：\n%s", rec.Body.String())
		assert.Equal(t, "response.output_item.added", frames[0].Get("type").String())
		assert.Equal(t, "完成", frames[1].Get("delta").String())
		assert.Equal(t, "response.output_text.delta", frames[2].Get("type").String(), "尾注先作为增量 delta 下发")
		assert.Equal(t, footer, frames[2].Get("delta").String())
		assert.Equal(t, "msg_1", frames[2].Get("item_id").String())
		// 之后四个带累积全文的事件都要带上尾注，SDK 读 completed、界面读 delta 才能拿到同一份文本。
		want := "完成" + footer
		assert.Equal(t, "response.output_text.done", frames[3].Get("type").String())
		assert.Equal(t, want, frames[3].Get("text").String())
		assert.Equal(t, "response.content_part.done", frames[4].Get("type").String())
		assert.Equal(t, want, frames[4].Get("part.text").String())
		assert.Equal(t, "response.output_item.done", frames[5].Get("type").String())
		assert.Equal(t, want, frames[5].Get("item.content.0.text").String())
		assert.Equal(t, "response.completed", frames[6].Get("type").String())
		assert.Equal(t, want, frames[6].Get("response.output.0.content.0.text").String())
		assert.Equal(t, "completed", frames[6].Get("response.status").String(), "其余字段保持不变")
	})

	t.Run("function call output is passed through without footer", func(t *testing.T) {
		rec, w, write, finish := newStreamContext(t, types.RelayFormatOpenAIResponses, footer)
		write(`event: response.output_item.added
data: {"type":"response.output_item.added","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[]}}` + "\n\n")
		write(`event: response.output_text.delta
data: {"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"我来查一下"}` + "\n\n")
		write(`event: response.output_text.done
data: {"type":"response.output_text.done","item_id":"msg_1","output_index":0,"content_index":0,"text":"我来查一下"}` + "\n\n")
		write(`event: response.output_item.added
data: {"type":"response.output_item.added","output_index":1,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"Read","arguments":""}}` + "\n\n")
		write(`event: response.completed
data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[{"id":"msg_1","type":"message","content":[{"type":"output_text","text":"我来查一下"}]},{"id":"fc_1","type":"function_call","call_id":"call_1","name":"Read","arguments":"{}"}]}}` + "\n\n")
		finish(false)
		assert.False(t, w.Injected())
		frames := decodedSSEFrames(t, rec.Body.String())
		require.Len(t, frames, 5, "暂扣的收尾事件原样按序放出")
		assert.Equal(t, "我来查一下", frames[2].Get("text").String())
	})
}

func TestAutoFeedbackWriterLeavesErrorsAndOtherMediaUntouched(t *testing.T) {
	gin.SetMode(gin.TestMode)
	footer := autorouter.BuildFeedbackFooter("https://maas.example.com", "Xy98Zw76Uv54")

	t.Run("non-200 error body", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Header("Content-Type", "application/json")
		w, finish := InstallAutoFeedbackWriter(c, types.RelayFormatOpenAI, func() string { return footer })
		c.Writer.WriteHeader(http.StatusBadGateway)
		_, _ = c.Writer.Write([]byte(`{"error":{"message":"upstream"}}`))
		finish(false)
		assert.False(t, w.Injected())
		assert.Equal(t, http.StatusBadGateway, rec.Code)
		assert.Equal(t, `{"error":{"message":"upstream"}}`, rec.Body.String())
	})

	t.Run("failed stream attempt flushes held frames unmodified", func(t *testing.T) {
		rec, w, write, finish := newStreamContext(t, types.RelayFormatClaude, footer)
		write(`event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n")
		write(`event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"半截"}}` + "\n\n")
		write(`event: content_block_stop
data: {"type":"content_block_stop","index":0}` + "\n\n")
		finish(true)
		assert.False(t, w.Injected())
		assert.Len(t, decodedSSEFrames(t, rec.Body.String()), 3, "暂扣的 content_block_stop 也要发出去")
	})

	t.Run("unsupported relay format installs nothing", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		w, finish := InstallAutoFeedbackWriter(c, types.RelayFormatGemini, func() string { return footer })
		assert.Nil(t, w)
		c.Writer.Write([]byte(`{"candidates":[]}`))
		finish(false)
	})
}
