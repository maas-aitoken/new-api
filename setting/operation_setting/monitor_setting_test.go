package operation_setting

import (
	"errors"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetMonitorSetting_ChannelTestEnabledEnvOverridesEnabledConfig(t *testing.T) {
	orig := monitorSetting
	t.Cleanup(func() { monitorSetting = orig })

	t.Setenv("CHANNEL_TEST_ENABLED", "false")
	t.Setenv("CHANNEL_TEST_FREQUENCY", "5")
	monitorSetting = MonitorSetting{
		AutoTestChannelEnabled: true,
		AutoTestChannelMinutes: 20,
	}

	setting := GetMonitorSetting()

	require.NotNil(t, setting)
	assert.False(t, setting.AutoTestChannelEnabled)
	assert.Equal(t, float64(5), setting.AutoTestChannelMinutes)
}

func TestGetMonitorSetting_ChannelTestEnabledEnvCanEnableDisabledConfig(t *testing.T) {
	orig := monitorSetting
	t.Cleanup(func() { monitorSetting = orig })

	t.Setenv("CHANNEL_TEST_ENABLED", "true")
	monitorSetting = MonitorSetting{
		AutoTestChannelEnabled: false,
		AutoTestChannelMinutes: 12,
	}

	setting := GetMonitorSetting()

	require.NotNil(t, setting)
	assert.True(t, setting.AutoTestChannelEnabled)
	assert.Equal(t, float64(12), setting.AutoTestChannelMinutes)
}

func TestGetMonitorSettingPreservesAutoBanOnlyMode(t *testing.T) {
	orig := monitorSetting
	t.Cleanup(func() { monitorSetting = orig })

	t.Setenv("CHANNEL_TEST_ENABLED", "")
	t.Setenv("CHANNEL_TEST_FREQUENCY", "")
	monitorSetting = MonitorSetting{ChannelTestMode: ChannelTestModeAutoBanOnly}

	setting := GetMonitorSetting()

	require.NotNil(t, setting)
	assert.Equal(t, ChannelTestModeAutoBanOnly, setting.ChannelTestMode)
}

func TestGetMonitorSettingNormalizesChannelTestConcurrency(t *testing.T) {
	orig := monitorSetting
	t.Cleanup(func() { monitorSetting = orig })

	tests := []struct {
		name        string
		concurrency int
		want        int
	}{
		{name: "missing uses safe default", concurrency: 0, want: DefaultChannelTestConcurrency},
		{name: "configured value is preserved", concurrency: 8, want: 8},
		{name: "oversized value is capped", concurrency: MaxChannelTestConcurrency + 1, want: MaxChannelTestConcurrency},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			monitorSetting = MonitorSetting{ChannelTestConcurrency: test.concurrency}

			setting := GetMonitorSetting()

			require.NotNil(t, setting)
			assert.Equal(t, test.want, setting.ChannelTestConcurrency)
		})
	}
}

func TestValidateChannelTestConcurrency(t *testing.T) {
	require.NoError(t, ValidateChannelTestConcurrency("1"))
	require.NoError(t, ValidateChannelTestConcurrency("32"))
	assert.Error(t, ValidateChannelTestConcurrency("0"))
	assert.Error(t, ValidateChannelTestConcurrency("33"))
	assert.Error(t, ValidateChannelTestConcurrency("1.5"))
}

func TestChannelModelCircuitBreakerSettingIsReadable(t *testing.T) {
	original := monitorSetting
	t.Cleanup(func() { monitorSetting = original })
	monitorSetting.ChannelModelCircuitBreakerEnabled = true

	assert.True(t, IsChannelModelCircuitBreakerEnabled())
}

func TestChannelModelCircuitBreakerDefaultsAreOptIn(t *testing.T) {
	assert.False(t, DefaultChannelModelCircuitBreakerEnabled)
	assert.False(t, DefaultChannelModelRecoveryEnabled)
}

func TestParseChannelModelExcludedChannelIDsNormalizesAndRejectsInvalidValues(t *testing.T) {
	ids, normalized, err := ParseChannelModelExcludedChannelIDs("10，2;10, 3")
	require.NoError(t, err)
	assert.Equal(t, []int{2, 3, 10}, ids)
	assert.Equal(t, "2,3,10", normalized)

	_, _, err = ParseChannelModelExcludedChannelIDs("1,invalid")
	assert.Error(t, err)
	_, _, err = ParseChannelModelExcludedChannelIDs("0")
	assert.Error(t, err)
}

func TestParseChannelErrorAlertRulesNormalizesDefaults(t *testing.T) {
	raw := `[{"name":" region-claude ","channel_ids":[10,2,10],"status_codes":"503, 429-430","keywords":["no available","NO AVAILABLE"],"consecutive_threshold":3}]`

	rules, normalized, err := ParseChannelErrorAlertRules(raw)
	require.NoError(t, err)
	require.Len(t, rules, 1)
	rule := rules[0]
	assert.Equal(t, "region-claude", rule.Name)
	assert.Equal(t, []int{2, 10}, rule.ChannelIDs)
	assert.Equal(t, "429-430,503", rule.StatusCodes)
	assert.Equal(t, []string{"no available"}, rule.Keywords)
	assert.Equal(t, DefaultChannelErrorAlertRuleWindowMinutes, rule.WindowMinutes)
	assert.Equal(t, 3, rule.ConsecutiveThreshold)
	assert.Equal(t, ChannelErrorAlertRuleActionAlert, rule.Action)
	assert.Equal(t, DefaultChannelErrorAlertRuleAlertCooldownMinutes, rule.AlertCooldownMinutes)

	var decoded []ChannelErrorAlertRule
	require.NoError(t, common.UnmarshalJsonStr(normalized, &decoded))
	require.Len(t, decoded, 1)
	assert.Equal(t, "429-430,503", decoded[0].StatusCodes)
	assert.Equal(t, ChannelErrorAlertRuleActionAlert, decoded[0].Action)
}

