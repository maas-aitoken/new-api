package controller

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/attemptlog"
	"github.com/QuantumNous/new-api/pkg/autorouter"
	"github.com/QuantumNous/new-api/relay/channel"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	relaydto "github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/autorouter_setting"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func disableRelayTestPerfMetrics(t *testing.T) {
	t.Helper()
	saved := map[string]string{}
	require.NoError(t, config.GlobalConfig.SaveToDB(func(key, value string) error {
		if key == "perf_metrics_setting.enabled" {
			saved[key] = value
		}
		return nil
	}))
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{"perf_metrics_setting.enabled": "false"}))
	t.Cleanup(func() { require.NoError(t, config.GlobalConfig.LoadFromDB(saved)) })
}

func TestRelayRetriesOnSchedulerSelectedChannel(t *testing.T) {
	gin.SetMode(gin.TestMode)
	disableRelayTestPerfMetrics(t)
	previousDB, previousLogDB := model.DB, model.LOG_DB
	initModelListColumnNames(t)
	database, err := gorm.Open(sqlite.Open(t.TempDir()+"/relay.db"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := database.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	require.NoError(t, database.AutoMigrate(&model.Model{}, &model.Channel{}, &model.Ability{}, &model.ChannelModelStatus{}, &model.ChannelModelCapability{}, &model.User{}, &model.UserSubscription{}, &model.SubscriptionPlan{}, &model.QuotaData{}, &model.Log{}, &model.Token{}))
	previousCache, previousRedis := common.MemoryCacheEnabled, common.RedisEnabled
	previousRetryTimes := common.RetryTimes
	previousRatios := ratio_setting.ModelRatio2JSONString()
	previousCompletions := ratio_setting.CompletionRatio2JSONString()
	autoSetting := autorouter_setting.GetAutoRouterSetting()
	previousAutoSetting := *autoSetting
	t.Cleanup(func() {
		service.ReloadSchedulerClient()
		model.DB, model.LOG_DB = previousDB, previousLogDB
		common.MemoryCacheEnabled, common.RedisEnabled = previousCache, previousRedis
		common.RetryTimes = previousRetryTimes
		*autoSetting = previousAutoSetting
		require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(previousRatios))
		require.NoError(t, ratio_setting.UpdateCompletionRatioByJSONString(previousCompletions))
	})
	model.DB, model.LOG_DB = database, database
	common.MemoryCacheEnabled, common.RedisEnabled = false, false
	common.RetryTimes = 1
	autoSetting.Enabled = true
	autoSetting.MaxRetries = 1
	autoSetting.RouteLogMode = autorouter_setting.RouteLogOff
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"retry-primary":1,"retry-alternative":1}`))
	require.NoError(t, ratio_setting.UpdateCompletionRatioByJSONString(`{"retry-primary":1,"retry-alternative":1}`))
	require.NoError(t, database.Create(&model.User{Id: 1, Username: "scheduler-retry-user", Quota: 1_000_000}).Error)
	require.NoError(t, i18n.Init())

	var upstreamMu sync.Mutex
	var upstreamKeys []string
	var disableOnFailure atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		upstreamMu.Lock()
		upstreamKeys = append(upstreamKeys, key)
		upstreamMu.Unlock()
		if key == "primary-first" {
			if disableOnFailure.Load() {
				assert.NoError(t, database.Model(&model.Channel{}).Where("id = ?", 27).Update("status", common.ChannelStatusManuallyDisabled).Error)
			}
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"ok","object":"chat.completion","created":1,"model":"retry-primary","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	}))
	t.Cleanup(upstream.Close)
	primary := model.Channel{
		Id: 27, Type: constant.ChannelTypeOpenAI, BaseURL: common.GetPointer(upstream.URL),
		Status: common.ChannelStatusEnabled, Models: "retry-primary", Group: "default", Priority: common.GetPointer(int64(100)),
		Key: "primary-first\nprimary-second", ChannelInfo: model.ChannelInfo{IsMultiKey: true, MultiKeySize: 2, MultiKeyMode: constant.MultiKeyModePolling},
	}
	backup := model.Channel{
		Id: 48, Type: constant.ChannelTypeOpenAI, BaseURL: common.GetPointer(upstream.URL),
		Status: common.ChannelStatusEnabled, Models: "retry-primary,retry-alternative", Group: "default", Priority: common.GetPointer(int64(1)), Key: "backup",
	}
	for _, channel := range []*model.Channel{&primary, &backup} {
		require.NoError(t, database.Create(channel).Error)
		require.NoError(t, channel.AddAbilities(database))
	}
	var scheduleCalls atomic.Int32
	scheduler := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/schedule":
			scheduleCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"decision_id":"retry","catalog_version":"v1","candidates":[{"endpoint_id":"new-api-ch-27","channel_id":27,"model":"retry-primary","reason":["available"]},{"endpoint_id":"new-api-ch-48","channel_id":48,"model":"retry-primary","reason":["same_model_fallback"]}]}`)
		case "/v1/route":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"decisions":[{"model":"retry-primary","effort_mode":"keep_client"},{"model":"retry-alternative","effort_mode":"keep_client"}]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(scheduler.Close)
	autoSetting.Strategies = []autorouter_setting.StrategyConfig{{ID: "scheduler-retry", Type: autorouter_setting.StrategyTypeRemoteHTTP, Endpoint: scheduler.URL}}
	autoSetting.TrafficPolicy = autorouter_setting.TrafficPolicy{ActiveStrategy: "scheduler-retry"}

	for _, tc := range []struct {
		name           string
		schedulerMode  string
		model          string
		disableChannel bool
		wantStatus     int
		wantKeys       []string
	}{
		{"enforced", "enforced", "retry-primary", false, http.StatusOK, []string{"primary-first", "primary-second"}},
		{"shadow", "shadow", "retry-primary", false, http.StatusOK, []string{"primary-first", "backup"}},
		{"auto keeps the scheduled model", "enforced", "auto", false, http.StatusOK, []string{"primary-first", "primary-second"}},
		{"disabled channel stops retry", "enforced", "retry-primary", true, http.StatusInternalServerError, []string{"primary-first"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, database.Model(&primary).Update("channel_info", primary.ChannelInfo).Error)
			upstreamMu.Lock()
			upstreamKeys = nil
			upstreamMu.Unlock()
			disableOnFailure.Store(tc.disableChannel)
			scheduleCalls.Store(0)
			service.ConfigureSchedulerClientForTest(service.SchedulerClientConfig{Enabled: true, Mode: tc.schedulerMode, BaseURL: scheduler.URL, Token: "scheduler-test", Timeout: time.Second})

			router := gin.New()
			router.POST("/v1/chat/completions", func(c *gin.Context) {
				common.SetContextKey(c, constant.ContextKeyUsingGroup, "default")
				common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
				common.SetContextKey(c, constant.ContextKeyUserId, 1)
				c.Set("id", 1)
			}, middleware.Distribute(), func(c *gin.Context) { Relay(c, types.RelayFormatOpenAI) })
			request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+tc.model+`","messages":[{"role":"user","content":"hello"}]}`))
			request.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, request)

			assert.Equal(t, tc.wantStatus, recorder.Code, recorder.Body.String())
			assert.EqualValues(t, 1, scheduleCalls.Load(), "only the first attempt asks Scheduler to choose a channel")
			upstreamMu.Lock()
			assert.Equal(t, tc.wantKeys, upstreamKeys)
			upstreamMu.Unlock()
		})
	}
}

