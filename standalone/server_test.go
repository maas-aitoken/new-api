package standalone

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"autorouterd/autorouter"
	"autorouterd/internal/jsonx"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newCatalogAndJev 提供网关 Catalog 与 JEV 分类器两个桩端点：
// 目录里 coder-pro 混合价 5 美元，coder-lite 1.25 美元，渠道 10 的倍率分别为 1.0 / 0.8。
func newCatalogAndJev(t *testing.T) (catalogURL, jevURL string) {
	t.Helper()
	snapshot := autorouter.CatalogSnapshot{
		Version:     "catalog-test-v1",
		GeneratedAt: time.Now().Unix(),
		GroupRatios: map[string]float64{"default": 1},
		Models: map[string]autorouter.CatalogModel{
			"coder-pro": {
				Pricing:  autorouter.CatalogModelPricing{Kind: autorouter.CatalogPricePerToken, InputPricePerM: 4, OutputPricePerM: 8},
				Channels: []autorouter.CatalogChannel{{ChannelID: 10, Priority: 0, Weight: 100, CostMultiplier: 1.0, CapacityScore: 1}},
			},
			"coder-lite": {
				Pricing:  autorouter.CatalogModelPricing{Kind: autorouter.CatalogPricePerToken, InputPricePerM: 1, OutputPricePerM: 2},
				Channels: []autorouter.CatalogChannel{{ChannelID: 10, Priority: 0, Weight: 100, CostMultiplier: 0.8, CapacityScore: 1}},
			},
		},
	}
	catalogSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer cat-tok-xyz" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		raw, err := jsonx.Marshal(snapshot)
		require.NoError(t, err)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(raw)
	}))
	t.Cleanup(catalogSrv.Close)

	jevSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{
			"model":"jev-mock",
			"answers":{
				"task_type":{"type":"choice","choice":"code.build","probabilities":{"code.build":0.95}},
				"difficulty":{"type":"choice","score":3.0,"probabilities":{"0":0.0,"1":0.0,"2":0.0,"3":1.0}},
				"larger_model_benefit":{"type":"noul","noul":0.2}
			}
		}`))
	}))
	t.Cleanup(jevSrv.Close)
	return catalogSrv.URL, jevSrv.URL
}

func newTestRequest() *autorouter.RouteRequest {
	return &autorouter.RouteRequest{
		Version:    autorouter.RouteProtocolVersion,
		Experiment: autorouter.ExperimentContext{TimeoutBudgetMs: 3000},
		Caller: autorouter.CallerContext{
			TokenID: 301, EffectiveGroupRatio: 1, AutoPreference: autorouter.PreferenceBalanced,
		},
		Instruction: autorouter.InstructionPayload{Text: "定位分布式死锁并给出架构修复方案"},
		Candidates: []autorouter.CandidateRouteInfo{
			{Model: "coder-pro", AllowsClientReasoning: true, AllowedChannelIDs: []int{10}},
			{Model: "coder-lite", AllowsClientReasoning: true, AllowedChannelIDs: []int{10}},
		},
	}
}

func TestRoutePicksTheHighestQualityRankedModelAndKeepsTopKFallbacks(t *testing.T) {
	catalogURL, jevURL := newCatalogAndJev(t)
	svc := NewService(Config{
		GatewayBaseURL: catalogURL,
		CatalogToken:   "cat-tok-xyz",
		JevEndpoint:    jevURL,
		JevModel:       "jev-mock",
		Ranking: &Ranking{
			DefaultModels: []string{"coder-pro", "coder-lite"},
			TaskModels: map[string][]string{
				"code.build": {"coder-pro", "coder-lite"},
				"code":       {"coder-pro", "coder-lite"},
			},
			TaskScores: map[string]map[string]float64{
				"code.build": {"coder-pro": 0.92, "coder-lite": 0.80},
				"code":       {"coder-pro": 0.92, "coder-lite": 0.80},
				"general":    {"coder-pro": 0.92, "coder-lite": 0.80},
			},
		},
	})
	require.NoError(t, svc.SyncCatalogOnce(context.Background()))

	resp := svc.Route(context.Background(), newTestRequest())
	require.NotEmpty(t, resp.Decisions)
	assert.Equal(t, "code.build", resp.TaskType)
	assert.Equal(t, "coder-pro", resp.Decisions[0].Model)
	assert.Equal(t, autorouter.EffortModeSet, resp.Decisions[0].EffortMode)
	assert.Equal(t, "xhigh", resp.Decisions[0].Effort)
	require.GreaterOrEqual(t, len(resp.Decisions), 2)
	assert.Equal(t, "coder-lite", resp.Decisions[1].Model, "Top-K 里要带上效用 runner-up 供网关 0ms 重试")
	assert.Equal(t, autorouter.EffortModeSet, resp.Decisions[1].EffortMode)
}

func TestHandlerServesHealthAuthAndRouteProtocol(t *testing.T) {
	catalogURL, jevURL := newCatalogAndJev(t)
	svc := NewService(Config{
		GatewayBaseURL: catalogURL,
		CatalogToken:   "cat-tok-xyz",
		ServerAPIKey:   "route-rpc-secret",
		JevEndpoint:    jevURL,
		JevModel:       "jev-mock",
	})
	require.NoError(t, svc.SyncCatalogOnce(context.Background()))
	srv := httptest.NewServer(svc.Handler())
	t.Cleanup(srv.Close)

	health, err := http.Get(srv.URL + "/healthz")
	require.NoError(t, err)
	defer health.Body.Close()
	assert.Equal(t, http.StatusOK, health.StatusCode)
	var healthBody HealthStatus
	require.NoError(t, jsonx.Unmarshal(readAll(t, health.Body), &healthBody))
	assert.True(t, healthBody.OK)
	assert.True(t, healthBody.CatalogSynced)
	assert.Equal(t, "catalog-test-v1", healthBody.CatalogVersion)
	assert.Equal(t, 2, healthBody.ModelsCount)
	assert.Empty(t, healthBody.LastSyncError)

	ready, err := http.Get(srv.URL + "/readyz")
	require.NoError(t, err)
	defer ready.Body.Close()
	assert.Equal(t, http.StatusOK, ready.StatusCode)

	raw, err := jsonx.Marshal(newTestRequest())
	require.NoError(t, err)

	unauthorized, err := http.Post(srv.URL+"/v1/route", "application/json", strings.NewReader(string(raw)))
	require.NoError(t, err)
	defer unauthorized.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, unauthorized.StatusCode)

	request, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/route", strings.NewReader(string(raw)))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer route-rpc-secret")
	routed, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	defer routed.Body.Close()
	assert.Equal(t, http.StatusOK, routed.StatusCode)
	var resp autorouter.RouteResponse
	require.NoError(t, jsonx.Unmarshal(readAll(t, routed.Body), &resp))
	require.NotEmpty(t, resp.Decisions)
	assert.Equal(t, "coder-pro", resp.Decisions[0].Model)
}

// auto 下推理强度都由策略给出：没有任务判断、jev 判成 unknown、沿用上一轮时也写档位，
// 候选模型也不因为接不住客户端自己的推理字段而被排除。
func TestRouteAlwaysSetsTheEffort(t *testing.T) {
	catalogURL, _ := newCatalogAndJev(t)
	unknownJev := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"model":"jev-mock","answers":{
			"task_type":{"type":"choice","choice":"unknown","probabilities":{"unknown":0.9}},
			"difficulty":{"type":"choice","score":0.6,"probabilities":{"0":0.4,"1":0.6}},
			"larger_model_benefit":{"type":"noul","noul":0.02}}}`))
	}))
	t.Cleanup(unknownJev.Close)
	newService := func(jev string) *Service {
		svc := NewService(Config{GatewayBaseURL: catalogURL, CatalogToken: "cat-tok-xyz", JevEndpoint: jev, Ranking: &Ranking{
			DefaultModels: []string{"coder-lite"},
			TaskModels:    map[string][]string{"code.build": {"coder-lite"}},
			TaskScores:    map[string]map[string]float64{"code.build": {"coder-lite": 0.8}, "general": {"coder-lite": 0.8}},
		}})
		require.NoError(t, svc.SyncCatalogOnce(context.Background()))
		return svc
	}
	request := func() *autorouter.RouteRequest {
		req := newTestRequest()
		for i := range req.Candidates {
			req.Candidates[i].AllowsClientReasoning = false
		}
		return req
	}
	assertSetsDefault := func(t *testing.T, resp autorouter.RouteResponse) {
		t.Helper()
		require.NotEmpty(t, resp.Decisions)
		assert.Equal(t, "coder-lite", resp.Decisions[0].Model)
		for _, decision := range resp.Decisions {
			assert.Equal(t, autorouter.EffortModeSet, decision.EffortMode, decision.Model)
			assert.Equal(t, "medium", decision.Effort, decision.Model)
		}
	}

	t.Run("classifier unavailable", func(t *testing.T) {
		assertSetsDefault(t, newService("").Route(context.Background(), request()))
	})
	t.Run("unknown is reported and gets the default effort", func(t *testing.T) {
		resp := newService(unknownJev.URL).Route(context.Background(), request())
		assertSetsDefault(t, resp)
		assert.Equal(t, autorouter.TaskTypeUnknown, resp.TaskType)
	})
	t.Run("a sub-agent inherits a turn that wrote no effort", func(t *testing.T) {
		req := request()
		req.Instruction.Text = ""
		req.Instruction.SessionID = "sess-1"
		req.SessionContext = &autorouter.SessionContext{LastTurn: &autorouter.LastTurnLedger{Model: "coder-lite"}}
		assertSetsDefault(t, newService("").Route(context.Background(), req))
	})
}

