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
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/autorouter"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	kitreasoning "github.com/QuantumNous/new-api/relaykit/relayconvert/reasoning"
	"github.com/QuantumNous/new-api/service/capability"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	hostreasoning "github.com/QuantumNous/new-api/setting/reasoning"

	"github.com/bytedance/gopkg/util/gopool"
	"gorm.io/gorm"
)

const (
	tvWatchSubmissionsPath  = "/api/v1/submissions"
	tvWatchHTTPTimeout      = 15 * time.Second
	tvWatchMaxResponseBytes = 1 << 20
	tvWatchMaxAutoAttempts  = 3
)

// TvWatchHTTPClient 允许测试注入自定义 Transport，生产默认使用带超时的 http.Client。
var TvWatchHTTPClient = &http.Client{Timeout: tvWatchHTTPTimeout}

// TvWatchActor 记录最近一次触发渠道或价格变更的管理端操作人，供异步自动提测写入审计日志。
type TvWatchActor struct {
	UserId   int
	Username string
}

// TvWatchTokenSummary 是配置接口返回给前端展示的绑定业务 Key 摘要（永不回传明文 Key）。
type TvWatchTokenSummary struct {
	Id            int    `json:"id"`
	Name          string `json:"name"`
	UserId        int    `json:"user_id"`
	Username      string `json:"username"`
	Scene         string `json:"scene"`
	Status        int    `json:"status"`
	Unlimited     bool   `json:"unlimited_quota"`
	RemainQuota   int    `json:"remain_quota"`
	UsedQuota     int    `json:"used_quota"`
	Valid         bool   `json:"valid"`
	InvalidReason string `json:"invalid_reason,omitempty"`
}

// TvWatchCandidate 表示当前满足「渠道启用 + 模型显式定价」的一个唯一 <渠道ID, 规范化上游模型名> 候选。
type TvWatchCandidate struct {
	ChannelId     int
	ChannelName   string
	ChannelType   int
	ExternalModel string
	UpstreamModel string
}

type tvWatchProtocolSpec struct {
	ID     string  `json:"id"`
	Weight float64 `json:"weight"`
}

type tvWatchEndpointSpec struct {
	Name      string                `json:"name"`
	RoleTag   string                `json:"role_tag"`
	BaseURL   string                `json:"base_url"`
	APIKey    string                `json:"api_key"`
	Model     string                `json:"model"`
	Protocols []tvWatchProtocolSpec `json:"protocols,omitempty"`
}

type tvWatchCreateSubmissionRequest struct {
	IdempotencyKey     string              `json:"idempotency_key"`
	Source             string              `json:"source"`
	Title              string              `json:"title"`
	ChannelKey         string              `json:"channel_key"`
	ExternalModel      string              `json:"external_model"`
	UpstreamModel      string              `json:"upstream_model,omitempty"`
	OutputModalities   []string            `json:"output_modalities,omitempty"`
	SupportedEndpoints []string            `json:"supported_endpoints,omitempty"`
	Endpoint           tvWatchEndpointSpec `json:"endpoint"`
}

type tvWatchCreateSubmissionResponse struct {
	ID            string `json:"id"`
	Status        string `json:"status"`
	IgnoredReason string `json:"ignored_reason"`
}

type tvWatchCallError struct {
	statusCode int
	message    string
	retryable  bool
}

func (e *tvWatchCallError) Error() string {
	return e.message
}

var (
	tvWatchReconcilerOnce sync.Once
	tvWatchReconcileMu    sync.Mutex
	tvWatchWakeup         = make(chan struct{}, 1)
	tvWatchLastActorMu    sync.Mutex
	tvWatchLastActor      TvWatchActor
)

// ValidateTvWatchToken 校验配置绑定的提测业务 Key 是否满足全部运行前置条件：
// 必须启用、未过期、有剩余额度、属于业务场景 (scene=business)、模型全开（未开启模型限制），
// 且归属用户处于启用状态并具备管理员/超管角色（满足网关 -<channelId> 后缀锁渠道权限）。
func ValidateTvWatchToken(tokenId int) (*model.Token, *model.User, error) {
	if tokenId <= 0 {
		return nil, nil, common.NewMessage("A business API key is required when TV-Watch auto-submission is enabled")
	}
	token, err := model.GetTokenById(tokenId)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, common.NewMessage("Selected business API key does not exist")
		}
		return nil, nil, err
	}
	if token.Status != common.TokenStatusEnabled {
		return token, nil, common.NewMessage("Selected business API key is not enabled")
	}
	if token.ExpiredTime != -1 && token.ExpiredTime <= common.GetTimestamp() {
		return token, nil, common.NewMessage("Selected business API key has expired")
	}
	if !token.UnlimitedQuota && token.RemainQuota <= 0 {
		return token, nil, common.NewMessage("Selected business API key has no remaining quota")
	}
	if common.NormalizeTokenScene(string(token.Scene)) != common.TokenSceneBusiness {
		return token, nil, common.NewMessage("Selected API key must be a business scene key")
	}
	if token.ModelLimitsEnabled {
		return token, nil, common.NewMessage("Selected business API key must allow all models (model limits disabled)")
	}
	owner, err := model.GetUserById(token.UserId, false)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return token, nil, common.NewMessage("Owner of the selected business API key does not exist")
		}
		return token, nil, err
	}
	if owner.Status != common.UserStatusEnabled {
		return token, owner, common.NewMessage("Owner of the selected business API key is disabled")
	}
	if owner.Role < common.RoleAdminUser {
		return token, owner, common.NewMessage("Owner of the selected business API key must have administrator or super administrator role to lock channels")
	}
	return token, owner, nil
}

