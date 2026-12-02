package autorouter

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRequestParamsKeepsEverythingButTheConversation(t *testing.T) {
	tests := []struct {
		name     string
		protocol Protocol
		body     string
		want     string
	}{
		{
			name:     "chat keeps sampling knobs and merged extra_body fields",
			protocol: ProtocolChat,
			body:     `{"model":"auto","experiment_id":"tau3_bench_1","temperature":0.2,"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function"}]}`,
			want:     `{"model":"auto","experiment_id":"tau3_bench_1","temperature":0.2}`,
		},
		{
			name:     "anthropic also drops the system prompt",
			protocol: ProtocolAnthropic,
			body:     `{"system":"sys","messages":[],"max_tokens":8,"metadata":{"user_id":"u1"}}`,
			want:     `{"max_tokens":8,"metadata":{"user_id":"u1"}}`,
		},
		{
			name:     "responses drops instructions and input",
			protocol: ProtocolResponses,
			body:     `{"instructions":"sys","input":"hi","reasoning":{"effort":"high"}}`,
			want:     `{"reasoning":{"effort":"high"}}`,
		},
		{
			name:     "large integers keep their digits",
			protocol: ProtocolChat,
			body:     `{"run_id":9007199254740993,"messages":[]}`,
			want:     `{"run_id":9007199254740993}`,
		},
		{name: "only conversation fields", protocol: ProtocolChat, body: `{"messages":[],"tools":[]}`, want: ""},
		{name: "unknown protocol", protocol: Protocol("gemini"), body: `{"temperature":1}`, want: ""},
		{name: "not an object", protocol: ProtocolChat, body: `[1,2]`, want: ""},
		{name: "not json", protocol: ProtocolChat, body: `nope`, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, RequestParams([]byte(tt.body), tt.protocol, 2048))
		})
	}
}

// 超出上限的字段整个丢掉，后面放得下的照样保留，结果始终是合法 JSON。
func TestRequestParamsDropsWholeFieldsThatDoNotFit(t *testing.T) {
	body := `{"a":1,"big":"` + strings.Repeat("x", 100) + `","b":2,"messages":[]}`

	got := RequestParams([]byte(body), ProtocolChat, 30)

	assert.Equal(t, `{"a":1,"b":2}`, got)
	assert.Empty(t, RequestParams([]byte(body), ProtocolChat, 5), "nothing fits")
}

func TestRequestParamsWithMetaInjectsSearchableExperimentTags(t *testing.T) {
	body := `{"model":"auto","temperature":0.3,"messages":[{"role":"user","content":"hi"}]}`
	got := RequestParamsWithMeta([]byte(body), ProtocolChat, map[string]string{
		"_auto_exp":      "exp_kv_1",
		"_auto_strategy": "algo_b",
		"_auto_var":      "treatment",
	}, 2048)
	assert.Equal(t, `{"_auto_exp":"exp_kv_1","_auto_strategy":"algo_b","_auto_var":"treatment","model":"auto","temperature":0.3}`, got)
}

func TestInspectAndSanitizePromptComposableHeadTailAndMediaRef(t *testing.T) {
	b64 := strings.Repeat("A", 400)
	anthropicBody := `{
		"system":[{"type":"text","text":"sys prompt","cache_control":{"type":"ephemeral"}}],
		"messages":[
			{"role":"user","content":[{"type":"text","text":"turn 1"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + b64 + `"}}]},
			{"role":"assistant","content":[{"type":"thinking","thinking":"deep cot","signature":"sig_123"},{"type":"tool_use","name":"bash","input":{"cmd":"ls"}}]},
			{"role":"user","content":[{"type":"tool_result","content":"file1.go"}]},
			{"role":"assistant","content":"reading file1"},
			{"role":"user","content":[{"type":"tool_result","content":"package main"}]}
		]
	}`

	// head=2 + tail=1 组合窗口（共 6 条：system + 5 messages -> 保留前 2 条 + omitted(3) + 最后 1 条）
	insp := InspectAndSanitizePrompt([]byte(anthropicBody), ProtocolAnthropic, MessageWindowSpec{
		Mode: MessagesModeWindow,
		Head: 2,
		Tail: 1,
	})
	assert.True(t, insp.IsToolResultTurn)
	assert.True(t, insp.HasSignedThinkingBlocks)
	assert.True(t, insp.ClientCacheControl)
	if assert.Len(t, insp.Messages, 4) {
		assert.Equal(t, "system", insp.Messages[0].Role)
		assert.Equal(t, "user", insp.Messages[1].Role)
		if assert.Len(t, insp.Messages[1].Parts, 2) {
			assert.Equal(t, "media_ref", insp.Messages[1].Parts[1].Type)
			assert.Equal(t, "image/png", insp.Messages[1].Parts[1].Mime)
			assert.Equal(t, 300, insp.Messages[1].Parts[1].ApproxBytes)
			assert.Empty(t, insp.Messages[1].Parts[1].Text, "base64 data must be stripped")
		}
		assert.Equal(t, "omitted", insp.Messages[2].Role)
		assert.Equal(t, 3, insp.Messages[2].OmittedCount)
		assert.Equal(t, "user", insp.Messages[3].Role)
		assert.Equal(t, "tool_result", insp.Messages[3].Parts[0].Type)
	}

	// none 模式不构建消息切片，但步态信号照常提取
	noneInsp := InspectAndSanitizePrompt([]byte(anthropicBody), ProtocolAnthropic, MessageWindowSpec{Mode: MessagesModeNone})
	assert.True(t, noneInsp.IsToolResultTurn)
	assert.True(t, noneInsp.HasSignedThinkingBlocks)
	assert.Nil(t, noneInsp.Messages)
}
