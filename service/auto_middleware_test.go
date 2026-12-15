package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/observability"
	"github.com/QuantumNous/new-api/pkg/autorouter"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/autorouter_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func newAutoTestGinContext(t *testing.T, path string, body string, userID, tokenID int, group string) *gin.Context {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	c.Request = req
	c.Set(common.RequestIdKey, "req-test-"+common.GetUUID())
	common.SetContextKey(c, constant.ContextKeyUserId, userID)
	common.SetContextKey(c, constant.ContextKeyTokenId, tokenID)
	common.SetContextKey(c, constant.ContextKeyUsingGroup, group)
	common.SetContextKey(c, constant.ContextKeyUserGroup, group)
	storage, err := common.CreateBodyStorage([]byte(body))
	require.NoError(t, err)
	t.Cleanup(func() { _ = storage.Close() })
	c.Set(common.KeyBodyStorage, storage)
	c.Request.Body = io.NopCloser(storage)
	return c
}

func testAutoCandidates(models map[string][]int, prices map[string]float64) AutoCandidates {
	return AutoCandidates{
		Serves: func(name string, _ bool) bool {
			_, ok := models[name]
			return ok
		},
		Why: func(name string) string {
			if _, ok := models[name]; ok {
				return ""
			}
			return autorouter.ReasonNoChannel
		},
		Channels: func(name string) []int {
			return models[name]
		},
		AllModels: func() []string {
			out := make([]string, 0, len(models))
			for k := range models {
				out = append(out, k)
			}
			return out
		},
		Price: func(name string) (float64, bool) {
			p, ok := prices[name]
			return p, ok
		},
	}
}

func snapshotAndRestoreAutoSetting(t *testing.T) *autorouter_setting.AutoRouterSetting {
	t.Helper()
	s := autorouter_setting.GetAutoRouterSetting()
	orig := *s
	orig.Strategies = append([]autorouter_setting.StrategyConfig(nil), s.Strategies...)
	t.Cleanup(func() {
		*s = orig
	})
	return s
}

func TestSelectAutoTrafficAssignmentAllowlistAndStableHash(t *testing.T) {
	setting := snapshotAndRestoreAutoSetting(t)
	setting.Strategies = []autorouter_setting.StrategyConfig{
		{ID: "autorouter_v1", Type: autorouter_setting.StrategyTypeRemoteHTTP, Endpoint: "http://127.0.0.1:9000"},
		{ID: "algo_a", Type: autorouter_setting.StrategyTypeRemoteHTTP, Endpoint: "http://127.0.0.1:9001"},
		{ID: "algo_b", Type: autorouter_setting.StrategyTypeRemoteHTTP, Endpoint: "http://127.0.0.1:9002"},
		{ID: "shadow_x", Type: autorouter_setting.StrategyTypeRemoteHTTP, Endpoint: "http://127.0.0.1:9003"},
		{ID: "shadow_y", Type: autorouter_setting.StrategyTypeRemoteHTTP, Endpoint: "http://127.0.0.1:9004"},
	}
	setting.TrafficPolicy = autorouter_setting.TrafficPolicy{
		ActiveStrategy:   "autorouter_v1",
		ShadowStrategies: []string{"shadow_x", "algo_b", "shadow_y"},
		Allowlist: []autorouter_setting.AllowlistRule{
			{TokenIDs: []int{999}, StrategyID: "algo_b", Variant: "dogfood"},
		},
		Experiment: &autorouter_setting.ExperimentConfig{
			ID:   "exp_2026_12",
			Salt: "s1",
			Unit: autorouter_setting.BucketingUnitToken,
			Buckets: []autorouter_setting.ExperimentBucket{
				{Variant: "control", StrategyID: "autorouter_v1", WeightBps: 5000},
				{Variant: "treatment", StrategyID: "algo_a", WeightBps: 5000},
			},
		},
	}

	// 白名单优先于百分比哈希分桶
	dogfood := SelectAutoTrafficAssignment(setting, 10, 999, "sess-1")
	assert.Equal(t, "algo_b", dogfood.StrategyID)
	assert.Equal(t, "dogfood", dogfood.Variant)
	assert.Equal(t, "allowlist", dogfood.AssignmentSource)
	assert.Equal(t, []string{"shadow_x", "shadow_y"}, dogfood.ShadowStrategyIDs, "命中的正式策略 algo_b 自动从 Shadow 列表跳过")

	// 同一 token 在不同请求与会话下保持 100% 粘性一致，且 50/50 覆盖两个实验桶
	seenVariants := map[string]int{}
	for tok := 1; tok <= 50; tok++ {
		first := SelectAutoTrafficAssignment(setting, 1, tok, "sess-a")
		second := SelectAutoTrafficAssignment(setting, 1, tok, "sess-b")
		require.Equal(t, first.StrategyID, second.StrategyID)
		require.Equal(t, first.Variant, second.Variant)
		seenVariants[first.Variant]++
	}
	assert.Greater(t, seenVariants["control"], 10)
	assert.Greater(t, seenVariants["treatment"], 10)
}

