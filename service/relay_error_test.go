package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/autorouter"
	kitdto "github.com/QuantumNous/new-api/relaykit/dto"
	kitreasoning "github.com/QuantumNous/new-api/relaykit/relayconvert/reasoning"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/system_setting"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestShouldRetryRelayErrorHonorsChannelPinOnChannelError(t *testing.T) {
	err := types.NewError(errors.New("channel failed"), types.ErrorCodeChannelNoAvailableKey)
	for _, test := range []struct {
		name      string
		pin       *dto.ChannelPin
		wantRetry bool
	}{
		{name: "unrestricted channel error", wantRetry: true},
		{
			name: "single attempt pin suppresses channel error retry",
			pin: &dto.ChannelPin{
				ChannelId: 1, Source: dto.PinSourceToken, Rank: dto.PinRankToken, RetryMode: dto.PinRetrySingleAttempt,
			},
			wantRetry: false,
		},
		{
			name: "origin task pin permits retry on the same channel",
			pin: &dto.ChannelPin{
				ChannelId: 1, Source: dto.PinSourceOriginTask, Rank: dto.PinRankOriginTask, RetryMode: dto.PinRetrySameChannel,
			},
			wantRetry: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			if test.pin != nil {
				GetChannelConstraints(c).AddPin(*test.pin)
			}
			assert.Equal(t, test.wantRetry, ShouldRetryRelayError(c, err, 1))
		})
	}
}

func setupProcessChannelErrorAlertRuleTest(t *testing.T) *model.Channel {
	t.Helper()
	setupChannelErrorAlertRuleTest(t)
	setupChannelModelWeComBotTest(t)
	previousDB, previousType := model.DB, common.MainDatabaseType()
	previousCache, previousRedis := common.MemoryCacheEnabled, common.RedisEnabled
	previousAutoDisable, previousErrorLog := common.AutomaticDisableChannelEnabled, constant.ErrorLogEnabled
	previousNotifyLimit := constant.NotifyLimitCount
	t.Cleanup(func() {
		model.DB = previousDB
		common.SetMainDatabaseType(previousType)
		common.MemoryCacheEnabled, common.RedisEnabled = previousCache, previousRedis
		common.AutomaticDisableChannelEnabled, constant.ErrorLogEnabled = previousAutoDisable, previousErrorLog
		constant.NotifyLimitCount = previousNotifyLimit
	})
	database, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := database.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	require.NoError(t, database.AutoMigrate(&model.Channel{}, &model.Ability{}, &model.ChannelModelStatus{}, &model.ChannelModelEvent{}))
	model.DB = database
	common.SetMainDatabaseType(common.DatabaseTypeSQLite)
	common.MemoryCacheEnabled, common.RedisEnabled = false, false
	common.AutomaticDisableChannelEnabled, constant.ErrorLogEnabled = true, false
	constant.NotifyLimitCount = 10
	channel := &model.Channel{Name: "kiro-pool", Key: "fixture-key", Type: 1, Status: common.ChannelStatusEnabled, Group: "default", Models: "claude"}
	require.NoError(t, channel.Insert())
	return channel
}

