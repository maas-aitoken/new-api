package controller

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetChannelDefaultBaseURLsUsesBuiltInDefaults(t *testing.T) {
	originalBaseURLs := constant.ChannelBaseURLs
	constant.ChannelBaseURLs = append([]string(nil), originalBaseURLs...)
	constant.ChannelBaseURLs[constant.ChannelTypeDeepSeek] = "https://deepseek.server.example"
	t.Cleanup(func() {
		constant.ChannelBaseURLs = originalBaseURLs
	})

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/channel/default_base_urls", nil)
	GetChannelDefaultBaseURLs(c)

	require.Equal(t, http.StatusOK, recorder.Code)
	var response struct {
		Success bool           `json:"success"`
		Data    map[int]string `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	require.True(t, response.Success)
	assert.Equal(t, "https://deepseek.server.example", response.Data[constant.ChannelTypeDeepSeek])
	assert.Equal(t, "https://api.openai.com", response.Data[constant.ChannelTypeOpenAI])
	assert.NotContains(t, response.Data, constant.ChannelTypeAzure)
	assert.NotContains(t, response.Data, constant.ChannelTypeNewAPI)
	assert.NotContains(t, response.Data, constant.ChannelTypeTaskPlugin)
}

func TestValidateChannelProxy(t *testing.T) {
	tests := []struct {
		name    string
		proxy   string
		wantErr bool
	}{
		{name: "empty"},
		{name: "http", proxy: "http://proxy.example:8080"},
		{name: "https", proxy: "https://proxy.example:8443"},
		{name: "socks5", proxy: "socks5://proxy.example"},
		{name: "socks5h", proxy: "socks5h://proxy.example:1080/"},
		{name: "unsupported", proxy: "ftp://proxy.example", wantErr: true},
		{name: "path", proxy: "socks5://proxy.example:1080/path", wantErr: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			setting, err := common.Marshal(dto.ChannelSettings{Proxy: test.proxy})
			require.NoError(t, err)
			channel := &model.Channel{
				Type:    constant.ChannelTypeOpenAI,
				Setting: common.GetPointer(string(setting)),
			}

			err = validateChannel(channel, false)

			if test.wantErr {
				require.ErrorContains(t, err, "invalid channel proxy")
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestValidateChannelRequiresNewAPIBaseURL(t *testing.T) {
	tests := []struct {
		name    string
		baseURL *string
		wantErr bool
	}{
		{name: "missing", wantErr: true},
		{name: "blank", baseURL: common.GetPointer("  "), wantErr: true},
		{name: "configured", baseURL: common.GetPointer("https://new-api.example")},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			channel := &model.Channel{
				Type:    constant.ChannelTypeNewAPI,
				BaseURL: test.baseURL,
			}

			err := validateChannel(channel, false)

			if test.wantErr {
				require.ErrorContains(t, err, "New API channel base URL cannot be empty")
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestNewAPIChannelRegistration(t *testing.T) {
	apiType, ok := common.ChannelType2APIType(constant.ChannelTypeNewAPI)

	require.True(t, ok)
	assert.Equal(t, constant.APITypeNewAPI, apiType)
	assert.Equal(t, "New API", constant.GetChannelTypeName(constant.ChannelTypeNewAPI))
	require.Greater(t, len(constant.ChannelBaseURLs), constant.ChannelTypeNewAPI)
	assert.Empty(t, constant.ChannelBaseURLs[constant.ChannelTypeNewAPI])
}

func TestResponsesCompactChannelSupport(t *testing.T) {
	tests := []struct {
		name        string
		channelType int
		apiType     int
		want        bool
	}{
		{name: "OpenAI", channelType: constant.ChannelTypeOpenAI, apiType: constant.APITypeOpenAI, want: true},
		{name: "Azure", channelType: constant.ChannelTypeAzure, apiType: constant.APITypeOpenAI, want: true},
		{name: "Codex", channelType: constant.ChannelTypeCodex, apiType: constant.APITypeCodex, want: true},
		{name: "Advanced Custom", channelType: constant.ChannelTypeAdvancedCustom, apiType: constant.APITypeAdvancedCustom, want: true},
		{name: "Sub2API", channelType: constant.ChannelTypeSub2API, apiType: constant.APITypeSub2API, want: true},
		{name: "New API", channelType: constant.ChannelTypeNewAPI, apiType: constant.APITypeNewAPI, want: true},
		{name: "Anthropic", channelType: constant.ChannelTypeAnthropic, apiType: constant.APITypeAnthropic, want: false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, common.SupportsResponsesCompact(test.channelType, test.apiType))
		})
	}
}

func TestMultiprotocolGatewayEndpointTypes(t *testing.T) {
	want := []constant.EndpointType{
		constant.EndpointTypeOpenAI,
		constant.EndpointTypeOpenAIResponse,
		constant.EndpointTypeOpenAIResponseCompact,
		constant.EndpointTypeAnthropic,
		constant.EndpointTypeGemini,
		constant.EndpointTypeOpenAIAlphaSearch,
	}

	assert.Equal(t, want, common.GetEndpointTypesByChannelType(constant.ChannelTypeNewAPI, "gpt-5"))
	assert.Equal(t, want, common.GetEndpointTypesByChannelType(constant.ChannelTypeSub2API, "gpt-5"))
}

func TestCopyChannelRejectsInvalidLegacyProxySettings(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	settingBytes, err := common.Marshal(dto.ChannelSettings{
		Proxy: "socks5://proxy.example/legacy-path",
	})
	require.NoError(t, err)
	setting := string(settingBytes)
	origin := &model.Channel{
		Type:    constant.ChannelTypeOpenAI,
		Name:    "legacy proxy channel",
		Key:     "test-key",
		Models:  "gpt-test",
		Group:   "default",
		Setting: &setting,
	}
	require.NoError(t, db.Create(origin).Error)

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", origin.Id)}}
	ctx.Request = httptest.NewRequest(http.MethodPost, "/api/channel/copy", nil)

	CopyChannel(ctx)

	assert.Contains(t, recorder.Body.String(), "invalid channel settings")
	var channelCount int64
	require.NoError(t, db.Model(&model.Channel{}).Count(&channelCount).Error)
	assert.Equal(t, int64(1), channelCount)
}

func TestDeleteChannelResetsProxyCacheWhenPreReadFails(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.Log{}, &model.AuditLog{}))
	service.ResetProxyClientCache()
	t.Cleanup(service.ResetProxyClientCache)

	proxyURL := "http://proxy.example:8080"
	beforeDelete, err := service.GetHttpClientWithProxy(proxyURL)
	require.NoError(t, err)

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Params = gin.Params{{Key: "id", Value: "999999"}}
	ctx.Request = httptest.NewRequest(http.MethodDelete, "/api/channel/999999", nil)

	DeleteChannel(ctx)

	assert.Contains(t, recorder.Body.String(), `"success":true`)
	afterDelete, err := service.GetHttpClientWithProxy(proxyURL)
	require.NoError(t, err)
	assert.NotSame(t, beforeDelete, afterDelete)
}

func TestDeleteChannelBatchReportsAndAuditsActualDeletedCount(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.Log{}, &model.AuditLog{}))
	channel := &model.Channel{Name: "existing", Key: "test-key"}
	require.NoError(t, db.Create(channel).Error)

	requestBody, err := common.Marshal(ChannelBatch{Ids: []int{channel.Id, 999999}})
	require.NoError(t, err)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodDelete, "/api/channel/batch", bytes.NewReader(requestBody))
	ctx.Request.Header.Set("Content-Type", "application/json")

	DeleteChannelBatch(ctx)

	var response struct {
		Success bool  `json:"success"`
		Data    int64 `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	assert.True(t, response.Success)
	assert.Equal(t, int64(1), response.Data)

	var auditLog model.AuditLog
	require.NoError(t, db.Order("id desc").First(&auditLog).Error)
	var auditData struct {
		Operation struct {
			Params map[string]any `json:"params"`
		} `json:"op"`
	}
	encodedAudit, err := common.Marshal(auditLog.Other)
	require.NoError(t, err)
	require.NoError(t, common.Unmarshal(encodedAudit, &auditData))
	assert.Equal(t, float64(1), auditData.Operation.Params["count"])
}

func TestSettleTestQuotaUsesTieredBilling(t *testing.T) {
	info := &relaycommon.RelayInfo{
		TieredBillingSnapshot: &billingexpr.BillingSnapshot{
			BillingMode:   "tiered_expr",
			ExprString:    `param("stream") == true ? tier("stream", p * 3) : tier("base", p * 2)`,
			ExprHash:      billingexpr.ExprHashString(`param("stream") == true ? tier("stream", p * 3) : tier("base", p * 2)`),
			GroupRatio:    1,
			EstimatedTier: "stream",
			QuotaPerUnit:  common.QuotaPerUnit,
			ExprVersion:   1,
		},
		BillingRequestInput: &billingexpr.RequestInput{
			Body: []byte(`{"stream":true}`),
		},
	}

	quota, result := settleTestQuota(info, types.PriceData{
		ModelRatio:      1,
		CompletionRatio: 2,
	}, &dto.Usage{
		PromptTokens: 1000,
	})

	require.Equal(t, 1500, quota)
	require.NotNil(t, result)
	require.Equal(t, "stream", result.MatchedTier)
}

func TestBuildTestLogOtherInjectsTieredInfo(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())

	info := &relaycommon.RelayInfo{
		TieredBillingSnapshot: &billingexpr.BillingSnapshot{
			BillingMode: "tiered_expr",
			ExprString:  `tier("base", p * 2)`,
		},
		ChannelMeta: &relaycommon.ChannelMeta{},
	}
	priceData := types.PriceData{
		GroupRatioInfo: types.GroupRatioInfo{GroupRatio: 1},
	}
	usage := &dto.Usage{
		PromptTokensDetails: dto.InputTokenDetails{
			CachedTokens: 12,
		},
	}

	requestRules := []billingexpr.RequestRuleTrace{{
		Cond:       `param("service_tier") == "fast"`,
		Multiplier: 2,
		Matched:    true,
	}}
	other := buildTestLogOther(ctx, info, priceData, usage, &billingexpr.TieredResult{
		MatchedTier:  "base",
		RequestRules: requestRules,
	})

	fields := other.Snapshot()
	require.Equal(t, "tiered_expr", fields["billing_mode"])
	require.Equal(t, "base", fields["matched_tier"])
	require.Equal(t, requestRules, fields["request_rules"])
	require.NotEmpty(t, fields["expr_b64"])
}