func TestPluggableRemoteStrategyLedgerMemoAndTopKRetry(t *testing.T) {
	setting := snapshotAndRestoreAutoSetting(t)

	var mu sync.Mutex
	var capturedRequests []autorouter.RouteRequest
	var capturedKeys [][]string

	algoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer secret-algo-token", r.Header.Get("Authorization"))
		assert.NotEmpty(t, r.Header.Get("X-Request-Id"))
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		var req autorouter.RouteRequest
		require.NoError(t, common.Unmarshal(body, &req))
		var fields map[string]json.RawMessage
		require.NoError(t, common.Unmarshal(body, &fields))
		keys := make([]string, 0, len(fields))
		for key := range fields {
			keys = append(keys, key)
		}
		mu.Lock()
		capturedRequests = append(capturedRequests, req)
		capturedKeys = append(capturedKeys, keys)
		turnIdx := len(capturedRequests)
		mu.Unlock()

		s1, s2 := 0.95, 0.82
		resp := autorouter.RouteResponse{
			Decisions: []autorouter.DecisionItem{
				{Model: "model-alpha", EffortMode: autorouter.EffortModeSet, Effort: "high", Score: &s1, Reason: "top1"},
				{Model: "model-beta", EffortMode: autorouter.EffortModeSet, Effort: "medium", Score: &s2, Reason: "top2"},
			},
			TaskType:    "code.build",
			SessionMemo: json.RawMessage(`{"turn":` + string(rune('0'+turnIdx)) + `}`),
			Trace:       json.RawMessage(`{"algo":"team_b_v1"}`),
		}
		encoded, _ := common.Marshal(resp)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(encoded)
	}))
	defer algoSrv.Close()

	setting.Enabled = true
	setting.Strategies = []autorouter_setting.StrategyConfig{{
		ID:        "team_b",
		Type:      autorouter_setting.StrategyTypeRemoteHTTP,
		Endpoint:  algoSrv.URL,
		TimeoutMs: 2000,
	}}
	setting.StrategyAPIKey = map[string]string{"team_b": "secret-algo-token"}
	setting.TrafficPolicy = autorouter_setting.TrafficPolicy{
		ActiveStrategy: "team_b",
	}

	candidates := testAutoCandidates(
		map[string][]int{
			"model-alpha":       {11},
			"model-alpha-high":  {11},
			"model-beta":        {22},
			"model-beta-medium": {22},
		},
		map[string]float64{"model-alpha": 6.0, "model-beta": 2.0},
	)

	turn1Body := `{"model":"auto","system":"You are a Go engineer.","tools":[{"name":"bash"}],"metadata":{"user_id":{"session_id":"sess-kv-42"}},"messages":[{"role":"user","content":"重构 distributor.go"}]}`
	c1 := newAutoTestGinContext(t, "/v1/messages", turn1Body, 88, 701, "default")
	res1, err := ResolveAutoModel(c1, candidates)
	require.NoError(t, err)
	assert.Equal(t, "model-alpha", res1.Model)
	assert.Equal(t, "model-alpha-high", res1.ResolvedModel)
	assert.Equal(t, "team_b", res1.StrategyID)

	// 策略没有声明可复用，同一指令的工具轮照常调用策略，并拿到上一轮的路由与 Memo。
	turn2Body := `{"model":"auto","system":"You are a Go engineer.","tools":[{"name":"bash"}],"metadata":{"user_id":{"session_id":"sess-kv-42"}},"messages":[{"role":"user","content":"重构 distributor.go"},{"role":"assistant","content":[{"type":"tool_use","name":"bash","input":{}}]},{"role":"user","content":[{"type":"tool_result","content":"ok"}]}]}`
	c2 := newAutoTestGinContext(t, "/v1/messages", turn2Body, 88, 701, "default")
	res2, err := ResolveAutoModel(c2, candidates)
	require.NoError(t, err)
	assert.Equal(t, "model-alpha-high", res2.ResolvedModel)

	mu.Lock()
	require.Len(t, capturedRequests, 2)
	secondReq := capturedRequests[1]
	secondKeys := capturedKeys[1]
	mu.Unlock()

	assert.ElementsMatch(t, []string{"version", "experiment", "caller", "instruction", "turn_signals", "session_context", "candidates"}, secondKeys)
	assert.Equal(t, autorouter.RouteProtocolVersion, secondReq.Version)
	assert.Equal(t, "sess-kv-42", secondReq.Instruction.SessionID)
	assert.Equal(t, "重构 distributor.go", secondReq.Instruction.Text)
	require.NotNil(t, secondReq.SessionContext)
	assert.Equal(t, &autorouter.LastTurnLedger{Model: "model-alpha", Effort: "high", TaskType: "code.build", Classified: true}, secondReq.SessionContext.LastTurn)
	assert.JSONEq(t, `{"turn":1}`, string(secondReq.SessionContext.StrategyMemo))

	// 模拟 model-alpha 上游 429 失败，触发网关内重试：应直接顺延 Top-2 model-beta-medium，不增加 HTTP 调用次数
	ExcludeAutoModel(c2, res2.ResolvedModel)
	retryRes, ok := ResolveAutoRetryModel(c2, candidates)
	require.True(t, ok)
	assert.Equal(t, "model-beta", retryRes.Model)
	assert.Equal(t, "model-beta-medium", retryRes.ResolvedModel)

	mu.Lock()
	assert.Len(t, capturedRequests, 2, "Top-K queue retry must not issue another network request when reroute_on_retry is false")
	mu.Unlock()
}

