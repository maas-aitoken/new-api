package autorouter_setting

import (
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/autorouter"
)

const (
	// StrategyBuiltin 是网关内置的默认 Auto 选路策略 ID。
	StrategyBuiltin = "builtin"

	StrategyTypeBuiltin    = "builtin"
	StrategyTypeRemoteHTTP = "remote_http"

	DefaultRemoteStrategyTimeoutMs = 1500
	MinRemoteStrategyTimeoutMs     = 50
	MaxRemoteStrategyTimeoutMs     = 30000
	MaxMessageWindowCount          = 200
)

// 分流一致性哈希的粘性粒度。
const (
	BucketingUnitToken        = "token"         // 按 token_id 分桶（默认，保护多轮缓存且隔离租户密钥）
	BucketingUnitUser         = "user"          // 按 user_id 分桶
	BucketingUnitTokenSession = "token_session" // 按 token_id + session_id 分桶（无会话退回 token_id）
)

var validBucketingUnits = []string{BucketingUnitToken, BucketingUnitUser, BucketingUnitTokenSession}

// StrategyConfig 定义一个可插拔 Auto 选路策略的静态注册项（不含明文密钥）。
type StrategyConfig struct {
	ID                   string   `json:"id"`
	Type                 string   `json:"type"`
	Endpoint             string   `json:"endpoint,omitempty"`
	APIKeyEnv            string   `json:"api_key_env,omitempty"`
	TimeoutMs            int      `json:"timeout_ms,omitempty"`
	CandidateModels      []string `json:"candidate_models,omitempty"`
	NeedSchedulerPreview bool     `json:"need_scheduler_preview,omitempty"`
	RerouteOnRetry       bool     `json:"reroute_on_retry,omitempty"`
	MessagesMode         string   `json:"messages_mode,omitempty"`
	HeadMessages         int      `json:"head_messages,omitempty"`
	TailMessages         int      `json:"tail_messages,omitempty"`
}

// EffectiveTimeoutMs 返回策略单次调用的有效超时毫秒数。
func (c StrategyConfig) EffectiveTimeoutMs() int {
	if c.TimeoutMs < MinRemoteStrategyTimeoutMs || c.TimeoutMs > MaxRemoteStrategyTimeoutMs {
		return DefaultRemoteStrategyTimeoutMs
	}
	return c.TimeoutMs
}

// EffectiveMessagesWindow 返回归一化后的消息裁剪窗口规格。
func (c StrategyConfig) EffectiveMessagesWindow() autorouter.MessageWindowSpec {
	mode := c.MessagesMode
	if mode != autorouter.MessagesModeWindow && mode != autorouter.MessagesModeFullSanitized {
		mode = autorouter.MessagesModeNone
	}
	return autorouter.MessageWindowSpec{
		Mode: mode,
		Head: min(max(c.HeadMessages, 0), MaxMessageWindowCount),
		Tail: min(max(c.TailMessages, 0), MaxMessageWindowCount),
	}
}

// AllowlistRule 支持按指定用户或令牌定向切到目标策略（金丝雀定向白名单，优先于百分比分桶）。
type AllowlistRule struct {
	UserIDs    []int  `json:"user_ids,omitempty"`
	TokenIDs   []int  `json:"token_ids,omitempty"`
	StrategyID string `json:"strategy_id"`
	Variant    string `json:"variant,omitempty"`
}

// ExperimentBucket 是万分位（0..10000）一致性哈希分桶项。
type ExperimentBucket struct {
	Variant    string `json:"variant"`
	StrategyID string `json:"strategy_id"`
	WeightBps  int    `json:"weight_bps"`
}

// ExperimentConfig 定义在线灰度 / A/B 正交对比实验的分桶规则。
type ExperimentConfig struct {
	ID      string             `json:"id"`
	Salt    string             `json:"salt,omitempty"`
	Unit    string             `json:"unit,omitempty"`
	Buckets []ExperimentBucket `json:"buckets"`
}

