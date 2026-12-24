package operation_setting

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
)

// UserChannelRPMOptionKey 存整份用户渠道限流配置（JSON）。它只能经
// /api/option/user_channel_rpm 带 revision 保存，通用的单项、批量写入口都拒绝它。
const UserChannelRPMOptionKey = "UserChannelRPMSetting"

const (
	UserChannelRPMModeObserve = "observe"
	UserChannelRPMModeEnforce = "enforce"

	// Redis 不可用时新请求的处置：self_only 只放行原授权下的自建候选（不计数、不切第三方），
	// reject 直接 503。
	UserChannelRPMRedisFailureSelfOnly = "self_only"
	UserChannelRPMRedisFailureReject   = "reject"
)

// 数值的安全上限。RPM 上限按单用户一分钟内的请求数取，足够覆盖平台容量；
// 时长都按秒配置，内部换成毫秒，上限保证换算后不溢出且 Redis 键寿命有界。
const (
	UserChannelRPMMaxPolicies       = 20
	UserChannelRPMMaxRPM            = 100000
	UserChannelRPMMaxHoldSeconds    = 86400
	UserChannelRPMMaxStableSeconds  = 86400
	UserChannelRPMMaxCooldown       = 604800
	UserChannelRPMMaxChannels       = 100
	UserChannelRPMMaxModels         = 200
	UserChannelRPMMaxModelNameRunes = 128
	UserChannelRPMMaxNameRunes      = 64
	UserChannelRPMMaxBusinessTokens = 200
)

// UserChannelRPMPolicyIDPattern 限制策略 ID：它是 Redis 计数桶的一部分，不能含冒号、花括号等分隔字符。
var UserChannelRPMPolicyIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

type UserChannelRPMPolicy struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
	Mode    string `json:"mode"`
	// Models 是经确认纳管的公开模型名。只有列在这里、且请求的授权范围里有受限渠道的模型才执行本策略，
	// 这样"自建尚未接入"和"自建临时故障"可以区分开。
	Models                []string `json:"models"`
	LimitedChannelIDs     []int    `json:"limited_channel_ids"`
	FallbackChannelIDs    []int    `json:"fallback_channel_ids"`
	UserRPM               int      `json:"user_rpm"`
	WarningPercent        int      `json:"warning_percent"`
	RecoveryPercent       int      `json:"recovery_percent"`
	FallbackHoldSeconds   int      `json:"fallback_hold_seconds"`
	RecoveryStableSeconds int      `json:"recovery_stable_seconds"`
	NotifyCooldownSeconds int      `json:"notify_cooldown_seconds"`
	WarningEnabled        bool     `json:"warning_enabled"`
	SwitchNotifyEnabled   bool     `json:"switch_notify_enabled"`
	// Epoch 是运行代次，由服务端在保存时维护：启用、观察与执行互转、渠道角色集合变化时更新，
	// 计数键带着它，旧代次的保持和预占不会被新代次读到。
	Epoch int64 `json:"epoch"`
}

type UserChannelRPMSetting struct {
	Enabled            bool                   `json:"enabled"`
	RedisFailureAction string                 `json:"redis_failure_action"`
	Policies           []UserChannelRPMPolicy `json:"policies"`
	// BusinessTokenIDs 是挂在个人账户下、但按业务 Key 处理的 API 密钥（如 iSelf 共享密钥），
	// 与业务 Key 一样完全不经过本功能。按服务端认证出的令牌 ID 判断，不看任何请求头。
	BusinessTokenIDs []int  `json:"business_token_ids"`
	Revision         int64  `json:"revision"`
	UpdatedBy        string `json:"updated_by,omitempty"`
	UpdatedAt        int64  `json:"updated_at,omitempty"`
}

// UserChannelRPMRuntimePolicy 是一条启用策略的编译结果，发布后不再修改。
type UserChannelRPMRuntimePolicy struct {
	ID                  string
	Name                string
	Enforce             bool
	Models              map[string]struct{}
	LimitedIDs          []int
	FallbackIDs         []int
	Limited             map[int]struct{}
	Fallback            map[int]struct{}
	RPM                 int
	WarningAt           int // A = ceil(R × warning% / 100)
	RecoveryAt          int // H = floor(R × recovery% / 100)
	HoldMs              int64
	StableMs            int64
	CooldownSeconds     int
	WarningEnabled      bool
	SwitchNotifyEnabled bool
	Epoch               int64
}

