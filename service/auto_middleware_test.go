package service

import (
	"encoding/json"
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
	"github.com/QuantumNous/new-api/pkg/attemptlog"
	"github.com/QuantumNous/new-api/pkg/autorouter"
	"github.com/QuantumNous/new-api/setting/autorouter_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

func TestPluggableRemoteStrategySessionKVCacheLedgerAndTopKRetry(t *testing.T) {
	setting := snapshotAndRestoreAutoSetting(t)
	common.QuotaPerUnit = 500000

	var mu sync.Mutex
	var capturedRequests []autorouter.RouteRequest

	algoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer secret-algo-token", r.Header.Get("Authorization"))
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		var req autorouter.RouteRequest
		require.NoError(t, common.Unmarshal(body, &req))
		mu.Lock()
		capturedRequests = append(capturedRequests, req)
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
		ID:           "team_b",
		Type:         autorouter_setting.StrategyTypeRemoteHTTP,
		Endpoint:     algoSrv.URL,
		TimeoutMs:    2000,
		MessagesMode: autorouter.MessagesModeWindow,
		HeadMessages: 1,
		TailMessages: 1,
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

	// 第 1 轮对话：选中 model-alpha-high，模拟结算写入 42000 cached_tokens 与渠道 11（system 超 256B 以覆盖首块前缀链匹配）
	longSystem := "You are an expert Go systems engineer. " + strings.Repeat("Follow strict clean architecture invariants. ", 8)
	turn1Body := `{"model":"auto","system":"` + longSystem + `","tools":[{"name":"bash"}],"metadata":{"user_id":{"session_id":"sess-kv-42"}},"messages":[{"role":"user","content":"重构 distributor.go"}]}`
	c1 := newAutoTestGinContext(t, "/v1/messages", turn1Body, 88, 701, "default")
	res1, err := ResolveAutoModel(c1, candidates)
	require.NoError(t, err)
	assert.Equal(t, "model-alpha", res1.Model)
	assert.Equal(t, "model-alpha-high", res1.ResolvedModel)
	assert.Equal(t, "team_b", res1.StrategyID)

	common.SetContextKey(c1, constant.ContextKeyFinishReason, "tool_calls")
	RecordAutoSessionSuccess(c1, attemptlog.AttemptSummary{
		ChannelID:           11,
		TtftMs:              820,
		TotalLatencyMs:      3100,
		Tps:                 64.5,
		UsageKnown:          true,
		InputTokens:         50000,
		CachedTokens:        42000,
		CacheCreationTokens: 8000,
		OutputTokens:        1200,
		ReasoningTokens:     700,
		CostActualQuota:     25000, // $0.05
	}, 0)

	// 第 2 轮工具回传续跑：前缀重合、system/tools 未变、model-alpha 单渠道 11 -> hot_cache_reachable 必须为 true，
	// 且上游首次失败时 0ms 从内存队列顺延到第 2 名 model-beta-medium（无需二次 HTTP 请求！）
	turn2Body := `{"model":"auto","system":"` + longSystem + `","tools":[{"name":"bash"}],"metadata":{"user_id":{"session_id":"sess-kv-42"}},"messages":[{"role":"user","content":"重构 distributor.go"},{"role":"assistant","content":[{"type":"thinking","thinking":"plan","signature":"sig1"},{"type":"tool_use","name":"bash","input":{}}]},{"role":"user","content":[{"type":"tool_result","content":"ok"}]}]}`
	c2 := newAutoTestGinContext(t, "/v1/messages", turn2Body, 88, 701, "default")
	res2, err := ResolveAutoModel(c2, candidates)
	require.NoError(t, err)
	assert.Equal(t, "model-alpha-high", res2.ResolvedModel)

	mu.Lock()
	require.Len(t, capturedRequests, 2)
	secondReq := capturedRequests[1]
	mu.Unlock()

	assert.True(t, secondReq.TurnSignals.IsToolResultTurn)
	assert.True(t, secondReq.TurnSignals.HasSignedThinkingBlocks)
	require.NotNil(t, secondReq.TurnSignals.SystemUnchanged)
	assert.True(t, *secondReq.TurnSignals.SystemUnchanged)
	require.NotNil(t, secondReq.TurnSignals.ToolsUnchanged)
	assert.True(t, *secondReq.TurnSignals.ToolsUnchanged)
	assert.Greater(t, secondReq.TurnSignals.MatchedPrefixBytes, 0)

	require.NotNil(t, secondReq.SessionContext)
	require.NotNil(t, secondReq.SessionContext.LastTurn)
	assert.Equal(t, 42000, secondReq.SessionContext.LastTurn.CachedTokens)
	assert.Equal(t, 8000, secondReq.SessionContext.LastTurn.CacheCreationTokens)
	assert.Equal(t, 700, secondReq.SessionContext.LastTurn.ReasoningTokens)
	assert.Equal(t, 11, secondReq.SessionContext.LastTurn.ChannelID)
	assert.InDelta(t, 0.05, secondReq.SessionContext.LastTurn.ActualCostUSD, 1e-6)
	assert.JSONEq(t, `{"turn":1}`, string(secondReq.SessionContext.StrategyMemo))

	alphaFound := false
	for _, cand := range secondReq.Candidates {
		if cand.Model == "model-alpha" {
			alphaFound = true
			assert.True(t, cand.HotCacheReachable, "same model + same channel 11 + unchanged system/tools must mark hot cache reachable")
		}
		if cand.Model == "model-beta" {
			assert.False(t, cand.HotCacheReachable)
		}
	}
	assert.True(t, alphaFound)

	// 验证网关不把 hot_cache_reachable 与固定时间阈值绑死：哪怕间隔 30 分钟，只要拓扑与前缀未变仍为 true；渠道或 system 变了则为 false
	trueVal, falseVal := true, false
	longGapCtx := &autorouter.SessionContext{
		LastTurn: &autorouter.LastTurnLedger{Model: "model-alpha", ChannelID: 11, ElapsedMs: 30 * 60 * 1000},
	}
	assert.True(t, isHotCacheReachable("model-alpha", 11, 0, longGapCtx, &trueVal, &trueVal))
	assert.False(t, isHotCacheReachable("model-alpha", 12, 0, longGapCtx, &trueVal, &trueVal))
	assert.False(t, isHotCacheReachable("model-alpha", 11, 0, longGapCtx, &falseVal, &trueVal))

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
	setting.RouteLogMode = autorouter_setting.RouteLogAll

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

func TestRouteBuiltinStrategyKeepsTheLastTurnAndOrdersTheRestByPrice(t *testing.T) {
	candidates := []autorouter.CandidateRouteInfo{
		{Model: "per-call", AllowsClientReasoning: true},
		{Model: "pricey", AllowedEfforts: []string{"low", "high", "max"}, AllowsClientReasoning: true},
		{Model: "cheap-b", AllowedEfforts: []string{"none", "medium"}},
		{Model: "cheap-a", AllowsClientReasoning: true},
		{Model: "no-think"},
	}
	prices := map[string]float64{"pricey": 9, "cheap-a": 1, "cheap-b": 1, "no-think": 3}
	price := func(name string) (float64, bool) {
		p, ok := prices[name]
		return p, ok
	}
	cheapA := autorouter.DecisionItem{Model: "cheap-a", EffortMode: autorouter.EffortModeKeepClient, Reason: builtinReasonPriceOrder}
	cheapB := autorouter.DecisionItem{Model: "cheap-b", EffortMode: autorouter.EffortModeSet, Effort: "medium", Reason: builtinReasonPriceOrder}
	noThink := autorouter.DecisionItem{Model: "no-think", EffortMode: autorouter.EffortModeStrip, Reason: builtinReasonPriceOrder}
	pricey := autorouter.DecisionItem{Model: "pricey", EffortMode: autorouter.EffortModeSet, Effort: "max", Reason: builtinReasonPriceOrder}
	perCall := autorouter.DecisionItem{Model: "per-call", EffortMode: autorouter.EffortModeKeepClient, Reason: builtinReasonPriceOrder}

	tests := []struct {
		name       string
		preference string
		lastTurn   *autorouter.LastTurnLedger
		limit      int
		want       []autorouter.DecisionItem
	}{
		{"cheapest first at the highest effort, per-call priced last", autorouter.PreferenceBalanced, nil, 10,
			[]autorouter.DecisionItem{cheapA, cheapB, noThink, pricey, perCall}},
		{"capability reverses the price order", autorouter.PreferenceCapability, nil, 10,
			[]autorouter.DecisionItem{pricey, noThink, cheapA, cheapB, perCall}},
		{"the last turn's model and effort come first", autorouter.PreferenceBalanced,
			&autorouter.LastTurnLedger{Model: "pricey", EffortMode: autorouter.EffortModeSet, Effort: "low"}, 10,
			[]autorouter.DecisionItem{{Model: "pricey", EffortMode: autorouter.EffortModeSet, Effort: "low", Reason: builtinReasonPreviousTurn}, cheapA, cheapB, noThink, perCall}},
		{"an effort no longer allowed falls back to the highest", autorouter.PreferenceBalanced,
			&autorouter.LastTurnLedger{Model: "pricey", EffortMode: autorouter.EffortModeSet, Effort: "xhigh"}, 10,
			[]autorouter.DecisionItem{{Model: "pricey", EffortMode: autorouter.EffortModeSet, Effort: "max", Reason: builtinReasonPreviousTurn}, cheapA, cheapB, noThink, perCall}},
		{"a last turn model that left the pool is ignored", autorouter.PreferenceBalanced,
			&autorouter.LastTurnLedger{Model: "retired", EffortMode: autorouter.EffortModeKeepClient}, 10,
			[]autorouter.DecisionItem{cheapA, cheapB, noThink, pricey, perCall}},
		{"decisions stop at the retry budget", autorouter.PreferenceCost, nil, 2,
			[]autorouter.DecisionItem{cheapA, cheapB}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &autorouter.RouteRequest{
				Caller:     autorouter.CallerContext{AutoPreference: tt.preference},
				Candidates: candidates,
			}
			if tt.lastTurn != nil {
				req.SessionContext = &autorouter.SessionContext{LastTurn: tt.lastTurn}
			}
			assert.Equal(t, tt.want, routeBuiltinStrategy(req, price, tt.limit).Decisions)
		})
	}
}

// 没注册策略时由内置策略选路；外部策略挂掉时内置策略读写它名下的会话账本，沿用真实的上一轮，
// 外部策略恢复后看到的上一轮也是内置策略那一轮。
func TestBuiltinStrategyRoutesWithoutStrategiesAndKeepsTheSessionWhenTheRemoteFails(t *testing.T) {
	setting := snapshotAndRestoreAutoSetting(t)
	setting.Enabled = true
	setting.MaxRetries = 3
	setting.Strategies = nil
	setting.TrafficPolicy = autorouter_setting.TrafficPolicy{}

	candidates := testAutoCandidates(
		map[string][]int{"cheap": {1}, "cheap-high": {1}, "mid": {2}, "pricey": {3}, "pricey-xhigh": {3}},
		map[string]float64{"cheap": 1, "cheap-high": 1, "mid": 2, "pricey": 9, "pricey-xhigh": 9},
	)
	chatBody := `{"model":"auto","messages":[{"role":"user","content":"hello"}]}`

	res, err := ResolveAutoModel(newAutoTestGinContext(t, "/v1/chat/completions", chatBody, 1, 301, "default"), candidates)
	require.NoError(t, err)
	assert.Equal(t, autorouter_setting.BuiltinStrategyID, res.StrategyID)
	assert.Equal(t, "cheap", res.Model)
	assert.Equal(t, "cheap-high", res.ResolvedModel, "the cheapest model at its highest effort variant")
	assert.Empty(t, res.FallbackFrom)

	capabilityCtx := newAutoTestGinContext(t, "/v1/chat/completions", chatBody, 1, 302, "default")
	common.SetContextKey(capabilityCtx, constant.ContextKeyTokenAutoPreference, autorouter.PreferenceCapability)
	res, err = ResolveAutoModel(capabilityCtx, candidates)
	require.NoError(t, err)
	assert.Equal(t, "pricey-xhigh", res.ResolvedModel)

	var down atomic.Bool
	var lastSeen atomic.Pointer[autorouter.RouteRequest]
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req autorouter.RouteRequest
		require.NoError(t, common.DecodeJson(r.Body, &req))
		lastSeen.Store(&req)
		if down.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte(`{"decisions":[{"model":"mid","effort_mode":"keep_client"}]}`))
	}))
	defer remote.Close()
	setting.Strategies = []autorouter_setting.StrategyConfig{{ID: "team_b", Type: autorouter_setting.StrategyTypeRemoteHTTP, Endpoint: remote.URL, TimeoutMs: 1000}}
	setting.TrafficPolicy = autorouter_setting.TrafficPolicy{ActiveStrategy: "team_b", FallbackStrategy: autorouter_setting.FallbackDisabled}
	sessionBody := `{"model":"auto","metadata":{"user_id":{"session_id":"sess-builtin-1"}},"messages":[{"role":"user","content":"fix the flaky test"}]}`

	turn1 := newAutoTestGinContext(t, "/v1/messages", sessionBody, 2, 303, "default")
	res, err = ResolveAutoModel(turn1, candidates)
	require.NoError(t, err)
	assert.Equal(t, "team_b", res.StrategyID)
	assert.Equal(t, "mid", res.Model)
	RecordAutoSessionSuccess(turn1, attemptlog.AttemptSummary{ChannelID: 2, UsageKnown: true}, 0)

	down.Store(true)
	turn2 := newAutoTestGinContext(t, "/v1/messages", sessionBody, 2, 303, "default")
	res, err = ResolveAutoModel(turn2, candidates)
	require.NoError(t, err)
	assert.Equal(t, autorouter_setting.BuiltinStrategyID, res.StrategyID)
	assert.Equal(t, "team_b", res.FallbackFrom)
	assert.Equal(t, "strategy_error", res.FallbackReason)
	assert.Equal(t, "mid", res.Model, "the built-in strategy keeps the model the session used last turn instead of the cheapest")
	assert.Equal(t, autorouter.SourceInherit, res.Source)
	assert.False(t, res.EffortOverride, "and keeps the client's reasoning as the last turn did")
	RecordAutoSessionSuccess(turn2, attemptlog.AttemptSummary{ChannelID: 2, UsageKnown: true}, 0)

	down.Store(false)
	turn3 := newAutoTestGinContext(t, "/v1/messages", sessionBody, 2, 303, "default")
	_, err = ResolveAutoModel(turn3, candidates)
	require.NoError(t, err)
	seen := lastSeen.Load()
	require.NotNil(t, seen)
	require.NotNil(t, seen.SessionContext)
	require.NotNil(t, seen.SessionContext.LastTurn)
	assert.Equal(t, 3, seen.SessionContext.TurnCount, "the recovered strategy sees the turn the built-in strategy served")
	assert.Equal(t, "mid", seen.SessionContext.LastTurn.Model)
}