func TestProcessChannelErrorAlertRuleAlertsWithoutDisablingChannelOrModel(t *testing.T) {
	channel := setupProcessChannelErrorAlertRuleTest(t)
	setting := operation_setting.GetMonitorSetting()
	setting.ChannelModelCircuitBreakerEnabled = false
	setting.ChannelErrorAlertRules = `[{"name":"region-claude","channel_ids":[` + fmt.Sprint(channel.Id) + `],"status_codes":"401","keywords":["unauthorized"],"threshold":1,"action":"alert"}]`
	notifications := make(chan channelModelWeComBotPayload, 1)
	channelModelWeComBotHTTPClient = func() *http.Client {
		return &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			var payload channelModelWeComBotPayload
			require.NoError(t, common.Unmarshal(body, &payload))
			select {
			case notifications <- payload:
			default:
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"errcode":0,"errmsg":"ok"}`)),
				Header:     make(http.Header),
			}, nil
		})}
	}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Set("original_model", "claude")
	apiErr := types.NewErrorWithStatusCode(errors.New("upstream unauthorized"), types.ErrorCodeBadResponseStatusCode, http.StatusUnauthorized)

	ProcessChannelError(c, types.ChannelError{ChannelId: channel.Id, ChannelName: channel.Name, AutoBan: true}, apiErr, nil)

	select {
	case payload := <-notifications:
		assert.Contains(t, payload.Content, "[渠道告警]")
		assert.Contains(t, payload.Content, "region-claude")
	case <-time.After(2 * time.Second):
		t.Fatal("alert notification was not delivered")
	}
	time.Sleep(100 * time.Millisecond)
	loaded, err := model.GetChannelById(channel.Id, true)
	require.NoError(t, err)
	assert.Equal(t, common.ChannelStatusEnabled, loaded.Status)
	var modelStatusCount int64
	require.NoError(t, model.DB.Model(&model.ChannelModelStatus{}).Where("channel_id = ? AND model = ?", channel.Id, "claude").Count(&modelStatusCount).Error)
	assert.Zero(t, modelStatusCount)
}

func TestProcessChannelErrorAlertAndDisableRuleDisablesWholeChannel(t *testing.T) {
	channel := setupProcessChannelErrorAlertRuleTest(t)
	operation_setting.GetMonitorSetting().ChannelErrorAlertRules = `[{"name":"pool-claude","channel_ids":[` + fmt.Sprint(channel.Id) + `],"status_codes":"401","threshold":1,"action":"alert_and_disable"}]`
	notifications := make(chan channelModelWeComBotPayload, 1)
	channelModelWeComBotHTTPClient = func() *http.Client {
		return &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			var payload channelModelWeComBotPayload
			require.NoError(t, common.Unmarshal(body, &payload))
			select {
			case notifications <- payload:
			default:
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"errcode":0,"errmsg":"ok"}`)),
				Header:     make(http.Header),
			}, nil
		})}
	}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Set("original_model", "claude")
	apiErr := types.NewErrorWithStatusCode(errors.New("upstream unauthorized"), types.ErrorCodeBadResponseStatusCode, http.StatusUnauthorized)

	ProcessChannelError(c, types.ChannelError{ChannelId: channel.Id, ChannelName: channel.Name, AutoBan: true}, apiErr, nil)

	select {
	case payload := <-notifications:
		assert.Contains(t, payload.Content, "[渠道禁用]")
		assert.Contains(t, payload.Content, "规则：pool-claude")
	case <-time.After(2 * time.Second):
		t.Fatal("channel error alert circuit-break notification was not delivered")
	}
	require.Eventually(t, func() bool {
		loaded, err := model.GetChannelById(channel.Id, true)
		return err == nil && loaded.Status == common.ChannelStatusAutoDisabled
	}, 2*time.Second, 10*time.Millisecond)
	loaded, err := model.GetChannelById(channel.Id, true)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(loaded.GetOtherInfo()["status_reason"].(string), "[alert rule: pool-claude] "))
	var modelStatusCount int64
	require.NoError(t, model.DB.Model(&model.ChannelModelStatus{}).Where("channel_id = ?", channel.Id).Count(&modelStatusCount).Error)
	assert.Zero(t, modelStatusCount)
	require.Eventually(t, func() bool {
		events, _, err := model.GetChannelModelEvents(model.ChannelModelEventQuery{ChannelId: channel.Id, RuleEvents: true, Limit: 20})
		return err == nil && len(events) == 1 && events[0].Event == model.ChannelModelEventRuleChannelDisabled &&
			strings.HasPrefix(events[0].Reason, "[pool-claude] ")
	}, 2*time.Second, 10*time.Millisecond)
}

func TestProcessChannelErrorMasksDisableReasonAndNotification(t *testing.T) {
	previousDB, previousType := model.DB, common.MainDatabaseType()
	previousCache, previousRedis := common.MemoryCacheEnabled, common.RedisEnabled
	previousAutoDisable, previousErrorLog := common.AutomaticDisableChannelEnabled, constant.ErrorLogEnabled
	previousNotifyLimit := constant.NotifyLimitCount
	previousClient, previousWorker := httpClient, system_setting.WorkerUrl
	fetch := system_setting.GetFetchSetting()
	previousFetch := *fetch
	t.Cleanup(func() {
		model.DB = previousDB
		common.SetMainDatabaseType(previousType)
		common.MemoryCacheEnabled, common.RedisEnabled = previousCache, previousRedis
		common.AutomaticDisableChannelEnabled, constant.ErrorLogEnabled = previousAutoDisable, previousErrorLog
		constant.NotifyLimitCount = previousNotifyLimit
		httpClient, system_setting.WorkerUrl = previousClient, previousWorker
		*fetch = previousFetch
	})
	database, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := database.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	require.NoError(t, database.AutoMigrate(&model.Channel{}, &model.Ability{}, &model.User{}))
	model.DB = database
	common.SetMainDatabaseType(common.DatabaseTypeSQLite)
	common.MemoryCacheEnabled, common.RedisEnabled = false, false
	common.AutomaticDisableChannelEnabled, constant.ErrorLogEnabled = true, false
	constant.NotifyLimitCount = 10
	channel := &model.Channel{Name: "relay-review", Key: "fixture-key", Type: 1, Status: common.ChannelStatusEnabled, Group: "default", Models: "test-model"}
	require.NoError(t, channel.Insert())
	notifications := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		notifications <- body
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	httpClient, system_setting.WorkerUrl = server.Client(), ""
	fetch.EnableSSRFProtection = false
	settings, err := common.Marshal(kitdto.UserSetting{NotifyType: kitdto.NotifyTypeWebhook, WebhookUrl: server.URL})
	require.NoError(t, err)
	root := &model.User{Username: "notification-test-root", Role: common.RoleRootUser, Status: common.UserStatusEnabled, Setting: string(settings)}
	require.NoError(t, database.Create(root).Error)
	notifyKey := fmt.Sprintf("%d:%s:%s", root.Id, formatNotifyType(channel.Id, common.ChannelStatusAutoDisabled), time.Now().Format("2006010215"))
	notifyLimitStore.Delete(notifyKey)
	t.Cleanup(func() { notifyLimitStore.Delete(notifyKey) })
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, "https://private.example.com")
	apiErr := types.NewErrorWithStatusCode(errors.New("upstream https://private.example.com/path?token=review-token api_key:review-secret"), types.ErrorCodeChannelNoAvailableKey, http.StatusUnauthorized)
	ProcessChannelError(c, types.ChannelError{ChannelId: channel.Id, ChannelName: channel.Name, AutoBan: true}, apiErr, nil)
	var notification WebhookPayload
	select {
	case payload := <-notifications:
		require.NoError(t, common.Unmarshal(payload, &notification))
	case <-time.After(5 * time.Second):
		t.Fatal("automatic channel-disable notification was not delivered")
	}
	loaded, err := model.GetChannelById(channel.Id, true)
	require.NoError(t, err)
	assert.Equal(t, common.ChannelStatusAutoDisabled, loaded.Status)
	wantReason := "status_code=401, upstream https://***.com/***?token=*** api_key:***"
	assert.Equal(t, wantReason, loaded.GetOtherInfo()["status_reason"])
	assert.Contains(t, notification.Content, wantReason)
	assert.NotContains(t, notification.Content, "review-token")
	assert.NotContains(t, notification.Content, "review-secret")
	assert.Equal(t, http.StatusUnauthorized, apiErr.StatusCode)
}

