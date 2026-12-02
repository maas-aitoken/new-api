package autorouter

import (
	"strings"

	"github.com/tidwall/gjson"
)

// SanitizedMessage 是剥离内联大体积媒体（base64 图片/音频/文件）后的轻量对话消息。
// Role 取值包括 system / developer / user / assistant / tool / omitted（窗口裁剪占位）。
type SanitizedMessage struct {
	Role         string          `json:"role"`
	Parts        []SanitizedPart `json:"parts,omitempty"`
	OmittedCount int             `json:"omitted_count,omitempty"`
}

// SanitizedPart 表示消息中的一个轻量内容块。
type SanitizedPart struct {
	Type        string `json:"type"` // "text" | "tool_use" | "tool_result" | "thinking" | "media_ref"
	Text        string `json:"text,omitempty"`
	ToolName    string `json:"tool_name,omitempty"`
	MediaKind   string `json:"media_kind,omitempty"` // "image" | "audio" | "video" | "file"
	Mime        string `json:"mime,omitempty"`
	ApproxBytes int    `json:"approx_bytes,omitempty"`
	Signed      bool   `json:"signed,omitempty"`
}

// MessageWindowSpec 控制发给外部策略的消息切片方式。
// Mode 为 "window" 时，Head 与 Tail 可单独使用或自由组合成 head+tail 窗口。
type MessageWindowSpec struct {
	Mode string
	Head int
	Tail int
}

// PromptInspection 是一次遍历入站请求体同时得到的步态信号与按需裁剪后的脱敏消息。
type PromptInspection struct {
	IsToolResultTurn        bool
	HasSignedThinkingBlocks bool
	ClientCacheControl      bool
	Messages                []SanitizedMessage
}

// InspectAndSanitizePrompt 解析三种入站对话协议的请求体，提取步态信号（是否工具回传轮、
// 是否含签名思考块、是否显式打缓存断点），并在 spec.Mode != "none" 时生成脱敏与窗口裁剪后的消息列表。
func InspectAndSanitizePrompt(body []byte, protocol Protocol, spec MessageWindowSpec) PromptInspection {
	var out PromptInspection
	if len(body) == 0 {
		return out
	}
	root := gjson.ParseBytes(body)
	if !root.IsObject() {
		return out
	}

	buildMessages := spec.Mode == MessagesModeWindow || spec.Mode == MessagesModeFullSanitized
	var all []SanitizedMessage

	switch protocol {
	case ProtocolAnthropic:
		if root.Get("cache_control").Exists() {
			out.ClientCacheControl = true
		}
		if sys := root.Get("system"); sys.Exists() {
			parts := inspectAnthropicContent(sys, &out, buildMessages)
			if buildMessages && len(parts) > 0 {
				all = append(all, SanitizedMessage{Role: "system", Parts: parts})
			}
		}
		msgs := root.Get("messages")
		var lastRole string
		var lastHasToolResult, lastHasUserText bool
		msgs.ForEach(func(_, msg gjson.Result) bool {
			role := msg.Get("role").String()
			lastRole = role
			lastHasToolResult, lastHasUserText = false, false
			content := msg.Get("content")
			parts := inspectAnthropicMessage(content, &out, &lastHasToolResult, &lastHasUserText, buildMessages)
			if buildMessages && len(parts) > 0 {
				all = append(all, SanitizedMessage{Role: role, Parts: parts})
			}
			return true
		})
		out.IsToolResultTurn = lastRole == "user" && lastHasToolResult && !lastHasUserText

	case ProtocolResponses:
		if instr := root.Get("instructions"); instr.Type == gjson.String && instr.String() != "" && buildMessages {
			all = append(all, SanitizedMessage{
				Role:  "system",
				Parts: []SanitizedPart{{Type: "text", Text: instr.String()}},
			})
		}
		input := root.Get("input")
		if input.Type == gjson.String {
			if buildMessages && input.String() != "" {
				all = append(all, SanitizedMessage{
					Role:  "user",
					Parts: []SanitizedPart{{Type: "text", Text: input.String()}},
				})
			}
			break
		}
		var lastItemType, lastRole string
		input.ForEach(func(_, item gjson.Result) bool {
			itemType := item.Get("type").String()
			role := item.Get("role").String()
			lastItemType, lastRole = itemType, role
			switch itemType {
			case "reasoning":
				if item.Get("encrypted_content").String() != "" || item.Get("signature").String() != "" {
					out.HasSignedThinkingBlocks = true
				}
				if buildMessages {
					all = append(all, SanitizedMessage{
						Role:  "assistant",
						Parts: []SanitizedPart{{Type: "thinking", Signed: out.HasSignedThinkingBlocks}},
					})
				}
			case "function_call":
				if buildMessages {
					all = append(all, SanitizedMessage{
						Role:  "assistant",
						Parts: []SanitizedPart{{Type: "tool_use", ToolName: item.Get("name").String(), Text: truncateSanitizedText(item.Get("arguments").String(), 4096)}},
					})
				}
			case "function_call_output", "custom_tool_call_output":
				if buildMessages {
					all = append(all, SanitizedMessage{
						Role:  "tool",
						Parts: []SanitizedPart{{Type: "tool_result", Text: truncateSanitizedText(item.Get("output").String(), 8192)}},
					})
				}
			default:
				if role == "" {
					role = "user"
				}
				parts := inspectOpenAIContent(item.Get("content"), &out, buildMessages)
				if buildMessages && len(parts) > 0 {
					all = append(all, SanitizedMessage{Role: role, Parts: parts})
				}
			}
			return true
		})
		out.IsToolResultTurn = lastItemType == "function_call_output" || lastItemType == "custom_tool_call_output" || lastRole == "tool"

	default: // ProtocolChat
		var lastRole string
		root.Get("messages").ForEach(func(_, msg gjson.Result) bool {
			role := msg.Get("role").String()
			lastRole = role
			if msg.Get("cache_control").Exists() {
				out.ClientCacheControl = true
			}
			if msg.Get("reasoning_opaque").String() != "" || msg.Get("thinking_blocks.#").Int() > 0 {
				out.HasSignedThinkingBlocks = true
			}
			var parts []SanitizedPart
			if buildMessages {
				parts = inspectOpenAIContent(msg.Get("content"), &out, true)
				msg.Get("tool_calls").ForEach(func(_, tc gjson.Result) bool {
					parts = append(parts, SanitizedPart{
						Type:     "tool_use",
						ToolName: tc.Get("function.name").String(),
						Text:     truncateSanitizedText(tc.Get("function.arguments").String(), 4096),
					})
					return true
				})
			} else {
				_ = inspectOpenAIContent(msg.Get("content"), &out, false)
			}
			if role == "tool" && buildMessages && len(parts) > 0 {
				for i := range parts {
					if parts[i].Type == "text" {
						parts[i].Type = "tool_result"
						parts[i].Text = truncateSanitizedText(parts[i].Text, 8192)
					}
				}
			}
			if buildMessages && len(parts) > 0 {
				all = append(all, SanitizedMessage{Role: role, Parts: parts})
			}
			return true
		})
		out.IsToolResultTurn = lastRole == "tool"
	}

	if !buildMessages || len(all) == 0 {
		return out
	}
	out.Messages = ApplyMessageWindow(all, spec)
	return out
}

