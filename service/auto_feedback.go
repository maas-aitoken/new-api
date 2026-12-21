package service

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/autorouter"
	"github.com/QuantumNous/new-api/pkg/cachex"
	"github.com/QuantumNous/new-api/setting/autorouter_setting"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/gin-gonic/gin"
	"github.com/samber/hot"
	"github.com/tidwall/gjson"
)

const (
	autoFeedbackCodeNamespace     = "new-api:autorouter:feedback:code:v1"
	autoFeedbackCooldownNamespace = "new-api:autorouter:feedback:cd:v1"

	autoFeedbackCodeTTL        = 7 * 24 * time.Hour
	autoFeedbackWebhookTimeout = 5 * time.Second
	maxAutoFeedbackTags        = 8
	maxAutoFeedbackTagRunes    = 32
	maxAutoFeedbackComment     = 500
	ginKeyAutoFeedbackIssued   = "auto_feedback_issued"
)

var (
	// ErrAutoFeedbackNotFound 表示短码不存在或已超过 7 天有效期。
	ErrAutoFeedbackNotFound = errors.New("feedback link expired or not found")
	// ErrAutoFeedbackInvalid 表示评分或参数不合法。
	ErrAutoFeedbackInvalid = errors.New("invalid feedback rating")
)

// AutoFeedbackRecord 缓存在 HybridCache（7 天 TTL）里，用于将 12 位短码反查到选路与回答上下文。
type AutoFeedbackRecord struct {
	ShortCode          string          `json:"short_code"`
	RouteRequestID     string          `json:"route_request_id"`
	AnswerRequestID    string          `json:"answer_request_id"`
	StrategyID         string          `json:"strategy_id"`
	LedgerStrategy     string          `json:"ledger_strategy"`
	ExperimentID       string          `json:"experiment_id,omitempty"`
	Variant            string          `json:"variant,omitempty"`
	UserID             int             `json:"user_id"`
	TokenID            int             `json:"token_id"`
	UsingGroup         string          `json:"using_group,omitempty"`
	SessionID          string          `json:"session_id,omitempty"`
	InstructionSession string          `json:"instruction_session,omitempty"`
	InstructionText    string          `json:"instruction_text,omitempty"`
	InstructionPrev    string          `json:"instruction_prev,omitempty"`
	Model              string          `json:"model"`
	Effort             string          `json:"effort,omitempty"`
	TaskType           string          `json:"task_type,omitempty"`
	Preference         string          `json:"preference,omitempty"`
	Meta               json.RawMessage `json:"meta,omitempty"`
	CreatedAt          int64           `json:"created_at"`
	LatestRating       int             `json:"latest_rating,omitempty"`
	LatestTags         []string        `json:"latest_tags,omitempty"`
	LatestComment      string          `json:"latest_comment,omitempty"`
	SubmittedAt        int64           `json:"submitted_at,omitempty"`
}

// AutoFeedbackView 是管理后台和 /self 选路日志接口附带的用户反馈摘要。
type AutoFeedbackView struct {
	Rating          int             `json:"rating"`
	Tags            []string        `json:"tags,omitempty"`
	Comment         string          `json:"comment,omitempty"`
	AnswerRequestID string          `json:"answer_request_id,omitempty"`
	SubmittedAt     int64           `json:"submitted_at"`
	Meta            json.RawMessage `json:"meta,omitempty"`
}

var (
	autoRouteFeedbacks        atomic.Pointer[eventWriter[model.AutoRouteFeedback]]
	autoFeedbackCodeOnce      sync.Once
	autoFeedbackCodeCache     *cachex.HybridCache[AutoFeedbackRecord]
	autoFeedbackCooldownOnce  sync.Once
	autoFeedbackCooldownCache *cachex.HybridCache[int64]
)

// StartAutoRouteFeedbackWriter 启动用户路由反馈异步批写协程（自动复用日志库 ClickHouse / SQL）。
func StartAutoRouteFeedbackWriter() {
	startEventWriter(&autoRouteFeedbacks, "auto route feedback", "AUTO_ROUTE_FEEDBACK", model.BatchInsertAutoRouteFeedbacks)
}

