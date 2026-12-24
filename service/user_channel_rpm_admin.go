package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/go-redis/redis/v8"
)

const (
	userChannelRPMRevisionKey = userChannelRPMKeyNamespace + "config_revision"
	userChannelRPMNodesKey    = userChannelRPMKeyNamespace + "nodes"
)

// ---- 观测：本实例的低基数计数和 Redis 耗时，管理端读取 ----

var userChannelRPMStats struct {
	sync.Mutex
	counts map[string]int64
}

var userChannelRPMLatency struct {
	calls   atomic.Int64
	totalUs atomic.Int64
	maxUs   atomic.Int64
}

func userChannelRPMCount(event string) {
	userChannelRPMStats.Lock()
	defer userChannelRPMStats.Unlock()
	if userChannelRPMStats.counts == nil {
		userChannelRPMStats.counts = map[string]int64{}
	}
	userChannelRPMStats.counts[event]++
}

func userChannelRPMObserveLatency(elapsed time.Duration) {
	us := elapsed.Microseconds()
	userChannelRPMLatency.calls.Add(1)
	userChannelRPMLatency.totalUs.Add(us)
	for {
		current := userChannelRPMLatency.maxUs.Load()
		if us <= current || userChannelRPMLatency.maxUs.CompareAndSwap(current, us) {
			return
		}
	}
}

// UserChannelRPMStatsSnapshot 返回本实例自启动以来的事件计数和 Redis 耗时。
func UserChannelRPMStatsSnapshot() map[string]int64 {
	userChannelRPMStats.Lock()
	snapshot := make(map[string]int64, len(userChannelRPMStats.counts)+3)
	for key, value := range userChannelRPMStats.counts {
		snapshot[key] = value
	}
	userChannelRPMStats.Unlock()
	calls := userChannelRPMLatency.calls.Load()
	snapshot["redis_calls"] = calls
	if calls > 0 {
		snapshot["redis_avg_us"] = userChannelRPMLatency.totalUs.Load() / calls
	}
	snapshot["redis_max_us"] = userChannelRPMLatency.maxUs.Load()
	return snapshot
}

// ---- 多实例版本：保存时把 revision 登记到 Redis，各实例发现自己落后就立刻重载 ----

var userChannelRPMRevisionCheck struct {
	sync.Mutex
	checkedAt  time.Time
	reportedAt time.Time
}

const userChannelRPMPublishRevisionScript = `
local current = tonumber(redis.call('GET', KEYS[1]) or '0')
if tonumber(ARGV[1]) > current then redis.call('SET', KEYS[1], ARGV[1]) end
return 1
`

var userChannelRPMPublishRevision = redis.NewScript(userChannelRPMPublishRevisionScript)

// checkUserChannelRPMRevision 每秒至多查一次 Redis 里登记的最新 revision，本实例落后时同步重载。
// 检查期间持锁，同时到达的请求等它完成再读快照，不会在重载的那一刻仍按旧配置判定。
// 从未保存过配置（revision 为 0）的实例不查，功能默认关闭时没有新增 Redis 操作；
// 首次启用靠节点同步任务传播（每 3 秒轮询）。
func checkUserChannelRPMRevision(local int64) {
	if local <= 0 || common.RDB == nil || !common.RedisEnabled {
		return
	}
	userChannelRPMRevisionCheck.Lock()
	defer userChannelRPMRevisionCheck.Unlock()
	now := time.Now()
	if now.Sub(userChannelRPMRevisionCheck.checkedAt) < time.Second {
		return
	}
	userChannelRPMRevisionCheck.checkedAt = now
	ctx, cancel := context.WithTimeout(context.Background(), userChannelRPMRedisTimeout)
	defer cancel()
	if now.Sub(userChannelRPMRevisionCheck.reportedAt) >= 15*time.Second {
		userChannelRPMRevisionCheck.reportedAt = now
		reportUserChannelRPMNode(ctx, local)
	}
	latest, err := common.RDB.Get(ctx, userChannelRPMRevisionKey).Int64()
	if err != nil || latest <= operation_setting.GetUserChannelRPMRuntime().Revision {
		return
	}
	if err := model.ReloadUserChannelRPMOption(); err != nil {
		common.SysError(common.LogText("user_channel_rpm reload failed: %v", err))
		return
	}
	userChannelRPMCount("config_reloaded")
	reportUserChannelRPMNode(ctx, operation_setting.GetUserChannelRPMRuntime().Revision)
}