// ApplyMessageWindow 对脱敏消息列表应用可组合的 head + tail 窗口切片。
// 当 Mode == "window" 且总数大于 Head + Tail 时，在中间插入一条 role="omitted" 占位消息。
func ApplyMessageWindow(messages []SanitizedMessage, spec MessageWindowSpec) []SanitizedMessage {
	switch spec.Mode {
	case MessagesModeNone:
		return nil
	case MessagesModeFullSanitized:
		return messages
	case MessagesModeWindow:
		head := max(spec.Head, 0)
		tail := max(spec.Tail, 0)
		if head == 0 && tail == 0 {
			return nil
		}
		total := len(messages)
		if total <= head+tail {
			return messages
		}
		windowed := make([]SanitizedMessage, 0, head+tail+1)
		if head > 0 {
			windowed = append(windowed, messages[:head]...)
		}
		windowed = append(windowed, SanitizedMessage{
			Role:         "omitted",
			OmittedCount: total - head - tail,
		})
		if tail > 0 {
			windowed = append(windowed, messages[total-tail:]...)
		}
		return windowed
	default:
		return nil
	}
}

func inspectAnthropicContent(content gjson.Result, out *PromptInspection, build bool) []SanitizedPart {
	var unusedTool, unusedText bool
	return inspectAnthropicMessage(content, out, &unusedTool, &unusedText, build)
}

func inspectAnthropicMessage(content gjson.Result, out *PromptInspection, hasToolResult, hasUserText *bool, build bool) []SanitizedPart {
	if content.Type == gjson.String {
		if strings.TrimSpace(content.String()) != "" {
			*hasUserText = true
			if build {
				return []SanitizedPart{{Type: "text", Text: content.String()}}
			}
		}
		return nil
	}
	var parts []SanitizedPart
	content.ForEach(func(_, block gjson.Result) bool {
		if block.Get("cache_control").Exists() {
			out.ClientCacheControl = true
		}
		switch block.Get("type").String() {
		case "text":
			txt := block.Get("text").String()
			if strings.TrimSpace(txt) != "" {
				*hasUserText = true
			}
			if build && txt != "" {
				parts = append(parts, SanitizedPart{Type: "text", Text: txt})
			}
		case "thinking":
			signed := block.Get("signature").String() != ""
			if signed {
				out.HasSignedThinkingBlocks = true
			}
			if build {
				parts = append(parts, SanitizedPart{
					Type:   "thinking",
					Text:   truncateSanitizedText(block.Get("thinking").String(), 2048),
					Signed: signed,
				})
			}
		case "redacted_thinking":
			out.HasSignedThinkingBlocks = true
			if build {
				parts = append(parts, SanitizedPart{Type: "thinking", Signed: true})
			}
		case "tool_use":
			if build {
				parts = append(parts, SanitizedPart{
					Type:     "tool_use",
					ToolName: block.Get("name").String(),
					Text:     truncateSanitizedText(block.Get("input").Raw, 4096),
				})
			}
		case "tool_result":
			*hasToolResult = true
			if build {
				parts = append(parts, SanitizedPart{
					Type: "tool_result",
					Text: truncateSanitizedText(extractToolResultPreview(block.Get("content")), 8192),
				})
			} else {
				// tool_result 里也可能嵌着图片与 cache_control
				inspectNestedMediaForCacheControl(block.Get("content"), out)
			}
		case "image", "document":
			kind := "image"
			if block.Get("type").String() == "document" {
				kind = "file"
			}
			if build {
				mime := block.Get("source.media_type").String()
				dataLen := len(block.Get("source.data").String())
				parts = append(parts, SanitizedPart{
					Type:        "media_ref",
					MediaKind:   kind,
					Mime:        mime,
					ApproxBytes: approxDecodedBase64Bytes(dataLen),
				})
			}
		}
		return true
	})
	return parts
}