// Only addresses the admin configured are masked: a channel on the base URL
// new-api presets reaches a public official endpoint, and so do adaptors that
// build official endpoints themselves.
func TestUpstreamAddressesMaskOnlyConfiguredAddresses(t *testing.T) {
	for _, tc := range []struct {
		name        string
		channelType int
		baseURL     string
		origin      string
		proxyEnv    string
		message     string
		want        string
	}{
		{
			name:        "preset base URL stays readable",
			channelType: constant.ChannelTypeAnthropic,
			baseURL:     "https://api.anthropic.com",
			origin:      "https://api.anthropic.com",
			message:     "request to https://api.anthropic.com/v1/messages failed, see https://platform.claude.com/docs/en/build-with-claude/task-budgets",
			want:        "request to https://api.anthropic.com/v1/messages failed, see https://platform.claude.com/docs/en/build-with-claude/task-budgets",
		},
		{
			name:        "official endpoint built by the adaptor stays readable",
			channelType: constant.ChannelTypeVertexAi,
			origin:      "https://us-central1-aiplatform.googleapis.com",
			message:     "request to https://us-central1-aiplatform.googleapis.com/v1/projects failed",
			want:        "request to https://us-central1-aiplatform.googleapis.com/v1/projects failed",
		},
		{
			name:        "configured base URL is masked",
			channelType: constant.ChannelTypeOpenAI,
			baseURL:     "https://relay.private.example",
			origin:      "https://relay.private.example",
			message:     "request to https://relay.private.example/v1/chat/completions failed",
			want:        "request to https://***.example/***/***/*** failed",
		},
		{
			name:        "absolute Advanced Custom route is masked",
			channelType: constant.ChannelTypeAdvancedCustom,
			origin:      "https://route.private.example",
			message:     "dial tcp: lookup route.private.example: no such host",
			want:        "dial tcp: lookup ***.***.example: no such host",
		},
		{
			name:        "environment proxy is masked on a preset channel",
			channelType: constant.ChannelTypeAnthropic,
			baseURL:     "https://api.anthropic.com",
			proxyEnv:    "http://egress.private.invalid:8080",
			message:     "proxyconnect tcp: dial tcp: lookup egress.private.invalid: no such host",
			want:        "proxyconnect tcp: dial tcp: lookup ***.***.invalid: no such host",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HTTPS_PROXY", tc.proxyEnv)
			t.Setenv("HTTP_PROXY", "")
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			common.SetContextKey(c, constant.ContextKeyChannelType, tc.channelType)
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, tc.baseURL)
			common.SetContextKey(c, constant.ContextKeyUpstreamRequestOrigin, tc.origin)
			apiErr := types.NewErrorWithStatusCode(errors.New(tc.message), types.ErrorCodeBadResponseStatusCode, http.StatusBadGateway)

			assert.Equal(t, tc.want, apiErr.ToOpenAIError(common.UpstreamAddresses(c)...).Message)
		})
	}
}

