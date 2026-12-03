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