func TestResolveChannelTestUserIDUsesRequestUser(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Set("id", 2)

	userID, err := resolveChannelTestUserID(ctx)

	require.NoError(t, err)
	require.Equal(t, 2, userID)
}

func TestSelectChannelsForAutomaticTestPassiveRecoveryOnlyUsesAutoDisabled(t *testing.T) {
	channels := []*model.Channel{
		{Id: 1, Status: common.ChannelStatusEnabled},
		{Id: 2, Status: common.ChannelStatusAutoDisabled},
		{Id: 3, Status: common.ChannelStatusManuallyDisabled},
	}

	selected := selectChannelsForAutomaticTest(channels, operation_setting.ChannelTestModePassiveRecovery)

	require.Len(t, selected, 1)
	require.Equal(t, 2, selected[0].Id)
}

func TestSelectChannelsForAutomaticTestScheduledSkipsManualDisabled(t *testing.T) {
	channels := []*model.Channel{
		{Id: 1, Status: common.ChannelStatusEnabled},
		{Id: 2, Status: common.ChannelStatusAutoDisabled},
		{Id: 3, Status: common.ChannelStatusManuallyDisabled},
	}

	selected := selectChannelsForAutomaticTest(channels, operation_setting.ChannelTestModeScheduledAll)

	require.Len(t, selected, 2)
	require.Equal(t, 1, selected[0].Id)
	require.Equal(t, 2, selected[1].Id)
}