// TrafficPolicy 控制 Auto 流量的策略选择、定向灰度、A/B 分桶、旁路暗跑与异常兜底。
type TrafficPolicy struct {
	// ActiveStrategy 是未命中白名单与实验桶时的主策略，空值默认为 "builtin"。
	ActiveStrategy string `json:"active_strategy,omitempty"`
	// FallbackStrategy 是远程策略超时、报错、弃权或返回非法候选时自动回退的兜底策略；
	// 空值默认回退到 "builtin"，显式设为 "none" 表示禁用兜底直接报错。
	FallbackStrategy string            `json:"fallback_strategy,omitempty"`
	ShadowStrategy   string            `json:"shadow_strategy,omitempty"`
	Allowlist        []AllowlistRule   `json:"allowlist,omitempty"`
	Experiment       *ExperimentConfig `json:"experiment,omitempty"`
}

const FallbackDisabled = "none"

// BuiltinStrategyConfig 返回默认内置策略的等价描述。
func BuiltinStrategyConfig() StrategyConfig {
	return StrategyConfig{
		ID:                   StrategyBuiltin,
		Type:                 StrategyTypeBuiltin,
		NeedSchedulerPreview: true,
		RerouteOnRetry:       true,
		MessagesMode:         autorouter.MessagesModeNone,
	}
}

// LookupStrategy 按 ID 查找已启用策略；"builtin" 始终内置可用。
func (s *AutoRouterSetting) LookupStrategy(id string) (StrategyConfig, bool) {
	id = strings.TrimSpace(id)
	if id == "" || id == StrategyBuiltin {
		return BuiltinStrategyConfig(), true
	}
	for _, cfg := range s.Strategies {
		if cfg.ID == id {
			return cfg, true
		}
	}
	return StrategyConfig{}, false
}

