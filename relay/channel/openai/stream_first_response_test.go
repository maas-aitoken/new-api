package openai

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHasOpenAIStreamOutput(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		data string
		want bool
	}{
		{
			name: "role and empty content keepalive chunk",
			data: `{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1700000005,"model":"gpt-4o","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}`,
			want: false,
		},
		{
			name: "role only chunk",
			data: `{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1700000000,"model":"gpt-4o","choices":[{"index":0,"delta":{"role":"assistant"}}]}`,
			want: false,
		},
		{
			name: "null content and empty tool calls",
			data: `{"choices":[{"index":0,"delta":{"role":"assistant","content":null,"reasoning_content":null,"tool_calls":[]},"finish_reason":null}]}`,
			want: false,
		},
		{
			name: "usage only chunk with empty choices",
			data: `{"id":"chatcmpl-1","choices":[],"usage":{"prompt_tokens":100,"completion_tokens":0,"total_tokens":100}}`,
			want: false,
		},
		{
			name: "zero output content filter terminal chunk",
			data: `{"choices":[{"index":0,"delta":{"content":""},"finish_reason":"content_filter"}],"usage":{"prompt_tokens":100,"completion_tokens":0,"total_tokens":100}}`,
			want: false,
		},
		{
			name: "legacy completions empty text",
			data: `{"choices":[{"index":0,"text":"","finish_reason":null}]}`,
			want: false,
		},
		{
			name: "inline error object",
			data: `{"error":{"message":"upstream failed","type":"server_error"}}`,
			want: false,
		},
		{
			name: "non-json payload",
			data: `not-json`,
			want: false,
		},
		{
			name: "text content token",
			data: `{"choices":[{"index":0,"delta":{"content":"Hello"}}]}`,
			want: true,
		},
		{
			name: "whitespace content token",
			data: `{"choices":[{"index":0,"delta":{"content":" "}}]}`,
			want: true,
		},
		{
			name: "reasoning_content token",
			data: `{"choices":[{"index":0,"delta":{"reasoning_content":"The"}}]}`,
			want: true,
		},
		{
			name: "reasoning alias token",
			data: `{"choices":[{"index":0,"delta":{"reasoning":"Step 1"}}]}`,
			want: true,
		},
		{
			name: "reasoning_details array",
			data: `{"choices":[{"index":0,"delta":{"reasoning_details":[{"type":"reasoning.text","text":"step"}]}}]}`,
			want: true,
		},
		{
			name: "refusal token",
			data: `{"choices":[{"index":0,"delta":{"refusal":"I cannot help with that."}}]}`,
			want: true,
		},
		{
			name: "tool_calls chunk",
			data: `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_weather","arguments":""}}]}}]}`,
			want: true,
		},
		{
			name: "legacy function_call chunk",
			data: `{"choices":[{"index":0,"delta":{"function_call":{"name":"get_weather","arguments":""}}}]}`,
			want: true,
		},
		{
			name: "audio chunk",
			data: `{"choices":[{"index":0,"delta":{"audio":{"id":"audio_1","data":"//uQ"}}}]}`,
			want: true,
		},
		{
			name: "annotations chunk",
			data: `{"choices":[{"index":0,"delta":{"annotations":[{"type":"url_citation"}]}}]}`,
			want: true,
		},
		{
			name: "multimodal content array",
			data: `{"choices":[{"index":0,"delta":{"content":[{"type":"text","text":"Hi"}]}}]}`,
			want: true,
		},
		{
			name: "legacy completions non-empty text",
			data: `{"choices":[{"index":0,"text":"Hello"}]}`,
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, hasOpenAIStreamOutput(tt.data))
		})
	}
}

func TestOaiStreamHandler_FirstResponseTimeSkipsEmptyChunks(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	pr, pw := io.Pipe()
	go func() {
		defer pw.Close()
		_, _ = fmt.Fprint(pw, "data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1700000005,\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"\"},\"finish_reason\":null}]}\n\n")
		time.Sleep(80 * time.Millisecond)
		_, _ = fmt.Fprint(pw, "data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1700000000,\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"Think\"},\"finish_reason\":null}]}\n\n")
		_, _ = fmt.Fprint(pw, "data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1700000000,\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Hello\"},\"finish_reason\":null}]}\n\n")
		_, _ = fmt.Fprint(pw, "data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1700000000,\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":10,\"total_tokens\":110}}\n\n")
		_, _ = fmt.Fprint(pw, "data: [DONE]\n\n")
	}()

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	stream := true
	info, err := relaycommon.GenRelayInfo(c, types.RelayFormatOpenAI, &dto.GeneralOpenAIRequest{Model: "gpt-4o", Stream: &stream}, nil)
	require.NoError(t, err)
	info.ChannelMeta = &relaycommon.ChannelMeta{UpstreamModelName: "gpt-4o"}
	info.DisablePing = true

	usage, apiErr := OaiStreamHandler(c, info, &http.Response{Body: pr})
	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	assert.Equal(t, 100, usage.PromptTokens)
	assert.Equal(t, 10, usage.CompletionTokens)
	assert.True(t, info.HasSendResponse())
	assert.GreaterOrEqual(t, info.FirstResponseTime.Sub(info.StartTime), 70*time.Millisecond)
	assert.Contains(t, recorder.Body.String(), `"reasoning_content":"Think"`)
	assert.Contains(t, recorder.Body.String(), `"content":"Hello"`)
}

