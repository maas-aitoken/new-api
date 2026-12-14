package service

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/observability"
	"github.com/QuantumNous/new-api/pkg/autorouter"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service/capability"
	"github.com/QuantumNous/new-api/setting/autorouter_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

const (
	testJevAPIKey = "test-jev-key"
	testJevModel  = "test/jev"
)

// fakeJev answers by the current task: "hard" is a very difficult coding task,
// "ok" is unclassifiable, "still broken" is unclassifiable too but would
// gain from a larger model, "split" spreads the task type over several leaves
// so that the most probable one stays well below half, anything else is a
// simple question. Every answer continues the previous task unless the task
// says otherwise. It expects the key and model that useAutoRouterSetting
// configures, and that no request asks the retired mode question.
func fakeJev(t *testing.T, calls *atomic.Int32, delay time.Duration) *httptest.Server {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		time.Sleep(delay)
		var payload struct {
			Model     string            `json:"model"`
			State     map[string]string `json:"state"`
			Questions map[string]struct {
				Type     string `json:"type"`
				Criteria any    `json:"criteria"`
			} `json:"questions"`
		}
		require.NoError(t, common.DecodeJson(r.Body, &payload))
		assert.Equal(t, "Bearer "+testJevAPIKey, r.Header.Get("Authorization"))
		assert.Equal(t, testJevModel, payload.Model)
		assert.NotContains(t, payload.Questions, "mode", "jev 不再判断 mode")
		taskType, difficulty := "general.chat", "0"
		probabilities, benefit, taskChange := "", "0.1", "0.1"
		switch payload.State["current_task"] {
		case "hard":
			taskType, difficulty = "code.build", "3"
		case "ok":
			taskType = autorouter.TaskTypeUnknown
		case "still broken":
			taskType, benefit = autorouter.TaskTypeUnknown, "0.8"
		case "new":
			taskType, taskChange = "general.chat", "1.0"
		case "split":
			// 概率最高的叶子是 general.chat，但只有 0.4；code 下的两个叶子加起来 0.6。
			difficulty = "3"
			probabilities = `"general.chat":0.4,"code.build":0.35,"code.ops":0.25`
		}
		if probabilities == "" {
			probabilities = `"` + taskType + `":0.9`
		}
		_, _ = w.Write([]byte(`{"answers":{
			"task_type":{"type":"choice","choice":"` + taskType + `","probabilities":{` + probabilities + `}},
			"difficulty":{"type":"score","probabilities":{"` + difficulty + `":0.8}},
			"task_change":{"type":"noul","noul":` + taskChange + `},
			"larger_model_benefit":{"type":"noul","noul":` + benefit + `}}}`))
	}))
	t.Cleanup(server.Close)
	return server
}

func useAutoRouterSetting(t *testing.T, endpoint string, timeoutMs int) {
	setting := autorouter_setting.GetAutoRouterSetting()
	saved := *setting
	t.Cleanup(func() { *setting = saved })
	t.Setenv("JEV_ENDPOINT", endpoint)
	t.Setenv("JEV_API_KEY", testJevAPIKey)
	t.Setenv("JEV_MODEL", testJevModel)
	setting.Enabled = true
	setting.JevTimeoutMs = timeoutMs
	setting.TaskModels = map[string][]string{
		"code.build":   {"coder"},
		"general.chat": {"chat"},
	}
	setting.DefaultModels = []string{"general"}
	setting.RankSources = map[string]string{"taxonomy_version": autorouter.TaxonomyVersion}
	setting.DifficultyEfforts = []string{"low", "medium", "high", "xhigh"}
	setting.DefaultEffort = "medium"
	setting.PreferenceWeights = autorouter.PreferenceWeights{
		autorouter.PreferenceCapability: {Quality: 1, Cost: 0},
		autorouter.PreferenceBalanced:   {Quality: 0.93, Cost: 0.07},
		autorouter.PreferenceCost:       {Quality: 0.7, Cost: 0.3},
	}
}

func newAutoRouterContext(tokenID int, body string) *gin.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	common.SetContextKey(c, constant.ContextKeyTokenId, tokenID)
	return c
}

// candidatesFrom 把"这个模型名能不能用"的判定包成 AutoCandidates。
// 这些用例不区分客户端的推理字段，也不关心渠道。
func candidatesFrom(serves func(name string) bool) AutoCandidates {
	return AutoCandidates{
		Serves:   func(name string, _ bool) bool { return serves(name) },
		Channels: func(string) []int { return nil },
	}
}

var allModelsAvailable = candidatesFrom(func(string) bool { return true })

// encryptedSubAgentBody 是子 agent 的任务：文字被加密读不出来，只有会话 id 可用。
func encryptedSubAgentBody(session string) string {
	return `{"client_metadata":{"session_id":"` + session + `"},"input":[{"type":"agent_message","content":[
		{"type":"input_text","text":"Message Type: NEW_TASK\nTask name: /root/scan\nSender: /root\nPayload:"},
		{"type":"encrypted_content","encrypted_content":"gAAA"}]}]}`
}

func TestResolveAutoModelCachesDecisionPerInstruction(t *testing.T) {
	var calls atomic.Int32
	useAutoRouterSetting(t, fakeJev(t, &calls, 0).URL, 1000)
	body := `{"model":"auto","messages":[{"role":"user","content":"hard"}]}`

	first, err := ResolveAutoModel(newAutoRouterContext(9101, body), allModelsAvailable)
	require.NoError(t, err)
	assert.Equal(t, "coder-xhigh", first.ResolvedModel)
	assert.Equal(t, autorouter.Route{Profile: "code.build", Model: "coder", Effort: "xhigh"}, first.Route)
	assert.Equal(t, autorouter.SourceJev, first.Source)
	require.NotNil(t, first.Jev)
	assert.NotEmpty(t, first.Jev.Response)

	c := newAutoRouterContext(9101, body)
	second, err := ResolveAutoModel(c, allModelsAvailable)
	require.NoError(t, err)
	assert.Equal(t, "coder-xhigh", second.ResolvedModel)
	assert.Equal(t, autorouter.SourceCache, second.Source)
	assert.Nil(t, second.Jev, "a cache hit must not carry jev output")
	assert.Equal(t, int32(1), calls.Load())
	assert.Equal(t, "code.build", common.GetContextKeyString(c, constant.ContextKeySchedulerWorkload))
	assert.True(t, common.GetContextKeyBool(c, constant.ContextKeyAutoRouted), "every resolved request is marked, a cache hit included")

	_, err = ResolveAutoModel(newAutoRouterContext(9102, body), allModelsAvailable)
	require.NoError(t, err)
	assert.Equal(t, int32(2), calls.Load(), "another token must not share the decision")
}

func TestResolveAutoModelFollowsPreviousRoute(t *testing.T) {
	var calls atomic.Int32
	useAutoRouterSetting(t, fakeJev(t, &calls, 0).URL, 1000)

	_, err := ResolveAutoModel(newAutoRouterContext(9201, `{"messages":[{"role":"user","content":"hard"}]}`), allModelsAvailable)
	require.NoError(t, err)

	unknown, err := ResolveAutoModel(newAutoRouterContext(9201, `{"messages":[
		{"role":"user","content":"hard"},{"role":"assistant","content":"done"},{"role":"user","content":"ok"}]}`), allModelsAvailable)
	require.NoError(t, err)
	assert.Equal(t, "coder-xhigh", unknown.ResolvedModel)
	assert.Equal(t, autorouter.SourceInherit, unknown.Source)
	assert.False(t, unknown.EffortOverride, "任务类型是 unknown 时沿用上一轮路由，不碰客户端的推理字段")
	require.NotNil(t, unknown.Decision)
	assert.Equal(t, autorouter.TaskTypeUnknown, unknown.Decision.TaskType)

	continued, err := ResolveAutoModel(newAutoRouterContext(9201, `{"messages":[
		{"role":"user","content":"hard"},{"role":"assistant","content":"done"},{"role":"user","content":"rename it"}]}`), allModelsAvailable)
	require.NoError(t, err)
	assert.Equal(t, "coder-low", continued.ResolvedModel, "a continuation keeps the model and lowers the effort when the current task is easier and larger-model benefit is low")
	assert.Equal(t, autorouter.SourceJev, continued.Source)
	assert.Equal(t, "general.chat", continued.Decision.TaskType)
	assert.True(t, continued.EffortOverride)

	retried, err := ResolveAutoModel(newAutoRouterContext(9201, `{"messages":[
		{"role":"user","content":"hard"},{"role":"assistant","content":"done"},{"role":"user","content":"still broken"}]}`), allModelsAvailable)
	require.NoError(t, err)
	assert.Equal(t, autorouter.Route{Profile: "code.build", Model: "coder", Effort: "max"}, retried.Route,
		"任务类型是 unknown 但大模型收益够高：沿用上一轮的模型，档位比上一轮高一档")
	assert.Equal(t, "coder-max", retried.ResolvedModel)
	assert.Equal(t, autorouter.SourceJev, retried.Source)
	assert.True(t, retried.EffortOverride, "档位由这次判断定下，覆盖客户端的推理字段")
}

// 只有上一轮的模型出自正确分类时，本轮的分类才延续它。上一轮 jev 失败、判断不合法或任务类型是
// unknown 时那个模型是兜底来的，本轮分类出任务类型就按本轮的榜单选；本轮仍没有分类时照旧沿用。
func TestResolveAutoModelContinuesOnlyAClassifiedPreviousRoute(t *testing.T) {
	var calls atomic.Int32
	jev := fakeJev(t, &calls, 0).URL
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	t.Cleanup(failing.Close)
	useAutoRouterSetting(t, jev, 1000)
	setting := autorouter_setting.GetAutoRouterSetting()
	setting.ContinuationTaskChange = 0.5
	turn := func(previous, current string) string {
		return `{"messages":[{"role":"user","content":"` + previous + `"},{"role":"assistant","content":"done"},{"role":"user","content":"` + current + `"}]}`
	}

	t.Run("a classified request after an unknown one ranks again", func(t *testing.T) {
		first, err := ResolveAutoModel(newAutoRouterContext(9261, `{"messages":[{"role":"user","content":"ok"}]}`), allModelsAvailable)
		require.NoError(t, err)
		require.Equal(t, "general-medium", first.ResolvedModel)

		next, err := ResolveAutoModel(newAutoRouterContext(9261, turn("ok", "rename it")), allModelsAvailable)
		require.NoError(t, err)
		assert.Equal(t, autorouter.Route{Profile: "general.chat", Model: "chat", Effort: "low"}, next.Route, "task_change 低也不延续兜底来的 general")
		assert.Equal(t, autorouter.SourceJev, next.Source)
		require.NotNil(t, next.Trace.Continuation)
		assert.True(t, next.Trace.Continuation.PreviousFallback)
		assert.False(t, next.Trace.Continuation.Continued)

		again, err := ResolveAutoModel(newAutoRouterContext(9261, turn("ok", "ok")), allModelsAvailable)
		require.NoError(t, err)
		assert.Equal(t, "general-medium", again.ResolvedModel, "本轮仍是 unknown 时照旧沿用上一轮的兜底模型")
		assert.Equal(t, autorouter.SourceInherit, again.Source)
	})

	t.Run("a classified request after a jev failure ranks again", func(t *testing.T) {
		t.Setenv("JEV_ENDPOINT", failing.URL)
		first, err := ResolveAutoModel(newAutoRouterContext(9262, `{"messages":[{"role":"user","content":"hard"}]}`), allModelsAvailable)
		t.Setenv("JEV_ENDPOINT", jev)
		require.NoError(t, err)
		require.Equal(t, "general-medium", first.ResolvedModel)

		next, err := ResolveAutoModel(newAutoRouterContext(9262, turn("hard", "rename it")), allModelsAvailable)
		require.NoError(t, err)
		assert.Equal(t, "chat-low", next.ResolvedModel)
		assert.True(t, next.Trace.Continuation.PreviousFallback)
	})

	t.Run("a model an unknown request kept from a classified one can still be continued", func(t *testing.T) {
		_, err := ResolveAutoModel(newAutoRouterContext(9263, `{"messages":[{"role":"user","content":"hard"}]}`), allModelsAvailable)
		require.NoError(t, err)
		unknown, err := ResolveAutoModel(newAutoRouterContext(9263, turn("hard", "ok")), allModelsAvailable)
		require.NoError(t, err)
		require.Equal(t, "coder-xhigh", unknown.ResolvedModel)

		next, err := ResolveAutoModel(newAutoRouterContext(9263, turn("ok", "rename it")), allModelsAvailable)
		require.NoError(t, err)
		assert.Equal(t, "coder-low", next.ResolvedModel, "coder 出自 hard 的正确分类，unknown 一轮只是沿用它；本轮变简单且收益低时保留模型并降档")
		require.NotNil(t, next.Trace.Continuation)
		assert.True(t, next.Trace.Continuation.Continued)
	})
}

