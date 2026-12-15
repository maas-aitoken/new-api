package service

import (
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/autorouter"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/autorouter_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newAutoRouterContext(tokenID int, body string) *gin.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	storage, err := common.CreateBodyStorage([]byte(body))
	if err == nil {
		c.Set(common.KeyBodyStorage, storage)
	}
	common.SetContextKey(c, constant.ContextKeyTokenId, tokenID)
	return c
}

func candidatesFrom(serves func(name string) bool, all ...string) AutoCandidates {
	return AutoCandidates{
		Serves:    func(name string, _ bool) bool { return serves(name) },
		Channels:  func(string) []int { return nil },
		AllModels: func() []string { return all },
	}
}

func useMockStrategy(t *testing.T, id string, candidateModels []string, rerouteOnRetry bool, handler func(*autorouter.RouteRequest) autorouter.RouteResponse) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req autorouter.RouteRequest
		require.NoError(t, common.DecodeJson(r.Body, &req))
		resp := handler(&req)
		raw, err := common.Marshal(resp)
		require.NoError(t, err)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(raw)
	}))
	t.Cleanup(srv.Close)

	setting := autorouter_setting.GetAutoRouterSetting()
	saved := *setting
	t.Cleanup(func() { *setting = saved })
	setting.Enabled = true
	setting.Strategies = []autorouter_setting.StrategyConfig{{
		ID:              id,
		Type:            autorouter_setting.StrategyTypeRemoteHTTP,
		Endpoint:        srv.URL,
		TimeoutMs:       2000,
		CandidateModels: candidateModels,
		RerouteOnRetry:  rerouteOnRetry,
	}}
	setting.TrafficPolicy = autorouter_setting.TrafficPolicy{
		ActiveStrategy:   id,
		FallbackStrategy: autorouter_setting.FallbackDisabled,
	}
}

func captureAutoRouteLogs(t *testing.T) func() []*model.AutoRouteLog {
	t.Helper()
	var mu sync.Mutex
	var captured []*model.AutoRouteLog
	previous := autoRouteLogs.Load()
	startEventWriter(&autoRouteLogs, "test auto route log", "AUTO_ROUTE_LOG_TEST", func(batch []*model.AutoRouteLog) error {
		mu.Lock()
		captured = append(captured, batch...)
		mu.Unlock()
		return nil
	})
	t.Cleanup(func() {
		stopEventWriter(&autoRouteLogs)
		autoRouteLogs.Store(previous)
	})
	return func() []*model.AutoRouteLog {
		stopEventWriter(&autoRouteLogs)
		mu.Lock()
		out := slices.Clone(captured)
		mu.Unlock()
		startEventWriter(&autoRouteLogs, "test auto route log", "AUTO_ROUTE_LOG_TEST", func(batch []*model.AutoRouteLog) error {
			mu.Lock()
			captured = append(captured, batch...)
			mu.Unlock()
			return nil
		})
		return out
	}
}

