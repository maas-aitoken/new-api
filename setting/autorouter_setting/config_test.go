package autorouter_setting

import (
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/pkg/autorouter"
	"github.com/QuantumNous/new-api/setting/config"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMiddlewareDefaultsAndOptionReload(t *testing.T) {
	setting := GetAutoRouterSetting()
	saved := *setting
	t.Cleanup(func() { *setting = saved })

	assert.Equal(t, 10, setting.MaxRetries)
	assert.Equal(t, autorouter.PreferenceBalanced, setting.DefaultPreference)
	assert.Equal(t, RouteLogDecisions, setting.RouteLogMode)
	assert.Equal(t, DefaultRouteLogRetentionDays, setting.RouteLogRetentionDays)
	assert.Equal(t, BuiltinStrategyID, setting.EffectiveActiveStrategy(), "an empty registry routes through the built-in strategy")
	assert.True(t, setting.Ready())

	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
		"autorouter_setting.enabled":                  "true",
		"autorouter_setting.max_retries":              "5",
		"autorouter_setting.default_preference":       "cost",
		"autorouter_setting.route_log_mode":           "all",
		"autorouter_setting.route_log_retention_days": "30",
		"autorouter_setting.catalog_api_key":          "cat-key-1",
		"autorouter_setting.strategy_api_key":         `{"autorouter_v1":"sk-1","algo_b":"sk-2"}`,
		"autorouter_setting.strategies":               `[{"id":"autorouter_v1","type":"remote_http","endpoint":"http://127.0.0.1:8310/v1/route"},{"id":"algo_b","type":"remote_http","endpoint":"http://127.0.0.1:8311/v1/route","api_key_env":"ALGO_B_KEY"}]`,
		"autorouter_setting.traffic_policy":           `{"active_strategy":"autorouter_v1","fallback_strategy":"autorouter_v1","shadow_strategy":"algo_b"}`,
	}))

	assert.True(t, setting.Enabled)
	assert.Equal(t, 5, setting.MaxRetries)
	assert.Equal(t, autorouter.PreferenceCost, setting.EffectivePreference(""))
	assert.Equal(t, autorouter.PreferenceCapability, setting.EffectivePreference(autorouter.PreferenceCapability))
	assert.Equal(t, RouteLogAll, setting.RouteLogMode)
	assert.Equal(t, 30*24*time.Hour, setting.RouteLogRetention())
	assert.True(t, setting.Ready())
	assert.Equal(t, Connection{Value: "cat-key-1", Source: SourceOption}, setting.CatalogToken())
	assert.Equal(t, map[string]string{"autorouter_v1": SourceOption, "algo_b": SourceOption}, setting.StrategyKeySources())

	merged, err := setting.MergeStrategyAPIKeys(`{"algo_b":"","autorouter_v1":"sk-updated"}`)
	require.NoError(t, err)
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
		"autorouter_setting.strategy_api_key": merged,
	}))
	t.Setenv("ALGO_B_KEY", "env-secret")
	assert.Equal(t, "sk-updated", setting.StrategyAPIKey["autorouter_v1"])
	assert.NotContains(t, setting.StrategyAPIKey, "algo_b")
	assert.Equal(t, map[string]string{"autorouter_v1": SourceOption, "algo_b": SourceEnv}, setting.StrategyKeySources())

	for _, days := range []int{0, -3, MaxRouteLogRetentionDays + 1} {
		setting.RouteLogRetentionDays = days
		assert.Equal(t, 7*24*time.Hour, setting.RouteLogRetention(), "stored %d days", days)
	}
}