// 概率最高的叶子哪怕只有 0.4，也按它的榜单选模型，code 下两个叶子加起来更高也不改走大类。
// 档位由 auto 定，会覆盖客户端自己写的推理字段。
func TestResolveAutoModelRoutesByTheMostProbableTaskType(t *testing.T) {
	var calls atomic.Int32
	useAutoRouterSetting(t, fakeJev(t, &calls, 0).URL, 1000)
	autorouter_setting.GetAutoRouterSetting().TaskModels["code"] = []string{"class-coder"}

	result, err := ResolveAutoModel(newAutoRouterContext(9451, `{"messages":[{"role":"user","content":"split"}]}`), allModelsAvailable)
	require.NoError(t, err)
	require.NotNil(t, result.Decision)
	assert.Less(t, result.Decision.TaskTypeProbability, 0.5, "概率最高的叶子没有过半")
	assert.Equal(t, autorouter.Route{Profile: "general.chat", Model: "chat", Effort: "xhigh"}, result.Route)
	assert.Equal(t, "leaf", result.Fallback())
	assert.Equal(t, autorouter.SourceJev, result.Source)
	assert.True(t, result.EffortOverride)
	assert.Equal(t, "chat-xhigh", result.ResolvedModel)
}

func TestResolveAutoModelEncryptedSubAgentInheritsSessionRoute(t *testing.T) {
	var calls atomic.Int32
	useAutoRouterSetting(t, fakeJev(t, &calls, 0).URL, 1000)
	subAgent := encryptedSubAgentBody

	_, err := ResolveAutoModel(newAutoRouterContext(9251, `{"client_metadata":{"session_id":"sess-a"},"input":[
		{"type":"message","role":"user","content":[{"type":"input_text","text":"hard"}]}]}`), allModelsAvailable)
	require.NoError(t, err)

	result, err := ResolveAutoModel(newAutoRouterContext(9251, subAgent("sess-a")), allModelsAvailable)
	require.NoError(t, err)
	assert.Equal(t, "coder-xhigh", result.ResolvedModel)
	assert.Equal(t, autorouter.SourceInherit, result.Source)
	assert.True(t, result.EffortOverride, "子 agent 继承的路由档位由判断定下，也继承覆盖推理字段的资格")
	assert.Nil(t, result.Jev)
	assert.Equal(t, int32(1), calls.Load())

	result, err = ResolveAutoModel(newAutoRouterContext(9251, subAgent("sess-b")), allModelsAvailable)
	require.NoError(t, err)
	assert.Equal(t, "general-medium", result.ResolvedModel, "an unknown session falls back to the default route")
	assert.Equal(t, autorouter.SourceDefault, result.Source)
	assert.False(t, result.EffortOverride)
}

func TestResolveAutoModelJevTimeoutFallsBackToDefault(t *testing.T) {
	var calls atomic.Int32
	useAutoRouterSetting(t, fakeJev(t, &calls, 200*time.Millisecond).URL, 50)

	result, err := ResolveAutoModel(newAutoRouterContext(9301, `{"messages":[{"role":"user","content":"hard"}]}`), allModelsAvailable)
	require.NoError(t, err, "a jev failure must not fail the request")
	assert.Equal(t, "general-medium", result.ResolvedModel)
	assert.Equal(t, autorouter.SourceDefault, result.Source)
	require.NotNil(t, result.Jev)
	assert.NotEmpty(t, result.Jev.Error)
	assert.Nil(t, result.Decision)
}

func TestResolveAutoModelOnlyPicksAvailableModels(t *testing.T) {
	var calls atomic.Int32
	useAutoRouterSetting(t, fakeJev(t, &calls, 0).URL, 1000)
	body := `{"messages":[{"role":"user","content":"hard"}]}`

	result, err := ResolveAutoModel(newAutoRouterContext(9401, body), candidatesFrom(func(model string) bool { return model == "coder-high" }))
	require.NoError(t, err)
	assert.Equal(t, "coder-high", result.ResolvedModel, "a missing effort variant falls to the nearest one")

	result, err = ResolveAutoModel(newAutoRouterContext(9401, body), candidatesFrom(func(model string) bool { return model == "general" }))
	require.NoError(t, err)
	assert.Equal(t, int32(1), calls.Load(), "the cached decision is reused, only the route is recomputed")
	assert.Equal(t, "general", result.ResolvedModel, "the bare model runs at the provider default effort")
	assert.Equal(t, "xhigh", result.Effort)

	_, err = ResolveAutoModel(newAutoRouterContext(9401, body), candidatesFrom(func(string) bool { return false }))
	require.Error(t, err)
}

func TestResolveAutoModelKeepsTurnRouteUntilItIsUnavailable(t *testing.T) {
	var calls atomic.Int32
	useAutoRouterSetting(t, fakeJev(t, &calls, 0).URL, 1000)
	body := `{"messages":[{"role":"user","content":"hard"}]}`

	first, err := ResolveAutoModel(newAutoRouterContext(9411, body), candidatesFrom(func(model string) bool { return model == "general" }))
	require.NoError(t, err)
	assert.Equal(t, "general", first.ResolvedModel)

	second, err := ResolveAutoModel(newAutoRouterContext(9411, body), allModelsAvailable)
	require.NoError(t, err)
	assert.Equal(t, "general-xhigh", second.ResolvedModel, "更多模型可用时，本轮仍用已选定的模型，只按可用变体落到对应档位")
	assert.Equal(t, autorouter.SourceCache, second.Source)

	third, err := ResolveAutoModel(newAutoRouterContext(9411, body), candidatesFrom(func(model string) bool { return !strings.HasPrefix(model, "general") }))
	require.NoError(t, err)
	assert.Equal(t, "coder-xhigh", third.ResolvedModel, "已选定的模型不可用时，按缓存的判断重新选")
	assert.Equal(t, autorouter.SourceCache, third.Source)
	assert.Equal(t, int32(1), calls.Load())
}

func TestResolveAutoModelReusesRouteWithinCurrentTurn(t *testing.T) {
	var calls atomic.Int32
	useAutoRouterSetting(t, fakeJev(t, &calls, 0).URL, 1000)
	setting := autorouter_setting.GetAutoRouterSetting()
	setting.TaskModels = map[string][]string{
		"code.build":   {"coder"},
		"general.chat": {"chat", "general"},
	}
	setting.TaskScores = map[string]map[string]float64{
		"code.build":   {"coder": 1},
		"general.chat": {"chat": 0.9, "general": 0.95},
	}
	prices := map[string]float64{"chat": 10, "general": 1, "coder": 1}
	candidates := func(allowed func(string) bool) AutoCandidates {
		return AutoCandidates{
			Serves:   func(name string, _ bool) bool { return allowed(name) },
			Channels: func(string) []int { return nil },
			Price: func(name string) (float64, bool) {
				price, ok := prices[name]
				return price, ok
			},
		}
	}

	_, err := ResolveAutoModel(newAutoRouterContext(9414, `{"messages":[{"role":"user","content":"hard"}]}`), candidates(func(name string) bool {
		return name == "coder"
	}))
	require.NoError(t, err)

	newTurn := `{"metadata":{"user_id":{"session_id":"sess-a"}},"messages":[
		{"role":"user","content":"hard"},
		{"role":"assistant","content":"done"},
		{"role":"user","content":"new"}
	]}`
	first, err := ResolveAutoModel(newAutoRouterContext(9414, newTurn), candidates(func(name string) bool {
		return name == "chat"
	}))
	require.NoError(t, err)
	assert.Equal(t, "chat", first.ResolvedModel)

	second, err := ResolveAutoModel(newAutoRouterContext(9414, newTurn), candidates(func(name string) bool {
		return name == "chat" || name == "general" || name == "coder"
	}))
	require.NoError(t, err)
	assert.Equal(t, "chat", second.ResolvedModel)
	assert.Equal(t, autorouter.SourceCache, second.Source)
	assert.Equal(t, int32(2), calls.Load())

	otherSession, err := ResolveAutoModel(newAutoRouterContext(9414, strings.Replace(newTurn, "sess-a", "sess-b", 1)), candidates(func(name string) bool {
		return name == "chat" || name == "general" || name == "coder"
	}))
	require.NoError(t, err)
	assert.Equal(t, "general", otherSession.ResolvedModel, "另一个会话使用独立的路由缓存")
	assert.Equal(t, int32(2), calls.Load(), "同一句话的判断仍可跨会话复用")
}

func TestResolveAutoModelKeepsSessionEffortOverrideAfterTurnReuse(t *testing.T) {
	var calls atomic.Int32
	useAutoRouterSetting(t, fakeJev(t, &calls, 0).URL, 1000)
	session := "sess-effort"
	hard := `{"client_metadata":{"session_id":"` + session + `"},"messages":[{"role":"user","content":"hard"}]}`
	_, err := ResolveAutoModel(newAutoRouterContext(9415, hard), allModelsAvailable)
	require.NoError(t, err)

	serves := AutoCandidates{
		Serves: func(name string, ignoreClientReasoning bool) bool {
			if ignoreClientReasoning {
				return name == "general"
			}
			return name == "coder" || name == "coder-xhigh"
		},
		Channels: func(string) []int { return nil },
	}
	unknown := `{"client_metadata":{"session_id":"` + session + `"},"messages":[
		{"role":"user","content":"hard"},
		{"role":"assistant","content":"done"},
		{"role":"user","content":"ok"}
	]}`
	_, err = ResolveAutoModel(newAutoRouterContext(9415, unknown), serves)
	require.NoError(t, err)
	_, err = ResolveAutoModel(newAutoRouterContext(9415, unknown), serves)
	require.NoError(t, err)

	subAgent, err := ResolveAutoModel(newAutoRouterContext(9415, encryptedSubAgentBody(session)), serves)
	require.NoError(t, err)
	assert.Equal(t, "coder-xhigh", subAgent.ResolvedModel)
	assert.False(t, subAgent.EffortOverride)
}

func TestResolveAutoRetryUpdatesSessionRoute(t *testing.T) {
	var calls atomic.Int32
	useAutoRouterSetting(t, fakeJev(t, &calls, 0).URL, 1000)
	setting := autorouter_setting.GetAutoRouterSetting()
	setting.DefaultModels = []string{"general"}
	session := "sess-retry"
	c := newAutoRouterContext(9416, `{"client_metadata":{"session_id":"`+session+`"},"messages":[{"role":"user","content":"hard"}]}`)
	_, err := ResolveAutoModel(c, allModelsAvailable)
	require.NoError(t, err)
	assert.Equal(t, "coder-xhigh", GetAutoRouterResult(c).ResolvedModel)

	ExcludeAutoModel(c, "coder")
	retry, ok := ResolveAutoRetryModel(c, allModelsAvailable)
	require.True(t, ok)
	assert.Equal(t, "general-xhigh", retry.ResolvedModel)
	RememberAutoRetrySuccess(c)

	subAgent, err := ResolveAutoModel(newAutoRouterContext(9416, encryptedSubAgentBody(session)), allModelsAvailable)
	require.NoError(t, err)
	assert.Equal(t, "general-xhigh", subAgent.ResolvedModel, "无文本子 agent 应继承重试后的会话路由")
}

func TestResolveAutoRetryUpdatesInheritedSessionRoute(t *testing.T) {
	var calls atomic.Int32
	useAutoRouterSetting(t, fakeJev(t, &calls, 0).URL, 1000)
	session := "sess-inherited-retry"
	_, err := ResolveAutoModel(newAutoRouterContext(9417, `{"client_metadata":{"session_id":"`+session+`"},"messages":[{"role":"user","content":"hard"}]}`), allModelsAvailable)
	require.NoError(t, err)

	retryContext := newAutoRouterContext(9417, encryptedSubAgentBody(session))
	inherited, err := ResolveAutoModel(retryContext, allModelsAvailable)
	require.NoError(t, err)
	assert.Equal(t, "coder-xhigh", inherited.ResolvedModel)
	ExcludeAutoModel(retryContext, "coder")
	retry, ok := ResolveAutoRetryModel(retryContext, allModelsAvailable)
	require.True(t, ok)
	assert.Equal(t, "general-medium", retry.ResolvedModel)
	RememberAutoRetrySuccess(retryContext)

	next, err := ResolveAutoModel(newAutoRouterContext(9417, encryptedSubAgentBody(session)), allModelsAvailable)
	require.NoError(t, err)
	assert.Equal(t, "general-medium", next.ResolvedModel, "后续无文本子 agent 应继承重试后的会话路由")
}