// UserChannelRPMRuntime 是请求路径读的不可变快照。
type UserChannelRPMRuntime struct {
	Enabled            bool
	Revision           int64
	RedisFailureReject bool
	Policies           []*UserChannelRPMRuntimePolicy
	byModel            map[string]*UserChannelRPMRuntimePolicy
	businessTokens     map[int]struct{}
}

var userChannelRPMRuntime atomic.Pointer[UserChannelRPMRuntime]
var userChannelRPMSetting atomic.Pointer[UserChannelRPMSetting]

func init() {
	userChannelRPMRuntime.Store(&UserChannelRPMRuntime{})
	defaultSetting := DefaultUserChannelRPMSetting()
	userChannelRPMSetting.Store(&defaultSetting)
}

func DefaultUserChannelRPMSetting() UserChannelRPMSetting {
	return UserChannelRPMSetting{RedisFailureAction: UserChannelRPMRedisFailureSelfOnly, Policies: []UserChannelRPMPolicy{}, BusinessTokenIDs: []int{}}
}

// DefaultUserChannelRPMSettingJSON 是出厂配置：总开关关闭，没有策略。
func DefaultUserChannelRPMSettingJSON() string {
	encoded, _ := common.Marshal(DefaultUserChannelRPMSetting())
	return string(encoded)
}

// GetUserChannelRPMRuntime 返回当前快照，永不为 nil。
func GetUserChannelRPMRuntime() *UserChannelRPMRuntime {
	return userChannelRPMRuntime.Load()
}

// GetUserChannelRPMSetting 返回当前已发布配置的副本。
func GetUserChannelRPMSetting() UserChannelRPMSetting {
	current := userChannelRPMSetting.Load()
	copied := *current
	copied.BusinessTokenIDs = slices.Clone(current.BusinessTokenIDs)
	copied.Policies = make([]UserChannelRPMPolicy, len(current.Policies))
	for i, policy := range current.Policies {
		policy.Models = slices.Clone(policy.Models)
		policy.LimitedChannelIDs = slices.Clone(policy.LimitedChannelIDs)
		policy.FallbackChannelIDs = slices.Clone(policy.FallbackChannelIDs)
		copied.Policies[i] = policy
	}
	return copied
}

// LoadUserChannelRPMSettingJSON 解析、校验并发布配置。库里的值无法通过校验时（例如被手工改坏）
// 发布关闭状态的快照：宁可让新功能整体失效，也不按一份半合法的配置限流或切换。
func LoadUserChannelRPMSettingJSON(raw string) error {
	parsed, err := ParseUserChannelRPMSetting(raw)
	if err == nil {
		err = parsed.Validate()
	}
	if err != nil {
		disabled := DefaultUserChannelRPMSetting()
		userChannelRPMSetting.Store(&disabled)
		userChannelRPMRuntime.Store(&UserChannelRPMRuntime{})
		return fmt.Errorf("invalid %s, feature disabled: %w", UserChannelRPMOptionKey, err)
	}
	userChannelRPMSetting.Store(&parsed)
	userChannelRPMRuntime.Store(parsed.Compile())
	return nil
}

func ParseUserChannelRPMSetting(raw string) (UserChannelRPMSetting, error) {
	setting := DefaultUserChannelRPMSetting()
	if strings.TrimSpace(raw) == "" {
		return setting, nil
	}
	if err := common.UnmarshalJsonStr(raw, &setting); err != nil {
		return setting, err
	}
	setting.Normalize()
	return setting, nil
}

// Normalize 去掉首尾空白、去重并排序 ID 列表；不改变任何数值。
func (s *UserChannelRPMSetting) Normalize() {
	s.RedisFailureAction = strings.TrimSpace(s.RedisFailureAction)
	if s.RedisFailureAction == "" {
		s.RedisFailureAction = UserChannelRPMRedisFailureSelfOnly
	}
	if s.Policies == nil {
		s.Policies = []UserChannelRPMPolicy{}
	}
	s.BusinessTokenIDs = normalizeIDList(s.BusinessTokenIDs)
	for i := range s.Policies {
		policy := &s.Policies[i]
		policy.ID = strings.TrimSpace(policy.ID)
		policy.Name = strings.TrimSpace(policy.Name)
		policy.Mode = strings.ToLower(strings.TrimSpace(policy.Mode))
		policy.LimitedChannelIDs = normalizeIDList(policy.LimitedChannelIDs)
		policy.FallbackChannelIDs = normalizeIDList(policy.FallbackChannelIDs)
		models := make([]string, 0, len(policy.Models))
		for _, name := range policy.Models {
			name = strings.TrimSpace(name)
			if name != "" && !slices.Contains(models, name) {
				models = append(models, name)
			}
		}
		slices.Sort(models)
		policy.Models = models
	}
}