// InspectTvWatchToken 生成管理页面展示的绑定令牌状态摘要。
func InspectTvWatchToken(tokenId int) *TvWatchTokenSummary {
	if tokenId <= 0 {
		return nil
	}
	token, owner, err := ValidateTvWatchToken(tokenId)
	if token == nil {
		return &TvWatchTokenSummary{
			Id:            tokenId,
			Valid:         false,
			InvalidReason: errString(err),
		}
	}
	username := ""
	if owner != nil {
		username = owner.Username
	} else {
		username, _ = model.GetUsernameById(token.UserId, false)
	}
	summary := &TvWatchTokenSummary{
		Id:          token.Id,
		Name:        token.Name,
		UserId:      token.UserId,
		Username:    username,
		Scene:       string(common.NormalizeTokenScene(string(token.Scene))),
		Status:      token.Status,
		Unlimited:   token.UnlimitedQuota,
		RemainQuota: token.RemainQuota,
		UsedQuota:   token.UsedQuota,
		Valid:       err == nil,
	}
	if err != nil {
		summary.InvalidReason = err.Error()
	}
	return summary
}

// ListCandidateTvWatchTokens 查询全站所有符合 TV-Watch 自动提测条件的业务 Key（启用、scene=business、
// 模型全开、归属人为启用态管理员或超管），按关键字匹配 Key 名称或归属用户名，绝不返回明文 Key。
func ListCandidateTvWatchTokens(keyword string, limit int) ([]TvWatchTokenSummary, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	type joinedRow struct {
		Id             int
		Name           string
		UserId         int
		Username       string
		Scene          string
		Status         int
		UnlimitedQuota bool
		RemainQuota    int
		UsedQuota      int
		ExpiredTime    int64
	}
	now := common.GetTimestamp()
	query := model.DB.Table("tokens").
		Select("tokens.id, tokens.name, tokens.user_id, users.username, tokens.scene, tokens.status, tokens.unlimited_quota, tokens.remain_quota, tokens.used_quota, tokens.expired_time").
		Joins("JOIN users ON users.id = tokens.user_id AND users.deleted_at IS NULL").
		Where("tokens.deleted_at IS NULL").
		Where("tokens.status = ?", common.TokenStatusEnabled).
		Where("tokens.scene = ?", string(common.TokenSceneBusiness)).
		Where("tokens.model_limits_enabled = ?", false).
		Where("(tokens.expired_time = -1 OR tokens.expired_time > ?)", now).
		Where("(tokens.unlimited_quota = ? OR tokens.remain_quota > 0)", true).
		Where("users.status = ? AND users.role >= ?", common.UserStatusEnabled, common.RoleAdminUser)

	if kw := strings.TrimSpace(keyword); kw != "" {
		like := "%" + kw + "%"
		query = query.Where("(tokens.name LIKE ? OR users.username LIKE ?)", like, like)
	}
	var rows []joinedRow
	if err := query.Order("tokens.id DESC").Limit(limit).Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]TvWatchTokenSummary, 0, len(rows))
	for _, r := range rows {
		out = append(out, TvWatchTokenSummary{
			Id:          r.Id,
			Name:        r.Name,
			UserId:      r.UserId,
			Username:    r.Username,
			Scene:       r.Scene,
			Status:      r.Status,
			Unlimited:   r.UnlimitedQuota,
			RemainQuota: r.RemainQuota,
			UsedQuota:   r.UsedQuota,
			Valid:       true,
		})
	}
	return out, nil
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// ResolveTvWatchUpstreamModel 复用中继链路完全一致的两步规则（ResolveMappedModel -> BaseModelName），
// 计算某个公开模型在该渠道上实际发往上游供应商的真实模型名：
// 1. 渠道重定向到同一上游模型的多个对外别名会收敛为同一个上游模型名；
// 2. gpt-5-high / @thinking=high 等宿主推理后缀收敛到基础名 gpt-5，而 qwen-4-max / gpt-5.1-codex-max 原样保留。
func ResolveTvWatchUpstreamModel(channel *model.Channel, externalModel string) string {
	externalModel = strings.TrimSpace(externalModel)
	if channel == nil || externalModel == "" {
		return externalModel
	}
	mapped, _, _ := model.ResolveMappedModel(channel.GetModelMapping(), externalModel)
	if model_setting.GetGlobalSettings().PassThroughRequestEnabled || channel.GetSetting().PassThroughBodyEnabled {
		return mapped
	}
	return hostreasoning.BaseModelName(mapped)
}

