package autorouter

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestBuildAndStripFeedbackFootersAcrossProtocols(t *testing.T) {
	footer := BuildFeedbackFooter("https://maas.example.com/", "Ab12Cd34Ef56")
	require.Equal(t,
		"\n\n---\n*路由反馈：[👍 满意](https://maas.example.com/api/f?c=Ab12Cd34Ef56&v=1) · [👎 不佳](https://maas.example.com/api/f?c=Ab12Cd34Ef56&v=-1)*",
		footer,
	)

	t.Run("no marker returns original slice untouched", func(t *testing.T) {
		raw := []byte(`{"model":"auto","messages":[{"role":"assistant","content":"hello world"}]}`)
		got, changed := StripFeedbackFooters(raw, ProtocolChat)
		assert.False(t, changed)
		assert.Equal(t, raw, got)
	})

	t.Run("openai chat strips assistant string content but leaves user messages alone", func(t *testing.T) {
		raw := []byte(`{"model":"auto","messages":[{"role":"user","content":"看这个` + footer + `"},{"role":"assistant","content":"已修好。` + footer + `"},{"role":"user","content":"继续"}]}`)
		got, changed := StripFeedbackFooters(raw, ProtocolChat)
		require.True(t, changed)
		assert.Equal(t, "看这个"+footer, gjson.GetBytes(got, "messages.0.content").String())
		assert.Equal(t, "已修好。", gjson.GetBytes(got, "messages.1.content").String())
	})

	t.Run("claude messages strips text block and keeps cache_control", func(t *testing.T) {
		raw := []byte(`{"model":"auto","messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"..."},{"type":"text","text":"修复完成` + footer + `","cache_control":{"type":"ephemeral"}}]}]}`)
		got, changed := StripFeedbackFooters(raw, ProtocolAnthropic)
		require.True(t, changed)
		assert.Equal(t, "修复完成", gjson.GetBytes(got, "messages.0.content.1.text").String())
		assert.Equal(t, "ephemeral", gjson.GetBytes(got, "messages.0.content.1.cache_control.type").String())
	})

	t.Run("openai responses strips assistant output_text and tolerates CRLF", func(t *testing.T) {
		crlfFooter := `\r\n\r\n---\r\n*路由反馈：[👍 满意](https://maas.example.com/api/f?c=Ab12Cd34Ef56&v=1) · [👎 不佳](https://maas.example.com/api/f?c=Ab12Cd34Ef56&v=-1)*`
		raw := []byte(`{"model":"auto","input":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"答案如下` + crlfFooter + `"}]}]}`)
		got, changed := StripFeedbackFooters(raw, ProtocolResponses)
		require.True(t, changed)
		assert.Equal(t, "答案如下", gjson.GetBytes(got, "input.0.content.0.text").String())
	})
}