func TestDecideRelayRetryReasons(t *testing.T) {
	upstream := func(status int) *types.NewAPIError {
		return types.NewOpenAIError(errors.New("upstream"), types.ErrorCodeBadResponseStatusCode, status)
	}
	for _, tc := range []struct {
		name    string
		err     *types.NewAPIError
		retries int
		setup   func(*gin.Context)
		want    PolicyDecision
	}{
		{name: "retry status matched", err: upstream(http.StatusTooManyRequests), retries: 1, want: PolicyDecision{Action: "retry", Reason: "retry_status_matched", Source: "global"}},
		{name: "status outside retry rules", err: upstream(http.StatusBadRequest), retries: 1, want: PolicyDecision{Action: "stop", Reason: "status_not_retryable", Source: "global"}},
		{name: "attempt budget exhausted", err: upstream(http.StatusTooManyRequests), retries: 0, want: PolicyDecision{Action: "stop", Reason: "attempt_budget_exhausted", Source: "global"}},
		{name: "always skipped status", err: upstream(http.StatusGatewayTimeout), retries: 1, want: PolicyDecision{Action: "stop", Reason: "system_retry_exclusion", Source: "system"}},
		{name: "success status never retries", err: upstream(http.StatusOK), retries: 1, want: PolicyDecision{Action: "stop", Reason: "system_retry_exclusion", Source: "system"}},
		{name: "skip retry error", err: types.NewErrorWithStatusCode(errors.New("local"), types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry()), retries: 1, want: PolicyDecision{Action: "stop", Reason: "non_retryable_error", Source: "system"}},
		{name: "client context cancelled", err: upstream(http.StatusInternalServerError), retries: 3, setup: func(c *gin.Context) {
			requestContext, cancel := context.WithCancel(context.Background())
			cancel()
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(requestContext)
		}, want: PolicyDecision{Action: "stop", Reason: "client_cancelled", Source: "client"}},
		{name: "structured client cancellation", err: types.NewErrorWithStatusCode(errors.New("client request cancelled"), types.ErrorCode("client_cancelled"), 499), retries: 3, want: PolicyDecision{Action: "stop", Reason: "client_cancelled", Source: "client"}},
		{name: "channel error retries without budget", err: types.NewError(errors.New("no key"), types.ErrorCodeChannelNoAvailableKey), retries: 0, want: PolicyDecision{Action: "retry", Reason: "channel_error", Source: "system"}},
		{name: "single attempt pin", err: upstream(http.StatusTooManyRequests), retries: 1, setup: func(c *gin.Context) {
			GetChannelConstraints(c).AddPin(dto.ChannelPin{ChannelId: 1, Source: dto.PinSourceToken, Rank: dto.PinRankToken, RetryMode: dto.PinRetrySingleAttempt})
		}, want: PolicyDecision{Action: "stop", Reason: "pinned_channel", Source: "channel_constraint"}},
		{name: "strict session", err: upstream(http.StatusTooManyRequests), retries: 1, setup: func(c *gin.Context) {
			c.Set(ginKeyChannelAffinitySkipRetry, true)
			RequestPolicy(c).SessionModeSource = "global"
		}, want: PolicyDecision{Action: "stop", Reason: "strict_session", Source: "global"}},
		{name: "auto keeps the native decision for its model", err: upstream(http.StatusBadRequest), retries: 1, setup: func(c *gin.Context) {
			common.SetContextKey(c, constant.ContextKeyAutoRouted, true)
		}, want: PolicyDecision{Action: "stop", Reason: "status_not_retryable", Source: "global"}},
		{name: "nil error", retries: 1, want: PolicyDecision{Action: "stop", Reason: "request_completed", Source: "system"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			if tc.setup != nil {
				tc.setup(c)
			}
			decision := DecideRelayRetry(c, tc.err, tc.retries)
			assert.Equal(t, tc.want, decision)
			assert.Equal(t, tc.want.Action == "retry", ShouldRetryRelayError(c, tc.err, tc.retries))
		})
	}
}

