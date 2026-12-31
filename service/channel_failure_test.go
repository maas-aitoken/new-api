package service

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupChannelFailureTest(t *testing.T) {
	t.Helper()
	previousEnabled := common.AutomaticDisableChannelEnabled
	previousRedisEnabled := common.RedisEnabled
	previousSetting := *operation_setting.GetMonitorSetting()
	previousStates := channelFailureStates.values

	common.AutomaticDisableChannelEnabled = true
	common.RedisEnabled = false
	setting := operation_setting.GetMonitorSetting()
	setting.ChannelErrorWindowMinutes = 5
	setting.ChannelErrorThreshold = 20
	setting.ChannelErrorConsecutiveThreshold = 10
	setting.ChannelErrorStatusCodes = operation_setting.DefaultChannelErrorStatusCodes
	setting.ChannelModelCircuitBreakerEnabled = true
	channelFailureStates.values = make(map[channelModelFailureKey]channelFailureState)

	t.Cleanup(func() {
		common.AutomaticDisableChannelEnabled = previousEnabled
		common.RedisEnabled = previousRedisEnabled
		*operation_setting.GetMonitorSetting() = previousSetting
		channelFailureStates.values = previousStates
	})
}

func TestIsChannelModelFailureMatchUsesOnlyConfiguredUpstreamStatusCode(t *testing.T) {
	setupChannelFailureTest(t)

	cases := []struct {
		name       string
		message    string
		statusCode int
		want       bool
	}{
		{name: "rate limit", message: "API key rate limit exceeded", statusCode: 429, want: true},
		{name: "account pool unavailable", message: "No available accounts", statusCode: 503, want: true},
		{name: "unconfigured status", message: "bad request", statusCode: 400, want: false},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			err := types.NewOpenAIError(errors.New(testCase.message), types.ErrorCodeBadResponseStatusCode, testCase.statusCode)
			assert.Equal(t, testCase.want, IsChannelModelFailureMatch(err))
		})
	}
}

func TestIsChannelModelFailureMatchUsesUpstreamStatusCodeAfterMapping(t *testing.T) {
	setupChannelFailureTest(t)

	err := types.NewOpenAIError(errors.New("rate limited"), types.ErrorCodeBadResponseStatusCode, 429)
	ResetStatusCode(err, `{"429": "500"}`)
	require.Equal(t, 500, err.StatusCode)
	require.Equal(t, 429, err.UpstreamStatusCode())
	assert.True(t, IsChannelModelFailureMatch(err))
}

func TestRecordChannelModelFailureKeepsModelsIndependent(t *testing.T) {
	setupChannelFailureTest(t)
	setting := operation_setting.GetMonitorSetting()
	setting.ChannelErrorThreshold = 2
	setting.ChannelErrorConsecutiveThreshold = 0

	assert.False(t, RecordChannelModelFailure(1001, "model-a"))
	assert.False(t, RecordChannelModelFailure(1001, "model-b"))
	assert.True(t, RecordChannelModelFailure(1001, "model-a"))
	assert.False(t, RecordChannelModelFailure(1002, "model-a"))

	ClearChannelModelFailureCounters(1001, "model-a")
	assert.False(t, RecordChannelModelFailure(1001, "model-a"))
}

func TestResetChannelModelFailureConsecutiveOnlyResetsRequestedPair(t *testing.T) {
	setupChannelFailureTest(t)
	setting := operation_setting.GetMonitorSetting()
	setting.ChannelErrorThreshold = 0
	setting.ChannelErrorConsecutiveThreshold = 3

	assert.False(t, RecordChannelModelFailure(1002, "model-a"))
	assert.False(t, RecordChannelModelFailure(1002, "model-b"))
	ResetChannelModelFailureConsecutive(1002, "model-a")
	assert.False(t, RecordChannelModelFailure(1002, "model-a"))
	assert.False(t, RecordChannelModelFailure(1002, "model-a"))
	assert.False(t, RecordChannelModelFailure(1002, "model-b"))
	assert.True(t, RecordChannelModelFailure(1002, "model-b"))
}