func TestPluggableFallbackOnRogueModelAndTimeoutPlusShadowLog(t *testing.T) {
	setting := snapshotAndRestoreAutoSetting(t)
	setting.Enabled = true
	setting.RouteLogMode = autorouter_setting.RouteLogOn

	// 1. 外部策略返回不在候选白名单内的越权模型 -> 宿主拦截并自动 Fallback 到 builtin
	rogueSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"decisions":[{"model":"unauthorized-expensive-model","effort_mode":"set","effort":"high"}]}`))
	}))
	defer rogueSrv.Close()

	var shadow1Called, shadow2Called atomic.Int32
	shadowSrv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		shadow1Called.Add(1)
		_, _ = w.Write([]byte(`{"decisions":[{"model":"safe-builtin","effort_mode":"keep_client"}],"task_type":"code.ops"}`))
	}))
	defer shadowSrv1.Close()

	shadowSrv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		shadow2Called.Add(1)
		_, _ = w.Write([]byte(`{"abstain":true,"abstain_reason":"outside_domain"}`))
	}))
	defer shadowSrv2.Close()

	// 稳定兜底服务（例如独立部署的默认 autorouterd）
	fallbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"decisions":[{"model":"safe-builtin","effort_mode":"keep_client"}],"task_type":"general.chat"}`))
	}))
	defer fallbackSrv.Close()

	// 2. 超时策略 -> 自动 Fallback 到稳定策略
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(300 * time.Millisecond):
		}
	}))
	defer slowSrv.Close()

	setting.Strategies = []autorouter_setting.StrategyConfig{
		{ID: "safe_fallback", Type: autorouter_setting.StrategyTypeRemoteHTTP, Endpoint: fallbackSrv.URL, TimeoutMs: 1000},
		{ID: "rogue_algo", Type: autorouter_setting.StrategyTypeRemoteHTTP, Endpoint: rogueSrv.URL, TimeoutMs: 1000},
		{ID: "slow_algo", Type: autorouter_setting.StrategyTypeRemoteHTTP, Endpoint: slowSrv.URL, TimeoutMs: 60},
		{ID: "shadow_algo_1", Type: autorouter_setting.StrategyTypeRemoteHTTP, Endpoint: shadowSrv1.URL, TimeoutMs: 1000},
		{ID: "shadow_algo_2", Type: autorouter_setting.StrategyTypeRemoteHTTP, Endpoint: shadowSrv2.URL, TimeoutMs: 1000},
	}

	candidates := testAutoCandidates(
		map[string][]int{"safe-builtin": {1}},
		map[string]float64{"safe-builtin": 1.5},
	)

	setting.TrafficPolicy = autorouter_setting.TrafficPolicy{
		ActiveStrategy:   "rogue_algo",
		FallbackStrategy: "safe_fallback",
		ShadowStrategies: []string{"shadow_algo_1", "shadow_algo_2", "safe_fallback"},
	}
	collectLogs := captureAutoRouteLogs(t)
	c1 := newAutoTestGinContext(t, "/v1/chat/completions", `{"model":"auto","messages":[{"role":"user","content":"hello"}]}`, 1, 201, "default")
	res1, err := ResolveAutoModel(c1, candidates)
	require.NoError(t, err)
	assert.Equal(t, "safe-builtin", res1.ResolvedModel)
	assert.Equal(t, "safe_fallback", res1.StrategyID)
	assert.Equal(t, "rogue_algo", res1.FallbackFrom)
	assert.Equal(t, "invalid_decision", res1.FallbackReason)
	assert.Eventually(t, func() bool {
		return shadow1Called.Load() == 1 && shadow2Called.Load() == 1
	}, time.Second, 10*time.Millisecond)
	FinishAutoRouteRelay(c1, nil)
	logs := collectLogs()
	require.Len(t, logs, 1)
	assert.Contains(t, logs[0].Detail, `"shadows":[`)
	assert.Contains(t, logs[0].Detail, `"strategy_id":"shadow_algo_1"`)
	assert.Contains(t, logs[0].Detail, `"strategy_id":"shadow_algo_2"`)

	setting.TrafficPolicy = autorouter_setting.TrafficPolicy{
		ActiveStrategy:   "slow_algo",
		FallbackStrategy: "safe_fallback",
	}
	c2 := newAutoTestGinContext(t, "/v1/chat/completions", `{"model":"auto","messages":[{"role":"user","content":"hello"}]}`, 1, 202, "default")
	res2, err := ResolveAutoModel(c2, candidates)
	require.NoError(t, err)
	assert.Equal(t, "safe-builtin", res2.ResolvedModel)
	assert.Equal(t, "slow_algo", res2.FallbackFrom)
	assert.Equal(t, "strategy_timeout", res2.FallbackReason)
}

