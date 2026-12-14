package standalone

import (
	"context"
	"io"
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

func TestRouteKeepsTheClientEffortWhenTheClassifierIsUnavailable(t *testing.T) {
	catalogURL, _ := newCatalogAndJev(t)
	svc := NewService(Config{
		GatewayBaseURL: catalogURL,
		CatalogToken:   "cat-tok-xyz",
		Ranking: &Ranking{
			DefaultModels: []string{"coder-lite"},
			TaskModels:    map[string][]string{"code.build": {"coder-lite"}},
			TaskScores:    map[string]map[string]float64{"code.build": {"coder-lite": 0.8}},
		},
	})
	require.NoError(t, svc.SyncCatalogOnce(context.Background()))

	resp := svc.Route(context.Background(), newTestRequest())
	require.NotEmpty(t, resp.Decisions)
	assert.Equal(t, "coder-lite", resp.Decisions[0].Model)
	assert.Equal(t, autorouter.EffortModeKeepClient, resp.Decisions[0].EffortMode, "没有 JEV 判断时不要改写客户端推理档位")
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
}

func TestRouteUsesCatalogMetrics15mTtftPenalty(t *testing.T) {
	_, jevURL := newCatalogAndJev(t)
	snapshot := autorouter.CatalogSnapshot{
		Version:     "catalog-ttft-v1",
		GeneratedAt: time.Now().Unix(),
		GroupRatios: map[string]float64{"default": 1},
		Models: map[string]autorouter.CatalogModel{
			"coder-pro": {
				Pricing:    autorouter.CatalogModelPricing{Kind: autorouter.CatalogPricePerToken, InputPricePerM: 2, OutputPricePerM: 2},
				Channels:   []autorouter.CatalogChannel{{ChannelID: 10, Priority: 0, Weight: 100, CostMultiplier: 1.0, CapacityScore: 1}},
				Metrics15m: autorouter.MetricSample{Successes: 10, TtftSumMs: 12000 * 10, TtftCount: 10},
			},
			"coder-lite": {
				Pricing:    autorouter.CatalogModelPricing{Kind: autorouter.CatalogPricePerToken, InputPricePerM: 2, OutputPricePerM: 2},
				Channels:   []autorouter.CatalogChannel{{ChannelID: 10, Priority: 0, Weight: 100, CostMultiplier: 1.0, CapacityScore: 1}},
				Metrics15m: autorouter.MetricSample{Successes: 10, TtftSumMs: 300 * 10, TtftCount: 10},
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
