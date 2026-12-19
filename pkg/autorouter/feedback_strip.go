package autorouter

import (
	"bytes"
	"fmt"
	"regexp"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	// FeedbackPathPrefix 是反馈短链的路径与查询参数前缀，既用于拼接短链，也用于入站 O(n) 零分配快速检测。
	FeedbackPathPrefix = "/api/f?c="
)

var (
	feedbackMarkerBytes = []byte(FeedbackPathPrefix)
	// feedbackFooterPattern 精确匹配网关注入在 assistant 回复末尾的 Markdown 双短链尾注，
	// 容忍客户端重发历史时把换行规范化为 \r\n 或裁剪末尾空白/星号。
	feedbackFooterPattern = regexp.MustCompile(
		`(?:\r?\n){1,3}(?:---\r?\n)?\*?路由反馈：\[👍 满意\]\(https?://[^\s)]+/api/f\?c=[A-Za-z0-9_-]{6,32}&v=1\) · \[👎 不佳\]\(https?://[^\s)]+/api/f\?c=[A-Za-z0-9_-]{6,32}&v=-1\)\*?\s*$`,
	)
)

// BuildFeedbackFooter 生成追加在终态回复末尾的极简 Markdown 双短链。
func BuildFeedbackFooter(baseURL, shortCode string) string {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	code := strings.TrimSpace(shortCode)
	if base == "" || code == "" {
		return ""
	}
	return fmt.Sprintf(
		"\n\n---\n*路由反馈：[👍 满意](%s%s%s&v=1) · [👎 不佳](%s%s%s&v=-1)*",
		base, FeedbackPathPrefix, code,
		base, FeedbackPathPrefix, code,
	)
}

// StripFeedbackFooterFromText 从单段 assistant 文本末尾剥离网关注入的路由反馈尾注。
func StripFeedbackFooterFromText(text string) (string, bool) {
	if !strings.Contains(text, FeedbackPathPrefix) {
		return text, false
	}
	loc := feedbackFooterPattern.FindStringIndex(text)
	if loc == nil {
		return text, false
	}
	return text[:loc[0]], true
}

// StripFeedbackFooters 仅在请求体包含网关反馈短链特征时，剥离历史 assistant 消息末尾的反馈尾注，
// 还原上游原始生成字节以保护前缀缓存并防止模型模仿输出假链接。未命中时零分配原样返回。
func StripFeedbackFooters(body []byte, protocol Protocol) ([]byte, bool) {
	if len(body) == 0 || !bytes.Contains(body, feedbackMarkerBytes) {
		return body, false
	}
	root := gjson.ParseBytes(body)
	if !root.IsObject() {
		return body, false
	}

	out := body
	changed := false
	stripStringAt := func(path, raw string) {
		if stripped, ok := StripFeedbackFooterFromText(raw); ok {
			if next, err := sjson.SetBytes(out, path, stripped); err == nil {
				out = next
				changed = true
			}
		}
	}

	switch protocol {
	case ProtocolResponses:
		input := root.Get("input")
		if !input.IsArray() {
			return body, false
		}
		for i, item := range input.Array() {
			if item.Get("role").Str != "assistant" {
				continue
			}
			content := item.Get("content")
			switch content.Type {
			case gjson.String:
				stripStringAt(fmt.Sprintf("input.%d.content", i), content.Str)
			default:
				if content.IsArray() {
					for k, part := range content.Array() {
						partType := part.Get("type").Str
						if partType != "output_text" && partType != "text" {
							continue
						}
						if text := part.Get("text"); text.Type == gjson.String {
							stripStringAt(fmt.Sprintf("input.%d.content.%d.text", i, k), text.Str)
						}
					}
				}
			}
		}
	case ProtocolChat, ProtocolAnthropic:
		messages := root.Get("messages")
		if !messages.IsArray() {
			return body, false
		}
		for i, msg := range messages.Array() {
			if msg.Get("role").Str != "assistant" {
				continue
			}
			content := msg.Get("content")
			switch content.Type {
			case gjson.String:
				stripStringAt(fmt.Sprintf("messages.%d.content", i), content.Str)
			default:
				if content.IsArray() {
					for k, part := range content.Array() {
						if part.Get("type").Str != "text" {
							continue
						}
						if text := part.Get("text"); text.Type == gjson.String {
							stripStringAt(fmt.Sprintf("messages.%d.content.%d.text", i, k), text.Str)
						}
					}
				}
			}
		}
	}
	return out, changed
}