func TestRelayAutoRetriesNextModelBeyondChannelRetryBudget(t *testing.T) {
	gin.SetMode(gin.TestMode)
	disableRelayTestPerfMetrics(t)
	previousDB, previousLogDB := model.DB, model.LOG_DB
	previousCache, previousRedis := common.MemoryCacheEnabled, common.RedisEnabled
	previousRetryTimes := common.RetryTimes
	previousRatios := ratio_setting.ModelRatio2JSONString()
	previousCompletions := ratio_setting.CompletionRatio2JSONString()
	previousGroups := ratio_setting.GroupRatio2JSONString()
	autoSetting := autorouter_setting.GetAutoRouterSetting()
	previousAutoSetting := *autoSetting
	strategyModels := []string{"failed-model", "available-model", "last-model"}
	strategySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var routeReq autorouter.RouteRequest
		_ = common.DecodeJson(r.Body, &routeReq)
		ordered := slices.Clone(strategyModels)
		if routeReq.Instruction.Text == "continue" && routeReq.SessionContext != nil && routeReq.SessionContext.LastTurn != nil && routeReq.SessionContext.LastTurn.Model != "" {
			prev := routeReq.SessionContext.LastTurn.Model
			ordered = append([]string{prev}, slices.DeleteFunc(ordered, func(m string) bool { return m == prev })...)
		}
		decisions := make([]autorouter.DecisionItem, 0, len(ordered))
		for _, m := range ordered {
			decisions = append(decisions, autorouter.DecisionItem{Model: m, EffortMode: autorouter.EffortModeKeepClient})
		}
		encoded, _ := common.Marshal(autorouter.RouteResponse{Decisions: decisions, TaskType: "code.build"})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(encoded)
	}))
	defer strategySrv.Close()
	autoSetting.Enabled = true
	autoSetting.Strategies = []autorouter_setting.StrategyConfig{{
		ID:       "test-strategy",
		Type:     autorouter_setting.StrategyTypeRemoteHTTP,
		Endpoint: strategySrv.URL,
	}}
	autoSetting.TrafficPolicy = autorouter_setting.TrafficPolicy{ActiveStrategy: "test-strategy"}
	database, err := gorm.Open(sqlite.Open(t.TempDir()+"/relay.db"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := database.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	require.NoError(t, database.AutoMigrate(&model.Model{}, &model.Channel{}, &model.Ability{}, &model.ChannelModelStatus{}, &model.ChannelModelCapability{}, &model.User{}, &model.UserSubscription{}, &model.SubscriptionPlan{}, &model.QuotaData{}, &model.Log{}, &model.Token{}))
	model.DB, model.LOG_DB = database, database
	common.MemoryCacheEnabled, common.RedisEnabled = true, false
	common.RetryTimes = 0
	t.Cleanup(func() {
		model.DB, model.LOG_DB = previousDB, previousLogDB
		common.MemoryCacheEnabled, common.RedisEnabled = previousCache, previousRedis
		model.InitChannelCache()
		common.RetryTimes = previousRetryTimes
		require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(previousRatios))
		require.NoError(t, ratio_setting.UpdateCompletionRatioByJSONString(previousCompletions))
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(previousGroups))
		*autoSetting = previousAutoSetting
	})
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"failed-model":1,"available-model":1,"last-model":1}`))
	require.NoError(t, ratio_setting.UpdateCompletionRatioByJSONString(`{"failed-model":1,"available-model":1,"last-model":1}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1}`))
	var requests []string
	var onRequest func(string)
	var onStream func()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, readErr := io.ReadAll(r.Body)
		assert.NoError(t, readErr)
		requests = append(requests, string(body))
		var requestModel struct {
			Model  string `json:"model"`
			Stream bool   `json:"stream"`
		}
		assert.NoError(t, common.Unmarshal(body, &requestModel))
		if onRequest != nil {
			onRequest(requestModel.Model)
		}
		if requestModel.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"id\":\"chunk\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"failed-model\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"},\"finish_reason\":null}]}\n\n")
			http.NewResponseController(w).Flush()
			if onStream != nil {
				onStream()
			}
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
			return
		}
		if requestModel.Model != "last-model" {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"ok","object":"chat.completion","created":1,"model":"last-model","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	}))
	defer upstream.Close()
	priority, weight := int64(0), uint(1)
	for id, name := range []string{"failed-model", "available-model", "last-model"} {
		channel := model.Channel{Id: id + 1, Name: name, Type: constant.ChannelTypeOpenAI, BaseURL: common.GetPointer(upstream.URL), Key: "test", Status: common.ChannelStatusEnabled, Models: name, Group: "default", Priority: &priority, Weight: &weight}
		require.NoError(t, database.Create(&channel).Error)
		require.NoError(t, channel.AddAbilities(database))
	}
	model.InitChannelCache()
	require.NoError(t, database.Create(&model.User{Id: 1, Username: "auto-retry-user", Quota: 1_000_000}).Error)
	require.NoError(t, i18n.Init())

	router := gin.New()
	router.POST("/v1/chat/completions", func(c *gin.Context) {
		common.SetContextKey(c, constant.ContextKeyUsingGroup, "default")
		common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
		common.SetContextKey(c, constant.ContextKeyUserId, 1)
		common.SetContextKey(c, constant.ContextKeyTokenId, 7301)
		c.Set("id", 1)
	}, middleware.Distribute(), func(c *gin.Context) {
		Relay(c, types.RelayFormatOpenAI)
	})
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"auto","messages":[{"role":"user","content":"hello"}]}`))
	request.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Len(t, requests, 3, "each model must be tried once even when the channel retry budget is zero")
	assert.Contains(t, requests[0], `"model":"failed-model"`)
	assert.Contains(t, requests[1], `"model":"available-model"`)
	assert.Contains(t, requests[2], `"model":"last-model"`)

	requests = nil
	response = httptest.NewRecorder()
	request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"auto","messages":[{"role":"user","content":"hello"},{"role":"assistant","content":"ok"},{"role":"user","content":"continue"}]}`))
	request.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Len(t, requests, 1, "a continuation must start with the model that actually answered the previous request")
	assert.Contains(t, requests[0], `"model":"last-model"`)

	requests = nil
	response = httptest.NewRecorder()
	request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"auto","messages":[{"role":"user","content":"exhaust all models"}]}`))
	request.Header.Set("Content-Type", "application/json")
	strategyModels = []string{"failed-model", "available-model"}
	router.ServeHTTP(response, request)
	require.Equal(t, http.StatusTooManyRequests, response.Code)
	assert.Len(t, requests, 2, "the request ends after every eligible model has failed once")

	for _, tt := range []struct {
		maxRetries   int
		wantRequests []string
	}{
		{0, []string{"failed-model"}},
		{1, []string{"failed-model", "available-model"}},
	} {
		requests = nil
		response = httptest.NewRecorder()
		request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"auto","messages":[{"role":"user","content":"retry limit `+strconv.Itoa(tt.maxRetries)+`"}]}`))
		request.Header.Set("Content-Type", "application/json")
		strategyModels = []string{"failed-model", "available-model", "last-model"}
		autoSetting.MaxRetries = tt.maxRetries
		router.ServeHTTP(response, request)
		require.Equal(t, http.StatusTooManyRequests, response.Code, "max_retries=%d", tt.maxRetries)
		require.Len(t, requests, len(tt.wantRequests), "max_retries=%d must stop before the model that would have answered", tt.maxRetries)
		for i, want := range tt.wantRequests {
			assert.Contains(t, requests[i], `"model":"`+want+`"`)
		}
	}

	requests = nil
	response = httptest.NewRecorder()
	request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"auto","messages":[{"role":"user","content":"retry limit 0"}]}`))
	request.Header.Set("Content-Type", "application/json")
	autoSetting.MaxRetries = 0
	router.ServeHTTP(response, request)
	require.Len(t, requests, 1)
	assert.Contains(t, requests[0], `"model":"available-model"`, "repeating an instruction must not route to the model it just failed on")

	t.Run("invalid client reasoning does not count against the model", func(t *testing.T) {
		require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"failed-model":1,"available-model":1,"last-model":1,"thinker-medium":1}`))
		require.NoError(t, ratio_setting.UpdateCompletionRatioByJSONString(`{"failed-model":1,"available-model":1,"last-model":1,"thinker-medium":1}`))
		thinker := model.Channel{Id: 4, Name: "thinker", Type: constant.ChannelTypeOpenAI, BaseURL: common.GetPointer(upstream.URL), Key: "test", Status: common.ChannelStatusEnabled, Models: "thinker-medium", Group: "default", Priority: &priority, Weight: &weight}
		require.NoError(t, database.Create(&thinker).Error)
		require.NoError(t, thinker.AddAbilities(database))
		model.InitChannelCache()
		strategyModels = []string{"thinker-medium", "last-model"}
		autoSetting.MaxRetries = 5

		requests = nil
		response := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"auto","reasoning":"oops","messages":[{"role":"user","content":"invalid client reasoning"}]}`))
		request.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(response, request)
		require.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
		require.Empty(t, requests, "the client's own reasoning settings are rejected before any upstream")

		requests = nil
		response = httptest.NewRecorder()
		request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"auto","messages":[{"role":"user","content":"invalid client reasoning"}]}`))
		request.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(response, request)
		require.NotEmpty(t, requests)
		assert.Contains(t, requests[0], `"model":"thinker-medium"`, "a client mistake must not take the model out of the conversation")
	})

	t.Run("native retries of a model come before the next model", func(t *testing.T) {
		common.RetryTimes = 2
		t.Cleanup(func() { common.RetryTimes = 0 })
		strategyModels = []string{"failed-model", "last-model"}
		autoSetting.MaxRetries = 5
		// failedModelFailures 429s of failed-model come before it answers.
		var models []string
		failedModelFailures := 0
		scripted := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			var sent struct {
				Model string `json:"model"`
			}
			assert.NoError(t, common.Unmarshal(body, &sent))
			models = append(models, sent.Model)
			if sent.Model == "failed-model" && failedModelFailures > 0 {
				failedModelFailures--
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"ok","object":"chat.completion","created":1,"model":"`+sent.Model+`","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
		}))
		defer scripted.Close()
		require.NoError(t, database.Model(&model.Channel{}).Where("id IN ?", []int{1, 3}).Update("base_url", scripted.URL).Error)
		model.InitChannelCache()
		t.Cleanup(func() {
			require.NoError(t, database.Model(&model.Channel{}).Where("id IN ?", []int{1, 3}).Update("base_url", upstream.URL).Error)
			model.InitChannelCache()
		})
		serve := func(content string) {
			models = nil
			response := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"auto","messages":[{"role":"user","content":"`+content+`"}]}`))
			request.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(response, request)
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		}

		failedModelFailures = 2
		serve("native retries first")
		assert.Equal(t, []string{"failed-model", "failed-model", "failed-model"}, models,
			"a model that recovers within the native retry budget keeps the request")

		failedModelFailures = 3
		serve("native budget used up")
		assert.Equal(t, []string{"failed-model", "failed-model", "failed-model", "last-model"}, models,
			"auto moves to the next model only after RetryTimes native retries")
	})

	t.Run("client cancellation stops subsequent auto retries", func(t *testing.T) {
		requests = nil
		strategyModels = []string{"failed-model", "available-model", "last-model"}
		autoSetting.MaxRetries = 5
		requestContext, cancel := context.WithCancel(context.Background())
		onRequest = func(model string) {
			if model == "failed-model" {
				cancel()
			}
		}
		defer func() { onRequest = nil }()
		response = httptest.NewRecorder()
		request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"auto","messages":[{"role":"user","content":"cancel after first attempt"}]}`)).WithContext(requestContext)
		request.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(response, request)
		assert.Len(t, requests, 1, "a cancelled caller must not be retried through the remaining auto models")
	})

	t.Run("already cancelled client starts no upstream attempt", func(t *testing.T) {
		requests = nil
		onRequest = nil
		strategyModels = []string{"failed-model", "available-model", "last-model"}
		autoSetting.MaxRetries = 5
		requestContext, cancel := context.WithCancel(context.Background())
		cancel()
		response = httptest.NewRecorder()
		request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"auto","messages":[{"role":"user","content":"already cancelled"}]}`)).WithContext(requestContext)
		request.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(response, request)
		assert.Empty(t, requests, "an already-cancelled caller must not reach any upstream")
		assert.Equal(t, 499, response.Code)
	})

	t.Run("cancelled stream does not reset channel failure streak", func(t *testing.T) {
		previousMonitor := *operation_setting.GetMonitorSetting()
		previousStreamingTimeout := constant.StreamingTimeout
		constant.StreamingTimeout = 30
		t.Cleanup(func() {
			*operation_setting.GetMonitorSetting() = previousMonitor
			constant.StreamingTimeout = previousStreamingTimeout
		})
		monitor := operation_setting.GetMonitorSetting()
		monitor.ChannelModelCircuitBreakerEnabled = true
		monitor.ChannelErrorThreshold = 0
		monitor.ChannelErrorConsecutiveThreshold = 2
		monitor.ChannelErrorStatusCodes = "400-599"
		service.ClearChannelModelFailureCounters(1, "failed-model")
		t.Cleanup(func() { service.ClearChannelModelFailureCounters(1, "failed-model") })
		assert.False(t, service.RecordChannelModelFailure(1, "failed-model"), "fixture starts with one consecutive failure")

		requests = nil
		onRequest = nil
		strategyModels = []string{"failed-model"}
		autoSetting.MaxRetries = 0
		requestContext, cancel := context.WithCancel(context.Background())
		onStream = cancel
		defer func() { onStream = nil }()
		response = httptest.NewRecorder()
		request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"auto","stream":true,"messages":[{"role":"user","content":"cancel during stream"}]}`)).WithContext(requestContext)
		request.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(response, request)

		assert.True(t, service.RecordChannelModelFailure(1, "failed-model"),
			"the pre-existing failure must remain consecutive after a client-cancelled stream")
	})
}

func TestRelayAutoRetryRefreshesModelScopedRequestState(t *testing.T) {
	t.Run("reasoning and billing", testRelayAutoRetryRefreshesModelScopedRequestState)
	t.Run("capability channel filter", testRelayAutoRetryReplacesCapabilityFilter)
}

func testRelayAutoRetryRefreshesModelScopedRequestState(t *testing.T) {
	gin.SetMode(gin.TestMode)
	disableRelayTestPerfMetrics(t)
	previousDB, previousLogDB := model.DB, model.LOG_DB
	previousCache, previousRedis := common.MemoryCacheEnabled, common.RedisEnabled
	previousRetryTimes := common.RetryTimes
	previousRatios := ratio_setting.ModelRatio2JSONString()
	previousCompletions := ratio_setting.CompletionRatio2JSONString()
	previousPrices := ratio_setting.ModelPrice2JSONString()
	previousGroups := ratio_setting.GroupRatio2JSONString()
	autoSetting := autorouter_setting.GetAutoRouterSetting()
	previousAutoSetting := *autoSetting
	gateSetting := operation_setting.GetCapabilityGateSetting()
	previousGateMode := gateSetting.Mode
	strategySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"decisions":[{"model":"auto-state-first","effort_mode":"set","effort":"medium"},{"model":"auto-state-second","effort_mode":"set","effort":"medium"},{"model":"auto-state-third","effort_mode":"set","effort":"medium"}],"task_type":"general.chat"}`)
	}))
	defer strategySrv.Close()
	autoSetting.Enabled = true
	autoSetting.Strategies = []autorouter_setting.StrategyConfig{{
		ID:              "test-strategy",
		Type:            autorouter_setting.StrategyTypeRemoteHTTP,
		Endpoint:        strategySrv.URL,
		CandidateModels: []string{"auto-state-first", "auto-state-second", "auto-state-third"},
	}}
	autoSetting.TrafficPolicy = autorouter_setting.TrafficPolicy{ActiveStrategy: "test-strategy"}
	database, err := gorm.Open(sqlite.Open(t.TempDir()+"/relay.db"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := database.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	require.NoError(t, database.AutoMigrate(&model.Model{}, &model.Channel{}, &model.Ability{}, &model.ChannelModelStatus{}, &model.ChannelModelCapability{}, &model.User{}, &model.UserSubscription{}, &model.SubscriptionPlan{}, &model.QuotaData{}, &model.Log{}, &model.Token{}))
	model.DB, model.LOG_DB = database, database
	common.MemoryCacheEnabled, common.RedisEnabled = true, false
	common.RetryTimes = 0
	gateSetting.Mode = operation_setting.CapabilityGateModeOff
	t.Cleanup(func() {
		model.DB, model.LOG_DB = previousDB, previousLogDB
		common.MemoryCacheEnabled, common.RedisEnabled = previousCache, previousRedis
		model.InitChannelCache()
		common.RetryTimes = previousRetryTimes
		require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(previousRatios))
		require.NoError(t, ratio_setting.UpdateCompletionRatioByJSONString(previousCompletions))
		require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(previousPrices))
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(previousGroups))
		*autoSetting = previousAutoSetting
		gateSetting.Mode = previousGateMode
		model.InvalidateCapabilityCache()
	})
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"auto-state-first":1,"auto-state-first-medium":1,"auto-state-second":2,"auto-state-second@effort:medium":2,"auto-state-third":4}`))
	require.NoError(t, ratio_setting.UpdateCompletionRatioByJSONString(`{"auto-state-first":1,"auto-state-second":1,"auto-state-third":1}`))
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1}`))
	var requests []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, readErr := io.ReadAll(r.Body)
		assert.NoError(t, readErr)
		requests = append(requests, string(body))
		var request relaydto.GeneralOpenAIRequest
		assert.NoError(t, common.Unmarshal(body, &request))
		if request.Model == "auto-state-first" || request.Model == "auto-state-first-medium" {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		if request.Model == "auto-state-second" && len(request.Tools) == 0 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"ok","object":"chat.completion","created":1,"model":"`+request.Model+`","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	}))
	defer upstream.Close()
	priority, weight := int64(0), uint(1)
	for id, name := range []string{"auto-state-first,auto-state-first-medium", "auto-state-second", "auto-state-third"} {
		channel := model.Channel{Id: id + 1, Name: name, Type: constant.ChannelTypeOpenAI, BaseURL: common.GetPointer(upstream.URL), Key: "test", Status: common.ChannelStatusEnabled, Models: name, Group: "default", Priority: &priority, Weight: &weight}
		require.NoError(t, database.Create(&channel).Error)
		require.NoError(t, channel.AddAbilities(database))
	}
	for id := 4; id <= 5; id++ {
		channel := model.Channel{Id: id, Name: "auto-state-first-extra", Type: constant.ChannelTypeOpenAI, BaseURL: common.GetPointer(upstream.URL), Key: "test", Status: common.ChannelStatusEnabled, Models: "auto-state-first,auto-state-first-medium", Group: "default", Priority: &priority, Weight: &weight}
		require.NoError(t, database.Create(&channel).Error)
		require.NoError(t, channel.AddAbilities(database))
	}
	require.NoError(t, database.Create(&[]model.Model{
		{ModelName: "auto-state-first", Capabilities: `{"context":{"max_input_tokens":1000},"tools":{"supported":true},"reasoning":{"supported":true,"efforts":["none","minimal","low","medium","high","xhigh"]}}`},
		{ModelName: "auto-state-second", Capabilities: `{"tools":{"supported":true},"reasoning":{"supported":true}}`},
		{ModelName: "auto-state-third", Capabilities: `{"tools":{"supported":true},"reasoning":{"supported":false}}`},
	}).Error)
	model.InitChannelCache()
	require.NoError(t, model.InitCapabilityCache())
	require.NoError(t, model.SetChannelModelCapability(4, "auto-state-first", `{"tools":{"supported":false}}`))
	require.NoError(t, model.SetChannelModelCapability(5, "auto-state-first", `{"reasoning":{"efforts":["low","medium"]}}`))
	require.NoError(t, database.Create(&model.User{Id: 1, Username: "auto-retry-state-user", Quota: 1_000_000}).Error)
	require.NoError(t, i18n.Init())

	router := gin.New()
	var billingModel, billingEffort string
	router.POST("/v1/chat/completions", func(c *gin.Context) {
		common.SetContextKey(c, constant.ContextKeyUsingGroup, "default")
		common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
		common.SetContextKey(c, constant.ContextKeyUserId, 1)
		c.Set("id", 1)
	}, middleware.Distribute(), func(c *gin.Context) {
		previousPrepare := prepareAutoRetryBilling
		prepareAutoRetryBilling = func(c *gin.Context, info *relaycommon.RelayInfo) *types.NewAPIError {
			apiErr := previousPrepare(c, info)
			billingModel = info.GetBillingModelName()
			billingEffort = info.Request.(*relaydto.GeneralOpenAIRequest).ReasoningEffort
			return apiErr
		}
		defer func() { prepareAutoRetryBilling = previousPrepare }()
		Relay(c, types.RelayFormatOpenAI)
	})
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"auto","messages":[{"role":"user","content":"auto retry request state"}],"max_tokens":16,"reasoning_effort":"high","tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}]}`))
	request.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Len(t, requests, 2)
	assert.Contains(t, requests[0], `"model":"auto-state-first"`)
	assert.Contains(t, requests[1], `"model":"auto-state-second"`)
	assert.Contains(t, requests[1], `"reasoning_effort":"medium"`)
	assert.Equal(t, "auto-state-second", billingModel)
	assert.Equal(t, "medium", billingEffort, "billing must use the same reasoning fields as the rewritten body")
}