func reportUserChannelRPMNode(ctx context.Context, revision int64) {
	if common.RDB == nil || !common.RedisEnabled {
		return
	}
	value := fmt.Sprintf("%d|%d", revision, time.Now().Unix())
	_ = common.RDB.HSet(ctx, userChannelRPMNodesKey, nodeNameOrDefault(), value).Err()
}

func nodeNameOrDefault() string {
	if common.NodeName != "" {
		return common.NodeName
	}
	return "default"
}

type UserChannelRPMNodeStatus struct {
	Node       string `json:"node"`
	Revision   int64  `json:"revision"`
	ReportedAt int64  `json:"reported_at"`
}

// ---- 管理端 ----

type UserChannelRPMChannelOption struct {
	ID     int      `json:"id"`
	Name   string   `json:"name"`
	Status int      `json:"status"`
	Type   int      `json:"type"`
	Groups []string `json:"groups"`
	Models []string `json:"models"`
}

type UserChannelRPMAdminView struct {
	Setting        operation_setting.UserChannelRPMSetting `json:"setting"`
	RedisEnabled   bool                                    `json:"redis_enabled"`
	Node           string                                  `json:"node"`
	LoadedRevision int64                                   `json:"loaded_revision"`
	Nodes          []UserChannelRPMNodeStatus              `json:"nodes"`
	Stats          map[string]int64                        `json:"stats"`
	Channels       []UserChannelRPMChannelOption           `json:"channels"`
}

func GetUserChannelRPMAdminView(ctx context.Context) (UserChannelRPMAdminView, error) {
	setting := operation_setting.GetUserChannelRPMSetting()
	view := UserChannelRPMAdminView{
		Setting:        setting,
		RedisEnabled:   common.RedisEnabled && common.RDB != nil,
		Node:           nodeNameOrDefault(),
		LoadedRevision: setting.Revision,
		Stats:          UserChannelRPMStatsSnapshot(),
		Nodes:          []UserChannelRPMNodeStatus{},
	}
	channels, err := model.GetAllChannels(0, 100000, false, true)
	if err != nil {
		return view, err
	}
	for _, channel := range channels {
		view.Channels = append(view.Channels, UserChannelRPMChannelOption{
			ID: channel.Id, Name: channel.Name, Status: channel.Status, Type: channel.Type,
			Groups: channel.GetGroups(), Models: channel.GetModels(),
		})
	}
	if view.RedisEnabled {
		callCtx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		reportUserChannelRPMNode(callCtx, setting.Revision)
		if values, err := common.RDB.HGetAll(callCtx, userChannelRPMNodesKey).Result(); err == nil {
			for node, value := range values {
				revisionText, reportedText, _ := strings.Cut(value, "|")
				revision, _ := strconv.ParseInt(revisionText, 10, 64)
				reported, _ := strconv.ParseInt(reportedText, 10, 64)
				view.Nodes = append(view.Nodes, UserChannelRPMNodeStatus{Node: node, Revision: revision, ReportedAt: reported})
			}
			slices.SortFunc(view.Nodes, func(a, b UserChannelRPMNodeStatus) int { return strings.Compare(a.Node, b.Node) })
		}
	}
	return view, nil
}