func TestSelectChannelsForAutomaticTestAutoBanOnlyUsesEligibleChannels(t *testing.T) {
	autoBanEnabled := 1
	autoBanDisabled := 0
	channels := []*model.Channel{
		{Id: 1, Status: common.ChannelStatusEnabled, AutoBan: &autoBanEnabled},
		{Id: 2, Status: common.ChannelStatusEnabled, AutoBan: &autoBanDisabled},
		{Id: 3, Status: common.ChannelStatusAutoDisabled, AutoBan: &autoBanEnabled},
		{Id: 4, Status: common.ChannelStatusManuallyDisabled, AutoBan: &autoBanEnabled},
		{Id: 5, Status: common.ChannelStatusEnabled},
	}

	selected := selectChannelsForAutomaticTest(channels, operation_setting.ChannelTestModeAutoBanOnly)

	require.Len(t, selected, 2)
	require.Equal(t, 1, selected[0].Id)
	require.Equal(t, 3, selected[1].Id)
}

func TestRunChannelTestWorkersHonorsConfiguredConcurrency(t *testing.T) {
	originalInterval := common.RequestInterval
	common.RequestInterval = 0
	t.Cleanup(func() { common.RequestInterval = originalInterval })

	channels := []*model.Channel{
		{Id: 1, Status: common.ChannelStatusEnabled},
		{Id: 2, Status: common.ChannelStatusEnabled},
		{Id: 3, Status: common.ChannelStatusEnabled},
		{Id: 4, Status: common.ChannelStatusEnabled},
	}
	started := make(chan struct{}, len(channels))
	release := make(chan struct{})
	var active atomic.Int32
	var maxActive atomic.Int32
	progress := make([]int, 0, len(channels)+1)
	summaryResult := make(chan channelTestSummary, 1)

	go func() {
		summaryResult <- runChannelTestWorkers(
			context.Background(),
			channels,
			2,
			func(_ context.Context, _ *model.Channel) channelTestSummary {
				current := active.Add(1)
				defer active.Add(-1)
				for {
					observed := maxActive.Load()
					if current <= observed || maxActive.CompareAndSwap(observed, current) {
						break
					}
				}
				started <- struct{}{}
				<-release
				return channelTestSummary{Tested: 1, Succeeded: 1}
			},
			func(processed, _ int) {
				progress = append(progress, processed)
			},
		)
	}()

	<-started
	<-started
	select {
	case <-started:
		t.Fatal("started more channel tests than the configured concurrency")
	default:
	}
	close(release)

	summary := <-summaryResult

	assert.Equal(t, int32(2), maxActive.Load())
	assert.Equal(t, channelTestSummary{Tested: 4, Succeeded: 4}, summary)
	assert.Equal(t, []int{0, 1, 2, 3, 4}, progress)
}

