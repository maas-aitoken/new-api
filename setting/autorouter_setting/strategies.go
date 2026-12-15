package autorouter_setting

import (
	"fmt"
	"maps"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/autorouter"
)

const (
	StrategyTypeRemoteHTTP = "remote_http"
	// StrategyTypeBuiltin 是网关进程内的兜底选路，只能通过保留 ID BuiltinStrategyID 引用，不可注册。
	StrategyTypeBuiltin = "builtin"
	// BuiltinStrategyID 是内置兜底策略的保留 ID：注册表为空时它就是主策略，
	// 其余策略超时、报错、弃权或没有合法决策时最后由它选路。
	BuiltinStrategyID = "builtin"

	DefaultRemoteStrategyTimeoutMs = 1500
	MinRemoteStrategyTimeoutMs     = 50
	MaxRemoteStrategyTimeoutMs     = 30000
	MaxMessageWindowCount          = 200
	MaxShadowStrategies            = 4
)

// 分流一致性哈希的粘性粒度。
const (
	BucketingUnitToken        = "token"         // 按 token_id 分桶（默认，保护多轮缓存且隔离租户密钥）
	BucketingUnitUser         = "user"          // 按 user_id 分桶
	BucketingUnitTokenSession = "token_session" // 按 token_id + session_id 分桶（无会话退回 token_id）
)

var validBucketingUnits = []string{BucketingUnitToken, BucketingUnitUser, BucketingUnitTokenSession}

// StrategyConfig 定义一个可插拔外部 Auto 选路服务的静态注册项（不含明文密钥）。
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

func (c StrategyConfig) EffectiveTimeoutMs() int {
	if c.TimeoutMs < MinRemoteStrategyTimeoutMs || c.TimeoutMs > MaxRemoteStrategyTimeoutMs {
		return DefaultRemoteStrategyTimeoutMs
	}
	return c.TimeoutMs
}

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
	// ActiveStrategy 是未命中白名单与实验桶时的默认主策略；未显式填写且仅注册了策略时默认取第一条策略。
	ActiveStrategy string `json:"active_strategy,omitempty"`
	// FallbackStrategy 是主策略超时、报错、弃权或返回非法候选时先回退的外部策略 ID；
	// 空值或 "none" 表示不经外部兜底，直接交给内置兜底策略。
	FallbackStrategy string            `json:"fallback_strategy,omitempty"`
	ShadowStrategy   string            `json:"shadow_strategy,omitempty"`
	ShadowStrategies []string          `json:"shadow_strategies,omitempty"`
	Allowlist        []AllowlistRule   `json:"allowlist,omitempty"`
	Experiment       *ExperimentConfig `json:"experiment,omitempty"`
}

const FallbackDisabled = "none"

// EffectiveShadowStrategies 合并并去重配置的旁路暗跑策略列表（向后兼容旧单值 shadow_strategy）。
func (p TrafficPolicy) EffectiveShadowStrategies() []string {
	var out []string
	seen := make(map[string]bool)
	add := func(raw string) {
		id := strings.TrimSpace(raw)
		if id == "" || id == FallbackDisabled || seen[id] {
			return
		}
		seen[id] = true
		out = append(out, id)
	}
	for _, item := range p.ShadowStrategies {
		add(item)
	}
	add(p.ShadowStrategy)
	return out
}

// EffectiveActiveStrategy 返回当前默认生效的主策略 ID：未显式填写时取首条注册策略，注册表为空时是内置兜底策略。
func (s *AutoRouterSetting) EffectiveActiveStrategy() string {
	if s == nil {
		return ""
	}
	if id := strings.TrimSpace(s.TrafficPolicy.ActiveStrategy); id != "" {
		return id
	}
	if len(s.Strategies) > 0 {
		return strings.TrimSpace(s.Strategies[0].ID)
	}
	return BuiltinStrategyID
}

// Ready 报告网关是否已配置有效可调用的主选路策略。
func (s *AutoRouterSetting) Ready() bool {
	if s == nil {
		return false
	}
	_, ok := s.LookupStrategy(s.EffectiveActiveStrategy())
	return ok
}