// validateUserChannelRPMChannels 检查配置引用的渠道和按业务 Key 处理的密钥都存在；停用的渠道允许提前配置。
func validateUserChannelRPMChannels(setting operation_setting.UserChannelRPMSetting) *operation_setting.UserChannelRPMValidationError {
	verr := &operation_setting.UserChannelRPMValidationError{}
	if found, err := model.ExistingTokenIDs(setting.BusinessTokenIDs); err != nil {
		verr.Errors = append(verr.Errors, operation_setting.UserChannelRPMFieldError{
			Field: "business_token_ids", Code: "token_lookup_failed", Message: "failed to look up the keys",
		})
	} else {
		for _, id := range setting.BusinessTokenIDs {
			if !slices.Contains(found, id) {
				verr.Errors = append(verr.Errors, operation_setting.UserChannelRPMFieldError{
					Field: "business_token_ids", Code: "token_not_found",
					Message: fmt.Sprintf("key %d does not exist", id), Params: map[string]any{"id": id},
				})
			}
		}
	}
	for i, policy := range setting.Policies {
		for _, field := range []struct {
			name string
			ids  []int
		}{{"limited_channel_ids", policy.LimitedChannelIDs}, {"fallback_channel_ids", policy.FallbackChannelIDs}} {
			for _, id := range field.ids {
				if channel, err := model.CacheGetChannel(id); err != nil || channel == nil {
					verr.Errors = append(verr.Errors, operation_setting.UserChannelRPMFieldError{
						Field: fmt.Sprintf("policies[%d].%s", i, field.name), Code: "channel_not_found",
						Message: fmt.Sprintf("channel %d does not exist", id), Params: map[string]any{"id": id},
					})
				}
			}
		}
	}
	if len(verr.Errors) == 0 {
		return nil
	}
	return verr
}

func userChannelRPMHasEnabledPolicy(setting operation_setting.UserChannelRPMSetting) bool {
	return setting.Enabled && slices.ContainsFunc(setting.Policies, func(policy operation_setting.UserChannelRPMPolicy) bool { return policy.Enabled })
}

// SaveUserChannelRPMSetting 校验后整份保存。expectedRevision 与库里不符时返回
// model.ErrUserChannelRPMRevisionConflict。运行代次在这里维护：策略启用、总开关重新打开、
// 观察与执行互转、自建或备用集合变化时换代，旧代次的保持和预占从此读不到；改名、改通知、
// 改 RPM 和恢复参数不换代，最近窗口与保持继续有效。
func SaveUserChannelRPMSetting(ctx context.Context, actor string, expectedRevision int64, incoming operation_setting.UserChannelRPMSetting) (operation_setting.UserChannelRPMSetting, error) {
	incoming.Normalize()
	if err := incoming.Validate(); err != nil {
		return incoming, err
	}
	if verr := validateUserChannelRPMChannels(incoming); verr != nil {
		return incoming, verr
	}
	if userChannelRPMHasEnabledPolicy(incoming) && (!common.RedisEnabled || common.RDB == nil) {
		return incoming, &operation_setting.UserChannelRPMValidationError{Errors: []operation_setting.UserChannelRPMFieldError{{
			Field: "enabled", Code: "redis_unavailable", Message: "Redis is not available; the policy cannot be enabled",
		}}}
	}
	saved, err := model.SaveUserChannelRPMOption(expectedRevision, func(current operation_setting.UserChannelRPMSetting) (operation_setting.UserChannelRPMSetting, error) {
		next := incoming
		next.Policies = slices.Clone(incoming.Policies)
		nextRevision := current.Revision + 1
		globalTurnedOn := next.Enabled && !current.Enabled
		for i := range next.Policies {
			policy := &next.Policies[i]
			oldIndex := slices.IndexFunc(current.Policies, func(old operation_setting.UserChannelRPMPolicy) bool { return old.ID == policy.ID })
			if oldIndex < 0 {
				policy.Epoch = nextRevision
				continue
			}
			old := current.Policies[oldIndex]
			policy.Epoch = old.Epoch
			if !policy.Enabled {
				continue
			}
			if globalTurnedOn || !old.Enabled || old.Mode != policy.Mode ||
				!slices.Equal(old.LimitedChannelIDs, policy.LimitedChannelIDs) || !slices.Equal(old.FallbackChannelIDs, policy.FallbackChannelIDs) {
				policy.Epoch = nextRevision
			}
		}
		next.UpdatedBy = actor
		next.UpdatedAt = time.Now().Unix()
		return next, nil
	})
	if err != nil {
		return incoming, err
	}
	if common.RedisEnabled && common.RDB != nil {
		callCtx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if err := userChannelRPMPublishRevision.Run(callCtx, common.RDB, []string{userChannelRPMRevisionKey}, saved.Revision).Err(); err != nil {
			common.SysError(common.LogText("user_channel_rpm publish revision failed: %v", err))
		}
		reportUserChannelRPMNode(callCtx, saved.Revision)
	}
	return saved, nil
}

