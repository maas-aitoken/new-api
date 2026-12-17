package autorouter_setting

import (
	"os"
	"slices"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/pkg/autorouter"
	"github.com/QuantumNous/new-api/setting/config"
)

// AutoRouterSetting 配置网关纯中间件形态的 "auto" 选路治理。
// 选项表键名为 autorouter_setting.<json name>；注意字段 json tag 不可加 omitempty，
// 否则 setting/config/config.go 按字面匹配 tag 时会跳过数据库中的热加载值。
type AutoRouterSetting struct {
	Enabled bool `json:"enabled"`
	// MaxRetries 是单次 auto 请求首次尝试失败后跨模型与渠道的最大换模重试次数，0 表示不重试。
	MaxRetries int `json:"max_retries"`
	// DefaultPreference 是令牌未显式指定偏好时透传给选路策略服务的平台默认偏好（capability/balanced/cost）。
	DefaultPreference string `json:"default_preference"`
	// RouteLogMode 控制选路日志记录范围：off、decisions 或 all。
	RouteLogMode          string `json:"route_log_mode"`
	RouteLogRetentionDays int    `json:"route_log_retention_days"`
	// Strategies 注册所有可插拔 HTTP 选路服务，TrafficPolicy 控制主策略、兜底、Shadow、白名单与 A/B 分桶。
	// *_api_key 结尾的只写密钥项在 GET /api/option/ 中自动脱敏隐藏。
	Strategies     []StrategyConfig  `json:"strategies"`
	TrafficPolicy  TrafficPolicy     `json:"traffic_policy"`
	StrategyAPIKey map[string]string `json:"strategy_api_key"`
	CatalogAPIKey  string            `json:"catalog_api_key"`
}

const (
	RouteLogOff       = "off"
	RouteLogDecisions = "decisions"
	RouteLogAll       = "all"
)

const (
	DefaultRouteLogRetentionDays = 7
	MaxRouteLogRetentionDays     = 365
)

var RouteLogModes = []string{RouteLogOff, RouteLogDecisions, RouteLogAll}

func (s *AutoRouterSetting) RouteLogRetention() time.Duration {
	days := s.RouteLogRetentionDays
	if days < 1 || days > MaxRouteLogRetentionDays {
		days = DefaultRouteLogRetentionDays
	}
	return time.Duration(days) * 24 * time.Hour
}

// EffectivePreference 归一化请求最终透传给选路策略的偏好档位。
func (s *AutoRouterSetting) EffectivePreference(keyPreference string) string {
	for _, candidate := range []string{keyPreference, s.DefaultPreference, autorouter.PreferenceBalanced} {
		if slices.Contains(autorouter.Preferences, candidate) {
			return candidate
		}
	}
	return autorouter.PreferenceBalanced
}

var autoRouterSetting = AutoRouterSetting{
	MaxRetries:            10,
	DefaultPreference:     autorouter.PreferenceBalanced,
	RouteLogMode:          RouteLogDecisions,
	RouteLogRetentionDays: DefaultRouteLogRetentionDays,
}

func init() {
	config.GlobalConfig.Register("autorouter_setting", &autoRouterSetting)
}

func GetAutoRouterSetting() *AutoRouterSetting {
	return &autoRouterSetting
}

const (
	SourceOption = "option"
	SourceEnv    = "env"
)

type Connection struct {
	Value  string
	Source string
}

// CatalogToken 返回 GET /api/autorouter/catalog 期望的只读机器令牌。
// 选项表 autorouter_setting.catalog_api_key 优先，依次回退 AUTOROUTER_CATALOG_TOKEN 与 AUTOROUTER_CATALOG_API_KEY。
func (s *AutoRouterSetting) CatalogToken() Connection {
	if s != nil {
		if val := strings.TrimSpace(s.CatalogAPIKey); val != "" {
			return Connection{Value: val, Source: SourceOption}
		}
	}
	for _, envName := range []string{"AUTOROUTER_CATALOG_TOKEN", "AUTOROUTER_CATALOG_API_KEY"} {
		if val := strings.TrimSpace(os.Getenv(envName)); val != "" {
			return Connection{Value: val, Source: SourceEnv}
		}
	}
	return Connection{}
}