func TestRecordChannelModelFailureCapsConsecutiveCounter(t *testing.T) {
	setupChannelFailureTest(t)
	setting := operation_setting.GetMonitorSetting()
	setting.ChannelErrorThreshold = 0
	setting.ChannelErrorConsecutiveThreshold = 2

	assert.False(t, RecordChannelModelFailure(1003, "model-a"))
	assert.True(t, RecordChannelModelFailure(1003, "model-a"))
	assert.True(t, RecordChannelModelFailure(1003, "model-a"))

	state := channelFailureStates.values[channelModelFailureKey{channelID: 1003, modelName: "model-a"}]
	assert.Equal(t, 2, state.consecutiveCount)
}

func TestRecordChannelModelFailureCapsWindowEntries(t *testing.T) {
	setupChannelFailureTest(t)
	setting := operation_setting.GetMonitorSetting()
	setting.ChannelErrorThreshold = 2
	setting.ChannelErrorConsecutiveThreshold = 0

	assert.False(t, RecordChannelModelFailure(1004, "model-a"))
	assert.True(t, RecordChannelModelFailure(1004, "model-a"))
	assert.True(t, RecordChannelModelFailure(1004, "model-a"))

	state := channelFailureStates.values[channelModelFailureKey{channelID: 1004, modelName: "model-a"}]
	assert.Len(t, state.failureTimes, 2)
}

func TestDisabledChannelModelCircuitBreakerDoesNotMatchOrRecord(t *testing.T) {
	setupChannelFailureTest(t)
	setting := operation_setting.GetMonitorSetting()
	setting.ChannelModelCircuitBreakerEnabled = false
	err := types.NewOpenAIError(errors.New("rate limited"), types.ErrorCodeBadResponseStatusCode, 429)

	assert.False(t, IsChannelModelFailureMatch(err))
	assert.False(t, RecordChannelModelFailure(1005, "model-a"))
	assert.Empty(t, channelFailureStates.values)
}

func TestClearAllChannelModelFailureCountersClearsEveryMemoryPair(t *testing.T) {
	setupChannelFailureTest(t)
	require.False(t, RecordChannelModelFailure(1006, "model-a"))
	require.False(t, RecordChannelModelFailure(1006, "model-b"))
	require.NotEmpty(t, channelFailureStates.values)

	require.NoError(t, ClearAllChannelModelFailureCounters())
	assert.Empty(t, channelFailureStates.values)
}

func TestExcludedChannelDoesNotAccumulateFailures(t *testing.T) {
	setupChannelFailureTest(t)
	operation_setting.GetMonitorSetting().ChannelModelExcludedChannelIDs = "1007"

	assert.False(t, RecordChannelModelFailure(1007, "model-a"))
	assert.Empty(t, channelFailureStates.values)
	assert.False(t, RecordChannelModelFailure(1008, "model-a"))
	assert.NotEmpty(t, channelFailureStates.values)
}

func setupChannelErrorAlertRuleTest(t *testing.T) {
	t.Helper()
	setupChannelFailureTest(t)
	setting := operation_setting.GetMonitorSetting()
	setting.ChannelErrorAlertRulesEnabled = true
	setting.ChannelErrorAlertRulesAllowDisable = true
	// Alert rules notify through their own bot, not the channel-model one.
	setting.ChannelErrorAlertWeComBotEnabled = true
	setting.ChannelErrorAlertWeComBotURL = "https://alert.example/api/alarm/receive/"
	setting.ChannelErrorAlertWeComBotWebhookKey = "rule-secret"
	previousRuleStates := channelErrorAlertRuleStates.values
	channelErrorAlertRuleStates.values = make(map[channelErrorAlertRuleStateKey]channelErrorAlertRuleState)
	t.Cleanup(func() {
		channelErrorAlertRuleStates.values = previousRuleStates
	})
}

func alertRuleForTest(name string, threshold, consecutiveThreshold int) operation_setting.ChannelErrorAlertRule {
	return operation_setting.ChannelErrorAlertRule{
		Name:                 name,
		StatusCodes:          "503",
		WindowMinutes:        operation_setting.DefaultChannelErrorAlertRuleWindowMinutes,
		Threshold:            threshold,
		ConsecutiveThreshold: consecutiveThreshold,
		Action:               operation_setting.ChannelErrorAlertRuleActionAlert,
		AlertCooldownMinutes: operation_setting.DefaultChannelErrorAlertRuleAlertCooldownMinutes,
	}
}