func testRelayAutoRetryReplacesCapabilityFilter(t *testing.T) {
	gin.SetMode(gin.TestMode)
	disableRelayTestPerfMetrics(t)
	previousDB, previousLogDB := model.DB, model.LOG_DB
	previousCache, previousRedis := common.MemoryCacheEnabled, common.RedisEnabled
	previousRetryTimes := common.RetryTimes
	previousRatios := ratio_setting.ModelRatio2JSONString()
	previousCompletions := ratio_setting.CompletionRatio2JSONString()
	previousGroups := ratio_setting.GroupRatio2JSONString()
	autoSetting := autorouter_setting.GetAutoRouterSetting()
	previousAutoSetting := *autoSetting
	gateSetting := operation_setting.GetCapabilityGateSetting()
	previousGateMode := gateSetting.Mode
	strategySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"decisions":[{"model":"first","effort_mode":"keep_client"},{"model":"second","effort_mode":"keep_client"},{"model":"third","effort_mode":"keep_client"}]}`)
	}))
	defer strategySrv.Close()
	autoSetting.Enabled = true
	autoSetting.Strategies = []autorouter_setting.StrategyConfig{{
		ID:              "test-strategy",
		Type:            autorouter_setting.StrategyTypeRemoteHTTP,
		Endpoint:        strategySrv.URL,
		CandidateModels: []string{"first", "second", "third"},
	}}
	autoSetting.TrafficPolicy = autorouter_setting.TrafficPolicy{ActiveStrategy: "test-strategy"}
	database, err := gorm.Open(sqlite.Open(t.TempDir()+"/relay.db"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := database.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	require.NoError(t, database.AutoMigrate(&model.Model{}, &model.Channel{}, &model.Ability{}, &model.ChannelModelStatus{}, &model.ChannelModelCapability{}, &model.User{}, &model.UserSubscription{}, &model.SubscriptionPlan{}, &model.QuotaData{}, &model.Log{}, &model.Token{}))
	model.DB, model.LOG_DB = database, database
	common.MemoryCacheEnabled, common.RedisEnabled = true, false
	common.RetryTimes = 0
	gateSetting.Mode = operation_setting.CapabilityGateModeEnforce
	t.Cleanup(func() {
		model.DB, model.LOG_DB = previousDB, previousLogDB
		common.MemoryCacheEnabled, common.RedisEnabled = previousCache, previousRedis
		model.InitChannelCache()
		common.RetryTimes = previousRetryTimes
		require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(previousRatios))
		require.NoError(t, ratio_setting.UpdateCompletionRatioByJSONString(previousCompletions))
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(previousGroups))
		*autoSetting = previousAutoSetting
		gateSetting.Mode = previousGateMode
		model.InvalidateCapabilityCache()
	})
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"first":1,"second":1,"third":1}`))
	require.NoError(t, ratio_setting.UpdateCompletionRatioByJSONString(`{"first":1,"second":1,"third":1}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1}`))
	var requests []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, readErr := io.ReadAll(r.Body)
		assert.NoError(t, readErr)
		requests = append(requests, string(body))
		var request struct{ Model string }
		assert.NoError(t, common.Unmarshal(body, &request))
		if request.Model != "third" {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"ok","object":"chat.completion","created":1,"model":"third","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	}))
	defer upstream.Close()
	priority, weight := int64(0), uint(1)
	for id, name := range []string{"first", "second", "third", "first"} {
		channel := model.Channel{Id: id + 1, Name: name, Type: constant.ChannelTypeOpenAI, BaseURL: common.GetPointer(upstream.URL), Key: "test", Status: common.ChannelStatusEnabled, Models: name, Group: "default", Priority: &priority, Weight: &weight}
		require.NoError(t, database.Create(&channel).Error)
		require.NoError(t, channel.AddAbilities(database))
	}
	require.NoError(t, database.Create(&[]model.Model{
		{ModelName: "first", Capabilities: `{"tools":{"supported":true},"reasoning":{"supported":true}}`},
		{ModelName: "second", Capabilities: `{"tools":{"supported":true}}`},
		{ModelName: "third", Capabilities: `{"tools":{"supported":true},"reasoning":{"supported":false}}`},
	}).Error)
	model.InitChannelCache()
	require.NoError(t, model.InitCapabilityCache())
	require.NoError(t, model.SetChannelModelCapability(4, "first", `{"tools":{"supported":false}}`))
	require.NoError(t, database.Create(&model.User{Id: 1, Username: "auto-retry-capability-user", Quota: 1_000_000}).Error)
	require.NoError(t, i18n.Init())
	router := gin.New()
	router.POST("/v1/chat/completions", func(c *gin.Context) {
		common.SetContextKey(c, constant.ContextKeyUsingGroup, "default")
		common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
		common.SetContextKey(c, constant.ContextKeyUserId, 1)
		c.Set("id", 1)
	}, middleware.Distribute(), func(c *gin.Context) {
		Relay(c, types.RelayFormatOpenAI)
	})
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"auto","messages":[{"role":"user","content":"auto retry capability filter"}],"max_tokens":16,"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}]}`))
	request.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Len(t, requests, 3, "the next model must not inherit the first model's capability channel filter")
	assert.Contains(t, requests[0], `"model":"first"`)
	assert.Contains(t, requests[1], `"model":"second"`)
	assert.Contains(t, requests[2], `"model":"third"`)
	assert.NotContains(t, requests[2], "reasoning_effort")
}