type UserChannelRPMChannelRef struct {
	ID             int     `json:"id"`
	Name           string  `json:"name"`
	Enabled        bool    `json:"enabled"`
	CostMultiplier float64 `json:"cost_multiplier"`
}

// UserChannelRPMModelPreview 的 Status：
// self_ready 自建与备用都有启用渠道；no_fallback 有自建无可用备用（超限后允许第三方的请求 503）；
// self_down 自建渠道全部停用（已纳管；只有为该模型明确选了第三方的 Key 改走所选第三方，其余 503）；
// fallback_only 自建渠道不提供该模型（未接入，按原授权运行，不计数）；unserved 两边都不提供。
type UserChannelRPMModelPreview struct {
	Model        string                     `json:"model"`
	Status       string                     `json:"status"`
	Limited      []UserChannelRPMChannelRef `json:"limited"`
	Fallback     []UserChannelRPMChannelRef `json:"fallback"`
	Unclassified []UserChannelRPMChannelRef `json:"unclassified"`
	Groups       []string                   `json:"groups"`
}

type UserChannelRPMPolicyPreview struct {
	ID              string                       `json:"id"`
	Name            string                       `json:"name"`
	Enabled         bool                         `json:"enabled"`
	Mode            string                       `json:"mode"`
	UserRPM         int                          `json:"user_rpm"`
	WarningAt       int                          `json:"warning_at"`
	RecoveryAt      int                          `json:"recovery_at"`
	Models          []UserChannelRPMModelPreview `json:"models"`
	UnmanagedModels []string                     `json:"unmanaged_models"`
}

type UserChannelRPMPreview struct {
	Errors   []operation_setting.UserChannelRPMFieldError `json:"errors"`
	Policies []UserChannelRPMPolicyPreview                `json:"policies"`
}

// PreviewUserChannelRPMSetting 只做集合计算：不读写计数、不发通知。
func PreviewUserChannelRPMSetting(incoming operation_setting.UserChannelRPMSetting) UserChannelRPMPreview {
	incoming.Normalize()
	preview := UserChannelRPMPreview{Errors: []operation_setting.UserChannelRPMFieldError{}, Policies: []UserChannelRPMPolicyPreview{}}
	var verr *operation_setting.UserChannelRPMValidationError
	if err := incoming.Validate(); errors.As(err, &verr) {
		preview.Errors = append(preview.Errors, verr.Errors...)
	}
	if channelErr := validateUserChannelRPMChannels(incoming); channelErr != nil {
		preview.Errors = append(preview.Errors, channelErr.Errors...)
	}
	for _, policy := range incoming.Policies {
		item := UserChannelRPMPolicyPreview{
			ID: policy.ID, Name: policy.Name, Enabled: policy.Enabled, Mode: policy.Mode, UserRPM: policy.UserRPM,
			WarningAt:  (policy.UserRPM*policy.WarningPercent + 99) / 100,
			RecoveryAt: policy.UserRPM * policy.RecoveryPercent / 100,
			Models:     []UserChannelRPMModelPreview{}, UnmanagedModels: []string{},
		}
		classified := slices.Concat(policy.LimitedChannelIDs, policy.FallbackChannelIDs)
		channels := map[int]*model.Channel{}
		for _, id := range classified {
			if channel, err := model.CacheGetChannel(id); err == nil && channel != nil {
				channels[id] = channel
			}
		}
		for _, modelName := range policy.Models {
			item.Models = append(item.Models, previewUserChannelRPMModel(modelName, policy, channels, classified))
		}
		unmanaged := map[string]struct{}{}
		for _, id := range policy.LimitedChannelIDs {
			if channel, ok := channels[id]; ok {
				for _, name := range channel.GetModels() {
					if name = strings.TrimSpace(name); name != "" && !slices.Contains(policy.Models, name) {
						unmanaged[name] = struct{}{}
					}
				}
			}
		}
		for name := range unmanaged {
			item.UnmanagedModels = append(item.UnmanagedModels, name)
		}
		slices.Sort(item.UnmanagedModels)
		preview.Policies = append(preview.Policies, item)
	}
	return preview
}