// HasExplicitModelPrice 判断模型是否配置了显式价格（按次价格、按量倍率或阶梯计费表达式），
// 不把 SelfUseModeEnabled 自用模式下的默认兜底倍率算作已定价。
func HasExplicitModelPrice(origin string) bool {
	origin = strings.TrimSpace(origin)
	if origin == "" {
		return false
	}
	var candidates []string
	if !kitreasoning.ParseModelModifiers(origin).HasModifiers() {
		candidates = append(candidates, origin)
	}
	candidates = append(candidates, hostreasoning.CanonicalBillingModelNames(origin)...)
	base := hostreasoning.BaseModelName(origin)
	if deepSeekBase, _, _, ok := kitreasoning.ParseDeepSeekV4ThinkingSuffix(base); ok && !model_setting.ShouldPreserveThinkingSuffix(base) {
		candidates = append(candidates, deepSeekBase)
	}
	candidates = append(candidates, base)

	seen := make(map[string]struct{}, len(candidates))
	for _, name := range candidates {
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		formatted := ratio_setting.FormatMatchingModelName(name)
		if _, ok := ratio_setting.GetModelPrice(formatted, false); ok {
			return true
		}
		if ratio_setting.HasConfiguredModelRatio(formatted) {
			return true
		}
		if billing_setting.GetBillingMode(formatted) == billing_setting.BillingModeTieredExpr {
			if expr, ok := billing_setting.GetBillingExpr(formatted); ok && strings.TrimSpace(expr) != "" {
				return true
			}
		}
	}
	return false
}

func channelHasUsableKey(ch *model.Channel) bool {
	if !ch.ChannelInfo.IsMultiKey {
		return true
	}
	if ch.ChannelInfo.MultiKeySize <= 0 {
		return len(ch.ChannelInfo.MultiKeyStatusList) == 0
	}
	for idx := range ch.ChannelInfo.MultiKeySize {
		status, exists := ch.ChannelInfo.MultiKeyStatusList[idx]
		if !exists || status == common.ChannelStatusEnabled {
			return true
		}
	}
	return false
}

// externalModelRank 给同一渠道指向同一上游模型的多个公开名打分，值越小越优先作为提测代表：
// 0 = 与上游模型名完全相同且无任何推理修饰；
// 1 = 不带任何宿主推理后缀/修饰符的干净别名；
// 2 = 带有宿主推理后缀或 @ 修饰符的变体（仅在渠道未列出基础名时兜底使用）。
func externalModelRank(externalModel, upstreamModel string) int {
	cleanBase := hostreasoning.BaseModelName(externalModel) == externalModel && !kitreasoning.ParseModelModifiers(externalModel).HasModifiers()
	if cleanBase && externalModel == upstreamModel {
		return 0
	}
	if cleanBase {
		return 1
	}
	return 2
}