func normalizeIDList(ids []int) []int {
	out := slices.Clone(ids)
	slices.Sort(out)
	out = slices.Compact(out)
	if out == nil {
		out = []int{}
	}
	return out
}

// UserChannelRPMFieldError 指出一个具体字段的问题，Field 形如 policies[0].user_rpm，Code 供前端本地化。
type UserChannelRPMFieldError struct {
	Field   string         `json:"field"`
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Params  map[string]any `json:"params,omitempty"`
}

type UserChannelRPMValidationError struct {
	Errors []UserChannelRPMFieldError
}

func (e *UserChannelRPMValidationError) Error() string {
	parts := make([]string, 0, len(e.Errors))
	for _, item := range e.Errors {
		parts = append(parts, item.Field+": "+item.Message)
	}
	return strings.Join(parts, "; ")
}

func (e *UserChannelRPMValidationError) add(field, code, message string, params map[string]any) {
	e.Errors = append(e.Errors, UserChannelRPMFieldError{Field: field, Code: code, Message: message, Params: params})
}

// Validate 只做不依赖数据库的结构校验；渠道是否存在由保存接口另外检查。
// 停用的策略同样要通过数值校验，以便提前配置；渠道与模型的跨策略冲突只在启用策略之间检查。
func (s *UserChannelRPMSetting) Validate() error {
	verr := &UserChannelRPMValidationError{}
	if s.RedisFailureAction != UserChannelRPMRedisFailureSelfOnly && s.RedisFailureAction != UserChannelRPMRedisFailureReject {
		verr.add("redis_failure_action", "invalid_redis_failure_action", "redis_failure_action must be self_only or reject", nil)
	}
	if len(s.Policies) > UserChannelRPMMaxPolicies {
		verr.add("policies", "too_many_policies", fmt.Sprintf("at most %d policies", UserChannelRPMMaxPolicies), map[string]any{"max": UserChannelRPMMaxPolicies})
	}
	if len(s.BusinessTokenIDs) > UserChannelRPMMaxBusinessTokens {
		verr.add("business_token_ids", "too_many_business_tokens", fmt.Sprintf("at most %d keys", UserChannelRPMMaxBusinessTokens), map[string]any{"max": UserChannelRPMMaxBusinessTokens})
	}
	for _, id := range s.BusinessTokenIDs {
		if id <= 0 {
			verr.add("business_token_ids", "invalid_token_id", fmt.Sprintf("invalid key id %d", id), map[string]any{"id": id})
		}
	}
	seenIDs := map[string]int{}
	channelOwner := map[int]string{}
	modelOwner := map[string]string{}
	for i, policy := range s.Policies {
		prefix := fmt.Sprintf("policies[%d]", i)
		if !UserChannelRPMPolicyIDPattern.MatchString(policy.ID) {
			verr.add(prefix+".id", "invalid_id", "id must match ^[a-z0-9][a-z0-9_-]{0,31}$", nil)
		} else if _, duplicate := seenIDs[policy.ID]; duplicate {
			verr.add(prefix+".id", "duplicate_id", "duplicate policy id "+policy.ID, map[string]any{"id": policy.ID})
		}
		seenIDs[policy.ID] = i
		if policy.Name == "" {
			verr.add(prefix+".name", "name_required", "name is required", nil)
		} else if utf8.RuneCountInString(policy.Name) > UserChannelRPMMaxNameRunes {
			verr.add(prefix+".name", "name_too_long", fmt.Sprintf("name must be at most %d characters", UserChannelRPMMaxNameRunes), map[string]any{"max": UserChannelRPMMaxNameRunes})
		}
		if policy.Mode != UserChannelRPMModeObserve && policy.Mode != UserChannelRPMModeEnforce {
			verr.add(prefix+".mode", "invalid_mode", "mode must be observe or enforce", nil)
		}
		if policy.UserRPM < 1 || policy.UserRPM > UserChannelRPMMaxRPM {
			verr.add(prefix+".user_rpm", "rpm_out_of_range", fmt.Sprintf("user_rpm must be an integer between 1 and %d", UserChannelRPMMaxRPM), map[string]any{"min": 1, "max": UserChannelRPMMaxRPM})
		}
		if policy.WarningPercent < 1 || policy.WarningPercent > 100 {
			verr.add(prefix+".warning_percent", "warning_out_of_range", "warning_percent must be an integer between 1 and 100", nil)
		}
		if policy.RecoveryPercent < 1 || policy.RecoveryPercent >= policy.WarningPercent {
			verr.add(prefix+".recovery_percent", "recovery_out_of_range", "recovery_percent must be at least 1 and lower than warning_percent", nil)
		}
		if policy.FallbackHoldSeconds < 0 || policy.FallbackHoldSeconds > UserChannelRPMMaxHoldSeconds {
			verr.add(prefix+".fallback_hold_seconds", "hold_out_of_range", fmt.Sprintf("fallback_hold_seconds must be between 0 and %d", UserChannelRPMMaxHoldSeconds), map[string]any{"max": UserChannelRPMMaxHoldSeconds})
		}
		if policy.RecoveryStableSeconds < 1 || policy.RecoveryStableSeconds > UserChannelRPMMaxStableSeconds {
			verr.add(prefix+".recovery_stable_seconds", "stable_out_of_range", fmt.Sprintf("recovery_stable_seconds must be between 1 and %d", UserChannelRPMMaxStableSeconds), map[string]any{"max": UserChannelRPMMaxStableSeconds})
		}
		if policy.NotifyCooldownSeconds < 1 || policy.NotifyCooldownSeconds > UserChannelRPMMaxCooldown {
			verr.add(prefix+".notify_cooldown_seconds", "cooldown_out_of_range", fmt.Sprintf("notify_cooldown_seconds must be between 1 and %d", UserChannelRPMMaxCooldown), map[string]any{"max": UserChannelRPMMaxCooldown})
		}
		for _, field := range []struct {
			name string
			ids  []int
		}{{"limited_channel_ids", policy.LimitedChannelIDs}, {"fallback_channel_ids", policy.FallbackChannelIDs}} {
			if len(field.ids) > UserChannelRPMMaxChannels {
				verr.add(prefix+"."+field.name, "too_many_channels", fmt.Sprintf("at most %d channels", UserChannelRPMMaxChannels), map[string]any{"max": UserChannelRPMMaxChannels})
			}
			for _, id := range field.ids {
				if id <= 0 {
					verr.add(prefix+"."+field.name, "invalid_channel_id", fmt.Sprintf("invalid channel id %d", id), map[string]any{"id": id})
				}
			}
		}
		for _, id := range policy.LimitedChannelIDs {
			if slices.Contains(policy.FallbackChannelIDs, id) {
				verr.add(prefix+".fallback_channel_ids", "channel_in_both", fmt.Sprintf("channel %d is both limited and fallback", id), map[string]any{"id": id})
			}
		}
		if len(policy.Models) > UserChannelRPMMaxModels {
			verr.add(prefix+".models", "too_many_models", fmt.Sprintf("at most %d models", UserChannelRPMMaxModels), map[string]any{"max": UserChannelRPMMaxModels})
		}
		for _, name := range policy.Models {
			if utf8.RuneCountInString(name) > UserChannelRPMMaxModelNameRunes {
				verr.add(prefix+".models", "model_name_too_long", "model name too long: "+name, map[string]any{"model": name})
			}
		}
		if !policy.Enabled {
			continue
		}
		// 本期启用的策略必须同时有自建和备用渠道；只有自建的场景用 Key 授权池即可实现。
		if len(policy.LimitedChannelIDs) == 0 {
			verr.add(prefix+".limited_channel_ids", "limited_required", "an enabled policy needs at least one limited channel", nil)
		}
		if len(policy.FallbackChannelIDs) == 0 {
			verr.add(prefix+".fallback_channel_ids", "fallback_required", "an enabled policy needs at least one fallback channel", nil)
		}
		if len(policy.Models) == 0 {
			verr.add(prefix+".models", "models_required", "an enabled policy needs at least one managed model", nil)
		}
		// 启用策略之间同一物理渠道不能重复使用，角色互换也算冲突。
		for _, id := range slices.Concat(policy.LimitedChannelIDs, policy.FallbackChannelIDs) {
			if owner, taken := channelOwner[id]; taken && owner != policy.ID {
				verr.add(prefix+".channels", "channel_conflict", fmt.Sprintf("channel %d is already used by enabled policy %s", id, owner), map[string]any{"id": id, "policy": owner})
				continue
			}
			channelOwner[id] = policy.ID
		}
		for _, name := range policy.Models {
			if owner, taken := modelOwner[name]; taken && owner != policy.ID {
				verr.add(prefix+".models", "model_conflict", fmt.Sprintf("model %s is already managed by enabled policy %s", name, owner), map[string]any{"model": name, "policy": owner})
				continue
			}
			modelOwner[name] = policy.ID
		}
	}
	if len(verr.Errors) > 0 {
		return verr
	}
	return nil
}