// 网关把响应里的 task_type 记进会话账本，非空就当作已分类。上报 unknown 之后，下一轮的画像和
// 是否分类要以本服务自己的 memo 为准，否则沿用的画像丢了，兜底路由也会被当成分类结果延续下去。
func TestRouteFollowsTheMemoWhenTheLedgerSaysUnknown(t *testing.T) {
	catalogURL, _ := newCatalogAndJev(t)
	jevAnswering := func(taskType string, taskChange float64) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprintf(w, `{"model":"jev-mock","answers":{
				"task_type":{"type":"choice","choice":%q,"probabilities":{%q:0.9}},
				"difficulty":{"type":"choice","score":1.0,"probabilities":{"1":1.0}},
				"task_change":{"type":"noul","noul":%v},
				"larger_model_benefit":{"type":"noul","noul":0.02}}}`, taskType, taskType, taskChange)
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	newService := func(jev string) *Service {
		svc := NewService(Config{GatewayBaseURL: catalogURL, CatalogToken: "cat-tok-xyz", JevEndpoint: jev, Ranking: &Ranking{
			DefaultModels: []string{"coder-lite"},
			TaskModels:    map[string][]string{"code.build": {"coder-pro", "coder-lite"}},
			TaskScores: map[string]map[string]float64{
				"code.build": {"coder-pro": 0.95, "coder-lite": 0.5},
				"general":    {"coder-lite": 0.8},
			},
		}})
		require.NoError(t, svc.SyncCatalogOnce(context.Background()))
		return svc
	}
	// ledger 按网关的写法记下这一轮：task_type 取响应里的值，非空即已分类。
	ledger := func(resp autorouter.RouteResponse) *autorouter.SessionContext {
		return &autorouter.SessionContext{
			LastTurn:     &autorouter.LastTurnLedger{Model: resp.Decisions[0].Model, TaskType: resp.TaskType, Classified: resp.TaskType != ""},
			StrategyMemo: resp.SessionMemo,
		}
	}
	unknown := newService(jevAnswering(autorouter.TaskTypeUnknown, 0.1))

	t.Run("an inherited profile survives an unknown turn", func(t *testing.T) {
		turn := newTestRequest()
		turn.Instruction.Previous = "实现一个 LRU 缓存"
		turn.SessionContext = &autorouter.SessionContext{LastTurn: &autorouter.LastTurnLedger{Model: "coder-pro", TaskType: "code.build", Classified: true}}
		inherited := unknown.Route(context.Background(), turn)
		require.Equal(t, "coder-pro", inherited.Decisions[0].Model)
		assert.Equal(t, autorouter.TaskTypeUnknown, inherited.TaskType)

		subAgent := newTestRequest()
		subAgent.Instruction.Text = ""
		subAgent.Instruction.SessionID = "sess-1"
		subAgent.SessionContext = ledger(inherited)
		assert.Equal(t, "code.build", unknown.Route(context.Background(), subAgent).TaskType)
	})

	t.Run("a fallback route is not continued as a classification", func(t *testing.T) {
		fallback := unknown.Route(context.Background(), newTestRequest())
		require.Equal(t, "coder-lite", fallback.Decisions[0].Model)

		next := newTestRequest()
		next.Instruction.Previous = newTestRequest().Instruction.Text
		next.SessionContext = ledger(fallback)
		resp := newService(jevAnswering("code.build", 0.1)).Route(context.Background(), next)
		trace := decodeTrace(t, resp)
		require.NotNil(t, trace.Input.Previous)
		assert.True(t, trace.Input.Previous.Ignored, "a classified turn picks from its ranking instead of continuing the fallback")
		assert.Equal(t, autorouter.SourceJev, trace.Source)
	})
}