// CollectEligibleTvWatchPairs 扫描主库所有启用渠道，返回去重后的全部可调用 <渠道ID, 规范化上游模型名> 候选。
func CollectEligibleTvWatchPairs() ([]TvWatchCandidate, error) {
	var channels []model.Channel
	if err := model.DB.Omit("key").Where("status = ?", common.ChannelStatusEnabled).Order("id ASC").Find(&channels).Error; err != nil {
		return nil, err
	}

	pluginGen := jsplugin.DefaultRegistry.Generation()
	var out []TvWatchCandidate
	for i := range channels {
		ch := &channels[i]
		if !channelHasUsableKey(ch) {
			continue
		}
		// 无标准中继适配器的纯异步任务渠道（如 Midjourney / Suno / Kling / Jimeng / Sora 等）直接跳过
		if apiType, ok := common.ChannelType2APIType(ch.Type); !ok || apiType == constant.APITypeAIProxyLibrary {
			continue
		}

		byUpstream := make(map[string]TvWatchCandidate)
		var order []string
		for _, rawModel := range ch.GetModels() {
			extModel := strings.TrimSpace(rawModel)
			if extModel == "" ||
				extModel == autorouter.AutoModel ||
				extModel == constant.DeepSeekSearchModel ||
				extModel == constant.DeepSeekFetchModel {
				continue
			}
			if !HasExplicitModelPrice(extModel) {
				continue
			}
			upstream := strings.TrimSpace(ResolveTvWatchUpstreamModel(ch, extModel))
			if upstream == "" {
				continue
			}
			// 混合渠道上由异步任务插件接管的模型（如 OpenAI 渠道上的 sora、Gemini 渠道上的 veo）不走标准对话接口
			if pluginGen != nil && (len(pluginGen.PluginsByModel(extModel)) > 0 || len(pluginGen.PluginsByModel(upstream)) > 0) {
				continue
			}
			cand := TvWatchCandidate{
				ChannelId:     ch.Id,
				ChannelName:   ch.Name,
				ChannelType:   ch.Type,
				ExternalModel: extModel,
				UpstreamModel: upstream,
			}
			existing, seen := byUpstream[upstream]
			if !seen {
				byUpstream[upstream] = cand
				order = append(order, upstream)
				continue
			}
			if externalModelRank(cand.ExternalModel, upstream) < externalModelRank(existing.ExternalModel, upstream) {
				byUpstream[upstream] = cand
			}
		}
		for _, upstream := range order {
			out = append(out, byUpstream[upstream])
		}
	}
	return out, nil
}

// FreezeCurrentTvWatchPairsAsSkipped 将当前全库满足条件的存量未登记对子批量标记为 skipped_existing，
// 用于首次开启自动提测或管理员手动冻结存量，避免历史渠道模型瞬间打爆 TV-Watch。
func FreezeCurrentTvWatchPairsAsSkipped(actor TvWatchActor) (int, error) {
	tvWatchReconcileMu.Lock()
	defer tvWatchReconcileMu.Unlock()

	candidates, err := CollectEligibleTvWatchPairs()
	if err != nil {
		return 0, err
	}
	if len(candidates) == 0 {
		return 0, nil
	}
	now := common.GetTimestamp()
	rows := make([]model.TvWatchSubmission, 0, len(candidates))
	for _, c := range candidates {
		rows = append(rows, model.TvWatchSubmission{
			ChannelId:       c.ChannelId,
			ChannelName:     c.ChannelName,
			ExternalModel:   c.ExternalModel,
			UpstreamModel:   c.UpstreamModel,
			Status:          model.TvWatchStatusSkippedExisting,
			TriggerActorId:  actor.UserId,
			TriggerUsername: actor.Username,
			CreatedAt:       now,
			UpdatedAt:       now,
		})
	}
	return model.InsertTvWatchSubmissionsIgnoreDuplicates(rows)
}

// StartTvWatchReconciler 在主节点启动后台纯度提测协调协程：支持变更即时唤醒、防抖到期精准唤醒与定时巡检。
func StartTvWatchReconciler() {
	tvWatchReconcilerOnce.Do(func() {
		if !common.IsMasterNode {
			return
		}
		pollSec := min(max(common.GetEnvOrDefault(operation_setting.EnvTvWatchReconcileSeconds, operation_setting.DefaultTvWatchReconcileSeconds), operation_setting.MinTvWatchReconcileSeconds), operation_setting.MaxTvWatchReconcileSeconds)
		pollInterval := time.Duration(pollSec) * time.Second

		gopool.Go(func() {
			ticker := time.NewTicker(pollInterval)
			defer ticker.Stop()

			var debounceTimer *time.Timer
			var debounceCh <-chan time.Time
			stopDebounce := func() {
				if debounceTimer != nil {
					debounceTimer.Stop()
					debounceTimer = nil
					debounceCh = nil
				}
			}
			defer stopDebounce()

			for {
				actor := consumeLastTvWatchActor()
				ReconcileTvWatchOnce(common.GetTimestamp(), actor)

				stopDebounce()
				if operation_setting.GetTvWatchSetting().Enabled {
					if nextReady, err := model.NextPendingTvWatchReadyAt(); err == nil && nextReady > 0 {
						waitSec := max(nextReady-common.GetTimestamp(), int64(1))
						if time.Duration(waitSec)*time.Second < pollInterval {
							debounceTimer = time.NewTimer(time.Duration(waitSec) * time.Second)
							debounceCh = debounceTimer.C
						}
					}
				}

				select {
				case <-ticker.C:
				case <-debounceCh:
				case <-tvWatchWakeup:
				}
			}
		})
	})
}

// NotifyTvWatchReconcile 在渠道或模型定价变更后非阻塞唤醒主节点协调器，并记录最近操作者供审计归因。
func NotifyTvWatchReconcile(actorUserId int, actorUsername string) {
	if actorUserId > 0 || actorUsername != "" {
		tvWatchLastActorMu.Lock()
		tvWatchLastActor = TvWatchActor{UserId: actorUserId, Username: actorUsername}
		tvWatchLastActorMu.Unlock()
	}
	select {
	case tvWatchWakeup <- struct{}{}:
	default:
	}
}