func TestRecordChannelErrorAlertRuleFailureKeepsRulesChannelsAndModelsIndependent(t *testing.T) {
	setupChannelErrorAlertRuleTest(t)
	ruleA := alertRuleForTest("rule-a", 2, 0)
	ruleB := alertRuleForTest("rule-b", 2, 0)

	assert.False(t, RecordChannelErrorAlertRuleFailure(ruleA, 1001, "model-a"))
	assert.False(t, RecordChannelErrorAlertRuleFailure(ruleA, 1001, "model-b"))
	assert.True(t, RecordChannelErrorAlertRuleFailure(ruleA, 1001, "model-a"))
	assert.False(t, RecordChannelErrorAlertRuleFailure(ruleA, 1002, "model-a"))
	assert.False(t, RecordChannelErrorAlertRuleFailure(ruleB, 1001, "model-a"))
}

func TestResetChannelErrorAlertRuleConsecutiveRetainsWindow(t *testing.T) {
	setupChannelErrorAlertRuleTest(t)

	consecutiveRule := alertRuleForTest("consecutive", 0, 3)
	assert.False(t, RecordChannelErrorAlertRuleFailure(consecutiveRule, 1002, "model-a"))
	assert.False(t, RecordChannelErrorAlertRuleFailure(consecutiveRule, 1002, "model-a"))
	ResetChannelErrorAlertRuleConsecutive("consecutive", 1002, "model-a")
	assert.False(t, RecordChannelErrorAlertRuleFailure(consecutiveRule, 1002, "model-a"))
	assert.False(t, RecordChannelErrorAlertRuleFailure(consecutiveRule, 1002, "model-a"))
	assert.True(t, RecordChannelErrorAlertRuleFailure(consecutiveRule, 1002, "model-a"))

	windowRule := alertRuleForTest("window", 2, 0)
	assert.False(t, RecordChannelErrorAlertRuleFailure(windowRule, 1003, "model-a"))
	ResetChannelErrorAlertRuleConsecutive("window", 1003, "model-a")
	assert.True(t, RecordChannelErrorAlertRuleFailure(windowRule, 1003, "model-a"))
}

func TestResetAllChannelErrorAlertRuleConsecutiveResetsEveryRuleForPair(t *testing.T) {
	setupChannelErrorAlertRuleTest(t)
	operation_setting.GetMonitorSetting().ChannelErrorAlertRules = `[{"name":"rule-a","status_codes":"503","consecutive_threshold":2},{"name":"rule-b","status_codes":"503","consecutive_threshold":2}]`
	ruleA := alertRuleForTest("rule-a", 0, 2)
	ruleB := alertRuleForTest("rule-b", 0, 2)
	require.False(t, RecordChannelErrorAlertRuleFailure(ruleA, 1004, "model-a"))
	require.False(t, RecordChannelErrorAlertRuleFailure(ruleB, 1004, "model-a"))

	ResetAllChannelErrorAlertRuleConsecutive(1004, "model-a")

	assert.False(t, RecordChannelErrorAlertRuleFailure(ruleA, 1004, "model-a"))
	assert.False(t, RecordChannelErrorAlertRuleFailure(ruleB, 1004, "model-a"))
}

func TestShouldSendChannelErrorAlertDeduplicatesWithinCooldown(t *testing.T) {
	setupChannelErrorAlertRuleTest(t)
	rule := alertRuleForTest("rule-a", 1, 0)
	rule.AlertCooldownMinutes = 10

	assert.True(t, ShouldSendChannelErrorAlert(rule, 1005, "model-a"))
	assert.False(t, ShouldSendChannelErrorAlert(rule, 1005, "model-a"))
	assert.True(t, ShouldSendChannelErrorAlert(rule, 1005, "model-b"))
	assert.True(t, ShouldSendChannelErrorAlert(rule, 1006, "model-a"))
}