// countingStrategy 是一个记录调用次数和最近一次请求的远程策略桩。
type countingStrategy struct {
	calls atomic.Int32
	mu    sync.Mutex
	last  autorouter.RouteRequest
}

func newCountingStrategy(t *testing.T, respond func(*autorouter.RouteRequest) autorouter.RouteResponse) (*countingStrategy, string) {
	t.Helper()
	strategy := &countingStrategy{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req autorouter.RouteRequest
		require.NoError(t, common.DecodeJson(r.Body, &req))
		strategy.mu.Lock()
		strategy.last = req
		strategy.mu.Unlock()
		strategy.calls.Add(1)
		if respond == nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		raw, err := common.Marshal(respond(&req))
		require.NoError(t, err)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(raw)
	}))
	t.Cleanup(srv.Close)
	return strategy, srv.URL
}

func (s *countingStrategy) lastRequest() autorouter.RouteRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last
}

func coderThenBackup(reusable bool) func(*autorouter.RouteRequest) autorouter.RouteResponse {
	return func(*autorouter.RouteRequest) autorouter.RouteResponse {
		return autorouter.RouteResponse{
			TaskType: "code.build",
			Reusable: reusable,
			Decisions: []autorouter.DecisionItem{
				{Model: "coder", EffortMode: autorouter.EffortModeKeepClient},
				{Model: "backup", EffortMode: autorouter.EffortModeKeepClient},
			},
		}
	}
}

func useCountingStrategies(t *testing.T, policy autorouter_setting.TrafficPolicy, strategies ...autorouter_setting.StrategyConfig) {
	t.Helper()
	setting := snapshotAndRestoreAutoSetting(t)
	setting.Enabled = true
	setting.RouteLogMode = autorouter_setting.RouteLogOn
	setting.Strategies = strategies
	if policy.FallbackStrategy == "" {
		policy.FallbackStrategy = autorouter_setting.FallbackDisabled
	}
	setting.TrafficPolicy = policy
}