func TestResolveAutoModelSkipsModelTheConversationFailedOn(t *testing.T) {
	var calls atomic.Int32
	useAutoRouterSetting(t, fakeJev(t, &calls, 0).URL, 1000)
	session := "sess-failed-model"
	human := `{"client_metadata":{"session_id":"` + session + `"},"messages":[{"role":"user","content":"hard"}]}`

	failedRequest := newAutoRouterContext(9420, human)
	first, err := ResolveAutoModel(failedRequest, allModelsAvailable)
	require.NoError(t, err)
	require.Equal(t, "coder-xhigh", first.ResolvedModel)
	// The request ends with coder failing.
	ExcludeAutoModel(failedRequest, first.ResolvedModel)

	again, err := ResolveAutoModel(newAutoRouterContext(9420, human), allModelsAvailable)
	require.NoError(t, err)
	assert.Equal(t, autorouter.JudgmentCache, again.Trace.Judgment, "the cached decision is still used")
	assert.Equal(t, "general-xhigh", again.ResolvedModel, "the cached route of the failed model is not reused")
	assert.Equal(t, []string{"coder"}, again.Trace.FailedModels)
	assert.Equal(t, int32(1), calls.Load())

	subAgent, err := ResolveAutoModel(newAutoRouterContext(9420, encryptedSubAgentBody(session)), allModelsAvailable)
	require.NoError(t, err)
	assert.NotEqual(t, "coder", subAgent.Route.Model, "a sub-agent does not inherit the failed model")

	other, err := ResolveAutoModel(newAutoRouterContext(9420, `{"client_metadata":{"session_id":"sess-other"},"messages":[{"role":"user","content":"hard"}]}`), allModelsAvailable)
	require.NoError(t, err)
	assert.Equal(t, "coder-xhigh", other.ResolvedModel, "another conversation keeps the model")

	t.Run("concurrent requests of a conversation keep each other's failures", func(t *testing.T) {
		setting := autorouter_setting.GetAutoRouterSetting()
		previousDefaults := setting.DefaultModels
		setting.DefaultModels = []string{"general", "backup"}
		t.Cleanup(func() { setting.DefaultModels = previousDefaults })
		session := "sess-concurrent-failures"
		hard := `{"client_metadata":{"session_id":"` + session + `"},"messages":[{"role":"user","content":"hard"}]}`
		chatty := `{"client_metadata":{"session_id":"` + session + `"},"messages":[{"role":"user","content":"ok"}]}`
		onCoder := newAutoRouterContext(9422, hard)
		onGeneral := newAutoRouterContext(9422, chatty)
		first, err := ResolveAutoModel(onCoder, allModelsAvailable)
		require.NoError(t, err)
		require.Equal(t, "coder", first.Route.Model)
		second, err := ResolveAutoModel(onGeneral, allModelsAvailable)
		require.NoError(t, err)
		require.Equal(t, "general", second.Route.Model)

		// Both were in flight before either failed.
		ExcludeAutoModel(onCoder, first.ResolvedModel)
		ExcludeAutoModel(onGeneral, second.ResolvedModel)

		next, err := ResolveAutoModel(newAutoRouterContext(9422, hard), allModelsAvailable)
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{"coder", "general"}, next.Trace.FailedModels)
		assert.Equal(t, "backup", next.Route.Model)
	})

	t.Run("failures that leave no default model are ignored", func(t *testing.T) {
		session := "sess-all-failed"
		body := `{"client_metadata":{"session_id":"` + session + `"},"messages":[{"role":"user","content":"hard"}]}`
		c := newAutoRouterContext(9421, body)
		_, err := ResolveAutoModel(c, allModelsAvailable)
		require.NoError(t, err)
		ExcludeAutoModel(c, "coder")
		retry, ok := ResolveAutoRetryModel(c, allModelsAvailable)
		require.True(t, ok)
		ExcludeAutoModel(c, retry.ResolvedModel)

		next, err := ResolveAutoModel(newAutoRouterContext(9421, body), allModelsAvailable)
		require.NoError(t, err)
		assert.Equal(t, "coder-xhigh", next.ResolvedModel)
		assert.Empty(t, next.Trace.FailedModels)
	})
}

func TestResolveAutoRetryDoesNotOverwriteSessionRouteForAgent(t *testing.T) {
	var calls atomic.Int32
	useAutoRouterSetting(t, fakeJev(t, &calls, 0).URL, 1000)
	session := "sess-agent-retry"
	_, err := ResolveAutoModel(newAutoRouterContext(9418, `{"client_metadata":{"session_id":"`+session+`"},"messages":[{"role":"user","content":"hard"}]}`), allModelsAvailable)
	require.NoError(t, err)

	agent := `{"client_metadata":{"session_id":"` + session + `"},"messages":[
		{"role":"user","content":"hard"},
		{"role":"assistant","content":"done"},
		{"role":"user","content":"Message Type: NEW_TASK\nTask name: /root/child\nSender: /root\nPayload: hard"}
	]}`
	retryContext := newAutoRouterContext(9418, agent)
	_, err = ResolveAutoModel(retryContext, allModelsAvailable)
	require.NoError(t, err)
	ExcludeAutoModel(retryContext, "coder")
	retry, ok := ResolveAutoRetryModel(retryContext, allModelsAvailable)
	require.True(t, ok)
	assert.Equal(t, "general-xhigh", retry.ResolvedModel)

	next, err := ResolveAutoModel(newAutoRouterContext(9418, encryptedSubAgentBody(session)), allModelsAvailable)
	require.NoError(t, err)
	assert.NotEqual(t, retry.ResolvedModel, next.ResolvedModel, "带明文任务的子 agent 重试不能覆盖人类轮次的会话路由")
	assert.Equal(t, "general-medium", next.ResolvedModel, "会话路由的 coder 刚失败过，后续子 agent 改走默认模型")
}

func TestResolveAutoModelSkipsJevWhenNothingIsRoutable(t *testing.T) {
	var calls atomic.Int32
	useAutoRouterSetting(t, fakeJev(t, &calls, 0).URL, 1000)

	c := newAutoRouterContext(9412, `{"messages":[{"role":"user","content":"hard"}]}`)
	_, err := ResolveAutoModel(c, candidatesFrom(func(string) bool { return false }))
	require.Error(t, err)
	assert.Equal(t, int32(0), calls.Load(), "没有任何可用模型时不该花一次 jev 调用")
	assert.False(t, common.GetContextKeyBool(c, constant.ContextKeyAutoRouted), "a request that resolved to no model is not marked")
}

// 候选的用户价格从 AutoCandidates.Price 进来，与榜单分归一化后加权比较。
func TestResolveAutoModelPicksByQualityAndPrice(t *testing.T) {
	var calls atomic.Int32
	useAutoRouterSetting(t, fakeJev(t, &calls, 0).URL, 1000)
	setting := autorouter_setting.GetAutoRouterSetting()
	setting.TaskModels = map[string][]string{"code.build": {"opus-m", "sonnet-m"}}
	setting.TaskScores = map[string]map[string]float64{"code.build": {"opus-m": 0.97, "sonnet-m": 0.96}}
	prices := map[string]float64{"opus-m": 8, "sonnet-m": 4}
	candidates := func(withPrice func(string) (float64, bool)) AutoCandidates {
		candidates := candidatesFrom(func(string) bool { return true })
		candidates.Price = withPrice
		return candidates
	}
	body := `{"messages":[{"role":"user","content":"hard"}]}`

	t.Run("the cost weight gives a cheaper model a higher cost score", func(t *testing.T) {
		result, err := ResolveAutoModel(newAutoRouterContext(9801, body), candidates(func(model string) (float64, bool) {
			price, ok := prices[model]
			return price, ok
		}))
		require.NoError(t, err)
		assert.Equal(t, "sonnet-m-xhigh", result.ResolvedModel)
		require.NotNil(t, result.Pick)
		assert.Equal(t, "sonnet-m", result.Pick.Chosen)
		assert.Len(t, result.Pick.Band, 2)
		assert.Less(t, result.Pick.Band[0].CostPenalty, result.Pick.Band[1].CostPenalty)
		assert.Equal(t, autorouter.PreferenceBalanced, result.Preference, "没设偏好的 key 走平台默认，出厂是均衡")
	})

	t.Run("a key that prefers capability keeps the best score whatever it costs", func(t *testing.T) {
		c := newAutoRouterContext(9804, body)
		common.SetContextKey(c, constant.ContextKeyTokenAutoPreference, autorouter.PreferenceCapability)
		result, err := ResolveAutoModel(c, candidates(func(model string) (float64, bool) { return prices[model], true }))
		require.NoError(t, err)
		assert.Equal(t, "sonnet-m-xhigh", result.ResolvedModel)
		assert.Equal(t, autorouter.PreferenceCapability, result.Preference)
		require.NotNil(t, result.Pick)
		assert.Len(t, result.Pick.Band, 2)
	})

	t.Run("a key without a preference follows a changed platform default", func(t *testing.T) {
		previous := setting.DefaultPreference
		setting.DefaultPreference = autorouter.PreferenceCapability
		t.Cleanup(func() { setting.DefaultPreference = previous })
		result, err := ResolveAutoModel(newAutoRouterContext(9805, body), candidates(func(model string) (float64, bool) { return prices[model], true }))
		require.NoError(t, err)
		assert.Equal(t, "sonnet-m-xhigh", result.ResolvedModel)
		assert.Equal(t, autorouter.PreferenceCapability, result.Preference)
	})

	t.Run("a model without a comparable price does not take part", func(t *testing.T) {
		result, err := ResolveAutoModel(newAutoRouterContext(9802, body), candidates(func(model string) (float64, bool) {
			return prices[model], model == "opus-m"
		}))
		require.NoError(t, err)
		assert.Equal(t, "opus-m-xhigh", result.ResolvedModel)
	})

	t.Run("without a price source the first available model in list order wins", func(t *testing.T) {
		result, err := ResolveAutoModel(newAutoRouterContext(9803, body), candidates(nil))
		require.NoError(t, err)
		assert.Equal(t, "opus-m-xhigh", result.ResolvedModel)
		assert.Nil(t, result.Pick)
	})
}

func TestResolveAutoModelRemembersJevFailureBriefly(t *testing.T) {
	var calls atomic.Int32
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	t.Cleanup(failing.Close)
	useAutoRouterSetting(t, failing.URL, 1000)
	body := `{"messages":[{"role":"user","content":"hard"}]}`

	first, err := ResolveAutoModel(newAutoRouterContext(9413, body), allModelsAvailable)
	require.NoError(t, err, "a jev failure must not fail the request")
	assert.Equal(t, "general-medium", first.ResolvedModel)
	require.NotNil(t, first.Jev)
	assert.NotEmpty(t, first.Jev.Error)

	second, err := ResolveAutoModel(newAutoRouterContext(9413, body), allModelsAvailable)
	require.NoError(t, err)
	assert.Equal(t, "general-medium", second.ResolvedModel)
	assert.Nil(t, second.Jev, "刚失败过的指令不再调 jev")
	assert.Equal(t, int32(1), calls.Load())
}

func TestResolveAutoModelConvergesEffortForDeclaredReasoningModels(t *testing.T) {
	setupReasoningCapabilities(t)
	var calls atomic.Int32
	useAutoRouterSetting(t, fakeJev(t, &calls, 0).URL, 1000)
	setting := autorouter_setting.GetAutoRouterSetting()
	setting.TaskModels = map[string][]string{"code.build": {"reasoner"}, "general.chat": {"no-think"}}
	setting.DefaultModels = []string{"reasoner"}
	withChannels := func(channels ...int) AutoCandidates {
		return AutoCandidates{Serves: func(string, bool) bool { return true }, Channels: func(string) []int { return channels }}
	}

	t.Run("a leaf task type converges the effort and the final filter judges it", func(t *testing.T) {
		// 客户端自己要 xhigh；请求带 tools，所以只有渠道 11、12 能服务（13 不支持 tools）。
		gate := &CapabilityGate{mode: CapabilityGateEnforce, needs: &capability.Needs{ToolsCount: 1, ReasoningEffort: "xhigh"}, modelVerdicts: map[string]capabilityVerdict{}}
		c := newAutoRouterContext(9701, `{"messages":[{"role":"user","content":"hard"}]}`)
		common.SetContextKey(c, constant.ContextKeyCapabilityGate, gate)

		result, err := ResolveAutoModel(c, withChannels(11, 12, 13))
		require.NoError(t, err)
		assert.Equal(t, "reasoner", result.ResolvedModel, "声明了推理的模型用裸模型名，档位不拼后缀")
		assert.True(t, result.EffortInBody)
		assert.True(t, result.EffortOverride)
		assert.Equal(t, "xhigh", result.Effort, "难度给出的期望档位")
		assert.Equal(t, "high", result.AppliedEffort, "渠道 11、12 声明过的档位最高到 high")
		assert.Equal(t, autorouter.EffortSet, result.EffortAction)
		assert.Equal(t, []int{12}, gate.FilterChannels(&gin.Context{}, "reasoner", []int{11, 12, 13}),
			"最终的渠道过滤按写进请求体的 high 判定：渠道 11 没声明 high")
	})

	t.Run("a model that does not support reasoning has the client's fields stripped", func(t *testing.T) {
		result, err := ResolveAutoModel(newAutoRouterContext(9702, `{"messages":[{"role":"user","content":"what is 2+2"}]}`), withChannels(15))
		require.NoError(t, err)
		assert.Equal(t, "no-think", result.ResolvedModel)
		assert.Equal(t, autorouter.EffortStrip, result.EffortAction)
		assert.Empty(t, result.AppliedEffort)
	})

	t.Run("an unknown task type leaves the client's reasoning fields alone", func(t *testing.T) {
		result, err := ResolveAutoModel(newAutoRouterContext(9703, `{"messages":[{"role":"user","content":"ok"}]}`), withChannels(11, 12))
		require.NoError(t, err)
		assert.Equal(t, "reasoner", result.ResolvedModel)
		assert.True(t, result.EffortInBody)
		assert.False(t, result.EffortOverride)
		assert.Equal(t, autorouter.EffortKeep, result.EffortAction)
		assert.Empty(t, result.AppliedEffort)
	})

	t.Run("a model without a reasoning declaration keeps the model-name suffix", func(t *testing.T) {
		setting.TaskModels = map[string][]string{"code.build": {"gated-model"}}
		result, err := ResolveAutoModel(newAutoRouterContext(9704, `{"messages":[{"role":"user","content":"hard"}]}`), withChannels(1))
		require.NoError(t, err)
		assert.Equal(t, "gated-model-xhigh", result.ResolvedModel)
		assert.False(t, result.EffortInBody)
		assert.Empty(t, result.EffortAction)
	})
}