// StopAutoRouteFeedbackWriter 在进程退出前刷完队列中尚未落盘的反馈记录。
func StopAutoRouteFeedbackWriter() {
	stopEventWriter(&autoRouteFeedbacks)
}

func enqueueAutoRouteFeedback(row *model.AutoRouteFeedback) {
	if row == nil {
		return
	}
	if writer := autoRouteFeedbacks.Load(); writer != nil {
		writer.enqueue(row)
		return
	}
	if model.LOG_DB != nil {
		if err := model.BatchInsertAutoRouteFeedbacks([]*model.AutoRouteFeedback{row}); err != nil {
			common.SysError(common.LogText("failed to save auto route feedback: %v", err))
		}
	}
}

func getAutoFeedbackCodeCache() *cachex.HybridCache[AutoFeedbackRecord] {
	autoFeedbackCodeOnce.Do(func() {
		autoFeedbackCodeCache = cachex.NewHybridCache[AutoFeedbackRecord](cachex.HybridCacheConfig[AutoFeedbackRecord]{
			Namespace: cachex.Namespace(autoFeedbackCodeNamespace),
			Redis:     common.RDB,
			RedisEnabled: func() bool {
				return common.RedisEnabled && common.RDB != nil
			},
			RedisCodec: cachex.JSONCodec[AutoFeedbackRecord]{},
			Memory: func() *hot.HotCache[string, AutoFeedbackRecord] {
				return hot.NewHotCache[string, AutoFeedbackRecord](hot.LRU, 200_000).
					WithTTL(autoFeedbackCodeTTL).
					WithJanitor().
					Build()
			},
		})
	})
	return autoFeedbackCodeCache
}

func getAutoFeedbackCooldownCache() *cachex.HybridCache[int64] {
	autoFeedbackCooldownOnce.Do(func() {
		autoFeedbackCooldownCache = cachex.NewHybridCache[int64](cachex.HybridCacheConfig[int64]{
			Namespace: cachex.Namespace(autoFeedbackCooldownNamespace),
			Redis:     common.RDB,
			RedisEnabled: func() bool {
				return common.RedisEnabled && common.RDB != nil
			},
			RedisCodec: cachex.JSONCodec[int64]{},
			Memory: func() *hot.HotCache[string, int64] {
				return hot.NewHotCache[string, int64](hot.LRU, 100_000).
					WithTTL(time.Duration(autorouter_setting.MaxFeedbackCooldownSeconds) * time.Second).
					WithJanitor().
					Build()
			},
		})
	})
	return autoFeedbackCooldownCache
}

// EffectiveAutoFeedbackBaseURL 返回用于拼接短链的对外根地址：优先 autorouter_setting.feedback_base_url，
// 留空回退系统 ServerAddress；两者均未配置或不是合法 http(s) URL 时返回空串（静默禁用插入）。
func EffectiveAutoFeedbackBaseURL() string {
	setting := autorouter_setting.GetAutoRouterSetting()
	candidates := []string{}
	if setting != nil {
		candidates = append(candidates, setting.FeedbackBaseURL)
	}
	candidates = append(candidates, system_setting.ServerAddress)
	for _, raw := range candidates {
		raw = strings.TrimRight(strings.TrimSpace(raw), "/")
		if raw == "" {
			continue
		}
		parsed, err := url.ParseRequestURI(raw)
		if err == nil && parsed.Host != "" && (parsed.Scheme == "http" || parsed.Scheme == "https") {
			return raw
		}
	}
	return ""
}

func feedbackCooldownKey(tokenID int, sessionID string) string {
	scope := strings.TrimSpace(sessionID)
	if scope == "" {
		scope = "token"
	}
	sum := sha256.Sum256([]byte(strconv.Itoa(tokenID) + "\x00" + scope))
	return hex.EncodeToString(sum[:])
}

func inAutoFeedbackCooldown(tokenID int, sessionID string) bool {
	cooldownSec := autorouter_setting.GetAutoRouterSetting().FeedbackCooldownSeconds
	if cooldownSec <= 0 {
		return false
	}
	until, found, _ := getAutoFeedbackCooldownCache().Get(feedbackCooldownKey(tokenID, sessionID))
	return found && until > time.Now().Unix()
}