func remoteStrategy(id, endpoint string) autorouter_setting.StrategyConfig {
	return autorouter_setting.StrategyConfig{ID: id, Type: autorouter_setting.StrategyTypeRemoteHTTP, Endpoint: endpoint, TimeoutMs: 2000}
}

const (
	fixTheBug         = `{"messages":[{"role":"user","content":"fix the bug"}]}`
	fixTheBugToolTurn = `{"messages":[{"role":"user","content":"fix the bug"},{"role":"assistant","content":null,"tool_calls":[{"id":"1","type":"function","function":{"name":"bash","arguments":"{}"}}]},{"role":"tool","tool_call_id":"1","content":"ok"}]}`
)

func TestAutoRouteReusesTheRouteOfAnInstruction(t *testing.T) {
	primary, endpoint := newCountingStrategy(t, coderThenBackup(true))
	useCountingStrategies(t, autorouter_setting.TrafficPolicy{ActiveStrategy: "primary"}, remoteStrategy("primary", endpoint))
	candidates := candidatesFrom(func(string) bool { return true }, "coder", "backup")
	collect := captureAutoRouteLogs(t)
	route := func(body string) *autorouter.Result {
		c := newAutoRouterContext(7101, body)
		res, err := ResolveAutoModel(c, candidates)
		require.NoError(t, err)
		FinishAutoRouteRelay(c, nil)
		return res
	}

	first := route(fixTheBug)
	assert.Equal(t, autorouter.JudgmentRemote, first.Trace.Judgment)
	assert.Equal(t, "coder", first.Model)

	toolTurn := route(fixTheBugToolTurn)
	assert.Equal(t, autorouter.JudgmentCache, toolTurn.Trace.Judgment)
	assert.Equal(t, autorouter.SourceCache, toolTurn.Source)
	assert.Equal(t, "coder", toolTurn.Model)
	assert.Equal(t, "primary", toolTurn.StrategyID)
	assert.EqualValues(t, 1, primary.calls.Load(), "the instruction's tool turns reuse its route")

	resent := route(`{"messages":[{"role":"user","content":"fix the bug"},{"role":"assistant","content":"done"},{"role":"user","content":"fix the bug"}]}`)
	assert.Equal(t, autorouter.JudgmentRemote, resent.Trace.Judgment, "the same words sent as a new turn route again")
	route(`{"messages":[{"role":"user","content":"fix the bug"},{"role":"assistant","content":"done"},{"role":"user","content":"add a test"}]}`)
	assert.EqualValues(t, 3, primary.calls.Load())

	logs := collect()
	require.Len(t, logs, 3, "only requests that asked the strategy leave a routing log")
	for _, entry := range logs {
		assert.Equal(t, autorouter.JudgmentRemote, entry.Judgment)
	}
}

func TestAutoRouteSpanInputIsWhatTheDecisionSaw(t *testing.T) {
	primary, endpoint := newCountingStrategy(t, coderThenBackup(true))
	useCountingStrategies(t, autorouter_setting.TrafficPolicy{ActiveStrategy: "primary"}, remoteStrategy("primary", endpoint))
	candidates := candidatesFrom(func(string) bool { return true }, "coder", "backup")
	routeSpanInput := func(body string) string {
		exporter := tracetest.NewInMemoryExporter()
		provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sdktrace.NewSimpleSpanProcessor(exporter)))
		t.Cleanup(func() { require.NoError(t, provider.Shutdown(context.Background())) })
		c := newAutoRouterContext(7105, body)
		c.Request = c.Request.WithContext(observability.ContextWithRuntimeForTest(c.Request.Context(), provider))
		_, err := ResolveAutoModel(c, candidates)
		require.NoError(t, err)
		FinishAutoRouteRelay(c, nil)
		spans := exporter.GetSpans()
		require.Len(t, spans, 1)
		require.Equal(t, "newapi.auto_router", spans[0].Name)
		for _, kv := range spans[0].Attributes {
			if kv.Key == "langfuse.observation.input" {
				return kv.Value.AsString()
			}
		}
		t.Fatal("the routing span has no input")
		return ""
	}

	asked := routeSpanInput(fixTheBug)
	sent, err := common.Marshal(primary.lastRequest())
	require.NoError(t, err)
	assert.JSONEq(t, string(sent), asked, "a route the strategy picked records the request sent to it")

	reused := routeSpanInput(fixTheBugToolTurn)
	assert.EqualValues(t, 1, primary.calls.Load())
	var input map[string]autorouter.InstructionPayload
	require.NoError(t, common.UnmarshalJsonStr(reused, &input))
	require.Len(t, input, 1, "a reused route records only the instruction it was reused for")
	assert.Equal(t, "fix the bug", input["instruction"].Text)
	assert.NotEmpty(t, input["instruction"].SessionID)
}