func consumeLastTvWatchActor() TvWatchActor {
	tvWatchLastActorMu.Lock()
	defer tvWatchLastActorMu.Unlock()
	actor := tvWatchLastActor
	tvWatchLastActor = TvWatchActor{}
	return actor
}

// ReconcileTvWatchOnce 执行一轮差集发现与到期提测：
// 1) 将新出现的 <渠道, 上游模型> 写入主库状态表并设置防抖到期时间；
// 2) 对防抖已到期的 pending 项二次复核，确保渠道已进内存缓存后发往 TV-Watch，并记录审计日志。
func ReconcileTvWatchOnce(now int64, actor TvWatchActor) {
	defer func() {
		if recovered := recover(); recovered != nil {
			common.SysError(fmt.Sprintf("tvwatch reconciler panic: %v", recovered))
		}
	}()

	cfg := operation_setting.GetTvWatchSetting()
	if !cfg.Enabled {
		return
	}

	tvWatchReconcileMu.Lock()
	defer tvWatchReconcileMu.Unlock()

	candidates, err := CollectEligibleTvWatchPairs()
	if err != nil {
		common.SysError(common.LogText("tvwatch: failed to collect eligible channel-model pairs: %s", err.Error()))
		return
	}
	eligibleMap := make(map[[2]string]TvWatchCandidate, len(candidates))
	for _, c := range candidates {
		eligibleMap[[2]string{strconv.Itoa(c.ChannelId), c.UpstreamModel}] = c
	}

	existingRows, err := model.GetAllTvWatchSubmissions()
	if err != nil {
		common.SysError(common.LogText("tvwatch: failed to load existing submissions: %s", err.Error()))
		return
	}
	existingSet := make(map[[2]string]struct{}, len(existingRows))
	for i := range existingRows {
		r := &existingRows[i]
		existingSet[[2]string{strconv.Itoa(r.ChannelId), r.UpstreamModel}] = struct{}{}
	}

	var newRows []model.TvWatchSubmission
	readyAt := now + int64(cfg.DebounceSeconds)
	for _, c := range candidates {
		key := [2]string{strconv.Itoa(c.ChannelId), c.UpstreamModel}
		if _, exists := existingSet[key]; exists {
			continue
		}
		newRows = append(newRows, model.TvWatchSubmission{
			ChannelId:       c.ChannelId,
			ChannelName:     c.ChannelName,
			ExternalModel:   c.ExternalModel,
			UpstreamModel:   c.UpstreamModel,
			Status:          model.TvWatchStatusPending,
			ReadyAt:         readyAt,
			TriggerActorId:  actor.UserId,
			TriggerUsername: actor.Username,
			CreatedAt:       now,
			UpdatedAt:       now,
		})
	}
	if len(newRows) > 0 {
		if _, err := model.InsertTvWatchSubmissionsIgnoreDuplicates(newRows); err != nil {
			common.SysError(common.LogText("tvwatch: failed to insert pending submissions: %s", err.Error()))
			return
		}
	}

	dueRows, err := model.GetDueTvWatchSubmissions(now)
	if err != nil || len(dueRows) == 0 {
		if err != nil {
			common.SysError(common.LogText("tvwatch: failed to query due submissions: %s", err.Error()))
		}
		return
	}

	if cfg.EffectiveAPIBase == "" || cfg.EffectiveGatewayBaseURL == "" {
		common.SysLog(common.LogText("tvwatch: skipping %d due submissions because api_base or gateway_base_url is empty", len(dueRows)))
		return
	}
	bizToken, bizOwner, tokenErr := ValidateTvWatchToken(cfg.TokenId)
	if tokenErr != nil {
		common.SysLog(common.LogText("tvwatch: skipping %d due submissions because configured token %d is invalid: %s", len(dueRows), cfg.TokenId, tokenErr.Error()))
		return
	}

	metaMap := loadExactModelMetadataForCandidates(dueRows)
	for i := range dueRows {
		row := &dueRows[i]
		cand, stillEligible := eligibleMap[[2]string{strconv.Itoa(row.ChannelId), row.UpstreamModel}]
		if !stillEligible {
			if row.Attempts == 0 {
				// 防抖静默窗口内已被管理员撤回（删模型、关停渠道或删除定价），直接清理待发记录
				_ = model.DeleteTvWatchSubmission(row.Id)
			} else {
				row.Status = model.TvWatchStatusFailed
				row.ReadyAt = 0
				row.LastError = "Channel or model is no longer active or priced"
				row.UpdatedAt = now
				_ = model.SaveTvWatchSubmission(row)
			}
			continue
		}

		row.ChannelName = cand.ChannelName
		row.ExternalModel = cand.ExternalModel
		dispatchTvWatchSubmission(row, cand, cfg, bizToken, bizOwner, metaMap, now, "auto")
	}
}