func TestReadinessReportsCatalogSyncFailuresHonestly(t *testing.T) {
	catalogURL, _ := newCatalogAndJev(t)
	badSvc := NewService(Config{
		GatewayBaseURL: catalogURL,
		CatalogToken:   "wrong-token",
	})
	err := badSvc.SyncCatalogOnce(context.Background())
	require.Error(t, err)

	srv := httptest.NewServer(badSvc.Handler())
	t.Cleanup(srv.Close)

	readyResp, err := http.Get(srv.URL + "/readyz")
	require.NoError(t, err)
	defer readyResp.Body.Close()
	assert.Equal(t, http.StatusServiceUnavailable, readyResp.StatusCode)
	var status HealthStatus
	require.NoError(t, jsonx.Unmarshal(readAll(t, readyResp.Body), &status))
	assert.False(t, status.OK)
	assert.False(t, status.CatalogSynced)
	assert.Empty(t, status.CatalogVersion, "同步失败时绝不能伪造 bootstrap 版本号")
	assert.Contains(t, status.LastSyncError, "HTTP 401")
}

func TestRouteCompactionFollowsSessionWithoutCallingJev(t *testing.T) {
	catalogURL, _ := newCatalogAndJev(t)
	jevCalls := 0
	jevSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		jevCalls++
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(jevSrv.Close)

	svc := NewService(Config{
		GatewayBaseURL: catalogURL,
		CatalogToken:   "cat-tok-xyz",
		JevEndpoint:    jevSrv.URL,
	})
	require.NoError(t, svc.SyncCatalogOnce(context.Background()))

	req := newTestRequest()
	req.Instruction.IsCompaction = true
	req.SessionContext = &autorouter.SessionContext{
		LastTurn: &autorouter.LastTurnLedger{
			Model:      "coder-lite",
			TaskType:   "code.build",
			Effort:     "high",
			Classified: true,
		},
	}

	resp := svc.Route(context.Background(), req)
	require.NotEmpty(t, resp.Decisions)
	assert.Equal(t, 0, jevCalls, "上下文压缩请求不应重新调用 JEV 分类器")
	assert.Equal(t, "coder-lite", resp.Decisions[0].Model)
	assert.Equal(t, autorouter.SourceInherit, resp.Decisions[0].Reason)

	trace := decodeTrace(t, resp)
	assert.Equal(t, autorouter.JudgmentCompaction, trace.Judgment)
	assert.Nil(t, trace.Jev, "没调 jev 就不记 jev")
	assert.Equal(t, []autorouter.LadderStep{{Profile: "code.build", Outcome: autorouter.OutcomeInherited, Model: "coder-lite"}}, trace.Trace.Ladder)
	require.NotNil(t, trace.Input.Previous)
	assert.Equal(t, "last_turn", trace.Input.Previous.From)
}