func inspectNestedMediaForCacheControl(content gjson.Result, out *PromptInspection) {
	if !content.IsArray() {
		return
	}
	content.ForEach(func(_, sub gjson.Result) bool {
		if sub.Get("cache_control").Exists() {
			out.ClientCacheControl = true
		}
		return true
	})
}

func extractToolResultPreview(content gjson.Result) string {
	if content.Type == gjson.String {
		return content.String()
	}
	if !content.IsArray() {
		return content.Raw
	}
	var sb strings.Builder
	content.ForEach(func(_, sub gjson.Result) bool {
		switch sub.Get("type").String() {
		case "text":
			if sb.Len() > 0 {
				sb.WriteByte('\n')
			}
			sb.WriteString(sub.Get("text").String())
		case "image":
			if sb.Len() > 0 {
				sb.WriteByte('\n')
			}
			sb.WriteString("[image media_ref]")
		}
		return true
	})
	return sb.String()
}

func inspectOpenAIContent(content gjson.Result, out *PromptInspection, build bool) []SanitizedPart {
	if content.Type == gjson.String {
		if build && content.String() != "" {
			return []SanitizedPart{{Type: "text", Text: content.String()}}
		}
		return nil
	}
	var parts []SanitizedPart
	content.ForEach(func(_, part gjson.Result) bool {
		if part.Get("cache_control").Exists() {
			out.ClientCacheControl = true
		}
		switch part.Get("type").String() {
		case "text", "input_text", "output_text":
			if build {
				if txt := part.Get("text").String(); txt != "" {
					parts = append(parts, SanitizedPart{Type: "text", Text: txt})
				}
			}
		case "image_url", "input_image":
			if build {
				rawURL := part.Get("image_url.url").String()
				if rawURL == "" {
					rawURL = part.Get("image_url").String()
				}
				mime, approx := parseDataURLMeta(rawURL)
				parts = append(parts, SanitizedPart{
					Type:        "media_ref",
					MediaKind:   "image",
					Mime:        mime,
					ApproxBytes: approx,
				})
			}
		case "input_audio", "audio_url":
			if build {
				dataLen := len(part.Get("input_audio.data").String())
				parts = append(parts, SanitizedPart{
					Type:        "media_ref",
					MediaKind:   "audio",
					Mime:        part.Get("input_audio.format").String(),
					ApproxBytes: approxDecodedBase64Bytes(dataLen),
				})
			}
		case "file", "input_file":
			if build {
				rawData := part.Get("file.file_data").String()
				if rawData == "" {
					rawData = part.Get("file_data").String()
				}
				mime, approx := parseDataURLMeta(rawData)
				if approx == 0 && len(rawData) > 0 {
					approx = approxDecodedBase64Bytes(len(rawData))
				}
				parts = append(parts, SanitizedPart{
					Type:        "media_ref",
					MediaKind:   "file",
					Mime:        mime,
					ApproxBytes: approx,
				})
			}
		}
		return true
	})
	return parts
}

func parseDataURLMeta(raw string) (mime string, approxBytes int) {
	rest, ok := strings.CutPrefix(raw, "data:")
	if !ok {
		return "", 0
	}
	header, payload, ok := strings.Cut(rest, ",")
	if !ok {
		return "", 0
	}
	mime, _, _ = strings.Cut(header, ";")
	return mime, approxDecodedBase64Bytes(len(payload))
}

func approxDecodedBase64Bytes(encodedLen int) int {
	if encodedLen <= 0 {
		return 0
	}
	return encodedLen * 3 / 4
}

func truncateSanitizedText(text string, maxBytes int) string {
	if len(text) <= maxBytes {
		return text
	}
	end := 0
	for idx := range text {
		if idx > maxBytes {
			break
		}
		end = idx
	}
	return text[:end] + "...[truncated]"
}