func TestAutoRouteLogRowCarriesTheRequestAndTheOutcome(t *testing.T) {
	useMockStrategy(t, "autorouter_v1", []string{"coder"}, false, func(_ *autorouter.RouteRequest) autorouter.RouteResponse {
		return autorouter.RouteResponse{
			TaskType: "code.build",
			Decisions: []autorouter.DecisionItem{
				{Model: "coder", EffortMode: autorouter.EffortModeSet, Effort: "xhigh"},
			},
		}
	})
	collect := captureAutoRouteLogs(t)
	newContext := func(tokenID int, requestID, body string) *gin.Context {
		c := newAutoRouterContext(tokenID, body)
		c.Set(common.RequestIdKey, requestID)
		common.SetContextKey(c, constant.ContextKeyUserId, 42)
		common.SetContextKey(c, constant.ContextKeyUsingGroup, "vip")
		return c
	}
	routedCtx := newContext(9960, "req-routed", `{"experiment_id":"tau3_bench_2026_11_12_18_10","messages":[{"role":"user","content":"hard"}]}`)
	_, err := ResolveAutoModel(routedCtx, candidatesFrom(func(string) bool { return true }, "coder", "coder-xhigh"))
	require.NoError(t, err)
	FinalizeAutoRouteLog(routedCtx)
	_, err = ResolveAutoModel(newContext(9960, "req-failed", `{"messages":[{"role":"user","content":"hard"}]}`), candidatesFrom(func(string) bool { return false }, "coder"))
	require.Error(t, err)

	logs := collect()
	require.Len(t, logs, 2)
	routed, failed := logs[0], logs[1]
	assert.Equal(t, "req-routed", routed.RequestId)
	assert.JSONEq(t, `{"_auto_strategy":"autorouter_v1","experiment_id":"tau3_bench_2026_11_12_18_10"}`, routed.RequestParams)
	assert.Equal(t, 42, routed.UserId)
	assert.Equal(t, 9960, routed.TokenId)
	assert.Equal(t, "vip", routed.UsingGroup)
	assert.Equal(t, model.AutoRouteOutcomeRouted, routed.Outcome)
	assert.Equal(t, autorouter.JudgmentRemote, routed.Judgment)
	assert.Equal(t, autorouter.SourceRemote, routed.Source)
	assert.Equal(t, "code.build", routed.TaskType)
	assert.Equal(t, "coder", routed.Model)
	assert.Equal(t, "xhigh", routed.Effort)
	assert.Equal(t, autorouter.PreferenceBalanced, routed.Preference)

	var detail map[string]any
	require.NoError(t, common.UnmarshalJsonStr(routed.Detail, &detail))
	assert.Equal(t, "coder-xhigh", detail["result"].(map[string]any)["resolved_model"])
	assert.NotEmpty(t, detail["decisions"])
	assert.NotContains(t, detail, "error")
	assert.NotContains(t, detail, "attempts", "没有重试时不重复记录请求尝试")

	assert.Equal(t, model.AutoRouteOutcomeFailed, failed.Outcome)
	assert.Equal(t, "req-failed", failed.RequestId)
	assert.Equal(t, autorouter.JudgmentUnroutable, failed.Judgment)
	assert.Empty(t, failed.Model)
	assert.Empty(t, failed.Effort)
	assert.Contains(t, failed.Detail, "no available model")
}