func TestResolveAutoModelClassifiesClientBackgroundPrompts(t *testing.T) {
	var calls atomic.Int32
	useAutoRouterSetting(t, fakeJev(t, &calls, 0).URL, 1000)

	result, err := ResolveAutoModel(newAutoRouterContext(9501, `{"messages":[{"role":"user","content":"[SUGGESTION MODE: next prompt]"}]}`), allModelsAvailable)
	require.NoError(t, err)
	assert.Equal(t, autorouter.JudgmentLive, result.Trace.Judgment)
	assert.Equal(t, autorouter.SourceJev, result.Source)
	assert.Equal(t, int32(1), calls.Load())
}

func TestResolveAutoModelTraceSpans(t *testing.T) {
	newTracedContext := func(t *testing.T, tokenID int, body string) (*gin.Context, *tracetest.InMemoryExporter) {
		exporter := tracetest.NewInMemoryExporter()
		provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sdktrace.NewSimpleSpanProcessor(exporter)))
		t.Cleanup(func() { require.NoError(t, provider.Shutdown(context.Background())) })
		c := newAutoRouterContext(tokenID, body)
		c.Request = c.Request.WithContext(observability.ContextWithRuntimeForTest(c.Request.Context(), provider))
		return c, exporter
	}
	spansByName := func(exporter *tracetest.InMemoryExporter) map[string]tracetest.SpanStub {
		spans := map[string]tracetest.SpanStub{}
		for _, span := range exporter.GetSpans() {
			spans[span.Name] = span
		}
		return spans
	}
	attr := func(span tracetest.SpanStub, key string) string {
		for _, kv := range span.Attributes {
			if string(kv.Key) == key {
				return kv.Value.AsString()
			}
		}
		return ""
	}
	body := `{"messages":[{"role":"user","content":"hard"}]}`

	t.Run("jev called then cache hit", func(t *testing.T) {
		var calls atomic.Int32
		useAutoRouterSetting(t, fakeJev(t, &calls, 0).URL, 1000)

		c, exporter := newTracedContext(t, 9601, body)
		_, err := ResolveAutoModel(c, allModelsAvailable)
		require.NoError(t, err)
		spans := spansByName(exporter)
		require.Len(t, spans, 2)
		route, jev := spans["newapi.auto_router"], spans["newapi.jev.classify"]
		assert.Equal(t, route.SpanContext.SpanID(), jev.Parent.SpanID())
		assert.Equal(t, "generation", attr(jev, "langfuse.observation.type"))
		assert.Contains(t, attr(jev, "langfuse.observation.input"), `"current_task":"hard"`)
		assert.Contains(t, attr(jev, "langfuse.observation.output"), `"task_type"`)
		assert.Equal(t, autorouter.SourceJev, attr(route, "langfuse.observation.metadata.source"))
		assert.Equal(t, "coder-xhigh", attr(route, "langfuse.observation.metadata.resolved_model"))
		assert.Equal(t, "coder", attr(route, "langfuse.trace.metadata.auto_router_model"))
		assert.Equal(t, "xhigh", attr(route, "langfuse.trace.metadata.auto_router_effort"))
		assert.Equal(t, "code.build", attr(route, "langfuse.observation.metadata.route_profile"))
		assert.Equal(t, "leaf", attr(route, "langfuse.trace.metadata.auto_router_fallback"))
		assert.Empty(t, attr(route, "langfuse.observation.level"))

		c, exporter = newTracedContext(t, 9601, body)
		_, err = ResolveAutoModel(c, allModelsAvailable)
		require.NoError(t, err)
		spans = spansByName(exporter)
		require.Len(t, spans, 1, "a cache hit must not record a jev call")
		assert.Equal(t, autorouter.SourceCache, attr(spans["newapi.auto_router"], "langfuse.observation.metadata.source"))
	})

	t.Run("jev timeout", func(t *testing.T) {
		var calls atomic.Int32
		useAutoRouterSetting(t, fakeJev(t, &calls, 200*time.Millisecond).URL, 50)

		c, exporter := newTracedContext(t, 9602, body)
		_, err := ResolveAutoModel(c, allModelsAvailable)
		require.NoError(t, err)
		spans := spansByName(exporter)
		require.Len(t, spans, 2)
		assert.Equal(t, codes.Error, spans["newapi.jev.classify"].Status.Code, "jev 的失败记在它自己的 span 上")
		route := spans["newapi.auto_router"]
		assert.Empty(t, attr(route, "langfuse.observation.level"))
		assert.NotEqual(t, codes.Error, route.Status.Code, "兜底选出了模型，选路本身没有失败")
	})

	t.Run("an unknown task type keeps the previous route without a warning", func(t *testing.T) {
		var calls atomic.Int32
		useAutoRouterSetting(t, fakeJev(t, &calls, 0).URL, 1000)
		_, err := ResolveAutoModel(newAutoRouterContext(9604, body), allModelsAvailable)
		require.NoError(t, err)

		c, exporter := newTracedContext(t, 9604, `{"messages":[
			{"role":"user","content":"hard"},{"role":"assistant","content":"done"},{"role":"user","content":"ok"}]}`)
		_, err = ResolveAutoModel(c, allModelsAvailable)
		require.NoError(t, err)
		route := spansByName(exporter)["newapi.auto_router"]
		assert.Equal(t, autorouter.SourceInherit, attr(route, "langfuse.observation.metadata.source"))
		assert.Empty(t, attr(route, "langfuse.observation.level"))
	})

	t.Run("no available model", func(t *testing.T) {
		useAutoRouterSetting(t, "", 1000)

		c, exporter := newTracedContext(t, 9603, `{"messages":[{"role":"user","content":"hard"},{"role":"assistant","content":"done"},{"role":"user","content":"next"}]}`)
		_, err := ResolveAutoModel(c, candidatesFrom(func(string) bool { return false }))
		require.Error(t, err)
		spans := spansByName(exporter)
		require.Len(t, spans, 1)
		route := spans["newapi.auto_router"]
		assert.Equal(t, codes.Error, route.Status.Code)
		// 没法选路时不调 jev，留痕的输入仍和 jev 判断的输入同一个形状。
		assert.JSONEq(t, `{"current_task":"next","previous_task":"hard"}`, attr(route, "langfuse.observation.input"))
	})
}