func previewUserChannelRPMModel(modelName string, policy operation_setting.UserChannelRPMPolicy, channels map[int]*model.Channel, classified []int) UserChannelRPMModelPreview {
	result := UserChannelRPMModelPreview{Model: modelName, Limited: []UserChannelRPMChannelRef{}, Fallback: []UserChannelRPMChannelRef{}, Unclassified: []UserChannelRPMChannelRef{}, Groups: []string{}}
	ref := func(channel *model.Channel) UserChannelRPMChannelRef {
		raw := ""
		if channel.Setting != nil {
			raw = *channel.Setting
		}
		multiplier := model.ChannelCostMultiplier(raw, modelName)
		if multiplier == 0 {
			multiplier = 1
		}
		return UserChannelRPMChannelRef{ID: channel.Id, Name: channel.Name, Enabled: channel.Status == common.ChannelStatusEnabled, CostMultiplier: multiplier}
	}
	groups := map[string]struct{}{}
	limitedEnabled, fallbackEnabled := false, false
	for _, id := range policy.LimitedChannelIDs {
		if channel, ok := channels[id]; ok && channel.SupportsModel(modelName) {
			result.Limited = append(result.Limited, ref(channel))
			limitedEnabled = limitedEnabled || channel.Status == common.ChannelStatusEnabled
			for _, group := range channel.GetGroups() {
				groups[group] = struct{}{}
			}
		}
	}
	for _, id := range policy.FallbackChannelIDs {
		if channel, ok := channels[id]; ok && channel.SupportsModel(modelName) {
			result.Fallback = append(result.Fallback, ref(channel))
			fallbackEnabled = fallbackEnabled || channel.Status == common.ChannelStatusEnabled
			for _, group := range channel.GetGroups() {
				groups[group] = struct{}{}
			}
		}
	}
	// 同分组里还提供该模型、却不在两个集合里的渠道：受管请求不会再选它们，提醒管理员补全配置。
	seen := map[int]struct{}{}
	for group := range groups {
		result.Groups = append(result.Groups, group)
		for _, id := range model.GetEnabledChannelIDsForGroupModel(group, modelName) {
			if _, done := seen[id]; done || slices.Contains(classified, id) {
				continue
			}
			seen[id] = struct{}{}
			if channel, err := model.CacheGetChannel(id); err == nil && channel != nil {
				result.Unclassified = append(result.Unclassified, ref(channel))
			}
		}
	}
	slices.Sort(result.Groups)
	switch {
	case len(result.Limited) == 0 && len(result.Fallback) == 0:
		result.Status = "unserved"
	case len(result.Limited) == 0:
		result.Status = "fallback_only"
	case !limitedEnabled:
		result.Status = "self_down"
	case !fallbackEnabled:
		result.Status = "no_fallback"
	default:
		result.Status = "self_ready"
	}
	return result
}

// UserChannelRPMRoleForChannel 给用户侧渠道列表标注角色：只在执行模式的启用策略纳管该模型时返回。
func UserChannelRPMRoleForChannel(modelName string, channelID int) (role string, policy *operation_setting.UserChannelRPMRuntimePolicy) {
	runtime := operation_setting.GetUserChannelRPMRuntime()
	if !runtime.HasEnabledPolicy() {
		return "", nil
	}
	policy = runtime.PolicyForModel(modelName, "")
	if policy == nil || !policy.Enforce {
		return "", nil
	}
	if _, ok := policy.Limited[channelID]; ok {
		return "self", policy
	}
	if _, ok := policy.Fallback[channelID]; ok {
		return "fallback", policy
	}
	return "", policy
}