func TestRelayKeepAliveDuringImagePreparation(t *testing.T) {
	settings := operation_setting.GetGeneralSetting()
	previousEnabled, previousInterval := settings.PingIntervalEnabled, settings.PingIntervalSeconds
	previousCount, previousMedia := constant.CountToken, constant.GetMediaToken
	fetchSettings := system_setting.GetFetchSetting()
	previousFetchSettings := *fetchSettings
	fetchSettings.AllowPrivateIp = true
	fetchSettings.AllowedPorts = []string{"1-65535"}
	settings.PingIntervalEnabled, settings.PingIntervalSeconds = true, 1
	constant.CountToken, constant.GetMediaToken = true, true
	t.Cleanup(func() {
		settings.PingIntervalEnabled, settings.PingIntervalSeconds = previousEnabled, previousInterval
		constant.CountToken, constant.GetMediaToken = previousCount, previousMedia
		*fetchSettings = previousFetchSettings
	})
	service.InitHttpClient()

	imageRequested := make(chan struct{})
	releaseImage := make(chan struct{})
	var releaseOnce sync.Once
	imageServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(imageRequested)
		<-releaseImage
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer imageServer.Close()
	engine := gin.New()
	engine.POST("/v1/messages", func(c *gin.Context) {
		common.SetContextKey(c, constant.ContextKeyOriginalModel, "claude-sonnet-4-20250514")
		Relay(c, types.RelayFormatClaude)
	})
	gateway := httptest.NewServer(engine)
	defer gateway.Close()
	defer releaseOnce.Do(func() { close(releaseImage) })

	body := `{"model":"claude-sonnet-4-20250514","max_tokens":16,"stream":true,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"url","url":"` + imageServer.URL + `"}}]}]}`
	client := &http.Client{Timeout: 4 * time.Second}
	response, err := client.Post(gateway.URL+"/v1/messages", "application/json", strings.NewReader(body))
	require.NoError(t, err, "the gateway must send keepalive while its image download is blocked")
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
	require.Equal(t, "text/event-stream", response.Header.Get("Content-Type"))
	reader := bufio.NewReader(response.Body)
	for range 2 {
		line, readErr := reader.ReadString('\n')
		require.NoError(t, readErr)
		require.Equal(t, ": PING\n", line)
		line, readErr = reader.ReadString('\n')
		require.NoError(t, readErr)
		require.Equal(t, "\n", line)
	}
	select {
	case <-imageRequested:
	default:
		t.Fatal("the request never reached image preparation")
	}
	releaseOnce.Do(func() { close(releaseImage) })
	remaining, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.Contains(t, string(remaining), "event: error\n")
	require.Contains(t, string(remaining), `"type":"error"`)
	require.Contains(t, string(remaining), "data: ")
}