func TestAutoNextModelDecisionMovesOnOnlyWhenNativeGivesUpOnTheModel(t *testing.T) {
	upstream := func(status int) *types.NewAPIError {
		return types.NewOpenAIError(errors.New("upstream"), types.ErrorCodeBadResponseStatusCode, status)
	}
	local := types.NewErrorWithStatusCode(errors.New("local"), types.ErrorCodeInvalidRequest, http.StatusBadRequest)
	next := PolicyDecision{Action: "retry", Reason: "auto_next_model", Source: "auto"}
	for _, tc := range []struct {
		name   string
		err    *types.NewAPIError
		native PolicyDecision
		want   PolicyDecision
		moves  bool
	}{
		{name: "a native retry stays on the model", err: upstream(http.StatusInternalServerError),
			native: PolicyDecision{Action: "retry", Reason: "retry_status_matched", Source: "global"},
			want:   PolicyDecision{Action: "retry", Reason: "retry_status_matched", Source: "global"}},
		{name: "a channel error stays on the model", err: types.NewError(errors.New("no key"), types.ErrorCodeChannelNoAvailableKey),
			native: PolicyDecision{Action: "retry", Reason: "channel_error", Source: "system"},
			want:   PolicyDecision{Action: "retry", Reason: "channel_error", Source: "system"}},
		{name: "the model's attempt budget is used up", err: upstream(http.StatusInternalServerError),
			native: PolicyDecision{Action: "stop", Reason: "attempt_budget_exhausted", Source: "global"}, want: next, moves: true},
		{name: "a strict session pins the failed channel", err: upstream(http.StatusTooManyRequests),
			native: PolicyDecision{Action: "stop", Reason: "strict_session", Source: "session_rule"}, want: next, moves: true},
		{name: "the upstream rejects the request", err: upstream(http.StatusBadRequest),
			native: PolicyDecision{Action: "stop", Reason: "status_not_retryable", Source: "global"}, want: next, moves: true},
		{name: "a refusal moves on at once", err: types.NewOpenAIError(errors.New("refused"), types.ErrorCodeUpstreamRefusal, http.StatusBadRequest),
			native: PolicyDecision{Action: "retry", Reason: "upstream_refusal", Source: "global"}, want: next, moves: true},
		{name: "a local rejection stops", err: local,
			native: PolicyDecision{Action: "stop", Reason: "status_not_retryable", Source: "global"},
			want:   PolicyDecision{Action: "stop", Reason: "status_not_retryable", Source: "global"}},
		{name: "a started response stops", err: upstream(http.StatusInternalServerError),
			native: PolicyDecision{Action: "stop", Reason: "response_started", Source: "system"},
			want:   PolicyDecision{Action: "stop", Reason: "response_started", Source: "system"}},
		{name: "a cancelled client stops", err: upstream(http.StatusInternalServerError),
			native: PolicyDecision{Action: "stop", Reason: "client_cancelled", Source: "client"},
			want:   PolicyDecision{Action: "stop", Reason: "client_cancelled", Source: "client"}},
		{name: "a gateway timeout stops", err: upstream(http.StatusGatewayTimeout),
			native: PolicyDecision{Action: "stop", Reason: "system_retry_exclusion", Source: "system"},
			want:   PolicyDecision{Action: "stop", Reason: "system_retry_exclusion", Source: "system"}},
		{name: "a channel that cannot convert the request moves on",
			err:    types.NewError(errors.New("not available"), types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry()),
			native: PolicyDecision{Action: "stop", Reason: "non_retryable_error", Source: "system"}, want: next, moves: true},
		{name: "invalid client reasoning settings stop",
			err:    types.NewErrorWithStatusCode(kitreasoning.AsClientError(errors.New("conflict")), types.ErrorCodeConvertRequestFailed, http.StatusBadRequest, types.ErrOptionWithSkipRetry()),
			native: PolicyDecision{Action: "stop", Reason: "non_retryable_error", Source: "system"},
			want:   PolicyDecision{Action: "stop", Reason: "non_retryable_error", Source: "system"}},
		{name: "an unreadable request body stops",
			err:    types.NewErrorWithStatusCode(errors.New("bad body"), types.ErrorCodeReadRequestBodyFailed, http.StatusBadRequest, types.ErrOptionWithSkipRetry()),
			native: PolicyDecision{Action: "stop", Reason: "non_retryable_error", Source: "system"},
			want:   PolicyDecision{Action: "stop", Reason: "non_retryable_error", Source: "system"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decision, moves := AutoNextModelDecision(tc.err, tc.native)
			assert.Equal(t, tc.want, decision)
			assert.Equal(t, tc.moves, moves)
		})
	}
}

func TestClientCancellationIsNeutralForChannelHealth(t *testing.T) {
	previousRedis, previousErrorLog := common.RedisEnabled, constant.ErrorLogEnabled
	previousMonitor := *operation_setting.GetMonitorSetting()
	t.Cleanup(func() {
		common.RedisEnabled, constant.ErrorLogEnabled = previousRedis, previousErrorLog
		*operation_setting.GetMonitorSetting() = previousMonitor
	})
	common.RedisEnabled, constant.ErrorLogEnabled = false, false
	monitor := operation_setting.GetMonitorSetting()
	monitor.ChannelModelCircuitBreakerEnabled = true
	monitor.ChannelErrorThreshold = 10
	monitor.ChannelErrorConsecutiveThreshold = 10
	monitor.ChannelErrorStatusCodes = "400-599"

	key := channelModelFailureKey{channelID: 73, modelName: "test-model"}
	channelFailureStates.Lock()
	previousState, hadPreviousState := channelFailureStates.values[key]
	channelFailureStates.values[key] = channelFailureState{failureTimes: []time.Time{time.Now()}, consecutiveCount: 2}
	channelFailureStates.Unlock()
	t.Cleanup(func() {
		channelFailureStates.Lock()
		if hadPreviousState {
			channelFailureStates.values[key] = previousState
		} else {
			delete(channelFailureStates.values, key)
		}
		channelFailureStates.Unlock()
	})

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Set("original_model", key.modelName)
	channelErr := types.ChannelError{ChannelId: key.channelID, ChannelName: "cancel-test", AutoBan: true}
	ProcessChannelError(c, channelErr, types.NewErrorWithStatusCode(context.Canceled, types.ErrorCode("client_cancelled"), 499), nil)
	ProcessChannelError(c, channelErr, types.NewErrorWithStatusCode(context.Canceled, types.ErrorCodeDoRequestFailed, http.StatusInternalServerError), nil)

	channelFailureStates.Lock()
	state := channelFailureStates.values[key]
	channelFailureStates.Unlock()
	assert.Len(t, state.failureTimes, 1, "client cancellation must not increment provider failures")
	assert.Equal(t, 2, state.consecutiveCount, "client cancellation must not reset or advance the failure streak")
}