// ResolveAutoModel 把选路是怎么走到最后那个模型的记在 result.Trace 里：指令长什么样、
// 判断从哪来、各榜单试了什么。留痕只给选路日志用，不进消费日志。
func TestResolveAutoModelTrace(t *testing.T) {
	body := `{"messages":[{"role":"user","content":"hard"}]}`

	t.Run("a live judgment, then the cached one", func(t *testing.T) {
		var calls atomic.Int32
		useAutoRouterSetting(t, fakeJev(t, &calls, 0).URL, 1000)

		first, err := ResolveAutoModel(newAutoRouterContext(9901, body), allModelsAvailable)
		require.NoError(t, err)
		trace := first.Trace
		require.NotNil(t, trace)
		assert.Equal(t, autorouter.JudgmentLive, trace.Judgment)
		assert.Equal(t, autorouter.RequestTrace{Protocol: autorouter.ProtocolChat, HumanTurns: 1, TextRunes: 4}, trace.Request)
		assert.Equal(t, &autorouter.Validity{Profiles: []string{"code.build", "code"}}, trace.Validity)
		assert.Equal(t, "xhigh", trace.Effort.Base)
		assert.Equal(t, []autorouter.LadderStep{{Profile: "code.build", Models: 1, Outcome: autorouter.OutcomeFirstAvailable, Model: "coder"}}, trace.Ladder)

		second, err := ResolveAutoModel(newAutoRouterContext(9901, body), allModelsAvailable)
		require.NoError(t, err)
		assert.Equal(t, autorouter.JudgmentCache, second.Trace.Judgment)
		assert.Equal(t, []autorouter.LadderStep{{Profile: "code.build", Outcome: autorouter.OutcomeInherited, Model: "coder"}}, second.Trace.Ladder, "同一轮的后续请求沿用本轮已选的路由")
	})

	t.Run("a jev failure, then the failure marker", func(t *testing.T) {
		failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		}))
		t.Cleanup(failing.Close)
		useAutoRouterSetting(t, failing.URL, 1000)

		first, err := ResolveAutoModel(newAutoRouterContext(9902, body), allModelsAvailable)
		require.NoError(t, err)
		assert.Equal(t, autorouter.JudgmentLiveFailed, first.Trace.Judgment)
		assert.Equal(t, autorouter.DecisionMissing, first.Trace.Validity.Error)
		assert.Equal(t, []autorouter.LadderStep{{Profile: autorouter.DefaultProfile, Models: 1, Outcome: autorouter.OutcomeFirstAvailable, Model: "general"}}, first.Trace.Ladder)

		second, err := ResolveAutoModel(newAutoRouterContext(9902, body), allModelsAvailable)
		require.NoError(t, err)
		assert.Equal(t, autorouter.JudgmentRecentFailure, second.Trace.Judgment)
	})

	t.Run("a request without an instruction says so", func(t *testing.T) {
		var calls atomic.Int32
		useAutoRouterSetting(t, fakeJev(t, &calls, 0).URL, 1000)

		empty, err := ResolveAutoModel(newAutoRouterContext(9904, `{"messages":[{"role":"assistant","content":"hi"}]}`), allModelsAvailable)
		require.NoError(t, err)
		assert.Equal(t, autorouter.JudgmentNoInstruction, empty.Trace.Judgment)
		assert.Zero(t, empty.Trace.Request.TextRunes)
		assert.Equal(t, int32(0), calls.Load(), "没有可分类的指令就不调 jev")
	})

	t.Run("a context compaction follows its session without calling jev", func(t *testing.T) {
		var calls atomic.Int32
		useAutoRouterSetting(t, fakeJev(t, &calls, 0).URL, 1000)
		claudeBody := func(session string, messages string) string {
			return `{"metadata":{"user_id":"{\"session_id\":\"` + session + `\"}"},"messages":` + messages + `}`
		}
		_, err := ResolveAutoModel(newAutoRouterContext(9906, claudeBody("sess-c", `[{"role":"user","content":"hard"}]`)), allModelsAvailable)
		require.NoError(t, err)
		require.Equal(t, int32(1), calls.Load())

		compaction := `[{"role":"user","content":"hard"},{"role":"assistant","content":"done"},
			{"role":"user","content":[{"type":"text","text":"CRITICAL: Respond with TEXT ONLY. Do NOT call any tools.\n\nSummarize."}]}]`
		compacted, err := ResolveAutoModel(newAutoRouterContext(9906, claudeBody("sess-c", compaction)), allModelsAvailable)
		require.NoError(t, err)
		assert.Equal(t, autorouter.JudgmentCompaction, compacted.Trace.Judgment)
		assert.Equal(t, "coder", compacted.Route.Model, "the compaction runs on the model of the session")
		assert.Equal(t, autorouter.SourceInherit, compacted.Source)

		continued := `[{"role":"user","content":[{"type":"text","text":"This session is being continued from a previous conversation that ran out of context.\n\nSummary: ..."}]}]`
		resumed, err := ResolveAutoModel(newAutoRouterContext(9906, claudeBody("sess-c", continued)), allModelsAvailable)
		require.NoError(t, err)
		assert.Equal(t, autorouter.JudgmentSession, resumed.Trace.Judgment)
		assert.Equal(t, "coder", resumed.Route.Model, "the conversation continued from the summary keeps the model")
		assert.Equal(t, int32(1), calls.Load(), "neither request is classified")

		unknown, err := ResolveAutoModel(newAutoRouterContext(9906, claudeBody("sess-none", compaction)), allModelsAvailable)
		require.NoError(t, err)
		assert.Equal(t, autorouter.JudgmentCompaction, unknown.Trace.Judgment)
		assert.Equal(t, "general", unknown.Route.Model, "a session without a route falls back to the defaults")
		assert.Equal(t, int32(1), calls.Load())
	})

	t.Run("a sub-agent task without text follows its session", func(t *testing.T) {
		var calls atomic.Int32
		useAutoRouterSetting(t, fakeJev(t, &calls, 0).URL, 1000)
		_, err := ResolveAutoModel(newAutoRouterContext(9905, `{"client_metadata":{"session_id":"sess-t"},"input":[
			{"type":"message","role":"user","content":[{"type":"input_text","text":"hard"}]}]}`), allModelsAvailable)
		require.NoError(t, err)

		known, err := ResolveAutoModel(newAutoRouterContext(9905, encryptedSubAgentBody("sess-t")), allModelsAvailable)
		require.NoError(t, err)
		assert.Equal(t, autorouter.JudgmentSession, known.Trace.Judgment)
		assert.True(t, known.Trace.Request.Session)
		assert.Equal(t, []autorouter.LadderStep{{Profile: "code.build", Outcome: autorouter.OutcomeInherited, Model: "coder"}}, known.Trace.Ladder)

		unknown, err := ResolveAutoModel(newAutoRouterContext(9905, encryptedSubAgentBody("sess-none")), allModelsAvailable)
		require.NoError(t, err)
		assert.Equal(t, autorouter.JudgmentSession, unknown.Trace.Judgment)
		assert.Equal(t, []autorouter.LadderStep{{Profile: autorouter.DefaultProfile, Models: 1, Outcome: autorouter.OutcomeFirstAvailable, Model: "general"}}, unknown.Trace.Ladder,
			"会话里没有记录就走兜底")
	})

	t.Run("nothing routable counts the models by reason and does not call jev", func(t *testing.T) {
		var calls atomic.Int32
		useAutoRouterSetting(t, fakeJev(t, &calls, 0).URL, 1000)
		reasons := map[string]string{"general": autorouter.ReasonGroupDisabled, "chat": autorouter.ReasonNoChannel, "coder": autorouter.ReasonNoChannel}
		candidates := candidatesFrom(func(string) bool { return false })
		candidates.Why = func(name string) string { return reasons[name] }

		result, err := ResolveAutoModel(newAutoRouterContext(9906, body), candidates)
		require.Error(t, err)
		require.NotNil(t, result.Trace, "失败的请求也带着留痕，选路日志要记它")
		assert.Equal(t, autorouter.JudgmentUnroutable, result.Trace.Judgment)
		assert.Nil(t, result.Trace.Validity)
		assert.Empty(t, result.Trace.Ladder, "兜底那一次不再写进留痕")
		assert.Equal(t, &autorouter.Unroutable{Reasons: []autorouter.ReasonCount{
			{Reason: autorouter.ReasonNoChannel, Count: 2, Examples: []string{"coder", "chat"}},
			{Reason: autorouter.ReasonGroupDisabled, Count: 1, Examples: []string{"general"}},
		}}, result.Trace.Unroutable)
		assert.Equal(t, int32(0), calls.Load())
	})

	t.Run("a failed route keeps the first attempt instead of the fallback's", func(t *testing.T) {
		var calls atomic.Int32
		useAutoRouterSetting(t, fakeJev(t, &calls, 0).URL, 1000)
		// "ok" 判成 unknown，沿用上一轮或默认模型；客户端原样的请求没有任何模型能服务，但撇开推理字段后有。
		candidates := AutoCandidates{
			Serves:   func(_ string, ignoreClientReasoning bool) bool { return ignoreClientReasoning },
			Channels: func(string) []int { return nil },
		}

		result, err := ResolveAutoModel(newAutoRouterContext(9907, `{"messages":[{"role":"user","content":"ok"}]}`), candidates)
		require.Error(t, err)
		assert.Equal(t, autorouter.JudgmentLive, result.Trace.Judgment)
		require.Len(t, result.Trace.Ladder, 1, "兜底重试一次不再追加第二步")
		assert.Equal(t, autorouter.OutcomeNone, result.Trace.Ladder[0].Outcome)
	})

	t.Run("truncation is flagged for the current and the previous instruction separately", func(t *testing.T) {
		var calls atomic.Int32
		useAutoRouterSetting(t, fakeJev(t, &calls, 0).URL, 1000)
		setting := autorouter_setting.GetAutoRouterSetting()
		setting.MaxRunes, setting.PreviousMaxRunes = 10, 5

		long, err := ResolveAutoModel(newAutoRouterContext(9908, `{"messages":[{"role":"user","content":"这是一段超过十个字的很长的指令内容"}]}`), allModelsAvailable)
		require.NoError(t, err)
		assert.Equal(t, 17, long.Trace.Request.TextRunes, "按字符数而不是字节数")
		assert.True(t, long.Trace.Request.Truncated)

		short, err := ResolveAutoModel(newAutoRouterContext(9909, body), allModelsAvailable)
		require.NoError(t, err)
		assert.False(t, short.Trace.Request.Truncated)

		withPrevious, err := ResolveAutoModel(newAutoRouterContext(9910, `{"messages":[
			{"role":"user","content":"previous task text"},{"role":"assistant","content":"done"},{"role":"user","content":"ok"}]}`), allModelsAvailable)
		require.NoError(t, err)
		assert.Equal(t, 18, withPrevious.Trace.Request.PreviousRunes)
		assert.Equal(t, 2, withPrevious.Trace.Request.HumanTurns)
		assert.True(t, withPrevious.Trace.Request.Truncated, "上一句被截断也算")
	})

	t.Run("the protocol follows the endpoint the request came in on", func(t *testing.T) {
		var calls atomic.Int32
		useAutoRouterSetting(t, fakeJev(t, &calls, 0).URL, 1000)
		for path, want := range map[string]autorouter.Protocol{
			"/v1/chat/completions": autorouter.ProtocolChat,
			"/v1/messages":         autorouter.ProtocolAnthropic,
			"/v1/responses":        autorouter.ProtocolResponses,
		} {
			c := newAutoRouterContext(9911, body)
			c.Request.URL.Path = path
			result, err := ResolveAutoModel(c, allModelsAvailable)
			require.NoError(t, err)
			assert.Equal(t, want, result.Trace.Request.Protocol, path)
		}
	})

	t.Run("the consume log's summary leaves the trace out", func(t *testing.T) {
		var calls atomic.Int32
		useAutoRouterSetting(t, fakeJev(t, &calls, 0).URL, 1000)
		setting := autorouter_setting.GetAutoRouterSetting()
		setting.TaskModels = map[string][]string{"code.build": {"opus-m", "sonnet-m"}}
		setting.TaskScores = map[string]map[string]float64{"code.build": {"opus-m": 0.97, "sonnet-m": 0.96}}
		// 模型名带不带档位后缀都要判不可用，否则 opus-m-medium 会让 opus-m 仍然算可用。
		candidates := candidatesFrom(func(model string) bool { return !strings.HasPrefix(model, "opus-m") })
		candidates.Why = func(string) string { return autorouter.ReasonCapability }
		candidates.Price = func(string) (float64, bool) { return 4, true }

		result, err := ResolveAutoModel(newAutoRouterContext(9912, body), candidates)
		require.NoError(t, err)
		require.NotNil(t, result.Pick)
		require.Len(t, result.Trace.Ladder, 1)
		assert.Equal(t, []autorouter.Skipped{{Model: "opus-m", Score: 0.97, Reason: autorouter.ReasonCapability}}, result.Trace.Ladder[0].Skipped)

		summary, err := common.Marshal(result)
		require.NoError(t, err)
		assert.Contains(t, string(summary), `"pick"`)
		for _, leaked := range []string{`"trace"`, `"ladder"`, `"skipped"`, `"unroutable"`} {
			assert.NotContains(t, string(summary), leaked)
		}
	})
}

// captureAutoRouteLogs 把进程级选路日志 writer 换成录制用的（批大小 1，每条单独交付）。
// 返回的函数停掉 writer，按写入顺序给出收到的全部日志，只能调用一次。
func captureAutoRouteLogs(t *testing.T) func() []model.AutoRouteLog {
	t.Helper()
	batches := make(chan []model.AutoRouteLog, 64)
	writer := newEventWriter("auto route log", 64, 1, time.Hour, func(batch []*model.AutoRouteLog) error {
		delivered := make([]model.AutoRouteLog, 0, len(batch))
		for _, entry := range batch {
			delivered = append(delivered, *entry)
		}
		batches <- delivered
		return nil
	})
	autoRouteLogs.Store(writer)
	t.Cleanup(func() { autoRouteLogs.Store(nil) })
	return func() []model.AutoRouteLog {
		autoRouteLogs.Store(nil)
		writer.shutdown(time.Second)
		close(batches)
		var logs []model.AutoRouteLog
		for batch := range batches {
			logs = append(logs, batch...)
		}
		return logs
	}
}

// 选路日志按 route_log_mode 决定记哪些请求：decisions 只记做了决定的（现调 jev，或者找不到任何模型），
// 命中判断缓存、没有可分类指令这类重复的只有 all 才记。
func TestResolveAutoModelRouteLogModes(t *testing.T) {
	tests := []struct {
		mode string
		want []string // 每条日志的 outcome/judgment
	}{
		{autorouter_setting.RouteLogOff, nil},
		{autorouter_setting.RouteLogDecisions, []string{"routed/live", "failed/unroutable"}},
		{autorouter_setting.RouteLogAll, []string{"routed/live", "routed/cache", "routed/no_instruction", "failed/unroutable"}},
		{"not-a-mode", nil},
	}
	for index, tt := range tests {
		t.Run(tt.mode, func(t *testing.T) {
			var calls atomic.Int32
			useAutoRouterSetting(t, fakeJev(t, &calls, 0).URL, 1000)
			autorouter_setting.GetAutoRouterSetting().RouteLogMode = tt.mode
			collect := captureAutoRouteLogs(t)
			tokenID := 9950 + index
			hard := `{"messages":[{"role":"user","content":"hard"}]}`

			for _, body := range []string{hard, hard, `{"messages":[{"role":"assistant","content":"hi"}]}`} {
				ctx := newAutoRouterContext(tokenID, body)
				_, err := ResolveAutoModel(ctx, allModelsAvailable)
				require.NoError(t, err)
				FinalizeAutoRouteLog(ctx)
			}
			_, err := ResolveAutoModel(newAutoRouterContext(tokenID, hard), candidatesFrom(func(string) bool { return false }))
			require.Error(t, err)

			var got []string
			for _, entry := range collect() {
				got = append(got, entry.Outcome+"/"+entry.Judgment)
			}
			assert.Equal(t, tt.want, got)
		})
	}

	t.Run("a failed jev call is a decision, the failure marker after it is not", func(t *testing.T) {
		failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		}))
		t.Cleanup(failing.Close)
		useAutoRouterSetting(t, failing.URL, 1000)
		autorouter_setting.GetAutoRouterSetting().RouteLogMode = autorouter_setting.RouteLogDecisions
		collect := captureAutoRouteLogs(t)

		for range 2 {
			ctx := newAutoRouterContext(9959, `{"messages":[{"role":"user","content":"hard"}]}`)
			_, err := ResolveAutoModel(ctx, allModelsAvailable)
			require.NoError(t, err)
			FinalizeAutoRouteLog(ctx)
		}

		var got []string
		for _, entry := range collect() {
			got = append(got, entry.Outcome+"/"+entry.Judgment)
		}
		assert.Equal(t, []string{"routed/live_failed"}, got)
	})
}

func TestAutoRouteLogRowCarriesTheRequestAndTheOutcome(t *testing.T) {
	var calls atomic.Int32
	useAutoRouterSetting(t, fakeJev(t, &calls, 0).URL, 1000)
	collect := captureAutoRouteLogs(t)
	newContext := func(tokenID int, requestID, body string) *gin.Context {
		c := newAutoRouterContext(tokenID, body)
		c.Set(common.RequestIdKey, requestID)
		common.SetContextKey(c, constant.ContextKeyUserId, 42)
		common.SetContextKey(c, constant.ContextKeyUsingGroup, "vip")
		return c
	}
	routedCtx := newContext(9960, "req-routed", `{"experiment_id":"tau3_bench_2026_11_12_18_10","messages":[{"role":"user","content":"hard"}]}`)
	_, err := ResolveAutoModel(routedCtx, allModelsAvailable)
	require.NoError(t, err)
	FinalizeAutoRouteLog(routedCtx)
	_, err = ResolveAutoModel(newContext(9960, "req-failed", `{"messages":[{"role":"user","content":"hard"}]}`), candidatesFrom(func(string) bool { return false }))
	require.Error(t, err)

	logs := collect()
	require.Len(t, logs, 2)
	routed, failed := logs[0], logs[1]
	assert.Equal(t, model.AutoRouteLog{
		CreatedAt: routed.CreatedAt, RequestId: "req-routed", RequestParams: `{"experiment_id":"tau3_bench_2026_11_12_18_10"}`, UserId: 42, TokenId: 9960, UsingGroup: "vip",
		Outcome: model.AutoRouteOutcomeRouted, Judgment: autorouter.JudgmentLive, Source: autorouter.SourceJev,
		TaskType: "code.build", Model: "coder", Effort: "xhigh", Preference: autorouter.PreferenceBalanced,
		JevLatencyMs: routed.JevLatencyMs, Detail: routed.Detail,
	}, routed)
	assert.NotZero(t, routed.CreatedAt)

	var detail map[string]any
	require.NoError(t, common.UnmarshalJsonStr(routed.Detail, &detail))
	assert.Equal(t, "coder-xhigh", detail["result"].(map[string]any)["resolved_model"])
	assert.Equal(t, autorouter.JudgmentLive, detail["trace"].(map[string]any)["judgment"])
	assert.NotContains(t, detail, "error")
	assert.NotContains(t, detail, "attempts", "没有重试时不重复记录请求尝试")

	assert.Equal(t, model.AutoRouteOutcomeFailed, failed.Outcome)
	assert.Equal(t, "req-failed", failed.RequestId)
	assert.Equal(t, autorouter.JudgmentUnroutable, failed.Judgment)
	assert.Empty(t, failed.Model, "没选出模型就没有模型和档位")
	assert.Empty(t, failed.Effort)
	assert.Contains(t, failed.Detail, "no available model")
}