// Compile 生成请求路径使用的快照。只编译启用的策略；总开关关闭时快照为空。
func (s *UserChannelRPMSetting) Compile() *UserChannelRPMRuntime {
	runtime := &UserChannelRPMRuntime{
		Enabled:            s.Enabled,
		Revision:           s.Revision,
		RedisFailureReject: s.RedisFailureAction == UserChannelRPMRedisFailureReject,
		byModel:            map[string]*UserChannelRPMRuntimePolicy{},
		businessTokens:     map[int]struct{}{},
	}
	if !s.Enabled {
		return runtime
	}
	for _, id := range s.BusinessTokenIDs {
		runtime.businessTokens[id] = struct{}{}
	}
	for _, policy := range s.Policies {
		if !policy.Enabled {
			continue
		}
		compiled := &UserChannelRPMRuntimePolicy{
			ID:                  policy.ID,
			Name:                policy.Name,
			Enforce:             policy.Mode == UserChannelRPMModeEnforce,
			Models:              map[string]struct{}{},
			LimitedIDs:          slices.Clone(policy.LimitedChannelIDs),
			FallbackIDs:         slices.Clone(policy.FallbackChannelIDs),
			Limited:             map[int]struct{}{},
			Fallback:            map[int]struct{}{},
			RPM:                 policy.UserRPM,
			WarningAt:           (policy.UserRPM*policy.WarningPercent + 99) / 100,
			RecoveryAt:          policy.UserRPM * policy.RecoveryPercent / 100,
			HoldMs:              int64(policy.FallbackHoldSeconds) * 1000,
			StableMs:            int64(policy.RecoveryStableSeconds) * 1000,
			CooldownSeconds:     policy.NotifyCooldownSeconds,
			WarningEnabled:      policy.WarningEnabled,
			SwitchNotifyEnabled: policy.SwitchNotifyEnabled,
			Epoch:               policy.Epoch,
		}
		for _, name := range policy.Models {
			compiled.Models[name] = struct{}{}
			runtime.byModel[name] = compiled
		}
		for _, id := range policy.LimitedChannelIDs {
			compiled.Limited[id] = struct{}{}
		}
		for _, id := range policy.FallbackChannelIDs {
			compiled.Fallback[id] = struct{}{}
		}
		runtime.Policies = append(runtime.Policies, compiled)
	}
	return runtime
}