func TestClearChannelModelFailureCountersClearsAlertRuleStates(t *testing.T) {
	setupChannelErrorAlertRuleTest(t)
	rule := alertRuleForTest("rule-a", 5, 0)
	require.False(t, RecordChannelErrorAlertRuleFailure(rule, 1007, "model-a"))
	require.False(t, RecordChannelErrorAlertRuleFailure(rule, 1007, "model-b"))
	require.False(t, RecordChannelErrorAlertRuleFailure(rule, 1008, "model-a"))

	ClearChannelModelFailureCounters(1007, "model-a")
	channelErrorAlertRuleStates.Lock()
	_, exists := channelErrorAlertRuleStates.values[channelErrorAlertRuleStateKey{ruleName: "rule-a", channelID: 1007, modelName: "model-a"}]
	_, otherModelExists := channelErrorAlertRuleStates.values[channelErrorAlertRuleStateKey{ruleName: "rule-a", channelID: 1007, modelName: "model-b"}]
	channelErrorAlertRuleStates.Unlock()
	assert.False(t, exists)
	assert.True(t, otherModelExists)

	require.NoError(t, ClearChannelModelFailureCountersByChannelIDs([]int{1007}))
	channelErrorAlertRuleStates.Lock()
	remaining := len(channelErrorAlertRuleStates.values)
	channelErrorAlertRuleStates.Unlock()
	assert.Equal(t, 1, remaining)

	require.NoError(t, ClearAllChannelModelFailureCounters())
	assert.Empty(t, channelErrorAlertRuleStates.values)
}

func TestEvaluateChannelErrorAlertRulesAlertsWithoutDisabling(t *testing.T) {
	setupChannelErrorAlertRuleTest(t)
	setupChannelModelWeComBotTest(t)
	setting := operation_setting.GetMonitorSetting()
	setting.ChannelModelCircuitBreakerEnabled = false
	setting.ChannelErrorAlertRules = `[{"name":"region-claude","channel_ids":[101],"status_codes":"503","keywords":["no available"],"threshold":1,"action":"alert"}]`
	var sent atomic.Int32
	received := make(chan channelModelWeComBotPayload, 1)
	channelModelWeComBotHTTPClient = func() *http.Client {
		return &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			var payload channelModelWeComBotPayload
			require.NoError(t, common.Unmarshal(body, &payload))
			sent.Add(1)
			select {
			case received <- payload:
			default:
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"errcode":0,"errmsg":"ok"}`)),
				Header:     make(http.Header),
			}, nil
		})}
	}
	err := types.NewOpenAIError(errors.New("No available channel for model claude"), types.ErrorCodeModelNotFound, 503)

	matched, disableReason := EvaluateChannelErrorAlertRules(101, "region-jp", "claude", err, "No available channel", true)
	require.True(t, matched)
	assert.Empty(t, disableReason)

	require.Eventually(t, func() bool { return sent.Load() == 1 }, 2*time.Second, 10*time.Millisecond)
	payload := <-received
	assert.Equal(t, "rule-secret", payload.WebhookKey)
	assert.Contains(t, payload.Content, "[渠道告警]")
	assert.Contains(t, payload.Content, "region-claude")
	assert.Contains(t, payload.Content, "claude")

	// 同一规则、渠道、模型在冷却期内只发送一次告警。
	matched, _ = EvaluateChannelErrorAlertRules(101, "region-jp", "claude", err, "No available channel", true)
	require.True(t, matched)
	assert.Equal(t, int32(1), sent.Load())
}

func TestEvaluateChannelErrorAlertRulesFallsBackToAlertWhenDisableUnavailable(t *testing.T) {
	setupChannelErrorAlertRuleTest(t)
	setupChannelModelWeComBotTest(t)
	operation_setting.GetMonitorSetting().ChannelErrorAlertRules = `[{"name":"pool-claude","channel_ids":[102],"status_codes":"503","threshold":1,"action":"alert_and_disable"}]`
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
	err := types.NewOpenAIError(errors.New("pool exhausted"), types.ErrorCodeBadResponseStatusCode, 503)

	matched, disableReason := EvaluateChannelErrorAlertRules(102, "kiro-pool", "claude", err, "pool exhausted", false)
	require.True(t, matched)
	assert.Empty(t, disableReason)
	require.Eventually(t, func() bool { return sent.Load() == 1 }, 2*time.Second, 10*time.Millisecond)
}

func TestEvaluateChannelErrorAlertRulesRequestsChannelDisableWhenAllowed(t *testing.T) {
	setupChannelErrorAlertRuleTest(t)
	setupChannelModelWeComBotTest(t)
	operation_setting.GetMonitorSetting().ChannelErrorAlertRules = `[{"name":"pool-claude","channel_ids":[103],"status_codes":"503","threshold":1,"action":"alert_and_disable"}]`
	received := make(chan channelModelWeComBotPayload, 1)
	channelModelWeComBotHTTPClient = func() *http.Client {
		return &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			var payload channelModelWeComBotPayload
			require.NoError(t, common.Unmarshal(body, &payload))
			select {
			case received <- payload:
			default:
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"errcode":0,"errmsg":"ok"}`)),
				Header:     make(http.Header),
			}, nil
		})}
	}
	err := types.NewOpenAIError(errors.New("pool exhausted"), types.ErrorCodeBadResponseStatusCode, 503)

	matched, disableReason := EvaluateChannelErrorAlertRules(103, "kiro-pool", "claude", err, "pool exhausted", true)
	require.True(t, matched)
	assert.Equal(t, "[alert rule: pool-claude] pool exhausted", disableReason)
	select {
	case payload := <-received:
		assert.Contains(t, payload.Content, "[渠道禁用]")
		assert.Contains(t, payload.Content, "站点：")
		assert.Contains(t, payload.Content, "规则：pool-claude")
		assert.NotContains(t, payload.Content, "错误码：")
	case <-time.After(2 * time.Second):
		t.Fatal("channel error alert circuit-break notification was not delivered")
	}
}