func markAutoFeedbackCooldown(tokenID int, sessionID string) {
	cooldownSec := autorouter_setting.GetAutoRouterSetting().FeedbackCooldownSeconds
	if cooldownSec <= 0 {
		return
	}
	ttl := time.Duration(cooldownSec) * time.Second
	_ = getAutoFeedbackCooldownCache().SetWithTTL(feedbackCooldownKey(tokenID, sessionID), time.Now().Add(ttl).Unix(), ttl)
}

func clearAutoFeedbackCooldown(tokenID int, sessionID string) {
	_, _ = getAutoFeedbackCooldownCache().DeleteMany([]string{feedbackCooldownKey(tokenID, sessionID)})
}

// requestExpectsStructuredJSON 检查请求体是否显式要求结构化 JSON 输出，不依赖能力门控是否启用。
func requestExpectsStructuredJSON(body []byte, protocol autorouter.Protocol) bool {
	if len(body) == 0 {
		return false
	}
	root := gjson.ParseBytes(body)
	switch protocol {
	case autorouter.ProtocolChat:
		rfType := root.Get("response_format.type").Str
		return rfType == "json_object" || rfType == "json_schema"
	case autorouter.ProtocolResponses:
		tfType := root.Get("text.format.type").Str
		return tfType == "json_object" || tfType == "json_schema"
	case autorouter.ProtocolAnthropic:
		if root.Get("output_config.format").Exists() {
			return true
		}
	}
	return false
}

// isAutoFeedbackRequestEligible 判断本次入站 auto 请求是否满足网关侧的反馈链接插入前提。
func isAutoFeedbackRequestEligible(c *gin.Context, sess *autoRouteSession) bool {
	if c == nil || sess == nil {
		return false
	}
	if EffectiveAutoFeedbackBaseURL() == "" {
		return false
	}
	if common.GetContextKeyBool(c, constant.ContextKeyTokenAutoFeedbackDisabled) {
		return false
	}
	if sess.instruction.Compaction || sess.instruction.Agent {
		return false
	}
	if gate := CapabilityGateFromContext(c); gate != nil && gate.needs != nil && (gate.needs.JSONMode || gate.needs.JSONSchema) {
		return false
	}
	if requestExpectsStructuredJSON(sess.originalBody, sess.protocol) {
		return false
	}
	tokenID := common.GetContextKeyInt(c, constant.ContextKeyTokenId)
	return !inAutoFeedbackCooldown(tokenID, sess.sessionID)
}

// ShouldInstallAutoFeedbackWriter 告知中继层本请求是否需要挂载终态尾插包装器。
// 仅当 auto 路由已启用、策略声明了 feedback.request 且尚未在本指令终态下发过、且满足入站前提时为 true。
func ShouldInstallAutoFeedbackWriter(c *gin.Context) bool {
	if c == nil || !common.GetContextKeyBool(c, constant.ContextKeyAutoRouted) {
		return false
	}
	sess := getAutoRouteSession(c)
	if sess == nil || !sess.feedbackRequested || sess.feedbackEmitted {
		return false
	}
	return isAutoFeedbackRequestEligible(c, sess)
}

type issuedAutoFeedback struct {
	shortCode string
	tokenID   int
	sessionID string
}

func generateAutoFeedbackCode() string {
	var raw [9]byte
	if _, err := rand.Read(raw[:]); err != nil {
		sum := sha256.Sum256([]byte(strconv.FormatInt(time.Now().UnixNano(), 10)))
		copy(raw[:], sum[:9])
	}
	return base64.RawURLEncoding.EncodeToString(raw[:])
}