func TestAutoRouteAsksTheStrategyWhenTheRouteCannotBeReused(t *testing.T) {
	tests := []struct {
		name       string
		reusable   bool
		pool       []string
		afterFirst func(c *gin.Context, setting *autorouter_setting.AutoRouterSetting)
		serves     func(string) bool
		wantCalls  int32
		wantFailed []string
	}{
		{name: "the strategy did not declare the route reusable", wantCalls: 2},
		{name: "the model can no longer serve the request", reusable: true, serves: func(name string) bool { return !strings.HasPrefix(name, "coder") }, wantCalls: 2},
		{name: "the model left the strategy's candidate models", reusable: true, wantCalls: 2,
			afterFirst: func(_ *gin.Context, setting *autorouter_setting.AutoRouterSetting) {
				setting.Strategies[0].CandidateModels = []string{"backup"}
			}},
		{name: "the conversation just failed on the model", reusable: true, wantCalls: 2, wantFailed: []string{"coder"},
			afterFirst: func(c *gin.Context, _ *autorouter_setting.AutoRouterSetting) { ExcludeAutoModel(c, "coder") }},
		{name: "a failed list that would leave no model is ignored", reusable: true, pool: []string{"coder"}, wantCalls: 1,
			afterFirst: func(c *gin.Context, _ *autorouter_setting.AutoRouterSetting) { ExcludeAutoModel(c, "coder") }},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			primary, endpoint := newCountingStrategy(t, coderThenBackup(tt.reusable))
			cfg := remoteStrategy("primary", endpoint)
			cfg.CandidateModels = tt.pool
			useCountingStrategies(t, autorouter_setting.TrafficPolicy{ActiveStrategy: "primary"}, cfg)
			setting := autorouter_setting.GetAutoRouterSetting()
			tokenID := 7201 + i

			c := newAutoRouterContext(tokenID, fixTheBug)
			_, err := ResolveAutoModel(c, candidatesFrom(func(string) bool { return true }, "coder", "backup"))
			require.NoError(t, err)
			if tt.afterFirst != nil {
				tt.afterFirst(c, setting)
			}

			serves := tt.serves
			if serves == nil {
				serves = func(string) bool { return true }
			}
			res, err := ResolveAutoModel(newAutoRouterContext(tokenID, fixTheBugToolTurn), candidatesFrom(serves, "coder", "backup"))
			require.NoError(t, err)
			assert.Equal(t, tt.wantCalls, primary.calls.Load())
			if tt.wantFailed != nil {
				assert.Equal(t, tt.wantFailed, res.Trace.FailedModels)
				assert.Equal(t, "backup", res.Model)
				for _, cand := range primary.lastRequest().Candidates {
					assert.NotContains(t, tt.wantFailed, cand.Model, "a model the conversation failed on is not offered")
				}
			}
		})
	}
}