// PolicyForModel 按请求的实际公开模型名找策略：先精确匹配，再按调用方给的归一化名匹配
// （推理后缀、@ 修饰等），防止换写法绕过计数。保存时已保证一个模型名只属于一条启用策略。
func (r *UserChannelRPMRuntime) PolicyForModel(modelName string, normalized string) *UserChannelRPMRuntimePolicy {
	if r == nil || !r.Enabled || modelName == "" {
		return nil
	}
	if policy, ok := r.byModel[modelName]; ok {
		return policy
	}
	if normalized != "" && normalized != modelName {
		return r.byModel[normalized]
	}
	return nil
}

// IsBusinessToken 报告这把 API 密钥是否按业务 Key 处理（例如 iSelf 共享密钥）。
func (r *UserChannelRPMRuntime) IsBusinessToken(tokenID int) bool {
	if r == nil {
		return false
	}
	_, ok := r.businessTokens[tokenID]
	return ok
}

// HasEnforcedPolicy 报告是否有执行模式的策略在运行。
func (r *UserChannelRPMRuntime) HasEnforcedPolicy() bool {
	return r.HasEnabledPolicy() && slices.ContainsFunc(r.Policies, func(policy *UserChannelRPMRuntimePolicy) bool { return policy.Enforce })
}

// HasEnabledPolicy 报告是否有任何策略在运行（含观察模式）。
func (r *UserChannelRPMRuntime) HasEnabledPolicy() bool {
	return r != nil && r.Enabled && len(r.Policies) > 0
}

var ErrUserChannelRPMOptionReadOnly = errors.New(UserChannelRPMOptionKey + " can only be saved through /api/option/user_channel_rpm")