func TestEvaluateChannelErrorAlertRulesResetsConsecutiveOnNonMatchingError(t *testing.T) {
	setupChannelErrorAlertRuleTest(t)
	setupChannelModelWeComBotTest(t)
	operation_setting.GetMonitorSetting().ChannelErrorAlertRules = `[{"name":"region-claude","channel_ids":[104],"status_codes":"503","consecutive_threshold":2,"action":"alert"}]`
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
	matchErr := types.NewOpenAIError(errors.New("unavailable"), types.ErrorCodeBadResponseStatusCode, 503)
	otherErr := types.NewOpenAIError(errors.New("bad request"), types.ErrorCodeBadResponseStatusCode, 400)

	matched, _ := EvaluateChannelErrorAlertRules(104, "region-jp", "claude", matchErr, "unavailable", true)
	require.True(t, matched)
	matched, _ = EvaluateChannelErrorAlertRules(104, "region-jp", "claude", otherErr, "bad request", true)
	assert.False(t, matched)
	matched, _ = EvaluateChannelErrorAlertRules(104, "region-jp", "claude", matchErr, "unavailable", true)
	require.True(t, matched)
	assert.Equal(t, int32(0), sent.Load())
}

func TestEvaluateChannelErrorAlertRulesFallsBackToAlertWithoutDisableSwitch(t *testing.T) {
	setupChannelErrorAlertRuleTest(t)
	setupChannelModelWeComBotTest(t)
	setting := operation_setting.GetMonitorSetting()
	setting.ChannelErrorAlertRulesAllowDisable = false
	setting.ChannelErrorAlertRules = `[{"name":"pool-claude","channel_ids":[105],"status_codes":"503","threshold":1,"action":"alert_and_disable"}]`
	received := make(chan channelModelWeComBotPayload, 1)
	channelModelWeComBotHTTPClient = func() *http.Client {
		return &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			var payload channelModelWeComBotPayload
			require.NoError(t, common.Unmarshal(body, &payload))
			select {
			case received <- payload:
			default:
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"errcode":0,"errmsg":"ok"}`)),
				Header:     make(http.Header),
			}, nil
		})}
	}
	err := types.NewOpenAIError(errors.New("pool exhausted"), types.ErrorCodeBadResponseStatusCode, 503)

	matched, disableReason := EvaluateChannelErrorAlertRules(105, "kiro-pool", "claude", err, "pool exhausted", true)
	require.True(t, matched)
	assert.Empty(t, disableReason)
	select {
	case payload := <-received:
		assert.Contains(t, payload.Content, "[渠道告警]")
	case <-time.After(2 * time.Second):
		t.Fatal("fallback alert notification was not delivered")
	}
}