func TestRecordPolicyFailureAttributesClientCancellation(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	apiErr := types.NewErrorWithStatusCode(context.Canceled, types.ErrorCode("client_cancelled"), 499)
	decision := PolicyDecision{Action: "stop", Reason: "client_cancelled", Source: "client"}
	RecordPolicyFailure(c, 73, apiErr, decision)

	events := RequestPolicy(c).Events()
	require.GreaterOrEqual(t, len(events), 2)
	failure := events[len(events)-2]
	assert.Equal(t, "client", failure.ErrorSource)
	assert.Equal(t, "client_cancelled", failure.Decision.Reason)
	assert.Equal(t, decision, events[len(events)-1].Decision)
}

// 上游拒答时重试只在开关打开时生效；拒答是 400，靠状态码规则重试不了。
// 拒答不触发渠道禁用和渠道×模型熔断，哪怕上游原文里带着禁用关键词。
func TestUpstreamRefusalRetryAndChannelHealth(t *testing.T) {
	previousEnabled, previousAutoDisable := operation_setting.UpstreamRefusalRetryEnabled, common.AutomaticDisableChannelEnabled
	previousAutoOnly := operation_setting.UpstreamRefusalRetryAutoOnly
	previousKeywords, previousMonitor := operation_setting.AutomaticDisableKeywords, *operation_setting.GetMonitorSetting()
	t.Cleanup(func() {
		operation_setting.UpstreamRefusalRetryEnabled, common.AutomaticDisableChannelEnabled = previousEnabled, previousAutoDisable
		operation_setting.UpstreamRefusalRetryAutoOnly = previousAutoOnly
		operation_setting.AutomaticDisableKeywords, *operation_setting.GetMonitorSetting() = previousKeywords, previousMonitor
	})
	refusal := types.NewOpenAIError(errors.New("The upstream model refused to answer: permission denied"), types.ErrorCodeUpstreamRefusal, http.StatusBadRequest)
	azureFilter := types.WithOpenAIError(types.OpenAIError{Message: "The response was filtered", Code: "content_filter"}, http.StatusBadRequest)
	promptBlocked := types.NewOpenAIError(errors.New("request blocked by Gemini API: SAFETY"), types.ErrorCodePromptBlocked, http.StatusBadRequest)
	retryRefusal := PolicyDecision{Action: "retry", Reason: "upstream_refusal", Source: "global"}
	stopNotRetryable := PolicyDecision{Action: "stop", Reason: "status_not_retryable", Source: "global"}
	for _, tc := range []struct {
		name     string
		enabled  bool
		autoOnly bool
		auto     bool
		err      *types.NewAPIError
		retries  int
		want     PolicyDecision
	}{
		{name: "withheld refusal retries", enabled: true, err: refusal, retries: 1, want: retryRefusal},
		{name: "azure content_filter error retries", enabled: true, err: azureFilter, retries: 1, want: retryRefusal},
		{name: "gemini prompt_blocked error retries", enabled: true, err: promptBlocked, retries: 1, want: retryRefusal},
		{name: "budget still applies", enabled: true, err: refusal, retries: 0, want: PolicyDecision{Action: "stop", Reason: "attempt_budget_exhausted", Source: "global"}},
		{name: "switch off keeps 400 not retryable", enabled: false, err: azureFilter, retries: 1, want: stopNotRetryable},
		{name: "auto only keeps auto requests retrying", enabled: true, autoOnly: true, auto: true, err: azureFilter, retries: 1, want: retryRefusal},
		{name: "auto only leaves locked requests alone", enabled: true, autoOnly: true, err: azureFilter, retries: 1, want: stopNotRetryable},
		{name: "auto only does not touch other retry rules", enabled: true, autoOnly: true, err: types.NewOpenAIError(errors.New("overloaded"), types.ErrorCodeBadResponseStatusCode, http.StatusTooManyRequests), retries: 1, want: PolicyDecision{Action: "retry", Reason: "retry_status_matched", Source: "global"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			operation_setting.UpstreamRefusalRetryEnabled = tc.enabled
			operation_setting.UpstreamRefusalRetryAutoOnly = tc.autoOnly
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			common.SetContextKey(c, constant.ContextKeyAutoRouted, tc.auto)
			assert.Equal(t, tc.want, DecideRelayRetry(c, tc.err, tc.retries))
			assert.Equal(t, tc.enabled && (!tc.autoOnly || tc.auto), RefusalRetryApplies(c))
		})
	}

	common.AutomaticDisableChannelEnabled = true
	operation_setting.AutomaticDisableKeywordsFromString("permission denied")
	monitor := operation_setting.GetMonitorSetting()
	monitor.ChannelModelCircuitBreakerEnabled, monitor.ChannelErrorThreshold, monitor.ChannelErrorStatusCodes = true, 1, "400-599"
	assert.False(t, ShouldDisableChannel(refusal), "a refusal is a content problem, not a broken channel")
	assert.False(t, IsChannelModelFailureMatch(refusal))
	assert.True(t, ShouldDisableChannel(types.NewOpenAIError(errors.New("permission denied"), types.ErrorCodeBadResponseStatusCode, http.StatusBadRequest)), "the keyword rule itself still works")
}