func TestRouteUsesCatalogMetrics10mTtftPenalty(t *testing.T) {
	_, jevURL := newCatalogAndJev(t)
	snapshot := autorouter.CatalogSnapshot{
		Version:     "catalog-ttft-v1",
		GeneratedAt: time.Now().Unix(),
		GroupRatios: map[string]float64{"default": 1},
		Models: map[string]autorouter.CatalogModel{
			"coder-pro": {
				Pricing:    autorouter.CatalogModelPricing{Kind: autorouter.CatalogPricePerToken, InputPricePerM: 2, OutputPricePerM: 2},
				Channels:   []autorouter.CatalogChannel{{ChannelID: 10, Priority: 0, Weight: 100, CostMultiplier: 1.0, CapacityScore: 1}},
				Metrics10m: &autorouter.CatalogModelMetrics{SuccessRate: 100, Samples: 10, AvgTtftMs: 12000, TtftSamples: 10},
				Metrics30m: &autorouter.CatalogModelMetrics{SuccessRate: 100, Samples: 30, AvgTtftMs: 300, TtftSamples: 30},
			},
			"coder-lite": {
				Pricing:    autorouter.CatalogModelPricing{Kind: autorouter.CatalogPricePerToken, InputPricePerM: 2, OutputPricePerM: 2},
				Channels:   []autorouter.CatalogChannel{{ChannelID: 10, Priority: 0, Weight: 100, CostMultiplier: 1.0, CapacityScore: 1}},
				Metrics10m: &autorouter.CatalogModelMetrics{SuccessRate: 100, Samples: 10, AvgTtftMs: 300, TtftSamples: 10},
				Metrics30m: &autorouter.CatalogModelMetrics{SuccessRate: 100, Samples: 30, AvgTtftMs: 12000, TtftSamples: 30},
			},
		},
	}
	catalogSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		raw, _ := jsonx.Marshal(snapshot)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(raw)
	}))
	t.Cleanup(catalogSrv.Close)

	svc := NewService(Config{
		GatewayBaseURL: catalogSrv.URL,
		JevEndpoint:    jevURL,
		Ranking: &Ranking{
			DefaultModels: []string{"coder-pro", "coder-lite"},
			TaskModels:    map[string][]string{"code.build": {"coder-pro", "coder-lite"}},
			TaskScores:    map[string]map[string]float64{"code.build": {"coder-pro": 0.92, "coder-lite": 0.89}},
		},
	})
	require.NoError(t, svc.SyncCatalogOnce(context.Background()))

	resp := svc.Route(context.Background(), newTestRequest())
	require.NotEmpty(t, resp.Decisions)
	assert.Equal(t, "coder-lite", resp.Decisions[0].Model, "显著更慢的 coder-pro 应因 TTFT 惩罚让位给 coder-lite")
}