func TestRunChannelTestWorkersStopsAfterCancellation(t *testing.T) {
	originalInterval := common.RequestInterval
	common.RequestInterval = 0
	t.Cleanup(func() { common.RequestInterval = originalInterval })

	ctx, cancel := context.WithCancel(context.Background())
	channels := []*model.Channel{
		{Id: 1, Status: common.ChannelStatusEnabled},
		{Id: 2, Status: common.ChannelStatusEnabled},
		{Id: 3, Status: common.ChannelStatusEnabled},
		{Id: 4, Status: common.ChannelStatusEnabled},
	}
	started := make(chan struct{}, len(channels))
	progress := make([]int, 0, 1)
	summaryResult := make(chan channelTestSummary, 1)

	go func() {
		summaryResult <- runChannelTestWorkers(
			ctx,
			channels,
			2,
			func(ctx context.Context, _ *model.Channel) channelTestSummary {
				started <- struct{}{}
				<-ctx.Done()
				return channelTestSummary{Tested: 1, Succeeded: 1}
			},
			func(processed, _ int) {
				progress = append(progress, processed)
			},
		)
	}()

	<-started
	<-started
	cancel()

	summary := <-summaryResult

	select {
	case <-started:
		t.Fatal("started another channel test after cancellation")
	default:
	}
	assert.Equal(t, channelTestSummary{Tested: 2, Succeeded: 2}, summary)
	assert.Equal(t, []int{0}, progress)
}

func TestTestAllChannelsRejectsExistingActiveTask(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.SystemTask{}, &model.SystemTaskLock{}))

	existing, err := model.CreateSystemTask(model.SystemTaskTypeChannelTest, nil, nil)
	require.NoError(t, err)

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/api/channel/test", nil)

	TestAllChannels(ctx)

	require.Equal(t, http.StatusConflict, recorder.Code)
	require.Contains(t, recorder.Body.String(), existing.TaskID)
	require.Contains(t, recorder.Body.String(), "A channel test task is already running or queued")
}