func TestNewAutoRouteLogDerivesEffortLatencyAndColumnWidths(t *testing.T) {
	route := func(modelName, resolved string) autorouter.Result {
		return autorouter.Result{Route: autorouter.Route{Model: modelName}, ResolvedModel: resolved, Trace: &autorouter.Trace{}}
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

	calledStrategy := route("coder", "coder")
	calledStrategy.StrategyLatencyMs = 24
	assert.Equal(t, int64(24), newAutoRouteLog(c, &calledStrategy, nil, "").JevLatencyMs)

	long := route(strings.Repeat("长", 300), "x")
	long.Decision = &autorouter.Decision{TaskType: strings.Repeat("t", 100)}
	entry := newAutoRouteLog(c, &long, nil, "")
	assert.Len(t, []rune(entry.Model), 255)
	assert.Len(t, entry.TaskType, 64)
}

func TestAutoRouteLogKeepsOriginalRequestParametersAfterRelayRewrite(t *testing.T) {
	useMockStrategy(t, "autorouter_v1", []string{"coder"}, false, func(_ *autorouter.RouteRequest) autorouter.RouteResponse {
		return autorouter.RouteResponse{
			TaskType:  "code.build",
			Decisions: []autorouter.DecisionItem{{Model: "coder", EffortMode: autorouter.EffortModeSet, Effort: "xhigh"}},
		}
	})
	autorouter_setting.GetAutoRouterSetting().RouteLogMode = autorouter_setting.RouteLogAll
	collect := captureAutoRouteLogs(t)
	c := newAutoRouterContext(9963, `{"model":"auto","experiment_id":"tau3_bench_1","messages":[{"role":"user","content":"hard"}]}`)

	_, err := ResolveAutoModel(c, candidatesFrom(func(string) bool { return true }, "coder", "coder-xhigh"))
	require.NoError(t, err)
	rewritten, err := common.CreateBodyStorage([]byte(`{"model":"coder-xhigh","experiment_id":"tau3_bench_1","messages":[{"role":"user","content":"hard"}]}`))
	require.NoError(t, err)
	c.Set(common.KeyBodyStorage, rewritten)
	FinalizeAutoRouteLog(c)

	logs := collect()
	require.Len(t, logs, 1)
	assert.JSONEq(t, `{"_auto_strategy":"autorouter_v1","model":"auto","experiment_id":"tau3_bench_1"}`, logs[0].RequestParams)
}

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
	assert.Equal(t, `{"keep":1}`, oversized.RequestParams)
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

	t.Run("a large candidate comparison keeps its evidence", func(t *testing.T) {
		const rankedCount = 200
		band := make([]autorouter.Candidate, rankedCount)
		for i := range rankedCount {
			name := "model-" + strconv.Itoa(i)
			score := 0.99 - float64(i)/1000
			band[i] = autorouter.Candidate{
				Model:          name,
				Score:          score,
				Price:          1,
				CostMultiplier: 1,
				Cost:           1,
				Channels:       2,
				CostSource:     autorouter.CostSourceExpected,
				Capacity:       float64(i%10+1) / 10,
				Success:        1,
				Utility:        score,
			}
		}
		route := autorouter.Route{Profile: "data.business", Model: band[0].Model, Effort: "medium"}
		decision := &autorouter.Decision{TaskType: "data.business", Difficulty: 2}
		pick := &autorouter.Pick{
			Chosen:     band[0].Model,
			Band:       band,
			Dimensions: autorouter.DimensionWeights{Quality: 0.4, Cost: 0.2, Capacity: 0.2, Success: 0.2, Temperature: 0.12},
		}
		trace := &autorouter.Trace{
			Judgment: autorouter.JudgmentRemote,
			Ladder:   []autorouter.LadderStep{{Profile: "data.business", Models: rankedCount, Outcome: autorouter.OutcomeCompared, Model: band[0].Model}},
		}
		result := &autorouter.Result{Route: route, ResolvedModel: route.Model, Decision: decision, Pick: pick, Trace: trace}
		full, err := common.Marshal(autoRouteDetail{Result: result, Trace: trace})
		require.NoError(t, err)
		require.Greater(t, len(full), model.AutoRouteLogDetailMax)

		encoded := encodeAutoRouteDetail(result, nil, "")
		assert.LessOrEqual(t, len(encoded), model.AutoRouteLogDetailMax)
		var got autoRouteDetailView
		require.NoError(t, common.UnmarshalJsonStr(encoded, &got))
		require.NotNil(t, got.Result)
		require.NotNil(t, got.Result.Pick)
		require.NotNil(t, got.Truncated)
		assert.Greater(t, len(got.Result.Pick.Band), 16)
	})

	t.Run("non-finite numbers degrade cleanly", func(t *testing.T) {
		result := &autorouter.Result{
			Route: autorouter.Route{Model: "coder"},
			Pick:  &autorouter.Pick{Chosen: "coder", Band: []autorouter.Candidate{{Model: "coder", Utility: math.NaN()}}},
			Trace: &autorouter.Trace{Judgment: autorouter.JudgmentRemote},
		}
		encoded := encodeAutoRouteDetail(result, nil, "")
		var got autoRouteDetailView
		require.NoError(t, common.UnmarshalJsonStr(encoded, &got))
		require.NotNil(t, got.Truncated)
		assert.Equal(t, "encoding_error", got.Truncated.Reason)
	})
}