func TestRouteIgnoresChannelCapacityScore(t *testing.T) {
	_, jevURL := newCatalogAndJev(t)
	snapshot := autorouter.CatalogSnapshot{
		Version:     "catalog-capacity-v1",
		GeneratedAt: time.Now().Unix(),
		GroupRatios: map[string]float64{"default": 1},
		Models: map[string]autorouter.CatalogModel{
			"coder-pro": {
				Pricing:  autorouter.CatalogModelPricing{Kind: autorouter.CatalogPricePerToken, InputPricePerM: 2, OutputPricePerM: 2},
				Channels: []autorouter.CatalogChannel{{ChannelID: 10, Priority: 0, Weight: 100, CostMultiplier: 1.0, CapacityScore: 0, CapacityKnown: true}},
			},
			"coder-lite": {
				Pricing:  autorouter.CatalogModelPricing{Kind: autorouter.CatalogPricePerToken, InputPricePerM: 2, OutputPricePerM: 2},
				Channels: []autorouter.CatalogChannel{{ChannelID: 10, Priority: 0, Weight: 100, CostMultiplier: 1.0, CapacityScore: 1, CapacityKnown: true}},
			},
		},
	}
	catalogSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		raw, _ := jsonx.Marshal(snapshot)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(raw)
	}))
	t.Cleanup(catalogSrv.Close)

	svc := NewService(Config{
		GatewayBaseURL: catalogSrv.URL,
		JevEndpoint:    jevURL,
		Ranking: &Ranking{
			DefaultModels: []string{"coder-pro", "coder-lite"},
			TaskModels:    map[string][]string{"code.build": {"coder-pro", "coder-lite"}},
			TaskScores:    map[string]map[string]float64{"code.build": {"coder-pro": 0.92, "coder-lite": 0.89}},
		},
	})
	require.NoError(t, svc.SyncCatalogOnce(context.Background()))

	resp := svc.Route(context.Background(), newTestRequest())
	require.NotEmpty(t, resp.Decisions)
	assert.Equal(t, "coder-pro", resp.Decisions[0].Model, "渠道容量分不参与选路，榜单分更高的 coder-pro 仍应胜出")
}

func readAll(t *testing.T, body io.Reader) []byte {
	t.Helper()
	raw, err := io.ReadAll(body)
	require.NoError(t, err)
	return raw
}

func TestRouteDeclaresOnlyClassifiedRoutesReusable(t *testing.T) {
	catalogURL, jevURL := newCatalogAndJev(t)
	failingJev := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(failingJev.Close)
	newService := func(jev string) *Service {
		svc := NewService(Config{GatewayBaseURL: catalogURL, CatalogToken: "cat-tok-xyz", JevEndpoint: jev, Ranking: &Ranking{
			DefaultModels: []string{"coder-pro", "coder-lite"},
			TaskModels:    map[string][]string{"code.build": {"coder-pro", "coder-lite"}},
			TaskScores:    map[string]map[string]float64{"code.build": {"coder-pro": 0.92, "coder-lite": 0.80}},
		}})
		require.NoError(t, svc.SyncCatalogOnce(context.Background()))
		return svc
	}

	classified := newTestRequest()
	classified.Instruction.Text = strings.Repeat("定位分布式死锁并给出修复方案，", 200)
	resp := newService(jevURL).Route(context.Background(), classified)
	assert.True(t, resp.Reusable, "a route chosen from a classification is reusable")
	assert.NotContains(t, string(resp.SessionMemo), "定位", "the memo carries no instruction text")
	assert.LessOrEqual(t, len(resp.SessionMemo), autorouter.MaxSessionMemoBytes)
	assert.NotEmpty(t, resp.SessionMemo, "a long instruction still leaves a memo")

	assert.False(t, newService(failingJev.URL).Route(context.Background(), newTestRequest()).Reusable,
		"a fallback route after a classifier failure is asked again on the next turn")

	subAgent := newTestRequest()
	subAgent.Instruction.Text = ""
	subAgent.Instruction.SessionID = "sess-1"
	subAgent.SessionContext = &autorouter.SessionContext{LastTurn: &autorouter.LastTurnLedger{Model: "coder-lite", TaskType: "code.build", Classified: true}}
	assert.False(t, newService(jevURL).Route(context.Background(), subAgent).Reusable)
}

// decodeTrace 解出响应里的选路留痕。
func decodeTrace(t *testing.T, resp autorouter.RouteResponse) routeTrace {
	t.Helper()
	var trace routeTrace
	require.NoError(t, jsonx.Unmarshal(resp.Trace, &trace))
	return trace
}

func newBufferLogger() (*slog.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	return slog.New(slog.NewJSONHandler(&buf, nil)), &buf
}