func TestDisablingChannelModelCircuitBreakerRestoresRoutes(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.Option{}, &model.Log{}))
	previousSetting := *operation_setting.GetMonitorSetting()
	previousOptionMap := common.OptionMap
	common.OptionMap = map[string]string{}
	operation_setting.GetMonitorSetting().ChannelModelCircuitBreakerEnabled = true
	t.Cleanup(func() {
		*operation_setting.GetMonitorSetting() = previousSetting
		common.OptionMap = previousOptionMap
	})
	require.NoError(t, db.Create(&model.ChannelModelStatus{
		ChannelId: 1,
		Model:     "gpt-5",
		Reason:    "upstream returned 429",
	}).Error)

	response := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(response)
	ctx.Request = httptest.NewRequest(
		http.MethodPut,
		"/api/option/",
		strings.NewReader(`{"key":"monitor_setting.channel_model_circuit_breaker_enabled","value":false}`),
	)

	UpdateOption(ctx)

	require.Equal(t, http.StatusOK, response.Code)
	var payload struct {
		Success bool `json:"success"`
	}
	require.NoError(t, common.Unmarshal(response.Body.Bytes(), &payload))
	assert.True(t, payload.Success)
	assert.False(t, operation_setting.IsChannelModelCircuitBreakerEnabled())
	var count int64
	require.NoError(t, db.Model(&model.ChannelModelStatus{}).Count(&count).Error)
	assert.Zero(t, count)
}

func TestEnablingChannelModelCircuitBreakerClearsStaleRoutes(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.Option{}, &model.Log{}))
	previousSetting := *operation_setting.GetMonitorSetting()
	previousOptionMap := common.OptionMap
	common.OptionMap = map[string]string{}
	operation_setting.GetMonitorSetting().ChannelModelCircuitBreakerEnabled = false
	t.Cleanup(func() {
		*operation_setting.GetMonitorSetting() = previousSetting
		common.OptionMap = previousOptionMap
	})
	require.NoError(t, db.Create(&model.ChannelModelStatus{
		ChannelId: 1,
		Model:     "gpt-5",
		Reason:    "stale failure",
	}).Error)

	response := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(response)
	ctx.Request = httptest.NewRequest(
		http.MethodPut,
		"/api/option/",
		strings.NewReader(`{"key":"monitor_setting.channel_model_circuit_breaker_enabled","value":true}`),
	)

	UpdateOption(ctx)

	require.Equal(t, http.StatusOK, response.Code)
	var payload struct {
		Success bool `json:"success"`
	}
	require.NoError(t, common.Unmarshal(response.Body.Bytes(), &payload))
	assert.True(t, payload.Success)
	assert.True(t, operation_setting.IsChannelModelCircuitBreakerEnabled())
	var count int64
	require.NoError(t, db.Model(&model.ChannelModelStatus{}).Count(&count).Error)
	assert.Zero(t, count)
}