func TestRelayKeepAliveAcrossUpstreamRetries(t *testing.T) {
	settings := operation_setting.GetGeneralSetting()
	previousEnabled, previousInterval := settings.PingIntervalEnabled, settings.PingIntervalSeconds
	settings.PingIntervalEnabled, settings.PingIntervalSeconds = true, 1
	t.Cleanup(func() {
		settings.PingIntervalEnabled, settings.PingIntervalSeconds = previousEnabled, previousInterval
	})
	service.InitHttpClient()
	var attempts atomic.Int32
	retryStarted, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		close(retryStarted)
		select {
		case <-release:
			_, _ = io.WriteString(w, "data: ok\n\n")
		case <-r.Context().Done():
		}
	}))
	defer upstream.Close()
	engine := gin.New()
	engine.POST("/v1/messages", func(c *gin.Context) {
		stop := helper.StartStreamKeepAlive(c, 10*time.Millisecond)
		defer stop()
		if !assert.NoError(t, http.NewResponseController(c.Writer).SetWriteDeadline(time.Now().Add(5*time.Second))) {
			return
		}
		info := &relaycommon.RelayInfo{IsStream: true, ChannelMeta: &relaycommon.ChannelMeta{}}
		for range 2 {
			request, err := http.NewRequestWithContext(c.Request.Context(), http.MethodPost, upstream.URL, strings.NewReader("{}"))
			if !assert.NoError(t, err) {
				return
			}
			response, err := channel.DoRequest(c, request, info)
			if !assert.NoError(t, err) {
				return
			}
			if response.StatusCode == http.StatusTooManyRequests {
				response.Body.Close()
				continue
			}
			_, _ = io.Copy(c.Writer, response.Body)
			response.Body.Close()
		}
	})
	gateway := httptest.NewServer(engine)
	defer gateway.Close()
	defer releaseOnce.Do(func() { close(release) })
	client := &http.Client{Timeout: 4 * time.Second}
	response, err := client.Post(gateway.URL+"/v1/messages", "application/json", strings.NewReader("{}"))
	require.NoError(t, err)
	defer response.Body.Close()
	select {
	case <-retryStarted:
	case <-time.After(time.Second):
		t.Fatal("the upstream retry did not start")
	}
	reader := bufio.NewReader(response.Body)
	for range 2 {
		line, readErr := reader.ReadString('\n')
		require.NoError(t, readErr)
		require.Equal(t, ": PING\n", line)
		line, readErr = reader.ReadString('\n')
		require.NoError(t, readErr)
		require.Equal(t, "\n", line)
	}
	releaseOnce.Do(func() { close(release) })
	body, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.Contains(t, string(body), "data: ok\n\n")
	require.Equal(t, int32(2), attempts.Load())
}