func TestRouteTraceRecordsTheWholeSelection(t *testing.T) {
	catalogURL, jevURL := newCatalogAndJev(t)
	logger, logs := newBufferLogger()
	svc := NewService(Config{
		GatewayBaseURL: catalogURL,
		CatalogToken:   "cat-tok-xyz",
		JevEndpoint:    jevURL,
		JevModel:       "jev-mock",
		Logger:         logger,
		Ranking: &Ranking{
			DefaultModels: []string{"coder-pro", "coder-lite"},
			TaskModels:    map[string][]string{"code.build": {"coder-max", "coder-pro", "coder-lite"}},
			TaskScores:    map[string]map[string]float64{"code.build": {"coder-max": 0.97, "coder-pro": 0.92, "coder-lite": 0.80}},
		},
	})
	require.NoError(t, svc.SyncCatalogOnce(context.Background()))
	req := newTestRequest()
	req.RequestID = "req-trace-1"
	req.SessionContext = &autorouter.SessionContext{LastTurn: &autorouter.LastTurnLedger{Model: "coder-lite", Effort: "low", TaskType: "code.build"}}

	resp := svc.Route(context.Background(), req)
	trace := decodeTrace(t, resp)
	build, config := svc.Version()
	assert.Equal(t, RouteTraceSchema, trace.Schema)
	assert.Equal(t, "req-trace-1", trace.RequestID)
	assert.NotEmpty(t, build)
	assert.Equal(t, build, trace.Build)
	assert.Len(t, config, 8)
	assert.Equal(t, config, trace.Config)
	assert.Equal(t, "catalog-test-v1", trace.CatalogVersion)
	assert.Equal(t, autorouter.JudgmentLive, trace.Judgment)
	assert.Equal(t, autorouter.JudgmentLive, trace.Trace.Judgment)
	assert.Equal(t, autorouter.SourceJev, trace.Source)
	require.NotNil(t, trace.Jev)
	assert.Equal(t, "jev-mock", trace.Jev.Model)
	assert.Empty(t, trace.Jev.Error)
	require.NotNil(t, trace.Decision)
	assert.Equal(t, "code.build", trace.Decision.TaskType)
	require.NotNil(t, trace.Trace.Validity)
	assert.Equal(t, []string{"code.build", "code"}, trace.Trace.Validity.Profiles)
	require.Len(t, trace.Trace.Ladder, 1)
	step := trace.Trace.Ladder[0]
	assert.Equal(t, autorouter.OutcomeCompared, step.Outcome)
	assert.Equal(t, "coder-pro", step.Model)
	assert.Equal(t, []autorouter.Skipped{{Model: "coder-max", Score: 0.97, Reason: autorouter.ReasonNotCandidate}}, step.Skipped,
		"榜单里不在网关候选中的模型要说明原因")
	require.NotNil(t, trace.Pick)
	assert.Equal(t, "coder-pro", trace.Pick.Chosen)
	assert.Equal(t, 2, trace.Pick.BandTotal)
	assert.Len(t, trace.Pick.Band, 2)
	assert.Equal(t, routeTraceOutcome{Profile: "code.build", Model: "coder-pro", Effort: "xhigh", EffortMode: autorouter.EffortModeSet}, trace.Route)
	assert.Equal(t, inputTrace{
		TokenID: 301, Preference: autorouter.PreferenceBalanced, GroupRatio: 1, Candidates: 2,
		Previous: &previousTrace{Route: autorouter.Route{Profile: "code.build", Model: "coder-lite", Effort: "low"}, From: "last_turn", Ignored: true},
	}, trace.Input, "上一轮没拿到判断、这一轮拿到了，要记下没沿用它")
	assert.Equal(t, len([]rune(req.Instruction.Text)), trace.Trace.Request.TextRunes)
	assert.NotContains(t, string(resp.Trace), req.Instruction.Text, "留痕不带指令原文")

	var line map[string]any
	require.NoError(t, jsonx.Unmarshal(logs.Bytes(), &line), "一个请求只写一行摘要")
	assert.Equal(t, "route", line["msg"])
	assert.Equal(t, "req-trace-1", line["request_id"])
	assert.Equal(t, "coder-pro", line["model"])
	assert.Equal(t, "code.build", line["task_type"])
}