// ---- 通知：给员工本人，经 TOKEN_SPEND_NOTIFY_URL（云平台只投递给 email 本人的通道） ----

// 通知在后台有界投递，不持有 gin.Context，只带不可变字段；队列满时丢弃并计数。
var userChannelRPMNotifySlots = make(chan struct{}, 16)

// userChannelRPMNoticeBackoff 是投递失败后的重试间隔（1 秒、4 秒），测试里换成 0。
var userChannelRPMNoticeBackoff = func(attempt int) time.Duration { return time.Duration(attempt*attempt) * time.Second }

type userChannelRPMNotice struct {
	scope   userChannelRPMScope
	event   string // warning_with_fallback / warning_self_only / switch
	usage   int64
	holdGen int64
}

func queueUserChannelRPMWarning(request *userChannelRPMRequest, usage int64) {
	event := "warning_self_only"
	if request.allowFallback {
		event = "warning_with_fallback"
	}
	queueUserChannelRPMNotice(userChannelRPMNotice{scope: request.scope, event: event, usage: usage})
}

func queueUserChannelRPMSwitchNotice(request *userChannelRPMRequest) {
	queueUserChannelRPMNotice(userChannelRPMNotice{scope: request.scope, event: "switch", holdGen: request.holdGen})
}

func queueUserChannelRPMNotice(notice userChannelRPMNotice) {
	if common.TokenSpendNotifyUrl == "" && !common.QuotaIncreaseNotifyDryRun {
		userChannelRPMCount("notify_unconfigured")
		return
	}
	select {
	case userChannelRPMNotifySlots <- struct{}{}:
	default:
		userChannelRPMCount("notify_dropped")
		return
	}
	go func() {
		defer func() {
			<-userChannelRPMNotifySlots
			if recovered := recover(); recovered != nil {
				common.SysError(fmt.Sprintf("user_channel_rpm notify panic: %v", recovered))
			}
		}()
		deliverUserChannelRPMNotice(notice)
	}()
}

// 键与计数共用 {policy:user} 同槽标签。切换通知按保持代次（episode）去重，再受冷却保护；
// 预警按类型受冷却保护。投递期间只占一个短租约，失败就释放，不留下整段假成功。
const userChannelRPMNotifyScriptSource = `
if ARGV[1] == 'switch' then
  local st = redis.call('HMGET', KEYS[1], 'hs', 'hg')
  if (tonumber(st[1]) or 0) == 0 or tonumber(st[2]) ~= tonumber(ARGV[2]) then return 0 end
  if not redis.call('SET', KEYS[2], '1', 'NX', 'PX', ARGV[4]) then return 0 end
end
if not redis.call('SET', KEYS[3], 'lease', 'NX', 'PX', ARGV[3]) then
  return 0
end
return 1
`

var userChannelRPMNotifyScript = redis.NewScript(userChannelRPMNotifyScriptSource)

func (n userChannelRPMNotice) keys() []string {
	base := fmt.Sprintf("%s{%s:%d}:", userChannelRPMKeyNamespace, n.scope.policy.ID, n.scope.userID)
	episode := fmt.Sprintf("%s%s:%d:notify_episode:%d", base, n.scope.mode, n.scope.policy.Epoch, n.holdGen)
	return []string{n.scope.prefix() + "state", episode, base + "notify:" + n.event}
}