func TestAutoRouteSubAgentsAndCompactionsFollowTheSessionRoute(t *testing.T) {
	primary, endpoint := newCountingStrategy(t, coderThenBackup(true))
	useCountingStrategies(t, autorouter_setting.TrafficPolicy{ActiveStrategy: "primary"}, remoteStrategy("primary", endpoint))
	candidates := candidatesFrom(func(string) bool { return true }, "coder", "backup")
	route := func(body string) *autorouter.Result {
		res, err := ResolveAutoModel(newAutoRouterContext(7301, body), candidates)
		require.NoError(t, err)
		return res
	}
	withSession := func(session, messages string) string {
		return `{"metadata":{"user_id":{"session_id":"` + session + `"}},"messages":` + messages + `}`
	}
	subAgent := `[{"role":"user","content":"<system-reminder>context only</system-reminder>"}]`

	route(withSession("sess-main", `[{"role":"user","content":"build the parser"}]`))
	require.EqualValues(t, 1, primary.calls.Load())

	sub := route(withSession("sess-main", subAgent))
	assert.Equal(t, autorouter.JudgmentSession, sub.Trace.Judgment)
	assert.Equal(t, autorouter.SourceInherit, sub.Source)
	assert.Equal(t, "coder", sub.Model)

	compaction := route(withSession("sess-main", `[{"role":"user","content":"build the parser"},{"role":"assistant","content":"working"},{"role":"user","content":"CRITICAL: Respond with TEXT ONLY. Do NOT call any tools. Summarize."}]`))
	assert.Equal(t, autorouter.JudgmentCompaction, compaction.Trace.Judgment)
	assert.EqualValues(t, 1, primary.calls.Load(), "sub-agents and compactions of a routed session do not ask the strategy")

	unknown := route(withSession("sess-unknown", subAgent))
	assert.Equal(t, autorouter.JudgmentRemote, unknown.Trace.Judgment)
	assert.EqualValues(t, 2, primary.calls.Load())

	route(withSession("sess-agent", `[{"role":"user","content":"Message Type: NEW_TASK\nTask name: /root/worker\nSender: /root\nPayload:\nscan the repo"}]`))
	route(withSession("sess-agent", subAgent))
	assert.EqualValues(t, 4, primary.calls.Load(), "a task a parent agent sent does not become its session's route")
}

func TestAutoRouteReuseIsSeparatedByStrategy(t *testing.T) {
	primary, primaryURL := newCountingStrategy(t, coderThenBackup(true))
	shadow, shadowURL := newCountingStrategy(t, coderThenBackup(true))
	other, otherURL := newCountingStrategy(t, coderThenBackup(true))
	useCountingStrategies(t, autorouter_setting.TrafficPolicy{ActiveStrategy: "primary", ShadowStrategies: []string{"shadow"}},
		remoteStrategy("primary", primaryURL), remoteStrategy("shadow", shadowURL), remoteStrategy("other", otherURL))
	candidates := candidatesFrom(func(string) bool { return true }, "coder", "backup")
	route := func(body string) *autorouter.Result {
		res, err := ResolveAutoModel(newAutoRouterContext(7401, body), candidates)
		require.NoError(t, err)
		return res
	}

	route(fixTheBug)
	require.Eventually(t, func() bool { return shadow.calls.Load() == 1 }, time.Second, 10*time.Millisecond)
	assert.Equal(t, autorouter.JudgmentCache, route(fixTheBugToolTurn).Trace.Judgment)
	route(`{"messages":[{"role":"user","content":"fix the bug"},{"role":"assistant","content":"done"},{"role":"user","content":"add a test"}]}`)
	require.Eventually(t, func() bool { return shadow.calls.Load() == 2 }, time.Second, 10*time.Millisecond)
	assert.EqualValues(t, 2, primary.calls.Load())
	assert.EqualValues(t, 2, shadow.calls.Load(), "a reused route runs no shadow")

	setting := autorouter_setting.GetAutoRouterSetting()
	setting.TrafficPolicy.Allowlist = []autorouter_setting.AllowlistRule{{TokenIDs: []int{7401}, StrategyID: "other"}}
	res := route(fixTheBugToolTurn)
	assert.Equal(t, autorouter.JudgmentRemote, res.Trace.Judgment, "a route another strategy chose is not reused")
	assert.EqualValues(t, 1, other.calls.Load())
	assert.EqualValues(t, 2, primary.calls.Load())

	t.Run("a fallback route is kept under the fallback strategy", func(t *testing.T) {
		broken, brokenURL := newCountingStrategy(t, nil)
		steady, steadyURL := newCountingStrategy(t, coderThenBackup(true))
		useCountingStrategies(t, autorouter_setting.TrafficPolicy{ActiveStrategy: "broken", FallbackStrategy: "steady"},
			remoteStrategy("broken", brokenURL), remoteStrategy("steady", steadyURL))
		for _, body := range []string{fixTheBug, fixTheBugToolTurn} {
			res, err := ResolveAutoModel(newAutoRouterContext(7402, body), candidates)
			require.NoError(t, err)
			assert.Equal(t, "steady", res.StrategyID)
		}
		assert.EqualValues(t, 2, broken.calls.Load(), "the primary strategy is asked again on the next turn")
		assert.EqualValues(t, 2, steady.calls.Load())
	})
}