// PrepareAutoFeedbackFooter 在确认本次回复是终态自然语言答案后签发短码并返回尾注 Markdown。
// 同条人类指令最多签发一次，并置入会话冷却；若后续被拒答重试丢弃可调用 RollbackAutoFeedback 回滚。
func PrepareAutoFeedbackFooter(c *gin.Context) string {
	if !ShouldInstallAutoFeedbackWriter(c) {
		return ""
	}
	baseURL := EffectiveAutoFeedbackBaseURL()
	if baseURL == "" {
		return ""
	}
	sess := getAutoRouteSession(c)
	result := GetAutoRouterResult(c)
	if sess == nil || result == nil || result.Model == "" {
		return ""
	}

	tokenID := common.GetContextKeyInt(c, constant.ContextKeyTokenId)
	userID := common.GetContextKeyInt(c, constant.ContextKeyUserId)
	usingGroup := common.GetContextKeyString(c, constant.ContextKeyUsingGroup)
	answerReqID := c.GetString(common.RequestIdKey)
	routeReqID := sess.routeRequestID
	if routeReqID == "" {
		routeReqID = answerReqID
	}

	effort := result.AppliedEffort
	if effort == "" {
		effort = result.Effort
	}
	taskType := result.Profile
	if result.Decision != nil && result.Decision.TaskType != "" {
		taskType = result.Decision.TaskType
	}

	code := generateAutoFeedbackCode()
	rec := AutoFeedbackRecord{
		ShortCode:          code,
		RouteRequestID:     routeReqID,
		AnswerRequestID:    answerReqID,
		StrategyID:         sess.effectiveStrategyID,
		LedgerStrategy:     sess.ledgerStrategyID(sess.effectiveStrategyID),
		ExperimentID:       sess.assignment.ExperimentID,
		Variant:            sess.assignment.Variant,
		UserID:             userID,
		TokenID:            tokenID,
		UsingGroup:         usingGroup,
		SessionID:          sess.sessionID,
		InstructionSession: sess.instruction.Session,
		InstructionText:    sess.instruction.Text,
		InstructionPrev:    sess.instruction.Previous,
		Model:              result.Model,
		Effort:             effort,
		TaskType:           taskType,
		Preference:         result.Preference,
		Meta:               append(json.RawMessage(nil), sess.feedbackMeta...),
		CreatedAt:          time.Now().Unix(),
	}
	if err := getAutoFeedbackCodeCache().SetWithTTL(code, rec, autoFeedbackCodeTTL); err != nil {
		common.SysError(common.LogText("failed to cache auto feedback code: %v", err))
		return ""
	}

	sess.feedbackEmitted = true
	if sess.instruction.Text != "" {
		sess.rememberRoute(c)
	}
	markAutoFeedbackCooldown(tokenID, sess.sessionID)
	c.Set(ginKeyAutoFeedbackIssued, issuedAutoFeedback{
		shortCode: code,
		tokenID:   tokenID,
		sessionID: sess.sessionID,
	})
	return autorouter.BuildFeedbackFooter(baseURL, code)
}

// RollbackAutoFeedback 在单次上游尝试最终失败（如拒答被 ResponseHold 丢弃准备换模重试）时撤销已签发短码，
// 让重试成功的真正回答仍能正常携带反馈链接。
func RollbackAutoFeedback(c *gin.Context) {
	if c == nil {
		return
	}
	raw, exists := c.Get(ginKeyAutoFeedbackIssued)
	if !exists {
		return
	}
	issued, ok := raw.(issuedAutoFeedback)
	if !ok {
		return
	}
	c.Set(ginKeyAutoFeedbackIssued, nil)
	if issued.shortCode != "" {
		_, _ = getAutoFeedbackCodeCache().DeleteMany([]string{issued.shortCode})
	}
	clearAutoFeedbackCooldown(issued.tokenID, issued.sessionID)
	if sess := getAutoRouteSession(c); sess != nil {
		sess.feedbackEmitted = false
		if sess.instruction.Text != "" {
			sess.rememberRoute(c)
		}
	}
}

// LookupAutoFeedbackRecord 按短码读取反馈上下文（GET /api/f 渲染微页用）。
func LookupAutoFeedbackRecord(shortCode string) (AutoFeedbackRecord, bool) {
	code := strings.TrimSpace(shortCode)
	if code == "" || len(code) > 32 {
		return AutoFeedbackRecord{}, false
	}
	rec, found, _ := getAutoFeedbackCodeCache().Get(code)
	return rec, found
}