func TestOaiStreamHandler_ZeroOutputDoesNotSetFirstResponseTime(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	body := strings.Join([]string{
		`data: {"id":"chatcmpl-2","object":"chat.completion.chunk","created":1700000005,"model":"gpt-4o-mini","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}`,
		`data: {"id":"chatcmpl-2","object":"chat.completion.chunk","created":1700000000,"model":"gpt-4o-mini","choices":[{"index":0,"delta":{"content":""},"finish_reason":"content_filter"}],"usage":{"prompt_tokens":100,"completion_tokens":0,"total_tokens":100}}`,
		`data: [DONE]`,
		``,
	}, "\n\n")

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	stream := true
	info, err := relaycommon.GenRelayInfo(c, types.RelayFormatOpenAI, &dto.GeneralOpenAIRequest{Model: "gpt-4o-mini", Stream: &stream}, nil)
	require.NoError(t, err)
	info.ChannelMeta = &relaycommon.ChannelMeta{UpstreamModelName: "gpt-4o-mini"}
	info.DisablePing = true

	usage, apiErr := OaiStreamHandler(c, info, &http.Response{Body: io.NopCloser(strings.NewReader(body))})
	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	assert.Equal(t, 0, usage.CompletionTokens)
	assert.False(t, info.HasSendResponse())
}

func TestRenameReasoningToContent(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		holder string
		body   string
		want   string
	}{
		{
			name:   "stream chunk with reasoning only",
			holder: "delta",
			body:   `{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1700000000,"model":"GLM-5.4-FP8","choices":[{"index":0,"delta":{"reasoning":"The user is asking me to list fruits in Chinese: 苹果, 香蕉, "},"finish_reason":null}]}`,
			want:   `{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1700000000,"model":"GLM-5.4-FP8","choices":[{"index":0,"delta":{"reasoning_content":"The user is asking me to list fruits in Chinese: 苹果, 香蕉, "},"finish_reason":null}]}`,
		},
		{
			name:   "non-stream response with reasoning only",
			holder: "message",
			body:   `{"id":"chatcmpl-1","object":"chat.completion","model":"GLM-5.4-FP8","choices":[{"index":0,"message":{"role":"assistant","content":null,"reasoning":"苹果, 香蕉, "},"finish_reason":"stop","stop_reason":"橘子"}],"usage":{"prompt_tokens":38,"completion_tokens":22,"total_tokens":60}}`,
			want:   `{"id":"chatcmpl-1","object":"chat.completion","model":"GLM-5.4-FP8","choices":[{"index":0,"message":{"role":"assistant","content":null,"reasoning_content":"苹果, 香蕉, "},"finish_reason":"stop","stop_reason":"橘子"}],"usage":{"prompt_tokens":38,"completion_tokens":22,"total_tokens":60}}`,
		},
		{
			name:   "empty reasoning_content string is filled",
			holder: "delta",
			body:   `{"choices":[{"index":0,"delta":{"reasoning_content":"","reasoning":"thinking"}}]}`,
			want:   `{"choices":[{"index":0,"delta":{"reasoning_content":"thinking"}}]}`,
		},
		{
			name:   "null reasoning_content is filled",
			holder: "delta",
			body:   `{"choices":[{"index":0,"delta":{"reasoning_content":null,"reasoning":"thinking"}}]}`,
			want:   `{"choices":[{"index":0,"delta":{"reasoning_content":"thinking"}}]}`,
		},
		{
			name:   "only the choice carrying reasoning is rewritten",
			holder: "delta",
			body:   `{"choices":[{"index":0,"delta":{"content":"answer"}},{"index":1,"delta":{"reasoning":"thinking"}}]}`,
			want:   `{"choices":[{"index":0,"delta":{"content":"answer"}},{"index":1,"delta":{"reasoning_content":"thinking"}}]}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := renameReasoningToContent([]byte(tt.body), tt.holder)
			assert.JSONEq(t, tt.want, string(got))
			assert.NotContains(t, string(got), `"reasoning":`)
		})
	}

	untouched := []struct {
		name   string
		holder string
		body   string
	}{
		{name: "no reasoning field", holder: "delta", body: `{"choices":[{"index":0,"delta":{"content":"Hello"},"finish_reason":"stop"}]}`},
		{name: "both fields carry text", holder: "delta", body: `{"choices":[{"index":0,"delta":{"reasoning_content":"first","reasoning":"second"}}]}`},
		{name: "empty reasoning string", holder: "delta", body: `{"choices":[{"index":0,"delta":{"reasoning":""}}]}`},
		{name: "null reasoning", holder: "message", body: `{"choices":[{"index":0,"message":{"role":"assistant","reasoning":null}}]}`},
		{name: "non-string reasoning", holder: "delta", body: `{"choices":[{"index":0,"delta":{"reasoning":{"text":"thinking"}}}]}`},
		{name: "reasoning mentioned in content text", holder: "delta", body: `{"choices":[{"index":0,"delta":{"content":"the field \"reasoning\" is not set"}}]}`},
		{name: "usage only chunk", holder: "delta", body: `{"id":"chatcmpl-1","choices":[],"usage":{"prompt_tokens":38}}`},
	}
	for _, tt := range untouched {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.body, string(renameReasoningToContent([]byte(tt.body), tt.holder)))
		})
	}
}

func TestOaiStreamHandler_RenamesUpstreamReasoning(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	body := strings.Join([]string{
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","model":"GLM-5.4-FP8","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`,
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","model":"GLM-5.4-FP8","choices":[{"index":0,"delta":{"reasoning":"The user is asking me to list fruits in Chinese: 苹果, 香蕉, "},"finish_reason":null}]}`,
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","model":"GLM-5.4-FP8","choices":[{"index":0,"delta":{},"finish_reason":"stop","stop_reason":"橘子"}]}`,
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","model":"GLM-5.4-FP8","choices":[],"usage":{"prompt_tokens":38,"completion_tokens":24,"total_tokens":62,"completion_tokens_details":{"reasoning_tokens":24}}}`,
		`data: [DONE]`,
		``,
	}, "\n\n")

	for _, tt := range []struct {
		name        string
		forceFormat bool
	}{
		{name: "raw passthrough", forceFormat: false},
		{name: "force format", forceFormat: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

			stream := true
			request := &dto.GeneralOpenAIRequest{Model: "glm-5.4", Stream: &stream, StreamOptions: &dto.StreamOptions{IncludeUsage: true}}
			info, err := relaycommon.GenRelayInfo(c, types.RelayFormatOpenAI, request, nil)
			require.NoError(t, err)
			info.ChannelMeta = &relaycommon.ChannelMeta{UpstreamModelName: "glm-5.4"}
			info.ChannelSetting.ForceFormat = tt.forceFormat
			// 线上由 compatible_handler 按请求的 stream_options 置位，这里直接设置
			info.ShouldIncludeUsage = true
			info.DisablePing = true

			usage, apiErr := OaiStreamHandler(c, info, &http.Response{Body: io.NopCloser(strings.NewReader(body))})
			require.Nil(t, apiErr)
			require.NotNil(t, usage)
			assert.Equal(t, 38, usage.PromptTokens)
			assert.Equal(t, 24, usage.CompletionTokens)

			sent := recorder.Body.String()
			assert.Contains(t, sent, `"reasoning_content":"The user is asking me to list fruits in Chinese: 苹果, 香蕉, "`)
			assert.NotContains(t, sent, `"reasoning":`)
			assert.Contains(t, sent, `"finish_reason":"stop"`)
			// 强制格式化会丢掉 DTO 之外的字段，stop_reason 只有原样转发时才保留
			if !tt.forceFormat {
				assert.Contains(t, sent, `"stop_reason":"橘子"`)
			}
			assert.Contains(t, sent, `"reasoning_tokens":24`)
		})
	}
}