// 会话失败名单：请求在某个模型上失败后，同一会话后续请求的所有策略都不把它当候选。
func TestConversationFailedModelsLeaveEveryStrategysCandidates(t *testing.T) {
	setting := snapshotAndRestoreAutoSetting(t)
	setting.Enabled = true
	setting.MaxRetries = 3
	setting.Strategies = nil
	setting.TrafficPolicy = autorouter_setting.TrafficPolicy{}

	prices := map[string]float64{"cheap": 1, "mid": 2, "pricey": 9}
	all := testAutoCandidates(map[string][]int{"cheap": {1}, "mid": {2}, "pricey": {3}}, prices)
	// 指令文字随会话变化：会话账本也按指令文字串联，同样的文字会让各个场景读到彼此的上一轮。
	route := func(session string, candidates AutoCandidates) (*gin.Context, *autorouter.Result) {
		body := `{"model":"auto","metadata":{"user_id":{"session_id":"` + session + `"}},"messages":[{"role":"user","content":"fix the flaky test in ` + session + `"}]}`
		c := newAutoTestGinContext(t, "/v1/messages", body, 4, 321, "default")
		res, err := ResolveAutoModel(c, candidates)
		require.NoError(t, err)
		return c, res
	}

	failing, first := route("sess-failed", all)
	require.Equal(t, "cheap", first.Model)
	// 这次请求最后在 cheap 上失败。
	ExcludeAutoModel(failing, first.ResolvedModel)

	_, again := route("sess-failed", all)
	assert.Equal(t, "mid", again.Model, "the built-in strategy does not keep a last turn that just failed")
	assert.Equal(t, []string{"cheap"}, again.Trace.FailedModels)

	_, other := route("sess-other", all)
	assert.Equal(t, "cheap", other.Model, "another conversation keeps the model")
	assert.Empty(t, other.Trace.FailedModels)

	var seen atomic.Pointer[autorouter.RouteRequest]
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req autorouter.RouteRequest
		require.NoError(t, common.DecodeJson(r.Body, &req))
		seen.Store(&req)
		_, _ = w.Write([]byte(`{"decisions":[{"model":"cheap","effort_mode":"keep_client"},{"model":"pricey","effort_mode":"keep_client"}]}`))
	}))
	defer remote.Close()
	setting.Strategies = []autorouter_setting.StrategyConfig{{ID: "team_c", Type: autorouter_setting.StrategyTypeRemoteHTTP, Endpoint: remote.URL, TimeoutMs: 1000}}
	setting.TrafficPolicy = autorouter_setting.TrafficPolicy{ActiveStrategy: "team_c", FallbackStrategy: autorouter_setting.FallbackDisabled}
	_, viaRemote := route("sess-failed", all)
	require.NotNil(t, seen.Load())
	var offered []string
	for _, cand := range seen.Load().Candidates {
		offered = append(offered, cand.Model)
	}
	assert.ElementsMatch(t, []string{"mid", "pricey"}, offered, "an external strategy is not offered the failed model")
	assert.Equal(t, "pricey", viaRemote.Model, "and its decision for the failed model is dropped")
	assert.Equal(t, []string{"cheap"}, viaRemote.Trace.FailedModels)
	setting.Strategies, setting.TrafficPolicy = nil, autorouter_setting.TrafficPolicy{}

	t.Run("concurrent requests of a conversation keep each other's failures", func(t *testing.T) {
		onCheap, cheap := route("sess-concurrent", all)
		require.Equal(t, "cheap", cheap.Model)
		// 第二个请求的内容 cheap 服务不了，选路时 cheap 不在它的候选里。
		onMid, mid := route("sess-concurrent", testAutoCandidates(map[string][]int{"mid": {2}, "pricey": {3}}, prices))
		require.Equal(t, "mid", mid.Model)
		// 两个请求都已在途，之后各自失败。
		ExcludeAutoModel(onCheap, cheap.ResolvedModel)
		ExcludeAutoModel(onMid, mid.ResolvedModel)

		_, next := route("sess-concurrent", all)
		assert.ElementsMatch(t, []string{"cheap", "mid"}, next.Trace.FailedModels)
		assert.Equal(t, "pricey", next.Model)
	})

	t.Run("failures that leave no model are ignored", func(t *testing.T) {
		pair := testAutoCandidates(map[string][]int{"cheap": {1}, "mid": {2}}, prices)
		c, res := route("sess-all-failed", pair)
		ExcludeAutoModel(c, res.ResolvedModel)
		retry, ok := ResolveAutoRetryModel(c, pair)
		require.True(t, ok)
		ExcludeAutoModel(c, retry.ResolvedModel)

		_, next := route("sess-all-failed", pair)
		assert.Empty(t, next.Trace.FailedModels)
		assert.Equal(t, "cheap", next.Model, "with nothing left the list is ignored and the last turn is kept")
	})
}