func TestRelayKeepAlivePreservesValidationErrors(t *testing.T) {
	settings := operation_setting.GetGeneralSetting()
	previousEnabled := settings.PingIntervalEnabled
	settings.PingIntervalEnabled = true
	t.Cleanup(func() { settings.PingIntervalEnabled = previousEnabled })
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-sonnet-4-20250514","stream":true}`))
	c.Request.Header.Set("Content-Type", "application/json")
	Relay(c, types.RelayFormatClaude)
	require.Equal(t, http.StatusBadRequest, recorder.Code)
	require.Contains(t, recorder.Header().Get("Content-Type"), "application/json")
	require.NotContains(t, recorder.Body.String(), ": PING")
}

func TestStreamKeepAlivePreservesFastHTTPFailures(t *testing.T) {
	settings := operation_setting.GetGeneralSetting()
	previousEnabled, previousInterval := settings.PingIntervalEnabled, settings.PingIntervalSeconds
	settings.PingIntervalEnabled, settings.PingIntervalSeconds = true, 60
	t.Cleanup(func() {
		settings.PingIntervalEnabled, settings.PingIntervalSeconds = previousEnabled, previousInterval
	})
	service.InitHttpClient()
	for _, status := range []int{http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusForbidden, http.StatusTooManyRequests} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"error":"request rejected"}`)
			}))
			defer upstream.Close()
			engine := gin.New()
			engine.POST("/v1/messages", func(c *gin.Context) {
				stop := helper.StartStreamKeepAlive(c, time.Minute)
				defer stop()
				request, err := http.NewRequestWithContext(c.Request.Context(), http.MethodPost, upstream.URL, strings.NewReader("{}"))
				if !assert.NoError(t, err) {
					return
				}
				info := &relaycommon.RelayInfo{IsStream: true, ChannelMeta: &relaycommon.ChannelMeta{}}
				response, err := channel.DoRequest(c, request, info)
				if !assert.NoError(t, err) {
					return
				}
				defer response.Body.Close()
				body, err := io.ReadAll(response.Body)
				if assert.NoError(t, err) {
					c.Header("Content-Type", "application/json")
					c.Data(response.StatusCode, "application/json", body)
				}
			})
			gateway := httptest.NewServer(engine)
			defer gateway.Close()
			client := &http.Client{Timeout: 4 * time.Second}
			response, err := client.Post(gateway.URL+"/v1/messages", "application/json", strings.NewReader("{}"))
			require.NoError(t, err)
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			require.NoError(t, err)
			require.Equal(t, status, response.StatusCode)
			require.Equal(t, "application/json", response.Header.Get("Content-Type"))
			require.JSONEq(t, `{"error":"request rejected"}`, string(body))
		})
	}
}

func TestRelayKeepAliveHonorsStreamSettings(t *testing.T) {
	settings := operation_setting.GetGeneralSetting()
	previousEnabled := settings.PingIntervalEnabled
	previousCount, previousMedia, previousNonStreamMedia := constant.CountToken, constant.GetMediaToken, constant.GetMediaTokenNotStream
	constant.CountToken, constant.GetMediaToken, constant.GetMediaTokenNotStream = true, true, true
	t.Cleanup(func() {
		settings.PingIntervalEnabled = previousEnabled
		constant.CountToken, constant.GetMediaToken, constant.GetMediaTokenNotStream = previousCount, previousMedia, previousNonStreamMedia
	})
	for _, test := range []struct {
		name    string
		enabled bool
		stream  bool
	}{
		{name: "ping disabled", enabled: false, stream: true},
		{name: "non-streaming", enabled: true, stream: false},
		{name: "fast streaming failure", enabled: true, stream: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			settings.PingIntervalEnabled = test.enabled
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			body := `{"model":"claude-sonnet-4-20250514","max_tokens":16,"stream":` + strconv.FormatBool(test.stream) + `,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"!"}}]}]}`
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
			c.Request.Header.Set("Content-Type", "application/json")
			common.SetContextKey(c, constant.ContextKeyOriginalModel, "claude-sonnet-4-20250514")
			Relay(c, types.RelayFormatClaude)
			require.Equal(t, http.StatusInternalServerError, recorder.Code)
			require.Contains(t, recorder.Header().Get("Content-Type"), "application/json")
			require.NotContains(t, recorder.Body.String(), ": PING")
			var response map[string]any
			require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
			require.Equal(t, "error", response["type"])
		})
	}
}

func TestRelayStreamErrorAfterKeepAlive(t *testing.T) {
	for _, format := range []types.RelayFormat{types.RelayFormatClaude, types.RelayFormatOpenAI} {
		t.Run(string(format), func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/stream", nil)
			helper.SetEventStreamHeaders(c)
			require.NoError(t, helper.PingData(c))
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, "https://provider.example")
			common.SetContextKey(c, constant.ContextKeyUpstreamRequestOrigin, "https://provider.example")
			apiError := types.NewErrorWithStatusCode(errors.New("upstream rejected input at https://provider.example/v1/messages"), types.ErrorCodeBadResponseStatusCode, http.StatusBadRequest)
			helper.StreamErrorData(c, format, apiError)
			require.Equal(t, http.StatusOK, recorder.Code)
			require.Equal(t, "text/event-stream", recorder.Header().Get("Content-Type"))
			require.Contains(t, recorder.Body.String(), "upstream rejected input")
			require.NotContains(t, recorder.Body.String(), "provider.example")
			status, ok := common.GetContextKeyType[*relaycommon.StreamStatus](c, constant.ContextKeyResponseStreamStatus)
			require.True(t, ok)
			require.True(t, status.ResponseFailed(), "stream errors must not consume the successful-request rate limit")
			require.Equal(t, http.StatusBadRequest, status.OutcomeSnapshot().ErrorStatus)
			if format == types.RelayFormatClaude {
				require.Contains(t, recorder.Body.String(), "event: error\n")
			} else {
				require.Contains(t, recorder.Body.String(), "data: [DONE]")
			}
		})
	}
}

func TestStreamKeepAliveCancellation(t *testing.T) {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	requestContext, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.Request = httptest.NewRequest(http.MethodPost, "/stream", nil).WithContext(requestContext)
	stop := helper.StartStreamKeepAlive(c, time.Hour)
	cancel()
	stopped := make(chan struct{})
	go func() {
		stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("keepalive did not stop after client cancellation")
	}
	_, err := c.Writer.WriteString("data: done\n\n")
	require.NoError(t, err)
	require.True(t, strings.HasSuffix(recorder.Body.String(), "data: done\n\n"))
}

func TestRelayClaudeStreamErrorHonorsResponseHoldAndCircuitBreaker(t *testing.T) {
	gin.SetMode(gin.TestMode)
	require.NoError(t, i18n.Init())
	disableRelayTestPerfMetrics(t)

	previousDB, previousLogDB := model.DB, model.LOG_DB
	previousCache, previousRedis := common.MemoryCacheEnabled, common.RedisEnabled
	previousRetryTimes := common.RetryTimes
	previousStreamingTimeout := constant.StreamingTimeout
	previousRefusalEnabled := operation_setting.UpstreamRefusalRetryEnabled
	previousMonitor := *operation_setting.GetMonitorSetting()
	previousRatios := ratio_setting.ModelRatio2JSONString()
	previousCompletions := ratio_setting.CompletionRatio2JSONString()
	previousGroups := ratio_setting.GroupRatio2JSONString()

	database, err := gorm.Open(sqlite.Open(t.TempDir()+"/claude_stream.db"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := database.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	require.NoError(t, database.AutoMigrate(&model.Model{}, &model.Channel{}, &model.Ability{}, &model.ChannelModelStatus{}, &model.ChannelModelCapability{}, &model.User{}, &model.UserSubscription{}, &model.SubscriptionPlan{}, &model.QuotaData{}, &model.Log{}, &model.Token{}))

	model.DB, model.LOG_DB = database, database
	common.MemoryCacheEnabled, common.RedisEnabled = true, false
	common.RetryTimes = 1
	constant.StreamingTimeout = 30
	operation_setting.UpstreamRefusalRetryEnabled = true
	t.Cleanup(func() {
		model.DB, model.LOG_DB = previousDB, previousLogDB
		common.MemoryCacheEnabled, common.RedisEnabled = previousCache, previousRedis
		model.InitChannelCache()
		common.RetryTimes = previousRetryTimes
		constant.StreamingTimeout = previousStreamingTimeout
		operation_setting.UpstreamRefusalRetryEnabled = previousRefusalEnabled
		*operation_setting.GetMonitorSetting() = previousMonitor
		require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(previousRatios))
		require.NoError(t, ratio_setting.UpdateCompletionRatioByJSONString(previousCompletions))
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(previousGroups))
	})

	const modelName = "claude-sonnet-4-5"
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"`+modelName+`":1}`))
	require.NoError(t, ratio_setting.UpdateCompletionRatioByJSONString(`{"`+modelName+`":1}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1}`))

	var firstChannelMode string
	var hitKeys []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("x-api-key")
		hitKeys = append(hitKeys, key)
		w.Header().Set("Content-Type", "text/event-stream")
		if key == "sk-ch1" {
			_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"model\":\""+modelName+"\",\"usage\":{\"input_tokens\":10,\"output_tokens\":1}}}\n\n")
			if firstChannelMode == "after_thinking" {
				_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"plan\"}}\n\n")
			}
			_, _ = io.WriteString(w, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n")
			return
		}
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_2\",\"model\":\""+modelName+"\",\"usage\":{\"input_tokens\":10,\"output_tokens\":2}}}\n\n")
		_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"recovered\"}}\n\n")
		_, _ = io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer upstream.Close()

	user := &model.User{Id: 1, Username: "u1", Group: "default", Status: common.UserStatusEnabled, Quota: 1_000_000}
	require.NoError(t, database.Create(user).Error)
	ch1 := &model.Channel{Name: "ch1", Key: "sk-ch1", Type: constant.ChannelTypeAnthropic, Status: common.ChannelStatusEnabled, Group: "default", Models: modelName, BaseURL: &upstream.URL, Priority: common.GetPointer(int64(20))}
	ch2 := &model.Channel{Name: "ch2", Key: "sk-ch2", Type: constant.ChannelTypeAnthropic, Status: common.ChannelStatusEnabled, Group: "default", Models: modelName, BaseURL: &upstream.URL, Priority: common.GetPointer(int64(10))}
	require.NoError(t, ch1.Insert())
	require.NoError(t, ch2.Insert())
	model.InitChannelCache()

	router := gin.New()
	router.POST("/v1/messages", func(c *gin.Context) {
		c.Set("id", user.Id)
		common.SetContextKey(c, constant.ContextKeyUserId, user.Id)
		common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
		common.SetContextKey(c, constant.ContextKeyUsingGroup, "default")
		common.SetContextKey(c, constant.ContextKeyUserQuota, user.Quota)
		common.SetContextKey(c, constant.ContextKeyTokenUnlimited, true)
		c.Next()
	}, middleware.Distribute(), func(c *gin.Context) {
		Relay(c, types.RelayFormatClaude)
	})

	t.Run("held message_start error discards buffer and retries backup channel", func(t *testing.T) {
		firstChannelMode = "before_output"
		hitKeys = nil
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"`+modelName+`","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, []string{"sk-ch1", "sk-ch2"}, hitKeys)
		assert.Contains(t, rec.Body.String(), "recovered")
		assert.NotContains(t, rec.Body.String(), "Overloaded")
		assert.Equal(t, 1, strings.Count(rec.Body.String(), `"type":"message_start"`), "buffered first attempt must not splice duplicate message_start")
	})

	t.Run("mid-stream error after output does not retry or reset circuit breaker streak", func(t *testing.T) {
		monitor := operation_setting.GetMonitorSetting()
		monitor.ChannelModelCircuitBreakerEnabled = true
		monitor.ChannelErrorThreshold = 0
		monitor.ChannelErrorConsecutiveThreshold = 2
		monitor.ChannelErrorStatusCodes = "400-599"
		service.ClearChannelModelFailureCounters(ch1.Id, modelName)
		t.Cleanup(func() { service.ClearChannelModelFailureCounters(ch1.Id, modelName) })
		assert.False(t, service.RecordChannelModelFailure(ch1.Id, modelName), "seed 1 prior failure")

		firstChannelMode = "after_thinking"
		hitKeys = nil
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"`+modelName+`","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, []string{"sk-ch1"}, hitKeys, "must not retry once thinking delta reached client")
		assert.Equal(t, 1, strings.Count(rec.Body.String(), `"type":"overloaded_error"`), "error frame written once")
		// Wait briefly for async gopool circuit-breaker recording in processChannelError, or verify streak was not reset.
		require.Eventually(t, func() bool {
			return model.IsChannelModelDisabled(ch1.Id, modelName)
		}, time.Second, 10*time.Millisecond, "mid-stream upstream error must trip consecutive circuit breaker instead of resetting streak")
	})
}