// auto 的决策过程在成功和失败的请求日志里都要有，失败的请求最需要知道它选了什么。
func TestAutoRouterDecisionReachesLogAdminInfo(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	result := &autorouter.Result{
		ResolvedModel: "sonnet-m",
		Route:         autorouter.Route{Profile: "code.build", Model: "sonnet-m", Effort: "xhigh"},
		Source:        autorouter.SourceJev,
		Preference:    autorouter.PreferenceBalanced,
		Pick:          &autorouter.Pick{Chosen: "sonnet-m", Dimensions: autorouter.DimensionWeights{Cost: 0.07}},
		EffortAction:  autorouter.EffortSet, AppliedEffort: "high",
	}
	c.Set(ginKeyAutoRouterResult, result)

	other := model.NewLogOther()
	AppendRelayLogAdminInfo(c, nil, other)
	assert.Same(t, result, other.Snapshot()["admin_info"].(map[string]any)["auto_router"])

	plain, _ := gin.CreateTestContext(httptest.NewRecorder())
	untouched := model.NewLogOther()
	AppendRelayLogAdminInfo(plain, nil, untouched)
	assert.NotContains(t, untouched.Snapshot()["admin_info"], "auto_router", "没经过 auto 的请求不带这个字段")
}

func TestRequestPolicyEventsReachLogAdminInfo(t *testing.T) {
	previousAutoDisable := common.AutomaticDisableChannelEnabled
	common.AutomaticDisableChannelEnabled = true
	t.Cleanup(func() { common.AutomaticDisableChannelEnabled = previousAutoDisable })
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	c.Set("auto_ban", true)
	c.Set("channel_id", 7)
	state := RequestPolicy(c)
	state.BeginAttempt(&model.Channel{Id: 7}, "default")
	apiErr := types.NewOpenAIError(errors.New("invalid credential"), types.ErrorCodeBadResponseStatusCode, http.StatusUnauthorized)
	RecordPolicyFailure(c, 7, apiErr, DecideRelayRetry(c, apiErr, 0))

	failed := model.NewLogOther()
	AppendRelayLogAdminInfo(c, nil, failed)
	events, ok := failed.Snapshot()["admin_info"].(map[string]any)["request_policy"].([]PolicyEvent)
	require.True(t, ok, "a failed relay exposes its decision events to administrators")
	require.Len(t, events, 3)
	assert.Equal(t, PolicyDecision{Action: "attempt", Reason: "channel_selected", Source: "routing"}, events[0].Decision)
	assert.Equal(t, "default", events[0].Group)
	assert.Equal(t, PolicyDecision{Action: "failure", Reason: "upstream_failure", Source: "upstream"}, events[1].Decision)
	assert.Equal(t, http.StatusUnauthorized, events[1].Status)
	assert.Equal(t, PolicyDecision{Action: "stop", Reason: "attempt_budget_exhausted", Source: "global"}, events[2].Decision)
	assert.Equal(t, "channel_disable_requested", events[2].Health, "the health entry follows the automatic disable rules")
	common.SetContextKey(c, constant.ContextKeyChannelIsMultiKey, true)
	RecordPolicyFailure(c, 7, apiErr, DecideRelayRetry(c, apiErr, 0))
	assert.Equal(t, "key_disable_requested", state.Events()[4].Health)

	state.BeginAttempt(&model.Channel{Id: 8}, "default")
	c.Set("channel_id", 8)
	MarkRequestPolicySuccess(c, nil)
	MarkRequestPolicySuccess(c, nil)
	succeeded := model.NewLogOther()
	AppendRelayLogAdminInfo(c, nil, succeeded)
	events, ok = succeeded.Snapshot()["admin_info"].(map[string]any)["request_policy"].([]PolicyEvent)
	require.True(t, ok, "a successful relay exposes its decision events to administrators")
	require.Len(t, events, 7, "the outcome is recorded once")
	assert.Equal(t, PolicyDecision{Action: "success", Reason: "request_completed", Source: "upstream"}, events[6].Decision)
	assert.Equal(t, 8, events[6].ChannelID)
	assert.Equal(t, 2, events[6].Attempt)
	assert.True(t, state.Successful)

	untouched, _ := gin.CreateTestContext(httptest.NewRecorder())
	other := model.NewLogOther()
	AppendRelayLogAdminInfo(untouched, nil, other)
	assert.NotContains(t, other.Snapshot()["admin_info"], "request_policy", "requests without decisions do not carry an empty record")
}