// ManualRetryTvWatchSubmission 由超管在后台列表点击「重试 / 立即提测」时立即执行单条送检（跳过防抖等待）。
func ManualRetryTvWatchSubmission(id int, actor TvWatchActor) (*model.TvWatchSubmission, error) {
	tvWatchReconcileMu.Lock()
	defer tvWatchReconcileMu.Unlock()

	row, err := model.GetTvWatchSubmissionById(id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, common.NewMessage("Submission record does not exist")
		}
		return nil, err
	}

	cfg := operation_setting.GetTvWatchSetting()
	if cfg.EffectiveAPIBase == "" || cfg.EffectiveGatewayBaseURL == "" {
		return nil, common.NewMessage("TV-Watch API base URL and gateway base URL must be configured first")
	}
	bizToken, bizOwner, err := ValidateTvWatchToken(cfg.TokenId)
	if err != nil {
		return nil, err
	}

	ch, err := model.GetChannelById(row.ChannelId, false)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, common.NewMessage("Channel does not exist")
		}
		return nil, err
	}
	if ch.Status != common.ChannelStatusEnabled || !channelHasUsableKey(ch) {
		return nil, common.NewMessage("Channel is not enabled")
	}

	// 找到该渠道当前对应同一 upstream_model（或原 external_model）的已定价模型名
	extModel := pickExternalModelOnChannel(ch, row.UpstreamModel, row.ExternalModel)
	if extModel == "" {
		return nil, common.NewMessage("Model is no longer served or priced on this channel")
	}
	cand := TvWatchCandidate{
		ChannelId:     ch.Id,
		ChannelName:   ch.Name,
		ChannelType:   ch.Type,
		ExternalModel: extModel,
		UpstreamModel: ResolveTvWatchUpstreamModel(ch, extModel),
	}

	now := common.GetTimestamp()
	row.ChannelName = cand.ChannelName
	row.ExternalModel = cand.ExternalModel
	row.UpstreamModel = cand.UpstreamModel
	row.TriggerActorId = actor.UserId
	row.TriggerUsername = actor.Username
	row.Attempts = 0

	metaMap := loadExactModelMetadataForCandidates([]model.TvWatchSubmission{*row})
	dispatchTvWatchSubmission(row, cand, cfg, bizToken, bizOwner, metaMap, now, "manual")
	if row.Status == model.TvWatchStatusFailed {
		return row, errors.New(row.LastError)
	}
	return row, nil
}

func pickExternalModelOnChannel(ch *model.Channel, targetUpstream, fallbackExternal string) string {
	var best string
	bestRank := 99
	for _, raw := range ch.GetModels() {
		ext := strings.TrimSpace(raw)
		if ext == "" || !HasExplicitModelPrice(ext) {
			continue
		}
		up := ResolveTvWatchUpstreamModel(ch, ext)
		if up == targetUpstream {
			r := externalModelRank(ext, up)
			if r < bestRank {
				best = ext
				bestRank = r
			}
		}
	}
	if best != "" {
		return best
	}
	if slices.ContainsFunc(ch.GetModels(), func(m string) bool { return strings.TrimSpace(m) == fallbackExternal }) && HasExplicitModelPrice(fallbackExternal) {
		return fallbackExternal
	}
	return ""
}

func loadExactModelMetadataForCandidates(rows []model.TvWatchSubmission) map[string]*model.Model {
	nameSet := make(map[string]struct{}, len(rows)*2)
	for i := range rows {
		if rows[i].ExternalModel != "" {
			nameSet[rows[i].ExternalModel] = struct{}{}
		}
		if rows[i].UpstreamModel != "" {
			nameSet[rows[i].UpstreamModel] = struct{}{}
		}
	}
	names := make([]string, 0, len(nameSet))
	for n := range nameSet {
		names = append(names, n)
	}
	if len(names) == 0 {
		return map[string]*model.Model{}
	}
	metaMap, err := model.ResolveModelMetadataByName(names)
	if err != nil {
		return map[string]*model.Model{}
	}
	return metaMap
}

func ensureChannelInCache(channelId int) {
	if !common.MemoryCacheEnabled {
		return
	}
	cached, err := model.CacheGetChannel(channelId)
	if err != nil || cached == nil || cached.Status != common.ChannelStatusEnabled {
		model.InitChannelCache()
	}
}

