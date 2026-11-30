package operation_setting

import (
	"os"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/system_setting"
)

const (
	TvWatchOptionPrefix              = "tvwatch_setting"
	TvWatchOptionEnabled             = "tvwatch_setting.enabled"
	TvWatchOptionAPIBase             = "tvwatch_setting.api_base"
	TvWatchOptionAPIKey              = "tvwatch_setting.api_key"
	TvWatchOptionGatewayBaseURL      = "tvwatch_setting.gateway_base_url"
	TvWatchOptionTokenId             = "tvwatch_setting.token_id"
	TvWatchOptionDebounceSeconds     = "tvwatch_setting.debounce_seconds"
	TvWatchOptionBaselineInitialized = "tvwatch_setting.baseline_initialized"

	EnvTvWatchAPIBase          = "TVWATCH_API_BASE"
	EnvTvWatchAPIKey           = "TVWATCH_API_KEY"
	EnvTvWatchReconcileSeconds = "TVWATCH_RECONCILE_SECONDS"

	DefaultTvWatchDebounceSeconds  = 20
	MinTvWatchDebounceSeconds      = 0
	MaxTvWatchDebounceSeconds      = 300
	DefaultTvWatchReconcileSeconds = 60
	MinTvWatchReconcileSeconds     = 5
	MaxTvWatchReconcileSeconds     = 3600
)

// TvWatchSetting 保存纯度检测平台 TV-Watch 自动提测配置（全部存储在主库 options 表，默认关闭）。
type TvWatchSetting struct {
	Enabled             bool   `json:"enabled"`
	APIBase             string `json:"api_base"`
	APIKey              string `json:"api_key"`
	GatewayBaseURL      string `json:"gateway_base_url"`
	TokenId             int    `json:"token_id"`
	DebounceSeconds     int    `json:"debounce_seconds"`
	BaselineInitialized bool   `json:"baseline_initialized"`
}

// ResolvedTvWatchSetting 包含结合环境变量与系统地址回退后的运行时生效值及来源标记。
type ResolvedTvWatchSetting struct {
	TvWatchSetting
	EffectiveAPIBase        string `json:"effective_api_base"`
	APIBaseSource           string `json:"api_base_source"`
	EffectiveAPIKey         string `json:"-"`
	APIKeySet               bool   `json:"api_key_set"`
	APIKeySource            string `json:"api_key_source"`
	EffectiveGatewayBaseURL string `json:"effective_gateway_base_url"`
	GatewayBaseURLSource    string `json:"gateway_base_url_source"`
}

var tvWatchSetting = TvWatchSetting{
	Enabled:         false,
	DebounceSeconds: DefaultTvWatchDebounceSeconds,
}

func init() {
	config.GlobalConfig.Register(TvWatchOptionPrefix, &tvWatchSetting)
}

// GetTvWatchSetting 从内存配置映射读取当前 TV-Watch 设置并计算环境变量与系统地址回退。
func GetTvWatchSetting() ResolvedTvWatchSetting {
	common.OptionMapRWMutex.RLock()
	enabled := strings.EqualFold(strings.TrimSpace(common.OptionMap[TvWatchOptionEnabled]), "true")
	optAPIBase := strings.TrimRight(strings.TrimSpace(common.OptionMap[TvWatchOptionAPIBase]), "/")
	optAPIKey := strings.TrimSpace(common.OptionMap[TvWatchOptionAPIKey])
	optGatewayBase := strings.TrimRight(strings.TrimSpace(common.OptionMap[TvWatchOptionGatewayBaseURL]), "/")
	tokenId, _ := strconv.Atoi(strings.TrimSpace(common.OptionMap[TvWatchOptionTokenId]))
	debounceRaw, hasDebounce := common.OptionMap[TvWatchOptionDebounceSeconds]
	baselineInitialized := strings.EqualFold(strings.TrimSpace(common.OptionMap[TvWatchOptionBaselineInitialized]), "true")
	common.OptionMapRWMutex.RUnlock()

	debounce := DefaultTvWatchDebounceSeconds
	if hasDebounce && strings.TrimSpace(debounceRaw) != "" {
		if parsed, err := strconv.Atoi(strings.TrimSpace(debounceRaw)); err == nil {
			debounce = min(max(parsed, MinTvWatchDebounceSeconds), MaxTvWatchDebounceSeconds)
		}
	}

	effectiveAPIBase := optAPIBase
	apiBaseSource := ""
	if effectiveAPIBase != "" {
		apiBaseSource = "option"
	} else if envBase := strings.TrimRight(strings.TrimSpace(os.Getenv(EnvTvWatchAPIBase)), "/"); envBase != "" {
		effectiveAPIBase = envBase
		apiBaseSource = "env"
	}

	effectiveAPIKey := optAPIKey
	apiKeySource := ""
	if effectiveAPIKey != "" {
		apiKeySource = "option"
	} else if envKey := strings.TrimSpace(os.Getenv(EnvTvWatchAPIKey)); envKey != "" {
		effectiveAPIKey = envKey
		apiKeySource = "env"
	}

	effectiveGateway := optGatewayBase
	gatewaySource := ""
	if effectiveGateway != "" {
		gatewaySource = "option"
	} else if srvAddr := strings.TrimRight(strings.TrimSpace(system_setting.ServerAddress), "/"); srvAddr != "" {
		if strings.HasSuffix(srvAddr, "/v1") {
			effectiveGateway = srvAddr
		} else {
			effectiveGateway = srvAddr + "/v1"
		}
		gatewaySource = "server_address"
	}

	return ResolvedTvWatchSetting{
		TvWatchSetting: TvWatchSetting{
			Enabled:             enabled,
			APIBase:             optAPIBase,
			GatewayBaseURL:      optGatewayBase,
			TokenId:             tokenId,
			DebounceSeconds:     debounce,
			BaselineInitialized: baselineInitialized,
		},
		EffectiveAPIBase:        effectiveAPIBase,
		APIBaseSource:           apiBaseSource,
		EffectiveAPIKey:         effectiveAPIKey,
		APIKeySet:               effectiveAPIKey != "",
		APIKeySource:            apiKeySource,
		EffectiveGatewayBaseURL: effectiveGateway,
		GatewayBaseURLSource:    gatewaySource,
	}
}