// 内置兜底策略能选池子里的任何对话模型，所以只要池子非空就列出 auto，与外部策略的 candidate_models 无关。
func TestAutoRouterListedWheneverThePoolHasAModel(t *testing.T) {
	setting := autorouter_setting.GetAutoRouterSetting()
	saved := *setting
	t.Cleanup(func() { *setting = saved })
	setting.Enabled = true
	setting.Strategies = []autorouter_setting.StrategyConfig{{
		ID:              "s1",
		Type:            autorouter_setting.StrategyTypeRemoteHTTP,
		Endpoint:        "http://127.0.0.1:8310/v1/route",
		CandidateModels: []string{"coder"},
	}}

	assert.True(t, AutoRouterListed([]string{"other"}), "a model outside every strategy's candidate list is still routed by the built-in strategy")
	assert.False(t, AutoRouterListed([]string{"auto", "chat"}), "a real auto model is listed already")
	assert.False(t, AutoRouterListed(nil))

	setting.Strategies = nil
	assert.True(t, AutoRouterListed([]string{"chat"}), "no registered strategy still routes through the built-in one")

	setting.Enabled = false
	assert.False(t, AutoRouterListed([]string{"chat"}))
}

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
			useMockStrategy(t, "autorouter_v1", tt.entries, false, func(_ *autorouter.RouteRequest) autorouter.RouteResponse {
				items := make([]autorouter.DecisionItem, 0, len(tt.entries))
				for _, m := range tt.entries {
					items = append(items, autorouter.DecisionItem{Model: m, EffortMode: autorouter.EffortModeSet, Effort: "xhigh"})
				}
				return autorouter.RouteResponse{TaskType: "code.build", Decisions: items}
			})
			candidates := candidatesFrom(func(name string) bool { return slices.Contains(tt.serves, name) }, tt.entries...)
			c := newAutoRouterContext(9931+i, `{"messages":[{"role":"user","content":"hard"}]}`)

			first, err := ResolveAutoModel(c, candidates)
			require.NoError(t, err)
			attempts := []string{first.ResolvedModel}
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
		useMockStrategy(t, "autorouter_v1", []string{"deepseek-v4.1-flash-1017", "glm-5.3-flash"}, false, func(_ *autorouter.RouteRequest) autorouter.RouteResponse {
			return autorouter.RouteResponse{
				TaskType: "code.build",
				Decisions: []autorouter.DecisionItem{
					{Model: "deepseek-v4.1-flash-1017", EffortMode: autorouter.EffortModeKeepClient},
					{Model: "glm-5.3-flash", EffortMode: autorouter.EffortModeKeepClient},
				},
			}
		})
		candidates := candidatesFrom(func(name string) bool {
			return name == "deepseek-v4.1-flash-1017" || name == "glm-5.3-flash"
		}, "deepseek-v4.1-flash-1017", "glm-5.3-flash")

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
		require.Len(t, logs, 1)
		entry := logs[0]
		assert.Equal(t, model.AutoRouteOutcomeRouted, entry.Outcome)
		assert.Equal(t, "glm-5.3-flash", entry.Model)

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

	t.Run("all attempts failing leaves model and effort empty and marks outcome failed", func(t *testing.T) {
		useMockStrategy(t, "autorouter_v1", []string{"coder", "backup"}, false, func(_ *autorouter.RouteRequest) autorouter.RouteResponse {
			return autorouter.RouteResponse{
				TaskType: "code.build",
				Decisions: []autorouter.DecisionItem{
					{Model: "coder", EffortMode: autorouter.EffortModeSet, Effort: "xhigh"},
					{Model: "backup", EffortMode: autorouter.EffortModeSet, Effort: "xhigh"},
				},
			}
		})
		candidates := candidatesFrom(func(string) bool { return true }, "coder", "backup")

		collect := captureAutoRouteLogs(t)
		c := newAutoRouterContext(9973, `{"messages":[{"role":"user","content":"hard"}]}`)

		first, err := ResolveAutoModel(c, candidates)
		require.NoError(t, err)
		assert.Equal(t, "coder-xhigh", first.ResolvedModel)
		RecordAutoRouteAttemptOutcome(c, types.NewErrorWithStatusCode(errors.New("coder 500"), types.ErrorCodeBadResponseStatusCode, http.StatusInternalServerError))
		ExcludeAutoModel(c, first.ResolvedModel)

		second, found := ResolveAutoRetryModel(c, candidates)
		require.True(t, found)
		assert.Equal(t, "backup-xhigh", second.ResolvedModel)
		lastErr := types.NewErrorWithStatusCode(errors.New("backup 503"), types.ErrorCodeBadResponseStatusCode, http.StatusServiceUnavailable)
		RecordAutoRouteAttemptOutcome(c, lastErr)
		ExcludeAutoModel(c, second.ResolvedModel)

		_, found = ResolveAutoRetryModel(c, candidates)
		assert.False(t, found)
		FinishAutoRouteRelay(c, lastErr)
		FinalizeAutoRouteLog(c)

		logs := collect()
		require.Len(t, logs, 1)
		assert.Equal(t, model.AutoRouteOutcomeFailed, logs[0].Outcome)
		assert.Empty(t, logs[0].Model)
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

	t.Run("abort before relay masks upstream addresses and panic marks attempt failed", func(t *testing.T) {
		useMockStrategy(t, "autorouter_v1", []string{"coder"}, false, func(_ *autorouter.RouteRequest) autorouter.RouteResponse {
			return autorouter.RouteResponse{
				TaskType:  "code.build",
				Decisions: []autorouter.DecisionItem{{Model: "coder", EffortMode: autorouter.EffortModeKeepClient}},
			}
		})
		candidates := candidatesFrom(func(string) bool { return true }, "coder")
		collect := captureAutoRouteLogs(t)
		c := newAutoRouterContext(9976, `{"messages":[{"role":"user","content":"hard"}]}`)
		common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, "https://internal-upstream.corp.local")

		_, err := ResolveAutoModel(c, candidates)
		require.NoError(t, err)
		_ = c.Error(errors.New("dial https://internal-upstream.corp.local/v1/chat/completions failed"))
		c.AbortWithStatus(http.StatusBadGateway)
		FinalizeAutoRouteLog(c)
		FinalizeAutoRouteLog(c)

		logs := collect()
		require.Len(t, logs, 1)
		assert.Equal(t, model.AutoRouteOutcomeFailed, logs[0].Outcome)
		assert.NotContains(t, logs[0].Detail, "internal-upstream.corp.local")
	})

	t.Run("size truncation preserves all attempts and their statuses", func(t *testing.T) {
		band := make([]autorouter.Candidate, 400)
		for i := range band {
			band[i] = autorouter.Candidate{Model: "candidate-" + strconv.Itoa(i), Score: 0.9, Price: 1, Utility: float64(i)}
		}
		band[len(band)-1] = autorouter.Candidate{Model: "glm-5.3-flash", Score: 0.95, Price: 1, Utility: 999}
		attempts := []AutoRouteAttempt{
			{RetryIndex: 0, Route: autorouter.Route{Profile: "code.build", Model: "deepseek-v4.1-flash-1017"}, ResolvedModel: "deepseek-v4.1-flash-1017", Status: AutoRouteAttemptFailed},
			{RetryIndex: 1, Route: autorouter.Route{Profile: "code.build", Model: "glm-5.3-flash"}, ResolvedModel: "glm-5.3-flash", Status: AutoRouteAttemptSucceeded},
		}
		result := &autorouter.Result{
			Route:         autorouter.Route{Profile: "code.build", Model: "glm-5.3-flash"},
			ResolvedModel: "glm-5.3-flash",
			Pick:          &autorouter.Pick{Chosen: "glm-5.3-flash", Band: band},
			Trace:         &autorouter.Trace{Judgment: autorouter.JudgmentRemote},
		}

		encoded := encodeAutoRouteDetailWithAttempts(result, result.Trace, attempts, nil, "")
		assert.LessOrEqual(t, len(encoded), model.AutoRouteLogDetailMax)
		var got struct {
			Attempts []AutoRouteAttempt `json:"attempts"`
		}
		require.NoError(t, common.UnmarshalJsonStr(encoded, &got))
		require.Len(t, got.Attempts, 2)
		assert.Equal(t, AutoRouteAttemptFailed, got.Attempts[0].Status)
		assert.Equal(t, AutoRouteAttemptSucceeded, got.Attempts[1].Status)
	})

	t.Run("size truncation keeps the first failed tries and counts the rest", func(t *testing.T) {
		failures := make([]AutoRouteFailure, maxAutoRouteAttemptFailures)
		for i := range failures {
			failures[i] = AutoRouteFailure{ChannelID: i + 1, StatusCode: http.StatusBadGateway, Error: strings.Repeat("upstream overloaded ", 25)}
		}
		attempts := make([]AutoRouteAttempt, 12)
		for i := range attempts {
			attempts[i] = AutoRouteAttempt{RetryIndex: i, Route: autorouter.Route{Model: "model-" + strconv.Itoa(i)}, Status: AutoRouteAttemptFailed, Failures: slices.Clone(failures), FailuresMore: 3}
		}
		attempts[len(attempts)-1].Status = AutoRouteAttemptSucceeded
		result := &autorouter.Result{Route: autorouter.Route{Model: "model-11"}, ResolvedModel: "model-11", Trace: &autorouter.Trace{Judgment: autorouter.JudgmentRemote}}

		encoded := encodeAutoRouteDetailWithAttempts(result, result.Trace, attempts, nil, "")
		assert.LessOrEqual(t, len(encoded), model.AutoRouteLogDetailMax)
		var got struct {
			Attempts []AutoRouteAttempt `json:"attempts"`
		}
		require.NoError(t, common.UnmarshalJsonStr(encoded, &got))
		require.Len(t, got.Attempts, len(attempts))
		for _, attempt := range got.Attempts {
			assert.Equal(t, maxAutoRouteAttemptFailures+3, len(attempt.Failures)+attempt.FailuresMore, "每次模型尝试的失败次数都要留下")
			if len(attempt.Failures) > 0 {
				assert.Equal(t, 1, attempt.Failures[0].ChannelID, "留下的是最先发生的失败")
			}
		}
		assert.Len(t, attempts[0].Failures, maxAutoRouteAttemptFailures, "编码不改动调用方的尝试记录")
	})
}