func TestOpenaiHandler_RenamesUpstreamReasoning(t *testing.T) {
	upstream := `{"id":"chatcmpl-1","object":"chat.completion","model":"GLM-5.4-FP8","choices":[{"index":0,"message":{"role":"assistant","content":null,"reasoning":"The user is asking me to list fruits in Chinese: 苹果, 香蕉, "},"finish_reason":"stop","stop_reason":"橘子"}],"usage":{"prompt_tokens":38,"completion_tokens":22,"total_tokens":60,"completion_tokens_details":{"reasoning_tokens":22}}}`

	for _, tt := range []struct {
		name        string
		forceFormat bool
	}{
		{name: "raw passthrough", forceFormat: false},
		{name: "force format", forceFormat: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

			info, err := relaycommon.GenRelayInfo(c, types.RelayFormatOpenAI, &dto.GeneralOpenAIRequest{Model: "glm-5.4"}, nil)
			require.NoError(t, err)
			info.ChannelMeta = &relaycommon.ChannelMeta{UpstreamModelName: "glm-5.4"}
			info.ChannelSetting.ForceFormat = tt.forceFormat
			info.DisablePing = true

			usage, apiErr := OpenaiHandler(c, info, &http.Response{Body: io.NopCloser(strings.NewReader(upstream)), Header: http.Header{}})
			require.Nil(t, apiErr)
			require.NotNil(t, usage)
			assert.Equal(t, 22, usage.CompletionTokens)

			sent := recorder.Body.String()
			assert.Contains(t, sent, `"reasoning_content":"The user is asking me to list fruits in Chinese: 苹果, 香蕉, "`)
			assert.NotContains(t, sent, `"reasoning":`)
			assert.Contains(t, sent, `"finish_reason":"stop"`)
			if !tt.forceFormat {
				assert.Contains(t, sent, `"stop_reason":"橘子"`)
			}
			assert.Contains(t, sent, `"reasoning_tokens":22`)
		})
	}
}