// SubmitAutoFeedback 确认入库用户反馈，并执行三路闭环：
// 1. 异步批量追加到日志库 auto_route_feedbacks（ClickHouse / SQL）；
// 2. 更新会话账本 last_turn.user_rating；负反馈时失效同轮 r 缓存（方案 A）；
// 3. 异步 Webhook 推送到原策略 POST /v1/feedback。
func SubmitAutoFeedback(shortCode string, rating int, rawTags []string, rawComment string) (*AutoFeedbackRecord, error) {
	code := strings.TrimSpace(shortCode)
	if code == "" || len(code) > 32 {
		return nil, ErrAutoFeedbackNotFound
	}
	if rating != model.AutoRouteFeedbackRatingUp && rating != model.AutoRouteFeedbackRatingDown {
		return nil, ErrAutoFeedbackInvalid
	}

	rec, found, _ := getAutoFeedbackCodeCache().Get(code)
	if !found {
		return nil, ErrAutoFeedbackNotFound
	}

	tags := sanitizeFeedbackTags(rawTags)
	comment := truncateRunes(strings.TrimSpace(rawComment), maxAutoFeedbackComment)
	now := time.Now().Unix()

	rec.LatestRating = rating
	rec.LatestTags = tags
	rec.LatestComment = comment
	rec.SubmittedAt = now
	_ = getAutoFeedbackCodeCache().SetWithTTL(code, rec, autoFeedbackCodeTTL)

	tagsJSON := ""
	if len(tags) > 0 {
		if encoded, err := common.Marshal(tags); err == nil {
			tagsJSON = string(encoded)
		}
	}
	metaJSON := ""
	if len(rec.Meta) > 0 {
		metaJSON = string(rec.Meta)
	}

	enqueueAutoRouteFeedback(&model.AutoRouteFeedback{
		CreatedAt:       now,
		RouteRequestId:  rec.RouteRequestID,
		AnswerRequestId: rec.AnswerRequestID,
		ShortCode:       rec.ShortCode,
		UserId:          rec.UserID,
		TokenId:         rec.TokenID,
		UsingGroup:      rec.UsingGroup,
		StrategyId:      rec.StrategyID,
		ExperimentId:    rec.ExperimentID,
		Variant:         rec.Variant,
		Model:           rec.Model,
		Effort:          rec.Effort,
		TaskType:        rec.TaskType,
		Preference:      rec.Preference,
		Rating:          rating,
		Tags:            tagsJSON,
		Comment:         comment,
		Meta:            metaJSON,
	})

	applyFeedbackToSessionState(rec, rating, tags)
	dispatchFeedbackWebhookAsync(rec, rating, tags, comment, now)
	return &rec, nil
}

func applyFeedbackToSessionState(rec AutoFeedbackRecord, rating int, tags []string) {
	instr := autorouter.Instruction{
		Text:     rec.InstructionText,
		Previous: rec.InstructionPrev,
		Session:  rec.InstructionSession,
	}
	ledgerStrategy := rec.LedgerStrategy
	if ledgerStrategy == "" {
		ledgerStrategy = rec.StrategyID
	}
	if ledgerStrategy != "" {
		if ledger, found := loadAutoSessionLedger(ledgerStrategy, rec.TokenID, rec.SessionID, instr); found && ledger.LastTurn != nil {
			updated := *ledger.LastTurn
			updated.UserRating = rating
			updated.UserFeedbackTags = slices.Clone(tags)
			ledger.LastTurn = &updated
			saveAutoSessionLedger(ledgerStrategy, rec.TokenID, rec.SessionID, instr, ledger)
		}
	}

	// 方案 A：负反馈只失效同轮 r 缓存并把 user_rating=-1 留给算法决策，不硬拉黑进会话失败名单。
	if rating < 0 && rec.InstructionText != "" {
		cache := getAutoRouteCache()
		stale := make([]string, 0, 2)
		if rec.StrategyID != "" {
			stale = append(stale, autoRouteCacheKey("r", rec.TokenID, rec.StrategyID, rec.InstructionSession, rec.InstructionText))
		}
		if ledgerStrategy != "" && ledgerStrategy != rec.StrategyID {
			stale = append(stale, autoRouteCacheKey("r", rec.TokenID, ledgerStrategy, rec.InstructionSession, rec.InstructionText))
		}
		_, _ = cache.DeleteMany(stale)
	}
}