func inferTvWatchProtocols(channelType int, externalModel string) []tvWatchProtocolSpec {
	if common.IsOpenAIResponseOnlyModel(externalModel) || channelType == constant.ChannelTypeCodex {
		return []tvWatchProtocolSpec{{ID: "openai-responses", Weight: 1}}
	}
	if channelType == constant.ChannelTypeAnthropic || channelType == constant.ChannelTypeAws {
		return []tvWatchProtocolSpec{{ID: "anthropic-messages", Weight: 1}}
	}
	// 默认走 openai-chat：留空让 TV-Watch 自动挂载内置的完整 openai-chat 思考档位与流式混合预设
	return nil
}

func collectModelHints(cand TvWatchCandidate, metaMap map[string]*model.Model) ([]string, []string) {
	var outModalities []string
	for _, key := range []string{cand.ExternalModel, cand.UpstreamModel} {
		if meta, ok := metaMap[key]; ok && meta != nil && strings.TrimSpace(meta.Capabilities) != "" {
			summary := capability.Summarize(capability.MustParse(meta.Capabilities))
			if len(summary.OutputModalities) > 0 {
				outModalities = summary.OutputModalities
				break
			}
		}
	}
	var endpoints []string
	for _, et := range model.GetModelSupportEndpointTypes(cand.ExternalModel) {
		if strings.TrimSpace(string(et)) != "" {
			endpoints = append(endpoints, string(et))
		}
	}
	return outModalities, endpoints
}

func dispatchTvWatchSubmission(
	row *model.TvWatchSubmission,
	cand TvWatchCandidate,
	cfg operation_setting.ResolvedTvWatchSetting,
	bizToken *model.Token,
	bizOwner *model.User,
	metaMap map[string]*model.Model,
	now int64,
	triggerSource string,
) {
	// 发往 TV-Watch 前确保内存缓存已加载该渠道，防止新建渠道后 TV-Watch 秒级回调探活时 CacheGetChannel 报 400
	ensureChannelInCache(cand.ChannelId)

	outModalities, supportedEndpoints := collectModelHints(cand, metaMap)
	reqPayload := tvWatchCreateSubmissionRequest{
		IdempotencyKey:     fmt.Sprintf("maas:ch:%d:up:%s", cand.ChannelId, cand.UpstreamModel),
		Source:             "maas",
		Title:              fmt.Sprintf("%s (#%d) / %s", cand.ChannelName, cand.ChannelId, cand.ExternalModel),
		ChannelKey:         strconv.Itoa(cand.ChannelId),
		ExternalModel:      cand.ExternalModel,
		UpstreamModel:      cand.UpstreamModel,
		OutputModalities:   outModalities,
		SupportedEndpoints: supportedEndpoints,
		Endpoint: tvWatchEndpointSpec{
			Name:      strings.TrimSpace(fmt.Sprintf("maas-ch%d-%s", cand.ChannelId, cand.ExternalModel)),
			RoleTag:   "relay",
			BaseURL:   cfg.EffectiveGatewayBaseURL,
			APIKey:    fmt.Sprintf("sk-%s-%d", bizToken.Key, cand.ChannelId),
			Model:     cand.ExternalModel,
			Protocols: inferTvWatchProtocols(cand.ChannelType, cand.ExternalModel),
		},
	}

	resp, callErr := callTvWatchCreateSubmission(cfg.EffectiveAPIBase, cfg.EffectiveAPIKey, reqPayload)
	row.Attempts++
	row.UpdatedAt = now

	if callErr != nil {
		row.LastError = callErr.message
		if triggerSource == "auto" && callErr.retryable && row.Attempts < tvWatchMaxAutoAttempts {
			backoffSec := int64(60)
			if row.Attempts == 2 {
				backoffSec = 300
			}
			row.Status = model.TvWatchStatusPending
			row.ReadyAt = now + backoffSec
			_ = model.SaveTvWatchSubmission(row)
			return
		}
		row.Status = model.TvWatchStatusFailed
		row.ReadyAt = 0
		_ = model.SaveTvWatchSubmission(row)
		recordTvWatchAudit(row, bizToken, bizOwner, triggerSource, false, callErr.message)
		return
	}

	if resp.Status == model.TvWatchStatusIgnored {
		row.Status = model.TvWatchStatusIgnored
		row.ReadyAt = 0
		row.LastError = resp.IgnoredReason
		_ = model.SaveTvWatchSubmission(row)
		return
	}

	row.Status = model.TvWatchStatusSubmitted
	row.SubmissionId = resp.ID
	row.SubmittedAt = now
	row.ReadyAt = 0
	row.LastError = ""
	_ = model.SaveTvWatchSubmission(row)
	recordTvWatchAudit(row, bizToken, bizOwner, triggerSource, true, "")
}