func TestParseChannelErrorAlertRulesRejectsInvalidRules(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{name: "invalid json", raw: "{"},
		{name: "empty name", raw: `[{"name":" ","keywords":["upstream"],"threshold":1}]`},
		{name: "duplicate names", raw: `[{"name":"a","keywords":["upstream"],"threshold":1},{"name":"a","keywords":["timeout"],"threshold":1}]`},
		{name: "invalid status code", raw: `[{"name":"a","status_codes":"abc","threshold":1}]`},
		{name: "no conditions", raw: `[{"name":"a","threshold":1}]`},
		{name: "no thresholds", raw: `[{"name":"a","keywords":["upstream"]}]`},
		{name: "negative threshold", raw: `[{"name":"a","keywords":["upstream"],"threshold":-1}]`},
		{name: "invalid action", raw: `[{"name":"a","keywords":["upstream"],"threshold":1,"action":"disable"}]`},
		{name: "invalid channel id", raw: `[{"name":"a","channel_ids":[0],"keywords":["upstream"],"threshold":1}]`},
		{name: "negative window", raw: `[{"name":"a","keywords":["upstream"],"threshold":1,"window_minutes":-1}]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := ParseChannelErrorAlertRules(tc.raw)
			assert.Error(t, err)
		})
	}

	_, normalized, err := ParseChannelErrorAlertRules("  ")
	require.NoError(t, err)
	assert.Empty(t, normalized)
}

func TestMatchChannelErrorAlertRulesRequiresAllConfiguredConditions(t *testing.T) {
	original := monitorSetting
	t.Cleanup(func() { monitorSetting = original })
	monitorSetting.ChannelErrorAlertRulesEnabled = true
	monitorSetting.ChannelErrorAlertRules = `[
		{"name":"region-claude","channel_ids":[10],"status_codes":"503","keywords":["no available"],"threshold":2},
		{"name":"rate-limit","status_codes":"429","threshold":2}
	]`

	regionErr := types.NewOpenAIError(errors.New("No available channel for model claude"), types.ErrorCodeModelNotFound, 503)
	matched := MatchChannelErrorAlertRules(10, regionErr)
	require.Len(t, matched, 1)
	assert.Equal(t, "region-claude", matched[0].Name)
	assert.Empty(t, MatchChannelErrorAlertRules(11, regionErr))

	keywordMismatchErr := types.NewOpenAIError(errors.New("something else"), types.ErrorCodeBadResponseStatusCode, 503)
	assert.Empty(t, MatchChannelErrorAlertRules(10, keywordMismatchErr))

	rateLimitErr := types.NewOpenAIError(errors.New("rate limited"), types.ErrorCodeBadResponseStatusCode, 429)
	matched = MatchChannelErrorAlertRules(11, rateLimitErr)
	require.Len(t, matched, 1)
	assert.Equal(t, "rate-limit", matched[0].Name)

	refusal := types.NewOpenAIError(errors.New("no available channel for model claude"), types.ErrorCodeUpstreamRefusal, 503)
	assert.Empty(t, MatchChannelErrorAlertRules(10, refusal))
}

func TestMatchChannelErrorAlertRulesUsesUpstreamStatusCodeAfterMapping(t *testing.T) {
	original := monitorSetting
	t.Cleanup(func() { monitorSetting = original })
	monitorSetting.ChannelErrorAlertRulesEnabled = true
	monitorSetting.ChannelErrorAlertRules = `[{"name":"rate-limit","status_codes":"429","threshold":1}]`

	err := types.NewOpenAIError(errors.New("rate limited"), types.ErrorCodeBadResponseStatusCode, 429)
	err.SetMappedStatusCode(500)
	require.Equal(t, 500, err.StatusCode)
	require.Equal(t, 429, err.UpstreamStatusCode())

	matched := MatchChannelErrorAlertRules(10, err)
	require.Len(t, matched, 1)
	assert.Equal(t, "rate-limit", matched[0].Name)
}

func TestMatchChannelErrorAlertRulesRespectsEnabledSwitch(t *testing.T) {
	original := monitorSetting
	t.Cleanup(func() { monitorSetting = original })
	monitorSetting.ChannelErrorAlertRules = `[{"name":"rate-limit","status_codes":"429","threshold":1}]`
	err := types.NewOpenAIError(errors.New("rate limited"), types.ErrorCodeBadResponseStatusCode, 429)

	monitorSetting.ChannelErrorAlertRulesEnabled = true
	require.Len(t, MatchChannelErrorAlertRules(10, err), 1)

	monitorSetting.ChannelErrorAlertRulesEnabled = false
	assert.Empty(t, MatchChannelErrorAlertRules(10, err))
}