func TestProcessChannelErrorIgnoresAlertRulesWhenSwitchIsOff(t *testing.T) {
	channel := setupProcessChannelErrorAlertRuleTest(t)
	setting := operation_setting.GetMonitorSetting()
	setting.ChannelErrorAlertRulesEnabled = false
	setting.ChannelModelCircuitBreakerEnabled = false
	// A matching alert-only rule would normally suppress the whole-channel
	// auto-disable; with the switch off the original 401 auto-disable applies.
	setting.ChannelErrorAlertRules = `[{"name":"region-claude","channel_ids":[` + fmt.Sprint(channel.Id) + `],"status_codes":"401","threshold":1,"action":"alert"}]`
	var sent atomic.Int32
	channelModelWeComBotHTTPClient = func() *http.Client {
		return &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			sent.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"errcode":0,"errmsg":"ok"}`)),
				Header:     make(http.Header),
			}, nil
		})}
	}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Set("original_model", "claude")
	apiErr := types.NewErrorWithStatusCode(errors.New("upstream unauthorized"), types.ErrorCodeBadResponseStatusCode, http.StatusUnauthorized)

	ProcessChannelError(c, types.ChannelError{ChannelId: channel.Id, ChannelName: channel.Name, AutoBan: true}, apiErr, nil)

	require.Eventually(t, func() bool {
		loaded, err := model.GetChannelById(channel.Id, true)
		return err == nil && loaded.Status == common.ChannelStatusAutoDisabled
	}, 2*time.Second, 10*time.Millisecond)
	assert.Zero(t, sent.Load())
	channelErrorAlertRuleStates.Lock()
	assert.Empty(t, channelErrorAlertRuleStates.values)
	channelErrorAlertRuleStates.Unlock()
}

// Automatic disabling only reacts to failures that say something about the
// channel. Errors new-api raised itself before or without an upstream answer
// never disable it, even when their text matches a disable keyword, while
// upstream credential failures and channel errors still do.
func TestShouldDisableChannelIgnoresLocalErrors(t *testing.T) {
	previousAutoDisable := common.AutomaticDisableChannelEnabled
	common.AutomaticDisableChannelEnabled = true
	t.Cleanup(func() { common.AutomaticDisableChannelEnabled = previousAutoDisable })
	upstreamKeyErr := types.WithOpenAIError(types.OpenAIError{Message: "Incorrect API key provided", Type: "invalid_request_error", Code: "invalid_api_key"}, http.StatusUnauthorized)
	for _, tc := range []struct {
		name        string
		err         *types.NewAPIError
		source      string
		wantDisable bool
		wantRetry   bool
	}{
		{name: "upstream invalid key", err: upstreamKeyErr, source: "upstream", wantDisable: true, wantRetry: true},
		{name: "upstream keyword in a 403 response", err: types.NewOpenAIError(errors.New("Permission denied"), types.ErrorCodeBadResponseStatusCode, http.StatusForbidden), source: "upstream", wantDisable: true, wantRetry: true},
		{name: "upstream keyword in an adaptor-parsed body", err: types.NewError(errors.New("Your credit balance is too low"), types.ErrorCodeBadResponseBody), source: "upstream", wantDisable: true, wantRetry: false},
		{name: "channel key error", err: types.NewError(errors.New("invalid auth"), types.ErrorCodeChannelInvalidKey), source: "channel", wantDisable: true, wantRetry: true},
		{name: "channel model mapping error", err: types.NewError(errors.New("bad mapping"), types.ErrorCodeChannelModelMappedError, types.ErrOptionWithSkipRetry()), source: "channel", wantDisable: true, wantRetry: true},
		{name: "local 401 from request conversion", err: types.NewErrorWithStatusCode(errors.New("bad image"), types.ErrorCodeConvertRequestFailed, http.StatusUnauthorized), source: "local", wantDisable: false, wantRetry: true},
		{name: "local error carrying a disable keyword from client input", err: types.NewError(errors.New("fetch https://x.invalid/Permission denied failed"), types.ErrorCodeConvertRequestFailed), source: "local", wantDisable: false, wantRetry: true},
		{name: "override condition type mismatch", err: types.NewErrorWithStatusCode(errors.New("comparison failed for path temperature"), types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry()), source: "local", wantDisable: false, wantRetry: false},
		{name: "local wrapper around an upstream key error", err: types.NewErrorWithStatusCode(upstreamKeyErr, types.ErrorCodeInvalidRequest, http.StatusUnauthorized), source: "upstream", wantDisable: true, wantRetry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			assert.Equal(t, tc.source, RelayErrorSource(tc.err))
			assert.Equal(t, tc.wantDisable, ShouldDisableChannel(tc.err))
			assert.Equal(t, tc.wantRetry, DecideRelayRetry(c, tc.err, 1).Action == "retry")

			c.Set("auto_ban", true)
			RecordPolicyFailure(c, 7, tc.err, DecideRelayRetry(c, tc.err, 1))
			events := RequestPolicy(c).Events()
			require.Len(t, events, 2)
			assert.Equal(t, tc.source, events[0].ErrorSource)
			wantHealth := "unchanged"
			if tc.wantDisable {
				wantHealth = "channel_disable_requested"
			}
			assert.Equal(t, wantHealth, events[1].Health, "the logged health matches the disable decision")
		})
	}
}