func TestGetChannelModelEventsFiltersQueryableHistory(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.Create(&[]model.ChannelModelEvent{
		{ChannelId: 1, ChannelName: "east", Model: "gpt-5", Event: model.ChannelModelEventDisabled, CreatedAt: 100},
		{ChannelId: 1, ChannelName: "east", Model: "gpt-5", Event: model.ChannelModelEventRecovered, CreatedAt: 200},
		{ChannelId: 2, ChannelName: "west", Model: "gpt-4", Event: model.ChannelModelEventDisabled, CreatedAt: 300},
	}).Error)

	response := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(response)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/api/channel/model-events?channel_id=1&model=gpt-5&event=recovered&start_time=150&end_time=250&p=1&page_size=20", nil)

	GetChannelModelEvents(ctx)

	require.Equal(t, http.StatusOK, response.Code)
	var payload struct {
		Success bool `json:"success"`
		Data    struct {
			Total int                       `json:"total"`
			Items []model.ChannelModelEvent `json:"items"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(response.Body.Bytes(), &payload))
	assert.True(t, payload.Success)
	assert.Equal(t, 1, payload.Data.Total)
	require.Len(t, payload.Data.Items, 1)
	assert.Equal(t, model.ChannelModelEventRecovered, payload.Data.Items[0].Event)
}

func TestUpdateOptionRejectsInvalidChannelModelRecoveryThreshold(t *testing.T) {
	response := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(response)
	ctx.Request = httptest.NewRequest(
		http.MethodPut,
		"/api/option/",
		strings.NewReader(`{"key":"monitor_setting.channel_model_recovery_success_threshold","value":0}`),
	)

	UpdateOption(ctx)

	require.Equal(t, http.StatusOK, response.Code)
	var payload struct {
		Success bool `json:"success"`
	}
	require.NoError(t, common.Unmarshal(response.Body.Bytes(), &payload))
	assert.False(t, payload.Success)
}

func TestUpdateOptionRejectsInvalidChannelErrorAlertRules(t *testing.T) {
	cases := []string{
		`[{"name":"missing-condition","threshold":1}]`,
		`[{`,
	}
	for _, value := range cases {
		body, marshalErr := common.Marshal(map[string]string{
			"key":   "monitor_setting.channel_error_alert_rules",
			"value": value,
		})
		require.NoError(t, marshalErr)
		response := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(response)
		ctx.Request = httptest.NewRequest(http.MethodPut, "/api/option/", bytes.NewReader(body))

		UpdateOption(ctx)

		require.Equal(t, http.StatusOK, response.Code)
		var payload struct {
			Success bool   `json:"success"`
			Message string `json:"message"`
		}
		require.NoError(t, common.Unmarshal(response.Body.Bytes(), &payload))
		assert.False(t, payload.Success)
		assert.NotEmpty(t, payload.Message)
	}
}

func TestUpdateOptionNormalizesChannelErrorAlertRules(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.Option{}))
	previousSetting := *operation_setting.GetMonitorSetting()
	previousOptionMap := common.OptionMap
	common.OptionMap = map[string]string{}
	t.Cleanup(func() {
		*operation_setting.GetMonitorSetting() = previousSetting
		common.OptionMap = previousOptionMap
	})
	rawValue := `[{"name":" kiro-upstream ","status_codes":"503, 429","keywords":[" Timeout "],"threshold":3}]`
	body, marshalErr := common.Marshal(map[string]string{
		"key":   "monitor_setting.channel_error_alert_rules",
		"value": rawValue,
	})
	require.NoError(t, marshalErr)
	response := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(response)
	ctx.Request = httptest.NewRequest(http.MethodPut, "/api/option/", bytes.NewReader(body))

	UpdateOption(ctx)

	require.Equal(t, http.StatusOK, response.Code)
	var payload struct {
		Success bool `json:"success"`
	}
	require.NoError(t, common.Unmarshal(response.Body.Bytes(), &payload))
	assert.True(t, payload.Success)

	expected := `[{"name":"kiro-upstream","channel_ids":null,"status_codes":"429,503","keywords":["timeout"],"window_minutes":5,"threshold":3,"consecutive_threshold":0,"action":"alert","alert_cooldown_minutes":10}]`
	assert.Equal(t, expected, operation_setting.GetMonitorSetting().ChannelErrorAlertRules)
	assert.Equal(t, expected, common.OptionMap["monitor_setting.channel_error_alert_rules"])
}

func TestChannelErrorAlertRecoveryReenablesOnlyRuleDisabledChannels(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	previousSetting := *operation_setting.GetMonitorSetting()
	previousCache := common.MemoryCacheEnabled
	t.Cleanup(func() {
		*operation_setting.GetMonitorSetting() = previousSetting
		common.MemoryCacheEnabled = previousCache
	})
	common.MemoryCacheEnabled = false
	setting := operation_setting.GetMonitorSetting()
	setting.ChannelErrorAlertRulesEnabled = true
	setting.ChannelErrorAlertRecoveryEnabled = true
	setting.ChannelErrorAlertRecoverySuccessThreshold = 2
	setting.ChannelErrorAlertRecoveryDelayMinutes = 0
	setting.ChannelErrorAlertRecoveryIntervalMinutes = 1
	setting.ChannelErrorAlertWeComBotEnabled = false

	disabledAt := common.GetTimestamp() - 600
	ruleDisabled := &model.Channel{Name: "kiro-us", Key: "k1", Type: 14, Status: common.ChannelStatusAutoDisabled, Group: "default", Models: "claude",
		OtherInfo: fmt.Sprintf(`{"status_reason":"[alert rule: kiro-429] status_code=429","status_time":%d}`, disabledAt)}
	otherDisabled := &model.Channel{Name: "openai-main", Key: "k2", Type: 1, Status: common.ChannelStatusAutoDisabled, Group: "default", Models: "gpt",
		OtherInfo: fmt.Sprintf(`{"status_reason":"channel failure rate 90%%","status_time":%d}`, disabledAt)}
	require.NoError(t, db.Create(ruleDisabled).Error)
	require.NoError(t, db.Create(otherDisabled).Error)

	var probed []int
	probe := func(_ context.Context, channel *model.Channel) (bool, string) {
		probed = append(probed, channel.Id)
		return true, ""
	}

	summary, err := runChannelErrorAlertRecoveryTask(context.Background(), probe, nil)
	require.NoError(t, err)
	assert.Equal(t, channelErrorAlertRecoverySummary{Tested: 1, Succeeded: 1}, summary)
	assert.Equal(t, []int{ruleDisabled.Id}, probed)

	// The next probe waits for the interval.
	summary, err = runChannelErrorAlertRecoveryTask(context.Background(), probe, nil)
	require.NoError(t, err)
	assert.Zero(t, summary.Tested)

	require.NoError(t, db.Model(&model.ChannelModelEvent{}).Where("channel_id = ?", ruleDisabled.Id).
		Update("created_at", common.GetTimestamp()-120).Error)
	summary, err = runChannelErrorAlertRecoveryTask(context.Background(), probe, nil)
	require.NoError(t, err)
	assert.Equal(t, channelErrorAlertRecoverySummary{Tested: 1, Succeeded: 1, Recovered: 1}, summary)

	recovered, err := model.GetChannelById(ruleDisabled.Id, true)
	require.NoError(t, err)
	assert.Equal(t, common.ChannelStatusEnabled, recovered.Status)
	untouched, err := model.GetChannelById(otherDisabled.Id, true)
	require.NoError(t, err)
	assert.Equal(t, common.ChannelStatusAutoDisabled, untouched.Status)
	events, _, err := model.GetChannelModelEvents(model.ChannelModelEventQuery{ChannelId: ruleDisabled.Id, RuleEvents: true, Limit: 20})
	require.NoError(t, err)
	require.Len(t, events, 3)
	assert.Equal(t, model.ChannelModelEventRuleChannelRecovered, events[0].Event)
	assert.Equal(t, 2, events[1].SuccessCount)
}

func TestChannelErrorAlertRecoveryRestartsCountAfterFailedProbe(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	previousSetting := *operation_setting.GetMonitorSetting()
	t.Cleanup(func() { *operation_setting.GetMonitorSetting() = previousSetting })
	setting := operation_setting.GetMonitorSetting()
	setting.ChannelErrorAlertRulesEnabled = true
	setting.ChannelErrorAlertRecoveryEnabled = true
	setting.ChannelErrorAlertRecoverySuccessThreshold = 2
	setting.ChannelErrorAlertRecoveryDelayMinutes = 0
	setting.ChannelErrorAlertRecoveryIntervalMinutes = 1

	disabledAt := common.GetTimestamp() - 600
	channel := &model.Channel{Name: "kiro-us", Key: "k1", Type: 14, Status: common.ChannelStatusAutoDisabled, Group: "default", Models: "claude",
		OtherInfo: fmt.Sprintf(`{"status_reason":"[alert rule: kiro-429] status_code=429","status_time":%d}`, disabledAt)}
	require.NoError(t, db.Create(channel).Error)
	results := []bool{true, false, true}
	probe := func(_ context.Context, _ *model.Channel) (bool, string) {
		result := results[0]
		results = results[1:]
		if result {
			return true, ""
		}
		return false, "status_code=429"
	}

	for range 3 {
		_, err := runChannelErrorAlertRecoveryTask(context.Background(), probe, nil)
		require.NoError(t, err)
		require.NoError(t, db.Model(&model.ChannelModelEvent{}).Where("channel_id = ?", channel.Id).
			Update("created_at", common.GetTimestamp()-120).Error)
	}

	loaded, err := model.GetChannelById(channel.Id, true)
	require.NoError(t, err)
	assert.Equal(t, common.ChannelStatusAutoDisabled, loaded.Status, "a failed probe restarts the success count")
	latest, err := model.GetLatestChannelRuleEvent(channel.Id)
	require.NoError(t, err)
	require.NotNil(t, latest)
	assert.Equal(t, model.ChannelModelEventRuleProbeSuccess, latest.Event)
	assert.Equal(t, 1, latest.SuccessCount)

	setting.ChannelErrorAlertRulesEnabled = false
	summary, err := runChannelErrorAlertRecoveryTask(context.Background(), probe, nil)
	require.NoError(t, err)
	assert.Zero(t, summary.Tested, "nothing is probed while alert rules are off")
}