func TestNewAutoRouteLogDerivesEffortLatencyAndColumnWidths(t *testing.T) {
	route := func(model, resolved string) autorouter.Result {
		return autorouter.Result{Route: autorouter.Route{Model: model}, ResolvedModel: resolved, Trace: &autorouter.Trace{}}
	}
	inBody := route("reasoner", "reasoner")
	inBody.EffortInBody, inBody.AppliedEffort = true, "high"
	clientOwn := route("reasoner", "reasoner")
	clientOwn.EffortInBody = true
	tests := []struct {
		name   string
		result autorouter.Result
		want   string
	}{
		{"effort written into the body", inBody, "high"},
		{"the client's own effort is kept", clientOwn, ""},
		{"effort in the model name", route("coder", "coder-high"), "high"},
		{"bare model runs at the provider's default", route("coder", "coder"), ""},
	}
	c := newAutoRouterContext(9961, "{}")
	for _, tt := range tests {
		assert.Equal(t, tt.want, newAutoRouteLog(c, &tt.result, nil, "").Effort, tt.name)
	}

	calledJev := route("coder", "coder")
	calledJev.Jev = &autorouter.JevCall{LatencyMs: 37}
	assert.Equal(t, int64(37), newAutoRouteLog(c, &calledJev, nil, "").JevLatencyMs)
	assert.Zero(t, newAutoRouteLog(c, &inBody, nil, "").JevLatencyMs, "没调 jev 的请求没有延迟")

	long := route(strings.Repeat("长", 300), "x")
	long.Decision = &autorouter.Decision{TaskType: strings.Repeat("t", 100)}
	entry := newAutoRouteLog(c, &long, nil, "")
	assert.Len(t, []rune(entry.Model), 255, "超出列宽的值要截断，否则整批 INSERT 会失败")
	assert.Len(t, entry.TaskType, 64)
}

func TestAutoRouteLogKeepsOriginalRequestParametersAfterRelayRewrite(t *testing.T) {
	var calls atomic.Int32
	useAutoRouterSetting(t, fakeJev(t, &calls, 0).URL, 1000)
	autorouter_setting.GetAutoRouterSetting().RouteLogMode = autorouter_setting.RouteLogAll
	collect := captureAutoRouteLogs(t)
	c := newAutoRouterContext(9963, `{"model":"auto","experiment_id":"tau3_bench_1","messages":[{"role":"user","content":"hard"}]}`)

	_, err := ResolveAutoModel(c, allModelsAvailable)
	require.NoError(t, err)
	rewritten, err := common.CreateBodyStorage([]byte(`{"model":"coder-xhigh","experiment_id":"tau3_bench_1","messages":[{"role":"user","content":"hard"}]}`))
	require.NoError(t, err)
	c.Set(common.KeyBodyStorage, rewritten)
	FinalizeAutoRouteLog(c)

	logs := collect()
	require.Len(t, logs, 1)
	assert.JSONEq(t, `{"model":"auto","experiment_id":"tau3_bench_1"}`, logs[0].RequestParams)
}

// 请求参数是去掉对话内容后的整个请求体，评测框架经 extra_body 并进来的任意字段都在里面；
// 对话内容不落库，协议不认识时也不存。
func TestNewAutoRouteLogKeepsTheRequestParametersButNotTheConversation(t *testing.T) {
	result := &autorouter.Result{Route: autorouter.Route{Model: "coder"}, Trace: &autorouter.Trace{}}
	newContext := func(path, body string) *gin.Context {
		c := newAutoRouterContext(9962, body)
		c.Request.URL.Path = path
		return c
	}

	chat := newAutoRouteLog(newContext("/v1/chat/completions", `{"model":"auto","experiment_id":"tau3_bench_1","run":{"team":"search"},"messages":[{"role":"user","content":"secret prompt"}]}`), result, nil, "")
	assert.JSONEq(t, `{"model":"auto","experiment_id":"tau3_bench_1","run":{"team":"search"}}`, chat.RequestParams)

	claude := newAutoRouteLog(newContext("/v1/messages", `{"system":"secret","messages":[],"max_tokens":8}`), result, nil, "")
	assert.Equal(t, `{"max_tokens":8}`, claude.RequestParams)

	unknown := newAutoRouteLog(newContext("/v1/embeddings", `{"model":"auto"}`), result, nil, "")
	assert.Empty(t, unknown.RequestParams)

	oversized := newAutoRouteLog(newContext("/v1/chat/completions", `{"keep":1,"big":"`+strings.Repeat("x", model.AutoRouteLogParamsMax)+`"}`), result, nil, "")
	assert.Equal(t, `{"keep":1}`, oversized.RequestParams, "a field that does not fit is left out whole")
}

type autoRouteCollectionTruncationView struct {
	Total              int      `json:"total"`
	Kept               int      `json:"kept"`
	OmittedProbability *float64 `json:"omitted_probability,omitempty"`
}

type autoRouteDetailView struct {
	Result    *autorouter.Result `json:"result"`
	Trace     *autorouter.Trace  `json:"trace"`
	Error     string             `json:"error"`
	Truncated *struct {
		Collections map[string]autoRouteCollectionTruncationView `json:"collections"`
		Fields      []string                                     `json:"fields"`
		Strings     []string                                     `json:"strings"`
		Reason      string                                       `json:"reason"`
	} `json:"truncated"`
}

// 详情超限只压缩日志副本：保留可核查的比较证据和省略说明，不能改变真实选路结果。
func TestEncodeAutoRouteDetailShrinksToFit(t *testing.T) {
	t.Run("a small detail stays complete", func(t *testing.T) {
		result := &autorouter.Result{
			Route: autorouter.Route{Model: "coder"},
			Pick: &autorouter.Pick{Chosen: "coder", Band: []autorouter.Candidate{
				{Model: "coder", Score: 0.9, Price: 1, Utility: 0.9, Probability: 1},
			}},
			Trace: &autorouter.Trace{Judgment: autorouter.JudgmentLive},
		}

		encoded := encodeAutoRouteDetail(result, nil, "")
		var got autoRouteDetailView
		require.NoError(t, common.UnmarshalJsonStr(encoded, &got))
		assert.Nil(t, got.Truncated)
		require.NotNil(t, got.Result)
		require.NotNil(t, got.Result.Pick)
		assert.Len(t, got.Result.Pick.Band, 1)
	})

	t.Run("the shipped candidate comparison keeps its evidence", func(t *testing.T) {
		policy := autorouter_setting.GetAutoRouterSetting().Policy(autorouter.PreferenceBalanced)
		decision := &autorouter.Decision{TaskType: "data.business", Difficulty: 2}
		shippedCount := len(policy.TaskModels[decision.TaskType])
		require.NotZero(t, shippedCount)
		available := func(string) bool { return true }
		trace := &autorouter.Trace{}
		route, _, ok, pick := autorouter.SelectRoute(decision, nil, policy, autorouter.Candidates{
			Available: available, Overridable: available,
			Price: func(string) (float64, bool) { return 1, true },
			Costs: func(models []string, _ string, _ bool) (map[string]autorouter.Cost, *autorouter.PreviewOutcome) {
				costs := make(map[string]autorouter.Cost, len(models))
				for i, name := range models {
					costs[name] = autorouter.Cost{Price: 1, Multiplier: 1, Channels: 2, Source: autorouter.CostSourceExpected, Capacity: float64(i%10+1) / 10, CapacityKnown: true}
				}
				return costs, nil
			},
		}, trace)
		require.True(t, ok)
		require.NotNil(t, pick)
		require.Len(t, pick.Band, shippedCount)
		result := &autorouter.Result{Route: route, ResolvedModel: route.Model, Decision: decision, Pick: pick, Trace: trace}
		full, err := common.Marshal(autoRouteDetail{Result: result, Trace: trace})
		require.NoError(t, err)
		require.Greater(t, len(full), model.AutoRouteLogDetailMax)
		beforeResult, err := common.Marshal(result)
		require.NoError(t, err)
		beforeTrace, err := common.Marshal(trace)
		require.NoError(t, err)
		originalBand := append([]autorouter.Candidate(nil), pick.Band...)

		encoded := encodeAutoRouteDetail(result, nil, "")
		assert.LessOrEqual(t, len(encoded), model.AutoRouteLogDetailMax)
		var got autoRouteDetailView
		require.NoError(t, common.UnmarshalJsonStr(encoded, &got))
		require.NotNil(t, got.Result)
		require.NotNil(t, got.Result.Pick, "超限时不能把整个比较过程删掉")
		require.NotNil(t, got.Trace)
		require.NotNil(t, got.Truncated)
		assert.NotContains(t, encoded, `"requests":`, "新容量日志不再携带历史请求数")
		kept := got.Result.Pick.Band
		assert.Greater(t, len(kept), 16, "只在确有字节压力时省略，不能粗暴砍到固定小样本")
		assert.Less(t, len(kept), len(originalBand))

		keptModels := make(map[string]bool, len(kept))
		originalIndexes := make(map[string]int, len(originalBand))
		for i, candidate := range originalBand {
			originalIndexes[candidate.Model] = i
		}
		previous := -1
		for _, candidate := range kept {
			keptModels[candidate.Model] = true
			index, found := originalIndexes[candidate.Model]
			require.True(t, found)
			assert.Equal(t, originalBand[index].Capacity, candidate.Capacity, "压缩必须保留渠道容量得分")
			assert.Greater(t, index, previous, "保留下来的候选必须维持原榜单顺序")
			previous = index
		}
		highestUtility, lowestCost, firstCostMetadata := 0, 0, -1
		for i, candidate := range originalBand {
			if candidate.Utility > originalBand[highestUtility].Utility {
				highestUtility = i
			}
			cost := candidate.Price
			if candidate.CostMultiplier > 0 {
				cost = candidate.Cost
			}
			lowest := originalBand[lowestCost].Price
			if originalBand[lowestCost].CostMultiplier > 0 {
				lowest = originalBand[lowestCost].Cost
			}
			if cost < lowest {
				lowestCost = i
			}
			if firstCostMetadata < 0 && candidate.CostMultiplier > 0 {
				firstCostMetadata = i
			}
		}
		assert.True(t, keptModels[pick.Chosen], "中选模型必须保留")
		assert.True(t, keptModels[originalBand[0].Model])
		assert.True(t, keptModels[originalBand[highestUtility].Model])
		assert.True(t, keptModels[originalBand[lowestCost].Model])
		assert.True(t, keptModels[originalBand[firstCostMetadata].Model])

		truncation, found := got.Truncated.Collections["result.pick.band"]
		require.True(t, found)
		assert.Equal(t, len(originalBand), truncation.Total)
		assert.Equal(t, len(kept), truncation.Kept)
		assert.Nil(t, truncation.OmittedProbability)
		afterResult, err := common.Marshal(result)
		require.NoError(t, err)
		afterTrace, err := common.Marshal(trace)
		require.NoError(t, err)
		assert.JSONEq(t, string(beforeResult), string(afterResult), "日志压缩不能修改真实选路结果")
		assert.JSONEq(t, string(beforeTrace), string(afterTrace), "日志压缩不能修改真实留痕")
	})

	t.Run("huge collections and strings degrade with a readable core", func(t *testing.T) {
		band := make([]autorouter.Candidate, 2000)
		probabilities := make(map[string]float64, 4000)
		ladder := make([]autorouter.LadderStep, 1500)
		for i := range band {
			band[i] = autorouter.Candidate{Model: "model-" + strconv.Itoa(i), Score: 0.9, Price: 1, Cost: 1, CostMultiplier: 1, Utility: float64(i), Probability: 0.0005}
		}
		band[len(band)-1].Utility = -1
		for i := range 4000 {
			probabilities["task-"+strconv.Itoa(i)] = 0.5
		}
		for i := range ladder {
			ladder[i] = autorouter.LadderStep{Profile: "general", Outcome: autorouter.OutcomeNone}
		}
		ladder[750] = autorouter.LadderStep{Profile: "code.build", Outcome: autorouter.OutcomeCompared, Model: "model-1999"}
		result := &autorouter.Result{
			Route:    autorouter.Route{Model: "model-1999"},
			Pick:     &autorouter.Pick{Chosen: "model-1999", Band: band},
			Decision: &autorouter.Decision{TaskType: "task-3999", TaskTypeProbabilities: probabilities},
			Trace:    &autorouter.Trace{Judgment: autorouter.JudgmentLive, Ladder: ladder},
		}
		longError := strings.Repeat("长", 30000)

		encoded := encodeAutoRouteDetail(result, errors.New(longError), "")
		assert.LessOrEqual(t, len(encoded), model.AutoRouteLogDetailMax)
		assert.True(t, utf8.ValidString(encoded))
		var got autoRouteDetailView
		require.NoError(t, common.UnmarshalJsonStr(encoded, &got))
		require.NotNil(t, got.Result)
		require.NotNil(t, got.Trace)
		require.NotNil(t, got.Result.Pick)
		require.NotNil(t, got.Truncated)
		assert.NotEmpty(t, got.Result.Pick.Band)
		assert.Equal(t, "model-1999", got.Result.Pick.Band[len(got.Result.Pick.Band)-1].Model, "最低效用且位于末尾的中选模型也不能丢")
		assert.Contains(t, got.Result.Decision.TaskTypeProbabilities, "task-3999", "实际选中的任务类型优先于概率表裁剪")
		assert.NotEmpty(t, got.Trace.Ladder)
		assert.Less(t, len(got.Error), len(longError))
		assert.Contains(t, got.Truncated.Strings, "error")
		assert.NotEqual(t, "{}", encoded)
	})

	t.Run("a marshal failure is explicit and does not invent a route error", func(t *testing.T) {
		result := &autorouter.Result{
			Route: autorouter.Route{Model: "coder"},
			Pick:  &autorouter.Pick{Chosen: "coder", Band: []autorouter.Candidate{{Model: "coder", Utility: math.NaN()}}},
			Trace: &autorouter.Trace{Judgment: autorouter.JudgmentLive},
		}

		encoded := encodeAutoRouteDetail(result, nil, "")
		var got autoRouteDetailView
		require.NoError(t, common.UnmarshalJsonStr(encoded, &got))
		require.NotNil(t, got.Result)
		require.NotNil(t, got.Trace)
		require.NotNil(t, got.Truncated)
		assert.Equal(t, "encoding_error", got.Truncated.Reason)
		assert.Equal(t, []string{"result.pick"}, got.Truncated.Fields, "只报告实际存在且被裁掉的字段")
		assert.Empty(t, got.Error)
		assert.NotEqual(t, "{}", encoded)
	})

	t.Run("the final fallback reports only actual omissions", func(t *testing.T) {
		detail := autoRouteDetail{
			Error: strings.Repeat("x", 600),
			Result: &autorouter.Result{Route: autorouter.Route{
				Model: strings.Repeat("m", 300),
			}},
			Trace: &autorouter.Trace{
				Judgment:     strings.Repeat("j", 100),
				Unroutable:   &autorouter.Unroutable{},
				Validity:     &autorouter.Validity{},
				Continuation: &autorouter.Continuation{},
				Effort:       &autorouter.EffortTrace{},
			},
			Truncated: &autoRouteTruncation{},
		}

		minimal := minimalAutoRouteDetail(detail)
		assert.ElementsMatch(t, []string{
			"trace.unroutable", "trace.validity", "trace.continuation", "trace.effort",
		}, minimal.Truncated.Fields)
		assert.NotContains(t, minimal.Truncated.Fields, "trace.ladder")
		assert.Contains(t, minimal.Truncated.Strings, "error")
		assert.Contains(t, minimal.Truncated.Strings, "result.model")
		assert.Contains(t, minimal.Truncated.Strings, "trace.judgment")
	})

	t.Run("the final fallback preserves the terminal attempt when attempts exceed cap", func(t *testing.T) {
		attempts := make([]AutoRouteAttempt, 20)
		for i := range attempts {
			attempts[i] = AutoRouteAttempt{
				RetryIndex:    i,
				Route:         autorouter.Route{Model: "failed-model-" + strconv.Itoa(i)},
				ResolvedModel: "failed-model-" + strconv.Itoa(i),
				Status:        AutoRouteAttemptFailed,
			}
		}
		attempts[19] = AutoRouteAttempt{
			RetryIndex:    19,
			Route:         autorouter.Route{Model: "winner-model"},
			ResolvedModel: "winner-model",
			Status:        AutoRouteAttemptSucceeded,
		}
		detail := autoRouteDetail{
			Result:    &autorouter.Result{Route: autorouter.Route{Model: "winner-model"}, ResolvedModel: "winner-model"},
			Attempts:  attempts,
			Truncated: &autoRouteTruncation{},
		}

		minimal := minimalAutoRouteDetail(detail)
		require.Len(t, minimal.Attempts, 16)
		assert.Equal(t, 0, minimal.Attempts[0].RetryIndex)
		last := minimal.Attempts[len(minimal.Attempts)-1]
		assert.Equal(t, 19, last.RetryIndex)
		assert.Equal(t, "winner-model", last.Route.Model)
		assert.Equal(t, AutoRouteAttemptSucceeded, last.Status)
		assert.Equal(t, autoRouteCollectionTruncation{Total: 20, Kept: 16}, minimal.Truncated.Collections["attempts"])
	})
}