func TestAttemptJudgesModel(t *testing.T) {
	gaveUp := clientGiveUpWait
	for _, tt := range []struct {
		name         string
		outcome      string
		internalCode string
		autoRouted   bool
		sentContent  bool
		elapsed      time.Duration
		want         bool
	}{
		{name: "success", outcome: attemptlog.OutcomeOK, autoRouted: true, want: true},
		{name: "upstream error", outcome: attemptlog.OutcomeUpstream5xx, want: true},
		{name: "auto request rejected", outcome: attemptlog.OutcomeInvalidRequest, internalCode: "400", autoRouted: true, want: true},
		{name: "named request rejected", outcome: attemptlog.OutcomeInvalidRequest, internalCode: "400", want: false},
		{name: "named request without the model", outcome: attemptlog.OutcomeInvalidRequest, internalCode: string(types.ErrorCodeModelNotFound), want: true},
		{name: "auto client gave up before content", outcome: attemptlog.OutcomeClientCancelled, autoRouted: true, elapsed: gaveUp, want: true},
		{name: "auto client left early", outcome: attemptlog.OutcomeClientCancelled, autoRouted: true, elapsed: gaveUp - time.Second, want: false},
		{name: "auto client left after content", outcome: attemptlog.OutcomeClientCancelled, autoRouted: true, sentContent: true, elapsed: 10 * gaveUp, want: false},
		{name: "named client gave up before content", outcome: attemptlog.OutcomeClientCancelled, elapsed: 10 * gaveUp, want: false},
		{name: "context too long", outcome: attemptlog.OutcomeContextLengthExceeded, autoRouted: true, want: false},
		{name: "quota exhausted", outcome: attemptlog.OutcomeQuotaExhausted, autoRouted: true, want: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, attemptJudgesModel(tt.outcome, tt.internalCode, tt.autoRouted, tt.sentContent, tt.elapsed))
		})
	}
}