func callTvWatchCreateSubmission(apiBase, apiKey string, reqBody tvWatchCreateSubmissionRequest) (*tvWatchCreateSubmissionResponse, *tvWatchCallError) {
	bodyBytes, err := common.Marshal(reqBody)
	if err != nil {
		return nil, &tvWatchCallError{message: fmt.Sprintf("marshal request failed: %v", err), retryable: false}
	}
	ctx, cancel := context.WithTimeout(context.Background(), tvWatchHTTPTimeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(apiBase, "/")+tvWatchSubmissionsPath, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, &tvWatchCallError{message: fmt.Sprintf("build HTTP request failed: %v", err), retryable: false}
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if strings.TrimSpace(apiKey) != "" {
		httpReq.Header.Set("Authorization", "Bearer "+strings.TrimSpace(apiKey))
	}

	resp, err := TvWatchHTTPClient.Do(httpReq)
	if err != nil {
		return nil, &tvWatchCallError{message: fmt.Sprintf("request TV-Watch failed: %v", err), retryable: true}
	}
	defer resp.Body.Close()

	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, tvWatchMaxResponseBytes))
	if err != nil {
		return nil, &tvWatchCallError{statusCode: resp.StatusCode, message: fmt.Sprintf("read TV-Watch response failed: %v", err), retryable: true}
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		var errBody struct {
			Error   string `json:"error"`
			Message string `json:"message"`
		}
		_ = common.Unmarshal(rawResp, &errBody)
		detail := strings.TrimSpace(errBody.Error)
		if detail == "" {
			detail = strings.TrimSpace(errBody.Message)
		}
		if detail == "" {
			detail = fmt.Sprintf("HTTP %d", resp.StatusCode)
		} else {
			detail = fmt.Sprintf("HTTP %d: %s", resp.StatusCode, detail)
		}
		retryable := resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= http.StatusInternalServerError
		return nil, &tvWatchCallError{statusCode: resp.StatusCode, message: detail, retryable: retryable}
	}

	var parsed tvWatchCreateSubmissionResponse
	if err := common.Unmarshal(rawResp, &parsed); err != nil {
		return nil, &tvWatchCallError{statusCode: resp.StatusCode, message: fmt.Sprintf("parse TV-Watch response failed: %v", err), retryable: false}
	}
	if parsed.Status != model.TvWatchStatusIgnored && strings.TrimSpace(parsed.ID) == "" {
		return nil, &tvWatchCallError{statusCode: resp.StatusCode, message: "TV-Watch response missing submission id", retryable: false}
	}
	return &parsed, nil
}

// recordTvWatchAudit 将自动或手动纯度提测结果写入现有日志库的 audit_logs 表（零 ClickHouse 表结构改动，不含任何密钥）。
func recordTvWatchAudit(
	row *model.TvWatchSubmission,
	bizToken *model.Token,
	bizOwner *model.User,
	triggerSource string,
	success bool,
	errMsg string,
) {
	actorUserId := row.TriggerActorId
	actorUsername := row.TriggerUsername
	if actorUserId <= 0 && bizOwner != nil {
		actorUserId = bizOwner.Id
		actorUsername = bizOwner.Username
	}
	action := "tvwatch.submission.trigger"
	statusCode := http.StatusOK
	content := fmt.Sprintf("Submitted channel #%d (%s) model %s (upstream: %s) to TV-Watch (%s)", row.ChannelId, row.ChannelName, row.ExternalModel, row.UpstreamModel, row.SubmissionId)
	if !success {
		action = "tvwatch.submission.failed"
		statusCode = http.StatusBadGateway
		content = fmt.Sprintf("Failed to submit channel #%d (%s) model %s (upstream: %s) to TV-Watch: %s", row.ChannelId, row.ChannelName, row.ExternalModel, row.UpstreamModel, errMsg)
	}
	params := map[string]any{
		"channel_id":      row.ChannelId,
		"channel_name":    row.ChannelName,
		"external_model":  row.ExternalModel,
		"upstream_model":  row.UpstreamModel,
		"submission_id":   row.SubmissionId,
		"trigger_source":  triggerSource,
		"billing_token":   bizToken.Id,
		"billing_user_id": bizToken.UserId,
	}
	if errMsg != "" {
		params["error"] = errMsg
	}
	adminInfo := &model.AuditAdminInfo{
		AdminID:       actorUserId,
		AdminUsername: actorUsername,
		AdminRole:     common.RoleRootUser,
		AuthMethod:    "system",
	}
	auditInfo := &model.AuditRequestInfo{
		Status:  statusCode,
		Success: success,
	}
	model.RecordOperationAuditLog(actorUserId, common.RoleRootUser, content, "", action, params, adminInfo, auditInfo)
}