// ResolveStrategyAPIKey 读取远程策略的调用凭证：库内只写字典优先，其次是该策略声明的环境变量。
func (s *AutoRouterSetting) ResolveStrategyAPIKey(cfg StrategyConfig) string {
	if s != nil && len(s.StrategyAPIKey) > 0 {
		if key := strings.TrimSpace(s.StrategyAPIKey[cfg.ID]); key != "" {
			return key
		}
	}
	if envName := strings.TrimSpace(cfg.APIKeyEnv); envName != "" {
		return strings.TrimSpace(os.Getenv(envName))
	}
	return ""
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

func validateStrategiesOption(raw string) error {
	var list []StrategyConfig
	if !decodeJSON(raw, &list) {
		return common.NewMessage("Invalid auto router strategies configuration")
	}
	seen := map[string]bool{StrategyBuiltin: true}
	for _, item := range list {
		id := strings.TrimSpace(item.ID)
		if id == "" || id == FallbackDisabled || seen[id] {
			return common.NewMessage("Each custom strategy must have a unique non-reserved id")
		}
		if err := plainText(id, 64); err != nil {
			return err
		}
		seen[id] = true
		if item.Type != StrategyTypeRemoteHTTP {
			return common.NewMessage("Custom strategy {{id}} must have type remote_http", map[string]any{"id": id})
		}
		if err := validateHTTPURL(item.Endpoint); err != nil {
			return err
		}
		if item.APIKeyEnv != "" {
			if err := plainText(item.APIKeyEnv, 128); err != nil {
				return err
			}
		}
		if item.TimeoutMs != 0 && (item.TimeoutMs < MinRemoteStrategyTimeoutMs || item.TimeoutMs > MaxRemoteStrategyTimeoutMs) {
			return common.NewMessage("Must be an integer between {{min}} and {{max}}", map[string]any{"min": MinRemoteStrategyTimeoutMs, "max": MaxRemoteStrategyTimeoutMs})
		}
		switch item.MessagesMode {
		case "", autorouter.MessagesModeNone, autorouter.MessagesModeFullSanitized:
		case autorouter.MessagesModeWindow:
			if item.HeadMessages < 0 || item.HeadMessages > MaxMessageWindowCount ||
				item.TailMessages < 0 || item.TailMessages > MaxMessageWindowCount ||
				(item.HeadMessages == 0 && item.TailMessages == 0) {
				return common.NewMessage("Window messages mode requires head_messages or tail_messages between 1 and {{max}}", map[string]any{"max": MaxMessageWindowCount})
			}
		default:
			return common.NewMessage("Invalid messages_mode for strategy {{id}}", map[string]any{"id": id})
		}
	}
	return nil
}

func validateTrafficPolicyOption(raw string) error {
	var policy TrafficPolicy
	if !decodeJSON(raw, &policy) {
		return common.NewMessage("Invalid auto router traffic policy")
	}
	checkStrategyID := func(id string, allowNone bool) error {
		if id == "" {
			return nil
		}
		if allowNone && id == FallbackDisabled {
			return nil
		}
		return plainText(id, 64)
	}
	if err := checkStrategyID(policy.ActiveStrategy, false); err != nil {
		return err
	}
	if err := checkStrategyID(policy.FallbackStrategy, true); err != nil {
		return err
	}
	if err := checkStrategyID(policy.ShadowStrategy, false); err != nil {
		return err
	}
	for _, rule := range policy.Allowlist {
		if strings.TrimSpace(rule.StrategyID) == "" || rule.StrategyID == FallbackDisabled {
			return common.NewMessage("Allowlist rule requires a valid strategy_id")
		}
		if err := plainText(rule.StrategyID, 64); err != nil {
			return err
		}
		if rule.Variant != "" {
			if err := plainText(rule.Variant, 64); err != nil {
				return err
			}
		}
		if len(rule.UserIDs) == 0 && len(rule.TokenIDs) == 0 {
			return common.NewMessage("Allowlist rule must specify user_ids or token_ids")
		}
	}
	if exp := policy.Experiment; exp != nil {
		if strings.TrimSpace(exp.ID) == "" {
			return common.NewMessage("Experiment id is required")
		}
		if err := plainText(exp.ID, 64); err != nil {
			return err
		}
		if exp.Unit != "" && !slices.Contains(validBucketingUnits, exp.Unit) {
			return common.NewMessage(fmt.Sprintf("Invalid experiment unit %q", exp.Unit))
		}
		totalBps := 0
		seenVariants := map[string]bool{}
		for _, bucket := range exp.Buckets {
			if strings.TrimSpace(bucket.Variant) == "" || seenVariants[bucket.Variant] {
				return common.NewMessage("Each experiment bucket must have a unique variant name")
			}
			if err := plainText(bucket.Variant, 64); err != nil {
				return err
			}
			seenVariants[bucket.Variant] = true
			if strings.TrimSpace(bucket.StrategyID) == "" || bucket.StrategyID == FallbackDisabled {
				return common.NewMessage("Experiment bucket requires a valid strategy_id")
			}
			if err := plainText(bucket.StrategyID, 64); err != nil {
				return err
			}
			if bucket.WeightBps <= 0 || bucket.WeightBps > 10000 {
				return common.NewMessage("Bucket weight_bps must be between 1 and 10000")
			}
			totalBps += bucket.WeightBps
		}
		if totalBps > 10000 {
			return common.NewMessage("Total experiment weight_bps must not exceed 10000")
		}
	}
	return nil
}

func validateStrategyAPIKeyMap(raw string) error {
	var keys map[string]string
	if !decodeJSON(raw, &keys) {
		return common.NewMessage("Must be a JSON object mapping strategy_id to api_key")
	}
	for id, secret := range keys {
		if err := plainText(id, 64); err != nil {
			return err
		}
		if err := plainText(secret, 512); err != nil {
			return err
		}
	}
	return nil
}

func validateHTTPURL(raw string) error {
	if err := plainText(raw, 2048); err != nil {
		return err
	}
	parsed, err := url.ParseRequestURI(raw)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return common.NewMessage("Must be an http or https URL")
	}
	return nil
}