// LookupStrategy 按 ID 查找已注册的外部选路策略。
func (s *AutoRouterSetting) LookupStrategy(id string) (StrategyConfig, bool) {
	if s == nil {
		return StrategyConfig{}, false
	}
	id = strings.TrimSpace(id)
	if id == "" || id == FallbackDisabled {
		return StrategyConfig{}, false
	}
	if id == BuiltinStrategyID {
		return StrategyConfig{ID: BuiltinStrategyID, Type: StrategyTypeBuiltin}, true
	}
	for _, cfg := range s.Strategies {
		if strings.TrimSpace(cfg.ID) == id {
			if cfg.Type == "" {
				cfg.Type = StrategyTypeRemoteHTTP
			}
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

// StrategyKeySources 返回各策略调用密钥的脱敏来源标记（"option" | "env" | ""），绝不返回密钥原文。
func (s *AutoRouterSetting) StrategyKeySources() map[string]string {
	sources := make(map[string]string)
	if s == nil {
		return sources
	}
	for _, cfg := range s.Strategies {
		id := strings.TrimSpace(cfg.ID)
		if id == "" {
			continue
		}
		switch {
		case strings.TrimSpace(s.StrategyAPIKey[id]) != "":
			sources[id] = SourceOption
		case strings.TrimSpace(cfg.APIKeyEnv) != "" && strings.TrimSpace(os.Getenv(strings.TrimSpace(cfg.APIKeyEnv))) != "":
			sources[id] = SourceEnv
		default:
			sources[id] = ""
		}
	}
	return sources
}

// MergeStrategyAPIKeys 将增量提交的策略密钥字典与现有库内密钥合并：
// 非空值更新对应策略密钥，显式空串 "" 清除该策略已保存的密钥，未出现的策略保留原值。
func (s *AutoRouterSetting) MergeStrategyAPIKeys(patchRaw string) (string, error) {
	if err := validateStrategyAPIKeyMap(patchRaw); err != nil {
		return "", err
	}
	var patch map[string]string
	if !decodeJSON(patchRaw, &patch) {
		return "", common.NewMessage("Must be a JSON object mapping strategy_id to api_key")
	}
	merged := make(map[string]string)
	if s != nil && len(s.StrategyAPIKey) > 0 {
		maps.Copy(merged, s.StrategyAPIKey)
	}
	for rawID, rawSecret := range patch {
		id := strings.TrimSpace(rawID)
		secret := strings.TrimSpace(rawSecret)
		if id == "" {
			continue
		}
		if secret == "" {
			delete(merged, id)
		} else {
			merged[id] = secret
		}
	}
	encoded, err := common.Marshal(merged)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

func validateStrategiesOption(raw string) error {
	var list []StrategyConfig
	if !decodeJSON(raw, &list) {
		return common.NewMessage("Invalid auto router strategies configuration")
	}
	seen := map[string]bool{}
	for _, item := range list {
		id := strings.TrimSpace(item.ID)
		if id == "" || id == FallbackDisabled || id == BuiltinStrategyID || seen[id] {
			return common.NewMessage("Each custom strategy must have a unique non-reserved id")
		}
		if err := plainText(id, 64); err != nil {
			return err
		}
		seen[id] = true
		if item.Type != "" && item.Type != StrategyTypeRemoteHTTP {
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
		if !allowNone && id == FallbackDisabled {
			return common.NewMessage("Invalid strategy id {{id}}", map[string]any{"id": id})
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
	seenShadows := map[string]bool{}
	for _, rawID := range policy.ShadowStrategies {
		id := strings.TrimSpace(rawID)
		if id == "" || seenShadows[id] {
			return common.NewMessage("Shadow strategies must not contain empty or duplicate ids")
		}
		if err := checkStrategyID(id, false); err != nil {
			return err
		}
		seenShadows[id] = true
	}
	if len(policy.EffectiveShadowStrategies()) > MaxShadowStrategies {
		return common.NewMessage("At most {{max}} shadow strategies can be enabled at once", map[string]any{"max": MaxShadowStrategies})
	}
	// 旁路暗跑只对比外部策略；内置兜底策略在线上本来就随时可用，不需要暗跑。
	if slices.Contains(policy.EffectiveShadowStrategies(), BuiltinStrategyID) {
		return common.NewMessage("Invalid strategy id {{id}}", map[string]any{"id": BuiltinStrategyID})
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
		if strings.TrimSpace(id) == "" {
			return common.NewMessage("Strategy id must not be empty")
		}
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