func TestValidateOption(t *testing.T) {
	tests := []struct {
		key, value string
		valid      bool
	}{
		{"autorouter_setting.enabled", "true", true},
		{"autorouter_setting.enabled", "yes", false},
		{"autorouter_setting.max_retries", "0", true},
		{"autorouter_setting.max_retries", "10", true},
		{"autorouter_setting.max_retries", "100", true},
		{"autorouter_setting.max_retries", "-1", false},
		{"autorouter_setting.max_retries", "101", false},
		{"autorouter_setting.max_retries", "2.5", false},
		{"autorouter_setting.default_preference", "cost", true},
		{"autorouter_setting.default_preference", "balanced", true},
		{"autorouter_setting.default_preference", "capability", true},
		{"autorouter_setting.default_preference", "adaptive", false},
		{"autorouter_setting.default_preference", "cheap", false},
		{"autorouter_setting.route_log_mode", "off", true},
		{"autorouter_setting.route_log_mode", "decisions", true},
		{"autorouter_setting.route_log_mode", "all", true},
		{"autorouter_setting.route_log_mode", "everything", false},
		{"autorouter_setting.route_log_mode", "", false},
		{"autorouter_setting.route_log_retention_days", "7", true},
		{"autorouter_setting.route_log_retention_days", "365", true},
		{"autorouter_setting.route_log_retention_days", "366", false},
		{"autorouter_setting.route_log_retention_days", "0", false},
		{"autorouter_setting.route_log_retention_days", "1.5", false},
		{"autorouter_setting.catalog_api_key", "cat-secret-123", true},
		{"autorouter_setting.catalog_api_key", "", true},
		{"autorouter_setting.catalog_api_key", "bad space", false},
		{"autorouter_setting.catalog_api_key", strings.Repeat("k", 513), false},
		{"autorouter_setting.strategy_api_key", `{"algo_b":"sk-123","old_algo":""}`, true},
		{"autorouter_setting.strategy_api_key", `{"":"sk-123"}`, false},
		{"autorouter_setting.strategy_api_key", `{"algo_b":"bad\nkey"}`, false},
		{"autorouter_setting.strategies", `[{"id":"algo_b","type":"remote_http","endpoint":"http://127.0.0.1:8310/v1/route","timeout_ms":1200,"messages_mode":"window","head_messages":2,"tail_messages":3}]`, true},
		{"autorouter_setting.strategies", `[{"id":"none","type":"remote_http","endpoint":"http://127.0.0.1:8310"}]`, false},
		{"autorouter_setting.strategies", `[{"id":"builtin","type":"remote_http","endpoint":"http://127.0.0.1:8310"}]`, false},
		{"autorouter_setting.strategies", `[{"id":"algo_b","type":"remote_http","endpoint":"ftp://127.0.0.1:8310"}]`, false},
		{"autorouter_setting.strategies", `[{"id":"algo_b","type":"remote_http","endpoint":"http://127.0.0.1:8310","messages_mode":"window","head_messages":0,"tail_messages":0}]`, false},
		{"autorouter_setting.traffic_policy", `{"active_strategy":"autorouter_v1","fallback_strategy":"autorouter_v1","shadow_strategies":["algo_b","algo_c"],"allowlist":[{"token_ids":[7],"strategy_id":"algo_b"}],"experiment":{"id":"exp1","unit":"token","buckets":[{"variant":"control","strategy_id":"autorouter_v1","weight_bps":5000},{"variant":"treatment","strategy_id":"algo_b","weight_bps":5000}]}}`, true},
		{"autorouter_setting.traffic_policy", `{"active_strategy":"autorouter_v1","shadow_strategies":["s1","s2","s3","s4"]}`, true},
		{"autorouter_setting.traffic_policy", `{"active_strategy":"autorouter_v1","shadow_strategies":["s1","s2","s3","s4","s5"]}`, false},
		{"autorouter_setting.traffic_policy", `{"active_strategy":"autorouter_v1","shadow_strategies":["s1","s1"]}`, false},
		{"autorouter_setting.traffic_policy", `{"active_strategy":"autorouter_v1","fallback_strategy":"none"}`, true},
		{"autorouter_setting.traffic_policy", `{"active_strategy":"none"}`, false},
		{"autorouter_setting.traffic_policy", `{"active_strategy":"builtin","fallback_strategy":"builtin"}`, true},
		{"autorouter_setting.traffic_policy", `{"active_strategy":"autorouter_v1","shadow_strategies":["builtin"]}`, false},
		{"autorouter_setting.traffic_policy", `{"experiment":{"id":"exp1","buckets":[{"variant":"a","strategy_id":"s1","weight_bps":6000},{"variant":"b","strategy_id":"s2","weight_bps":5000}]}}`, false},
		{"other_setting.enabled", "yes", true},
	}
	for _, tt := range tests {
		err := ValidateOption(tt.key, tt.value)
		if tt.valid {
			assert.NoError(t, err, "%s=%q", tt.key, tt.value)
		} else {
			assert.Error(t, err, "%s=%q", tt.key, tt.value)
		}
	}
}