// recoveredDetail 是选路日志里每次模型尝试和它的失败记录。
type recoveredDetail struct {
	Attempts []struct {
		Route    autorouter.Route `json:"route"`
		Status   string           `json:"status"`
		Failures []struct {
			ChannelID  int    `json:"channel_id"`
			StatusCode int    `json:"status_code"`
			Code       string `json:"code"`
			Error      string `json:"error"`
		} `json:"failures"`
		FailuresMore int `json:"failures_more"`
	} `json:"attempts"`
}

func TestAutoRouteLogKeepsTheFailedTriesOfARecoveredRequest(t *testing.T) {
	timeout := func() *types.NewAPIError {
		return types.NewErrorWithStatusCode(errors.New("http2: timeout awaiting response headers"), types.ErrorCodeDoRequestFailed, http.StatusInternalServerError)
	}
	singleModel := func(t *testing.T, models ...string) AutoCandidates {
		decisions := make([]autorouter.DecisionItem, 0, len(models))
		for _, name := range models {
			decisions = append(decisions, autorouter.DecisionItem{Model: name, EffortMode: autorouter.EffortModeKeepClient})
		}
		useMockStrategy(t, "autorouter_v1", models, false, func(_ *autorouter.RouteRequest) autorouter.RouteResponse {
			return autorouter.RouteResponse{TaskType: "code.build", Decisions: decisions}
		})
		return candidatesFrom(func(string) bool { return true }, models...)
	}

	t.Run("a native retry of the same model that succeeds leaves one routed log with the failed try", func(t *testing.T) {
		candidates := singleModel(t, "coder")
		collect := captureAutoRouteLogs(t)
		c := newAutoRouterContext(9981, `{"messages":[{"role":"user","content":"hard"}]}`)
		_, err := ResolveAutoModel(c, candidates)
		require.NoError(t, err)

		common.SetContextKey(c, constant.ContextKeyChannelId, 5)
		RecordAutoRouteAttemptOutcome(c, timeout())
		common.SetContextKey(c, constant.ContextKeyChannelId, 6)
		RecordAutoRouteAttemptOutcome(c, nil)
		FinishAutoRouteRelay(c, nil)
		FinalizeAutoRouteLog(c)

		logs := collect()
		require.Len(t, logs, 1)
		assert.Equal(t, model.AutoRouteOutcomeRouted, logs[0].Outcome)
		assert.Equal(t, "coder", logs[0].Model)
		var detail recoveredDetail
		require.NoError(t, common.UnmarshalJsonStr(logs[0].Detail, &detail))
		require.Len(t, detail.Attempts, 1)
		assert.Equal(t, AutoRouteAttemptSucceeded, detail.Attempts[0].Status)
		require.Len(t, detail.Attempts[0].Failures, 1)
		failure := detail.Attempts[0].Failures[0]
		assert.Equal(t, 5, failure.ChannelID)
		assert.Equal(t, http.StatusInternalServerError, failure.StatusCode)
		assert.Equal(t, string(types.ErrorCodeDoRequestFailed), failure.Code)
		assert.Contains(t, failure.Error, "timeout awaiting response headers")
	})

	t.Run("moving to the next model keeps each failed try under the model it ran on", func(t *testing.T) {
		candidates := singleModel(t, "coder", "backup")
		collect := captureAutoRouteLogs(t)
		c := newAutoRouterContext(9982, `{"messages":[{"role":"user","content":"hard"}]}`)
		first, err := ResolveAutoModel(c, candidates)
		require.NoError(t, err)

		common.SetContextKey(c, constant.ContextKeyChannelId, 5)
		RecordAutoRouteAttemptOutcome(c, timeout())
		common.SetContextKey(c, constant.ContextKeyChannelId, 7)
		RecordAutoRouteAttemptOutcome(c, types.NewErrorWithStatusCode(errors.New("upstream 502 bad gateway"), types.ErrorCodeBadResponseStatusCode, http.StatusBadGateway))
		ExcludeAutoModel(c, first.ResolvedModel)
		_, found := ResolveAutoRetryModel(c, candidates)
		require.True(t, found)
		common.SetContextKey(c, constant.ContextKeyChannelId, 9)
		RecordAutoRouteAttemptOutcome(c, nil)
		FinishAutoRouteRelay(c, nil)
		FinalizeAutoRouteLog(c)

		logs := collect()
		require.Len(t, logs, 1)
		assert.Equal(t, model.AutoRouteOutcomeRouted, logs[0].Outcome)
		assert.Equal(t, "backup", logs[0].Model)
		var detail recoveredDetail
		require.NoError(t, common.UnmarshalJsonStr(logs[0].Detail, &detail))
		require.Len(t, detail.Attempts, 2)
		assert.Equal(t, "coder", detail.Attempts[0].Route.Model)
		assert.Equal(t, AutoRouteAttemptFailed, detail.Attempts[0].Status)
		require.Len(t, detail.Attempts[0].Failures, 2)
		assert.Equal(t, 5, detail.Attempts[0].Failures[0].ChannelID)
		assert.Equal(t, 7, detail.Attempts[0].Failures[1].ChannelID)
		assert.Contains(t, detail.Attempts[0].Failures[1].Error, "502 bad gateway")
		assert.Equal(t, AutoRouteAttemptSucceeded, detail.Attempts[1].Status)
		assert.Empty(t, detail.Attempts[1].Failures)
	})

	t.Run("failed tries past the cap are only counted", func(t *testing.T) {
		candidates := singleModel(t, "coder")
		collect := captureAutoRouteLogs(t)
		c := newAutoRouterContext(9983, `{"messages":[{"role":"user","content":"hard"}]}`)
		_, err := ResolveAutoModel(c, candidates)
		require.NoError(t, err)
		for range maxAutoRouteAttemptFailures + 2 {
			RecordAutoRouteAttemptOutcome(c, timeout())
		}
		RecordAutoRouteAttemptOutcome(c, nil)
		FinishAutoRouteRelay(c, nil)
		FinalizeAutoRouteLog(c)

		logs := collect()
		require.Len(t, logs, 1)
		var detail recoveredDetail
		require.NoError(t, common.UnmarshalJsonStr(logs[0].Detail, &detail))
		require.Len(t, detail.Attempts, 1)
		assert.Len(t, detail.Attempts[0].Failures, maxAutoRouteAttemptFailures)
		assert.Equal(t, 2, detail.Attempts[0].FailuresMore)
	})
}

func TestAutoRankedModelCountsDirectRequests(t *testing.T) {
	setting := autorouter_setting.GetAutoRouterSetting()
	saved := *setting
	t.Cleanup(func() { *setting = saved })
	setting.Enabled = true
	setting.Strategies = []autorouter_setting.StrategyConfig{{
		ID:              "s1",
		Type:            autorouter_setting.StrategyTypeRemoteHTTP,
		Endpoint:        "http://127.0.0.1:8310/v1/route",
		CandidateModels: []string{"coder", "gpt-5.1-codex-max"},
	}}

	tests := []struct {
		name string
		want string
	}{
		{"coder", "coder"},
		{"coder-high", "coder"},
		{"chat-none", "chat"},
		{"gpt-5.1-codex-max", "gpt-5.1-codex-max"},
		{"coder-turbo", "coder-turbo"},
		{"unranked", "unranked"},
		{"", ""},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, AutoRankedModel(tt.name), tt.name)
	}

	setting.Enabled = false
	assert.Empty(t, AutoRankedModel("coder"))
}