func TestRouteTraceFitsTheGatewayLogWithManyCandidates(t *testing.T) {
	_, jevURL := newCatalogAndJev(t)
	const total = 120
	ranked := make([]string, 0, total)
	scores := make(map[string]float64, total)
	snap := autorouter.CatalogSnapshot{Version: "catalog-big-v1", Models: map[string]autorouter.CatalogModel{}}
	candidates := make([]autorouter.CandidateRouteInfo, 0, total)
	for i := range total {
		model := fmt.Sprintf("model-%03d", i)
		ranked = append(ranked, model)
		scores[model] = 0.95 - float64(i)*0.003
		snap.Models[model] = autorouter.CatalogModel{
			Pricing:    autorouter.CatalogModelPricing{Kind: autorouter.CatalogPricePerToken, InputPricePerM: 0.3 + float64(i%17)/3, OutputPricePerM: 1 + float64(i%11)},
			Channels:   []autorouter.CatalogChannel{{ChannelID: i + 1, Weight: 1, CostMultiplier: 0.1 + float64(i%7)/9, CapacityScore: 1}},
			Metrics10m: &autorouter.CatalogModelMetrics{SuccessRate: 100 - float64(i%3)*2.5, Samples: 30 + int64(i%13), AvgTtftMs: int64(900 + i*37), TtftSamples: 10},
		}
		candidates = append(candidates, autorouter.CandidateRouteInfo{Model: model, AllowsClientReasoning: true, AllowedChannelIDs: []int{i + 1}})
	}
	svc := NewService(Config{
		JevEndpoint: jevURL,
		TopK:        12,
		Logger:      slog.New(slog.DiscardHandler),
		Ranking: &Ranking{
			DefaultModels: ranked[:3],
			TaskModels:    map[string][]string{"code.build": ranked},
			TaskScores:    map[string]map[string]float64{"code.build": scores},
		},
	})
	svc.catalog.Store(&snap)
	req := newTestRequest()
	req.Candidates = candidates

	resp := svc.Route(context.Background(), req)
	trace := decodeTrace(t, resp)
	require.NotNil(t, trace.Pick)
	assert.Positive(t, trace.Pick.TtftReferenceMs, "TTFT 参与打分时每行字段最多，记录体积按这种情况测")
	assert.Equal(t, total, trace.Pick.BandTotal)
	require.Len(t, trace.Pick.Band, 12, "Top-K 里排在前 10 行之后的成员也要留下")
	require.Len(t, resp.Decisions, 12)
	for i, item := range resp.Decisions {
		assert.Equal(t, item.Model, trace.Pick.Band[i].Model)
	}
	assert.LessOrEqual(t, len(resp.Trace), 8*1024, "要给网关 32KB 的选路详情留出余量")
	assert.NotRegexp(t, `\d\.\d{5,}`, string(resp.Trace), "小数只保留 4 位")
}

func TestRouteLogsClassifierFailures(t *testing.T) {
	catalogURL, _ := newCatalogAndJev(t)
	failingJev := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(failingJev.Close)
	logger, logs := newBufferLogger()
	svc := NewService(Config{GatewayBaseURL: catalogURL, CatalogToken: "cat-tok-xyz", JevEndpoint: failingJev.URL, Logger: logger})
	require.NoError(t, svc.SyncCatalogOnce(context.Background()))
	req := newTestRequest()
	req.RequestID = "req-jev-down"

	trace := decodeTrace(t, svc.Route(context.Background(), req))
	assert.Equal(t, autorouter.JudgmentLiveFailed, trace.Judgment)
	require.NotNil(t, trace.Jev)
	assert.Contains(t, trace.Jev.Error, "jev returned 500")
	assert.Equal(t, fallbackFirstCandidate, trace.Route.Fallback, "内嵌榜单里没有这两个候选，只能退回第一个候选")
	require.NotNil(t, trace.Trace.Unroutable)
	assert.Equal(t, autorouter.ReasonNotCandidate, trace.Trace.Unroutable.Reasons[0].Reason)

	lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
	require.Len(t, lines, 2)
	var warn, summary map[string]any
	require.NoError(t, jsonx.Unmarshal([]byte(lines[0]), &warn))
	require.NoError(t, jsonx.Unmarshal([]byte(lines[1]), &summary))
	assert.Equal(t, "WARN", warn["level"])
	assert.Equal(t, "jev classify failed", warn["msg"])
	assert.Equal(t, "req-jev-down", warn["request_id"])
	assert.Contains(t, warn["error"], "500")
	assert.Equal(t, autorouter.JudgmentLiveFailed, summary["judgment"])
	assert.Equal(t, fallbackFirstCandidate, summary["fallback"])
}

func TestRouteTraceExplainsUnroutableOnlyWhenNoRankingCanServe(t *testing.T) {
	catalogURL, _ := newCatalogAndJev(t)
	svc := NewService(Config{
		GatewayBaseURL: catalogURL,
		CatalogToken:   "cat-tok-xyz",
		Logger:         slog.New(slog.DiscardHandler),
		Ranking: &Ranking{
			DefaultModels: []string{"ghost"},
			TaskModels:    map[string][]string{"code.build": {"coder-lite"}},
			TaskScores:    map[string]map[string]float64{"code.build": {"coder-lite": 0.8}},
		},
	})
	require.NoError(t, svc.SyncCatalogOnce(context.Background()))

	trace := decodeTrace(t, svc.Route(context.Background(), newTestRequest()))
	assert.Equal(t, fallbackFirstCandidate, trace.Route.Fallback, "没有判断时只试默认榜单，里面没有候选")
	assert.Nil(t, trace.Trace.Unroutable, "coder-lite 在任务榜单里能服务，不能被说成服务不了")
}