// resolveStrategyFeedbackURL 解析策略反馈回调地址：显式 feedback_endpoint 优先；
// 否则仅当 endpoint 路径为空、"/" 或以 "/v1/route" 结尾时自动推导 "/v1/feedback"。
func resolveStrategyFeedbackURL(cfg autorouter_setting.StrategyConfig) string {
	if explicit := strings.TrimSpace(cfg.FeedbackEndpoint); explicit != "" {
		return explicit
	}
	parsed, err := url.Parse(strings.TrimSpace(cfg.Endpoint))
	if err != nil || parsed.Host == "" {
		return ""
	}
	switch {
	case parsed.Path == "" || parsed.Path == "/":
		parsed.Path = "/v1/feedback"
		return parsed.String()
	case strings.HasSuffix(parsed.Path, "/v1/route"):
		parsed.Path = strings.TrimSuffix(parsed.Path, "/v1/route") + "/v1/feedback"
		return parsed.String()
	default:
		return ""
	}
}

func dispatchFeedbackWebhookAsync(rec AutoFeedbackRecord, rating int, tags []string, comment string, submittedAt int64) {
	setting := autorouter_setting.GetAutoRouterSetting()
	cfg, ok := setting.LookupStrategy(rec.StrategyID)
	if !ok || cfg.Type != autorouter_setting.StrategyTypeRemoteHTTP {
		return
	}
	targetURL := resolveStrategyFeedbackURL(cfg)
	if targetURL == "" {
		return
	}
	payload := autorouter.FeedbackWebhookPayload{
		Version:         autorouter.RouteProtocolVersion,
		RouteRequestID:  rec.RouteRequestID,
		AnswerRequestID: rec.AnswerRequestID,
		StrategyID:      rec.StrategyID,
		ExperimentID:    rec.ExperimentID,
		Variant:         rec.Variant,
		TokenID:         rec.TokenID,
		SessionID:       rec.SessionID,
		Model:           rec.Model,
		Effort:          rec.Effort,
		TaskType:        rec.TaskType,
		Preference:      rec.Preference,
		Rating:          rating,
		Tags:            tags,
		Comment:         comment,
		Meta:            rec.Meta,
		SubmittedAt:     submittedAt,
	}
	body, err := common.Marshal(payload)
	if err != nil {
		return
	}
	apiKey := setting.ResolveStrategyAPIKey(cfg)

	go func() {
		defer func() {
			_ = recover()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), autoFeedbackWebhookTimeout)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(body))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")
		if rec.RouteRequestID != "" {
			req.Header.Set("X-Request-Id", rec.RouteRequestID)
		}
		if apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
		resp, err := autoRouterHTTPClient.Do(req)
		if err != nil {
			common.SysLog(fmt.Sprintf("auto feedback webhook failed (strategy=%s, url=%s): %v", cfg.ID, targetURL, err))
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			common.SysLog(fmt.Sprintf("auto feedback webhook returned HTTP %d (strategy=%s, url=%s)", resp.StatusCode, cfg.ID, targetURL))
		}
	}()
}

// BuildAutoFeedbackView 将持久化行转为前端选路日志展示结构；self=true 时剥离内部策略诊断 meta。
func BuildAutoFeedbackView(row model.AutoRouteFeedback, self bool) *AutoFeedbackView {
	if row.Rating == 0 {
		return nil
	}
	var tags []string
	if row.Tags != "" {
		_ = common.UnmarshalJsonStr(row.Tags, &tags)
	}
	view := &AutoFeedbackView{
		Rating:          row.Rating,
		Tags:            tags,
		Comment:         row.Comment,
		AnswerRequestID: row.AnswerRequestId,
		SubmittedAt:     row.CreatedAt,
	}
	if !self && row.Meta != "" && gjson.Valid(row.Meta) {
		view.Meta = json.RawMessage(row.Meta)
	}
	return view
}

func trimFeedbackMeta(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || len(trimmed) > autorouter.MaxFeedbackMetaBytes {
		return nil
	}
	return bytes.Clone(trimmed)
}

func sanitizeFeedbackTags(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(raw))
	out := make([]string, 0, min(len(raw), maxAutoFeedbackTags))
	for _, tag := range raw {
		tag = truncateRunes(strings.TrimSpace(tag), maxAutoFeedbackTagRunes)
		if tag == "" || seen[tag] {
			continue
		}
		seen[tag] = true
		out = append(out, tag)
		if len(out) >= maxAutoFeedbackTags {
			break
		}
	}
	return out
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i]
		}
		count++
	}
	return s
}