func TestAutoRouteRetryAfterAReusedRoute(t *testing.T) {
	upstreamFailure := types.NewErrorWithStatusCode(errors.New("upstream 502"), types.ErrorCodeBadResponseStatusCode, http.StatusBadGateway)

	t.Run("the next decision of the reused route is tried and becomes the instruction's route", func(t *testing.T) {
		primary, endpoint := newCountingStrategy(t, coderThenBackup(true))
		useCountingStrategies(t, autorouter_setting.TrafficPolicy{ActiveStrategy: "primary"}, remoteStrategy("primary", endpoint))
		candidates := candidatesFrom(func(string) bool { return true }, "coder", "backup")
		_, err := ResolveAutoModel(newAutoRouterContext(7501, fixTheBug), candidates)
		require.NoError(t, err)

		c := newAutoRouterContext(7501, fixTheBugToolTurn)
		reused, err := ResolveAutoModel(c, candidates)
		require.NoError(t, err)
		require.Equal(t, autorouter.JudgmentCache, reused.Trace.Judgment)
		ExcludeAutoModel(c, reused.ResolvedModel)
		next, found := ResolveAutoRetryModel(c, candidates)
		require.True(t, found)
		assert.Equal(t, "backup", next.Model)
		assert.Equal(t, autorouter.SourceCache, next.Source, "the queued decision did not ask the strategy")
		RememberAutoRetrySuccess(c)

		later, err := ResolveAutoModel(newAutoRouterContext(7501, fixTheBugToolTurn), candidates)
		require.NoError(t, err)
		assert.Equal(t, autorouter.JudgmentCache, later.Trace.Judgment)
		assert.Equal(t, "backup", later.Model)
		assert.EqualValues(t, 1, primary.calls.Load())
	})

	t.Run("a strategy that reroutes on retry is asked and the request leaves a routing log", func(t *testing.T) {
		primary, endpoint := newCountingStrategy(t, coderThenBackup(true))
		cfg := remoteStrategy("primary", endpoint)
		cfg.RerouteOnRetry = true
		useCountingStrategies(t, autorouter_setting.TrafficPolicy{ActiveStrategy: "primary"}, cfg)
		candidates := candidatesFrom(func(string) bool { return true }, "coder", "backup")
		collect := captureAutoRouteLogs(t)
		first := newAutoRouterContext(7502, fixTheBug)
		_, err := ResolveAutoModel(first, candidates)
		require.NoError(t, err)
		FinishAutoRouteRelay(first, nil)

		c := newAutoRouterContext(7502, fixTheBugToolTurn)
		reused, err := ResolveAutoModel(c, candidates)
		require.NoError(t, err)
		RecordAutoRouteAttemptOutcome(c, upstreamFailure)
		ExcludeAutoModel(c, reused.ResolvedModel)
		next, found := ResolveAutoRetryModel(c, candidates)
		require.True(t, found)
		assert.Equal(t, "backup", next.Model)
		assert.EqualValues(t, 2, primary.calls.Load())
		RecordAutoRouteAttemptOutcome(c, nil)
		FinishAutoRouteRelay(c, nil)

		logs := collect()
		require.Len(t, logs, 2)
		assert.Equal(t, autorouter.JudgmentCache, logs[1].Judgment)
		assert.Equal(t, "backup", logs[1].Model)
		var detail struct {
			Attempts []AutoRouteAttempt `json:"attempts"`
		}
		require.NoError(t, common.UnmarshalJsonStr(logs[1].Detail, &detail))
		require.Len(t, detail.Attempts, 2)
		assert.Equal(t, "coder", detail.Attempts[0].Route.Model)
		assert.Equal(t, AutoRouteAttemptFailed, detail.Attempts[0].Status)
		assert.Equal(t, "backup", detail.Attempts[1].Route.Model)
		assert.Equal(t, AutoRouteAttemptSucceeded, detail.Attempts[1].Status)
	})
}