func TestRouteTraceKeepsJevErrorBodiesOut(t *testing.T) {
	catalogURL, _ := newCatalogAndJev(t)
	echoingJev := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write(append([]byte(`{"error":"invalid state","input":`), body...))
	}))
	t.Cleanup(echoingJev.Close)
	logger, logs := newBufferLogger()
	svc := NewService(Config{GatewayBaseURL: catalogURL, CatalogToken: "cat-tok-xyz", JevEndpoint: echoingJev.URL, Logger: logger})
	require.NoError(t, svc.SyncCatalogOnce(context.Background()))
	req := newTestRequest()

	resp := svc.Route(context.Background(), req)
	trace := decodeTrace(t, resp)
	require.NotNil(t, trace.Jev)
	assert.Equal(t, "jev returned 422", trace.Jev.Error)
	assert.NotContains(t, string(resp.Trace), req.Instruction.Text, "jev 回显的指令不能进留痕")
	assert.NotContains(t, logs.String(), req.Instruction.Text, "jev 回显的指令不能进日志")
}

func TestHandlerReadsXRequestIDAndSupportsFeedbackLoop(t *testing.T) {
	catalogURL, jevURL := newCatalogAndJev(t)
	logger, logs := newBufferLogger()
	svc := NewService(Config{
		GatewayBaseURL:     catalogURL,
		CatalogToken:       "cat-tok-xyz",
		ServerAPIKey:       "route-rpc-secret",
		JevEndpoint:        jevURL,
		FeedbackSampleRate: 1.0,
		Logger:             logger,
	})
	require.NoError(t, svc.SyncCatalogOnce(context.Background()))
	srv := httptest.NewServer(svc.Handler())
	t.Cleanup(srv.Close)

	// 1. body 不带 request_id 时必须从 X-Request-Id 头读取并写入 trace；feedback_eligible=true 时返回 feedback.request=true。
	reqPayload := newTestRequest()
	reqPayload.RequestID = ""
	reqPayload.Caller.FeedbackEligible = true
	raw, err := jsonx.Marshal(reqPayload)
	require.NoError(t, err)

	httpReq, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/route", strings.NewReader(string(raw)))
	require.NoError(t, err)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer route-rpc-secret")
	httpReq.Header.Set("X-Request-Id", "hdr-req-20261219")
	respHTTP, err := http.DefaultClient.Do(httpReq)
	require.NoError(t, err)
	defer respHTTP.Body.Close()
	require.Equal(t, http.StatusOK, respHTTP.StatusCode)

	var routeResp autorouter.RouteResponse
	require.NoError(t, jsonx.Unmarshal(readAll(t, respHTTP.Body), &routeResp))
	trace := decodeTrace(t, routeResp)
	assert.Equal(t, "hdr-req-20261219", trace.RequestID, "v2.2 协议通过 X-Request-Id 头传递 request_id")
	require.NotNil(t, routeResp.Feedback)
	assert.True(t, routeResp.Feedback.Request)

	// 2. feedback_eligible=false 时不下发 feedback.request。
	ineligible := newTestRequest()
	ineligible.Caller.FeedbackEligible = false
	assert.Nil(t, svc.Route(context.Background(), ineligible).Feedback)

	// 3. POST /v1/feedback 校验 Bearer 密钥并记录结构化评价日志。
	fbBody := `{"version":"v2.2","route_request_id":"hdr-req-20261219","answer_request_id":"ans-1","strategy_id":"autorouterd","model":"coder-pro","rating":-1,"tags":["slow"],"comment":"太慢"}`
	unauth, err := http.Post(srv.URL+"/v1/feedback", "application/json", strings.NewReader(fbBody))
	require.NoError(t, err)
	defer unauth.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, unauth.StatusCode)

	fbReq, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/feedback", strings.NewReader(fbBody))
	require.NoError(t, err)
	fbReq.Header.Set("Content-Type", "application/json")
	fbReq.Header.Set("Authorization", "Bearer route-rpc-secret")
	fbResp, err := http.DefaultClient.Do(fbReq)
	require.NoError(t, err)
	defer fbResp.Body.Close()
	require.Equal(t, http.StatusOK, fbResp.StatusCode)
	assert.Contains(t, logs.String(), "auto feedback received")
	assert.Contains(t, logs.String(), "hdr-req-20261219")

	// 4. last_turn.user_rating < 0 时打断同任务延续，不再沿用被点踩的上一轮模型。
	rerouteReq := newTestRequest()
	rerouteReq.Instruction.Previous = "上一条任务"
	rerouteReq.SessionContext = &autorouter.SessionContext{
		LastTurn: &autorouter.LastTurnLedger{
			Model:      "coder-lite",
			TaskType:   "code.build",
			Effort:     "high",
			Classified: true,
			UserRating: -1,
		},
	}
	rerouteResp := svc.Route(context.Background(), rerouteReq)
	rerouteTrace := decodeTrace(t, rerouteResp)
	require.NotNil(t, rerouteTrace.Input.Previous)
	assert.True(t, rerouteTrace.Input.Previous.Ignored, "负反馈应忽略上一轮延续，交给榜单重选")
}