func TestAutoRouterListedOnlyWhenResolvable(t *testing.T) {
	useAutoRouterSetting(t, "", 1000)

	assert.True(t, AutoRouterListed([]string{"other", "coder-high"}), "an effort variant makes its model resolvable")
	assert.True(t, AutoRouterListed([]string{"general"}))
	assert.False(t, AutoRouterListed([]string{"other", "coder-turbo"}))
	assert.False(t, AutoRouterListed([]string{"auto", "chat"}), "a real auto model is listed already")

	autorouter_setting.GetAutoRouterSetting().Enabled = false
	assert.False(t, AutoRouterListed([]string{"chat"}))
}

// 重试按榜单条目排除失败的模型：名字自带 -max 这类后缀的模型和它的档位变体
// 靠名字区分不开，条目没有这个歧义。
func TestResolveAutoRetryModelExcludesFailedRankingEntries(t *testing.T) {
	tests := []struct {
		name    string
		entries []string
		serves  []string
		want    []string
	}{
		{"a model named like an effort is tried once", []string{"qwen3.7-max"}, []string{"qwen3.7-max", "qwen3.7-max-xhigh"}, []string{"qwen3.7-max-xhigh"}},
		{"a failed model does not exclude the model named after it", []string{"foo", "foo-max"}, []string{"foo", "foo-max"}, []string{"foo", "foo-max"}},
		{"the model named after another is tried first", []string{"foo-max", "foo"}, []string{"foo", "foo-max"}, []string{"foo-max", "foo"}},
		{"effort variants of one model are excluded together", []string{"coder", "other"}, []string{"coder-low", "coder-xhigh", "other"}, []string{"coder-xhigh", "other"}},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			useAutoRouterSetting(t, fakeJev(t, &calls, 0).URL, 1000)
			setting := autorouter_setting.GetAutoRouterSetting()
			setting.TaskModels = map[string][]string{"code.build": tt.entries}
			setting.DefaultModels = tt.entries
			candidates := candidatesFrom(func(name string) bool { return slices.Contains(tt.serves, name) })
			// 路由缓存按令牌和指令文字取键且跨用例共享，每个子用例用自己的令牌，才不会读到别的榜单缓存的路由。
			c := newAutoRouterContext(9931+i, `{"messages":[{"role":"user","content":"hard"}]}`)
			common.SetContextKey(c, constant.ContextKeyAutoRouted, true)

			first, err := ResolveAutoModel(c, candidates)
			require.NoError(t, err)
			attempts := []string{first.ResolvedModel}
			// 榜单条目有限，每次重试排除一个，所以走完所有条目后一定停下；上限只防止测试自己挂死。
			for range len(tt.entries) + 1 {
				ExcludeAutoModel(c, attempts[len(attempts)-1])
				next, found := ResolveAutoRetryModel(c, candidates)
				if !found {
					break
				}
				attempts = append(attempts, next.ResolvedModel)
			}
			assert.Equal(t, tt.want, attempts)
		})
	}
}