func deliverUserChannelRPMNotice(notice userChannelRPMNotice) {
	if common.RDB == nil || !common.RedisEnabled {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	keys := notice.keys()
	acquired, err := userChannelRPMNotifyScript.Run(ctx, common.RDB, keys, notice.event, notice.holdGen, 60000, 86400000).Int()
	if err != nil || acquired != 1 {
		if err != nil {
			userChannelRPMCount("notify_failed")
		}
		return
	}
	release := func() {
		releaseCtx, releaseCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer releaseCancel()
		toDelete := []string{keys[2]}
		if notice.event == "switch" {
			toDelete = append(toDelete, keys[1])
		}
		_ = common.RDB.Del(releaseCtx, toDelete...).Err()
	}
	user, err := model.GetUserById(notice.scope.userID, false)
	if err != nil || user == nil || user.Email == "" {
		userChannelRPMCount("notify_no_email")
		release()
		return
	}
	message := userChannelRPMNoticeMessage(notice)
	var sendErr error
	for attempt := range 3 {
		if attempt > 0 {
			time.Sleep(userChannelRPMNoticeBackoff(attempt))
		}
		if sendErr = postUserChannelRPMNotice(ctx, user.Email, message, notice); sendErr == nil {
			break
		}
	}
	if sendErr != nil {
		userChannelRPMCount("notify_failed")
		common.SysError(common.LogText("user_channel_rpm notify failed: event=%s policy=%s user=%d err=%s", notice.event, notice.scope.policy.ID, notice.scope.userID, common.MaskSensitiveInfo(sendErr.Error())))
		release()
		return
	}
	userChannelRPMCount("notify_" + notice.event)
	cooldown := time.Duration(notice.scope.policy.CooldownSeconds) * time.Second
	_ = common.RDB.Set(ctx, keys[2], "sent", cooldown).Err()
}

func userChannelRPMDurationText(seconds int64) string {
	if seconds > 0 && seconds%60 == 0 {
		return i18n.Translate("", i18n.MsgUserChannelRPMDurationMinutes, map[string]any{"N": seconds / 60})
	}
	return i18n.Translate("", i18n.MsgUserChannelRPMDurationSeconds, map[string]any{"N": seconds})
}

func userChannelRPMNoticeMessage(notice userChannelRPMNotice) string {
	policy := notice.scope.policy
	switch notice.event {
	case "warning_with_fallback":
		return i18n.Translate("", i18n.MsgNotifyUserChannelRPMWarningFallback, map[string]any{"Policy": policy.Name, "Used": notice.usage, "Limit": policy.RPM})
	case "warning_self_only":
		// 用户可以在自己的「API 密钥」里按模型选择第三方渠道，提示统一引导自行选择。
		return i18n.Translate("", i18n.MsgNotifyUserChannelRPMWarningSelfOnly, map[string]any{"Policy": policy.Name, "Used": notice.usage, "Limit": policy.RPM})
	default:
		return i18n.Translate("", i18n.MsgNotifyUserChannelRPMSwitched, map[string]any{
			"Policy": policy.Name, "Limit": policy.RPM, "Recovery": policy.RecoveryAt,
			"Hold": userChannelRPMDurationText(policy.HoldMs / 1000), "Stable": userChannelRPMDurationText(policy.StableMs / 1000),
		})
	}
}

// postUserChannelRPMNotice 与额度通知用同一个员工本人投递接口。dry-run 只记事件和长度，
// 不把邮箱、正文写进日志。排队成功只说明云平台接收了，不代表员工已读到。
func postUserChannelRPMNotice(ctx context.Context, email, message string, notice userChannelRPMNotice) error {
	if common.QuotaIncreaseNotifyDryRun {
		common.SysLog(common.LogText("user_channel_rpm notice (dry run, not sent): event=%s policy=%s user=%d message_len=%d", notice.event, notice.scope.policy.ID, notice.scope.userID, len(message)))
		return nil
	}
	body, err := common.Marshal(quotaIncreaseNotice{Email: email, Message: message})
	if err != nil {
		return err
	}
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(callCtx, http.MethodPost, common.TokenSpendNotifyUrl, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if common.QuotaIncreaseNotifyPlatId != "" {
		req.Header["platId"] = []string{common.QuotaIncreaseNotifyPlatId}
	}
	client := quotaIncreaseNotifyHTTPClient()
	if client == nil {
		return errors.New("HTTP client is not initialized")
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer CloseResponseBodyGracefully(resp)
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 512))
		return fmt.Errorf("notice endpoint returned HTTP %d", resp.StatusCode)
	}
	return nil
}
