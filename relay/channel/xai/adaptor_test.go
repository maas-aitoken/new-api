package xai

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newClaudeFormatTestContext(t *testing.T, isStream bool) (*gin.Context, *httptest.ResponseRecorder, *relaycommon.RelayInfo) {
	t.Helper()

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	c.Set(common.RequestIdKey, "xai-claude-test")

	info := &relaycommon.RelayInfo{
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType:          constant.ChannelTypeXai,
			ChannelBaseUrl:       "http://xai.test",
			UpstreamModelName:    "grok-4.6",
			SupportStreamOptions: true,
		},
		RelayFormat:       types.RelayFormatClaude,
		RequestURLPath:    "/v1/messages",
		IsStream:          isStream,
		DisablePing:       true,
		ClaudeConvertInfo: &relaycommon.ClaudeConvertInfo{LastMessagesType: relaycommon.LastMessageTypeNone},
	}
	return c, recorder, info
}

func TestClaudeRequestIsSentAsChatCompletions(t *testing.T) {
	c, _, info := newClaudeFormatTestContext(t, true)
	stream := true
	request := &dto.ClaudeRequest{
		Model:     "grok-4.6",
		System:    "be brief",
		MaxTokens: lo.ToPtr(uint(512)),
		Stream:    &stream,
		Messages:  []dto.ClaudeMessage{{Role: "user", Content: "hello"}},
	}

	adaptor := &Adaptor{}
	adaptor.Init(info)
	converted, err := adaptor.ConvertClaudeRequest(c, info, request)
	require.NoError(t, err)

	openaiRequest, ok := converted.(*dto.GeneralOpenAIRequest)
	require.True(t, ok, "got %T", converted)
	assert.Equal(t, "grok-4.6", openaiRequest.Model)
	require.Len(t, openaiRequest.Messages, 2)
	assert.Equal(t, "system", openaiRequest.Messages[0].Role)
	assert.Equal(t, "be brief", openaiRequest.Messages[0].StringContent())
	assert.Equal(t, "user", openaiRequest.Messages[1].Role)
	assert.Equal(t, "hello", openaiRequest.Messages[1].StringContent())
	require.NotNil(t, openaiRequest.StreamOptions)
	assert.True(t, openaiRequest.StreamOptions.IncludeUsage)

	url, err := adaptor.GetRequestURL(info)
	require.NoError(t, err)
	assert.Equal(t, "http://xai.test/v1/chat/completions", url)
}

// xAI reports reasoning tokens outside completion_tokens; the Claude client
// and billing both see output tokens as total_tokens - prompt_tokens.
func TestClaudeFormatResponses(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	t.Run("stream", func(t *testing.T) {
		body := strings.Join([]string{
			`data: {"id":"x1","object":"chat.completion.chunk","created":1,"model":"grok-4.6","choices":[{"index":0,"delta":{"role":"assistant","content":"hel"}}]}`,
			`data: {"id":"x1","object":"chat.completion.chunk","created":1,"model":"grok-4.6","choices":[{"index":0,"delta":{"content":"lo"},"finish_reason":"stop"}]}`,
			`data: {"id":"x1","object":"chat.completion.chunk","created":1,"model":"grok-4.6","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":30,"completion_tokens_details":{"reasoning_tokens":18}}}`,
			`data: [DONE]`,
			``,
		}, "\n")
		c, recorder, info := newClaudeFormatTestContext(t, true)
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(body)),
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		}

		usageAny, apiErr := (&Adaptor{}).DoResponse(c, resp, info)
		require.Nil(t, apiErr)
		usage, ok := usageAny.(*dto.Usage)
		require.True(t, ok)
		assert.Equal(t, 10, usage.PromptTokens)
		assert.Equal(t, 20, usage.CompletionTokens)

		got := recorder.Body.String()
		assert.Equal(t, 1, strings.Count(got, "event: message_start\n"))
		assert.Contains(t, got, `"text":"hel"`)
		assert.Contains(t, got, `"text":"lo"`)
		assert.Equal(t, 1, strings.Count(got, "event: message_stop\n"))
		assert.NotContains(t, got, "chat.completion.chunk")
		assert.NotContains(t, got, "[DONE]")

		lastDelta := ""
		for frame := range strings.SplitSeq(got, "\n\n") {
			if strings.HasPrefix(frame, "event: message_delta\n") {
				lastDelta = frame
			}
		}
		assert.Contains(t, lastDelta, `"output_tokens":20`)
	})

	t.Run("non-stream", func(t *testing.T) {
		body := `{"id":"x2","object":"chat.completion","created":1,"model":"grok-4.6","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":30,"completion_tokens_details":{"reasoning_tokens":18}}}`
		c, recorder, info := newClaudeFormatTestContext(t, false)
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(body)),
			Header:     http.Header{"Content-Type": []string{"application/json"}},
		}

		usageAny, apiErr := (&Adaptor{}).DoResponse(c, resp, info)
		require.Nil(t, apiErr)
		usage, ok := usageAny.(*dto.Usage)
		require.True(t, ok)
		assert.Equal(t, 20, usage.CompletionTokens)

		var claudeResponse dto.ClaudeResponse
		require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &claudeResponse))
		assert.Equal(t, "message", claudeResponse.Type)
		require.Len(t, claudeResponse.Content, 1)
		assert.Equal(t, "hello", claudeResponse.Content[0].GetText())
		require.NotNil(t, claudeResponse.Usage)
		assert.Equal(t, 10, claudeResponse.Usage.InputTokens)
		assert.Equal(t, 20, claudeResponse.Usage.OutputTokens)
	})
}