func TestAutoRouteLogRecordsModelRetriesAndFinalOutcome(t *testing.T) {
	t.Run("retry switches to a backup model and records failed and succeeded attempts", func(t *testing.T) {
		var calls atomic.Int32
		useAutoRouterSetting(t, fakeJev(t, &calls, 0).URL, 1000)
		setting := autorouter_setting.GetAutoRouterSetting()
		setting.TaskModels = map[string][]string{"code.build": {"deepseek-v4.1-flash-1017", "glm-5.3-flash"}}
		setting.TaskScores = map[string]map[string]float64{"code.build": {"deepseek-v4.1-flash-1017": 0.96, "glm-5.3-flash": 0.92}}
		candidates := candidatesFrom(func(name string) bool {
			return name == "deepseek-v4.1-flash-1017" || name == "glm-5.3-flash"
		})
		candidates.Price = func(string) (float64, bool) { return 1, true }

		collect := captureAutoRouteLogs(t)
		c := newAutoRouterContext(9971, `{"messages":[{"role":"user","content":"hard"}]}`)
		c.Set(common.RequestIdKey, "req-retry-ok")

		first, err := ResolveAutoModel(c, candidates)
		require.NoError(t, err)
		assert.Equal(t, "deepseek-v4.1-flash-1017", first.ResolvedModel)

		RecordAutoRouteAttemptOutcome(c, types.NewErrorWithStatusCode(errors.New("upstream 502 bad gateway"), types.ErrorCodeBadResponseStatusCode, http.StatusBadGateway))
		ExcludeAutoModel(c, first.ResolvedModel)
		second, found := ResolveAutoRetryModel(c, candidates)
		require.True(t, found)
		assert.Equal(t, "glm-5.3-flash", second.ResolvedModel)

		RecordAutoRouteAttemptOutcome(c, nil)
		FinishAutoRouteRelay(c, nil)
		FinalizeAutoRouteLog(c)

		logs := collect()
		require.Len(t, logs, 1, "一次 auto 请求只追加写一条选路日志")
		entry := logs[0]
		assert.Equal(t, model.AutoRouteOutcomeRouted, entry.Outcome)
		assert.Equal(t, "glm-5.3-flash", entry.Model, "列表模型列只保留最终成功的模型")

		var detail struct {
			Result   *autorouter.Result `json:"result"`
			Attempts []AutoRouteAttempt `json:"attempts"`
		}
		require.NoError(t, common.UnmarshalJsonStr(entry.Detail, &detail))
		require.Len(t, detail.Attempts, 2)
		assert.Equal(t, "deepseek-v4.1-flash-1017", detail.Attempts[0].Route.Model)
		assert.Equal(t, AutoRouteAttemptFailed, detail.Attempts[0].Status)
		assert.Equal(t, "glm-5.3-flash", detail.Attempts[1].Route.Model)
		assert.Equal(t, AutoRouteAttemptSucceeded, detail.Attempts[1].Status)
		require.NotNil(t, detail.Result)
		assert.Equal(t, "glm-5.3-flash", detail.Result.ResolvedModel)
	})

	t.Run("multiple retries across fallback profiles record every ladder and pick", func(t *testing.T) {
		var calls atomic.Int32
		useAutoRouterSetting(t, fakeJev(t, &calls, 0).URL, 1000)
		setting := autorouter_setting.GetAutoRouterSetting()
		setting.TaskModels = map[string][]string{
			"code.build": {"model-a"},
			"code":       {"model-b"},
		}
		setting.DefaultModels = []string{"model-c"}
		candidates := candidatesFrom(func(name string) bool {
			return name == "model-a" || name == "model-b" || name == "model-c"
		})
		candidates.Price = func(string) (float64, bool) { return 1, true }

		collect := captureAutoRouteLogs(t)
		c := newAutoRouterContext(9972, `{"messages":[{"role":"user","content":"hard"}]}`)

		first, err := ResolveAutoModel(c, candidates)
		require.NoError(t, err)
		assert.Equal(t, "model-a", first.Model)
		RecordAutoRouteAttemptOutcome(c, types.NewErrorWithStatusCode(errors.New("a failed"), types.ErrorCodeDoRequestFailed, http.StatusServiceUnavailable))
		ExcludeAutoModel(c, first.ResolvedModel)

		second, found := ResolveAutoRetryModel(c, candidates)
		require.True(t, found)
		assert.Equal(t, "model-b", second.Model)
		RecordAutoRouteAttemptOutcome(c, types.NewErrorWithStatusCode(errors.New("b rate limited"), types.ErrorCodeBadResponseStatusCode, http.StatusTooManyRequests))
		ExcludeAutoModel(c, second.ResolvedModel)

		third, found := ResolveAutoRetryModel(c, candidates)
		require.True(t, found)
		assert.Equal(t, "model-c", third.Model)
		RecordAutoRouteAttemptOutcome(c, nil)
		FinishAutoRouteRelay(c, nil)
		FinalizeAutoRouteLog(c)

		logs := collect()
		require.Len(t, logs, 1)
		assert.Equal(t, "model-c", logs[0].Model)
		assert.Equal(t, model.AutoRouteOutcomeRouted, logs[0].Outcome)

		var detail struct {
			Result   *autorouter.Result `json:"result"`
			Attempts []AutoRouteAttempt `json:"attempts"`
		}
		require.NoError(t, common.UnmarshalJsonStr(logs[0].Detail, &detail))
		require.Len(t, detail.Attempts, 3)
		assert.Equal(t, "code.build", detail.Attempts[0].Route.Profile)
		assert.Equal(t, AutoRouteAttemptFailed, detail.Attempts[0].Status)
		assert.Equal(t, "code", detail.Attempts[1].Route.Profile)
		assert.Equal(t, AutoRouteAttemptFailed, detail.Attempts[1].Status)
		assert.NotEmpty(t, detail.Attempts[1].Ladder, "重选应保留回退榜单阶梯")
		assert.Equal(t, autorouter.DefaultProfile, detail.Attempts[2].Ladder[len(detail.Attempts[2].Ladder)-1].Profile)
		assert.Empty(t, detail.Attempts[2].Route.Profile, "回退到 DefaultModels 时 Route.Profile 遵循 SelectRoute 契约为空")
		assert.Equal(t, AutoRouteAttemptSucceeded, detail.Attempts[2].Status)
		assert.NotEmpty(t, detail.Attempts[2].Ladder)
		require.NotNil(t, detail.Result)
		require.NotNil(t, detail.Result.Decision, "重试成功后的 Result 仍保留初始分类元数据")
		assert.Equal(t, "code.build", detail.Result.Decision.TaskType)
	})

	t.Run("all attempts failing leaves model and effort empty and marks outcome failed", func(t *testing.T) {
		var calls atomic.Int32
		useAutoRouterSetting(t, fakeJev(t, &calls, 0).URL, 1000)
		setting := autorouter_setting.GetAutoRouterSetting()
		setting.TaskModels = map[string][]string{"code.build": {"coder", "backup"}}
		setting.DefaultModels = nil

		collect := captureAutoRouteLogs(t)
		c := newAutoRouterContext(9973, `{"messages":[{"role":"user","content":"hard"}]}`)

		first, err := ResolveAutoModel(c, allModelsAvailable)
		require.NoError(t, err)
		assert.Equal(t, "coder-xhigh", first.ResolvedModel)
		RecordAutoRouteAttemptOutcome(c, types.NewErrorWithStatusCode(errors.New("coder 500"), types.ErrorCodeBadResponseStatusCode, http.StatusInternalServerError))
		ExcludeAutoModel(c, first.ResolvedModel)

		second, found := ResolveAutoRetryModel(c, allModelsAvailable)
		require.True(t, found)
		assert.Equal(t, "backup-xhigh", second.ResolvedModel)
		lastErr := types.NewErrorWithStatusCode(errors.New("backup 503"), types.ErrorCodeBadResponseStatusCode, http.StatusServiceUnavailable)
		RecordAutoRouteAttemptOutcome(c, lastErr)
		ExcludeAutoModel(c, second.ResolvedModel)

		_, found = ResolveAutoRetryModel(c, allModelsAvailable)
		assert.False(t, found)
		FinishAutoRouteRelay(c, lastErr)
		FinalizeAutoRouteLog(c)

		logs := collect()
		require.Len(t, logs, 1)
		assert.Equal(t, model.AutoRouteOutcomeFailed, logs[0].Outcome)
		assert.Empty(t, logs[0].Model, "全部尝试失败时列表模型列应为空")
		assert.Empty(t, logs[0].Effort)

		var detail struct {
			Error    string             `json:"error"`
			Attempts []AutoRouteAttempt `json:"attempts"`
		}
		require.NoError(t, common.UnmarshalJsonStr(logs[0].Detail, &detail))
		require.Len(t, detail.Attempts, 2)
		assert.Equal(t, AutoRouteAttemptFailed, detail.Attempts[0].Status)
		assert.Equal(t, AutoRouteAttemptFailed, detail.Attempts[1].Status)
		assert.Contains(t, detail.Error, "backup 503")
	})

	t.Run("inherited initial route without pick records retry ladder and pick and logs in decisions mode", func(t *testing.T) {
		var calls atomic.Int32
		useAutoRouterSetting(t, fakeJev(t, &calls, 0).URL, 1000)
		setting := autorouter_setting.GetAutoRouterSetting()
		setting.RouteLogMode = autorouter_setting.RouteLogDecisions
		setting.DefaultModels = []string{"coder", "backup-default"}
		setting.TaskScores = map[string]map[string]float64{
			autorouter.DefaultProfile: {
				"coder":          0.9,
				"backup-default": 0.85,
			},
		}
		session := "sess-inherit-log"

		seed := newAutoRouterContext(9974, `{"client_metadata":{"session_id":"`+session+`"},"messages":[{"role":"user","content":"hard"}]}`)
		_, err := ResolveAutoModel(seed, allModelsAvailable)
		require.NoError(t, err)
		RecordAutoRouteAttemptOutcome(seed, nil)
		FinalizeAutoRouteLog(seed)

		collect := captureAutoRouteLogs(t)
		sub := newAutoRouterContext(9974, encryptedSubAgentBody(session))
		inherited, err := ResolveAutoModel(sub, allModelsAvailable)
		require.NoError(t, err)
		assert.Nil(t, inherited.Pick, "直接继承会话路由时初选没有比价表")

		RecordAutoRouteAttemptOutcome(sub, types.NewErrorWithStatusCode(errors.New("coder overloaded"), types.ErrorCodeBadResponseStatusCode, http.StatusTooManyRequests))
		ExcludeAutoModel(sub, inherited.ResolvedModel)
		candidates := allModelsAvailable
		candidates.Price = func(string) (float64, bool) { return 1, true }
		retried, found := ResolveAutoRetryModel(sub, candidates)
		require.True(t, found)
		require.NotNil(t, retried.Pick, "重选应产生新的比价表")

		RecordAutoRouteAttemptOutcome(sub, nil)
		FinishAutoRouteRelay(sub, nil)
		FinalizeAutoRouteLog(sub)

		logs := collect()
		require.Len(t, logs, 1, "decisions 模式下发生重试也应留痕")
		assert.Equal(t, retried.Model, logs[0].Model)
		var detail struct {
			Trace    *autorouter.Trace  `json:"trace"`
			Attempts []AutoRouteAttempt `json:"attempts"`
		}
		require.NoError(t, common.UnmarshalJsonStr(logs[0].Detail, &detail))
		require.Len(t, detail.Attempts, 2)
		require.NotNil(t, detail.Trace)
		require.Len(t, detail.Trace.Ladder, 1)
		assert.Equal(t, autorouter.OutcomeInherited, detail.Trace.Ladder[0].Outcome)
		assert.Equal(t, logs[0].Model, detail.Attempts[1].Route.Model)
		assert.NotEmpty(t, detail.Attempts[1].Ladder)
	})

	t.Run("abort before relay finalizes pending attempt as failed once", func(t *testing.T) {
		var calls atomic.Int32
		useAutoRouterSetting(t, fakeJev(t, &calls, 0).URL, 1000)
		collect := captureAutoRouteLogs(t)
		c := newAutoRouterContext(9975, `{"messages":[{"role":"user","content":"hard"}]}`)

		_, err := ResolveAutoModel(c, allModelsAvailable)
		require.NoError(t, err)
		c.AbortWithStatus(http.StatusServiceUnavailable)
		FinalizeAutoRouteLog(c)
		FinalizeAutoRouteLog(c)

		logs := collect()
		require.Len(t, logs, 1, "重复收尾必须幂等")
		assert.Equal(t, model.AutoRouteOutcomeFailed, logs[0].Outcome)
		assert.Empty(t, logs[0].Model)
		var detail struct {
			Attempts []AutoRouteAttempt `json:"attempts"`
		}
		require.NoError(t, common.UnmarshalJsonStr(logs[0].Detail, &detail))
		require.Len(t, detail.Attempts, 1)
		assert.Equal(t, AutoRouteAttemptFailed, detail.Attempts[0].Status)
	})

	t.Run("abort before relay masks upstream addresses in gin context errors", func(t *testing.T) {
		var calls atomic.Int32
		useAutoRouterSetting(t, fakeJev(t, &calls, 0).URL, 1000)
		collect := captureAutoRouteLogs(t)
		c := newAutoRouterContext(9976, `{"messages":[{"role":"user","content":"hard"}]}`)
		common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, "https://internal-upstream.corp.local")

		_, err := ResolveAutoModel(c, allModelsAvailable)
		require.NoError(t, err)
		_ = c.Error(errors.New("dial https://internal-upstream.corp.local/v1/chat/completions failed"))
		c.AbortWithStatus(http.StatusBadGateway)
		FinalizeAutoRouteLog(c)

		logs := collect()
		require.Len(t, logs, 1)
		assert.Equal(t, model.AutoRouteOutcomeFailed, logs[0].Outcome)
		assert.NotContains(t, logs[0].Detail, "internal-upstream.corp.local")
	})

	t.Run("panic unwinding finalize records pending attempt as failed", func(t *testing.T) {
		var calls atomic.Int32
		useAutoRouterSetting(t, fakeJev(t, &calls, 0).URL, 1000)
		collect := captureAutoRouteLogs(t)
		c := newAutoRouterContext(9977, `{"messages":[{"role":"user","content":"hard"}]}`)

		_, err := ResolveAutoModel(c, allModelsAvailable)
		require.NoError(t, err)
		assert.PanicsWithValue(t, "distributor boom", func() {
			defer func() {
				if recovered := recover(); recovered != nil {
					FailAutoRouteLogOnPanic(c)
					panic(recovered)
				}
				FinalizeAutoRouteLog(c)
			}()
			panic("distributor boom")
		})

		logs := collect()
		require.Len(t, logs, 1)
		assert.Equal(t, model.AutoRouteOutcomeFailed, logs[0].Outcome)
		assert.Empty(t, logs[0].Model)
		var detail struct {
			Error    string             `json:"error"`
			Attempts []AutoRouteAttempt `json:"attempts"`
		}
		require.NoError(t, common.UnmarshalJsonStr(logs[0].Detail, &detail))
		require.Len(t, detail.Attempts, 1)
		assert.Equal(t, AutoRouteAttemptFailed, detail.Attempts[0].Status)
		assert.NotEmpty(t, detail.Error)
	})

	t.Run("panic inside relay after initial route marks attempt failed instead of succeeded", func(t *testing.T) {
		var calls atomic.Int32
		useAutoRouterSetting(t, fakeJev(t, &calls, 0).URL, 1000)
		collect := captureAutoRouteLogs(t)
		c := newAutoRouterContext(9978, `{"messages":[{"role":"user","content":"hard"}]}`)

		_, err := ResolveAutoModel(c, allModelsAvailable)
		require.NoError(t, err)
		FinishAutoRouteRelay(c, nil)
		FinalizeAutoRouteLog(c)

		logs := collect()
		require.Len(t, logs, 1)
		assert.Equal(t, model.AutoRouteOutcomeFailed, logs[0].Outcome)
		assert.Empty(t, logs[0].Model)
	})

	t.Run("size truncation preserves all attempts and their statuses", func(t *testing.T) {
		makeBigBand := func(chosen string) *autorouter.Pick {
			band := make([]autorouter.Candidate, 400)
			for i := range band {
				band[i] = autorouter.Candidate{Model: "candidate-" + strconv.Itoa(i), Score: 0.9, Price: 1, Utility: float64(i)}
			}
			band[len(band)-1] = autorouter.Candidate{Model: chosen, Score: 0.95, Price: 1, Utility: 999}
			return &autorouter.Pick{Chosen: chosen, Band: band}
		}
		attempts := []AutoRouteAttempt{
			{
				RetryIndex:    0,
				Route:         autorouter.Route{Profile: "code.build", Model: "deepseek-v4.1-flash-1017"},
				ResolvedModel: "deepseek-v4.1-flash-1017",
				Status:        AutoRouteAttemptFailed,
			},
			{
				RetryIndex:    1,
				Route:         autorouter.Route{Profile: "code.build", Model: "glm-5.3-flash"},
				ResolvedModel: "glm-5.3-flash",
				Status:        AutoRouteAttemptSucceeded,
			},
		}
		result := &autorouter.Result{
			Route:         autorouter.Route{Profile: "code.build", Model: "glm-5.3-flash"},
			ResolvedModel: "glm-5.3-flash",
			Pick:          makeBigBand("glm-5.3-flash"),
			Trace:         &autorouter.Trace{Judgment: autorouter.JudgmentLive},
		}

		encoded := encodeAutoRouteDetailWithAttempts(result, result.Trace, attempts, nil, "")
		assert.LessOrEqual(t, len(encoded), model.AutoRouteLogDetailMax)
		var got struct {
			Attempts []AutoRouteAttempt `json:"attempts"`
		}
		require.NoError(t, common.UnmarshalJsonStr(encoded, &got))
		require.Len(t, got.Attempts, 2)
		assert.Equal(t, "deepseek-v4.1-flash-1017", got.Attempts[0].Route.Model)
		assert.Equal(t, AutoRouteAttemptFailed, got.Attempts[0].Status)
		assert.Equal(t, "glm-5.3-flash", got.Attempts[1].Route.Model)
		assert.Equal(t, AutoRouteAttemptSucceeded, got.Attempts[1].Status)
	})
}

func TestAutoRankedModelCountsDirectRequestsOfRankedModels(t *testing.T) {
	useAutoRouterSetting(t, "http://jev.invalid", 1000)
	autorouter_setting.GetAutoRouterSetting().TaskModels["general.chat"] = []string{"chat", "gpt-5.1-codex-max"}

	tests := []struct {
		name string
		want string
	}{
		{"coder", "coder"},
		{"general", "general"},
		{"coder-high", "coder"},
		{"chat-none", "chat"},
		{"gpt-5.1-codex-max", "gpt-5.1-codex-max"},
		{"coder-turbo", ""},
		{"unranked", ""},
		{"", ""},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, AutoRankedModel(tt.name), tt.name)
	}

	autorouter_setting.GetAutoRouterSetting().Enabled = false
	assert.Empty(t, AutoRankedModel("coder"))
}
