package service

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/autorouter"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/autorouter_setting"
	"github.com/gin-gonic/gin"
)

const ginKeyAutoRouteTracker = "auto_route_tracker"

// autoRouteLogs 是进程唯一的选路日志 writer。
// 没有启动 writer 的入口（命令行子命令、单元测试）产生的留痕会被直接丢弃。
var autoRouteLogs atomic.Pointer[eventWriter[model.AutoRouteLog]]

// StartAutoRouteLogWriter 启动选路日志 writer，重复调用无副作用。
// 队列、批量和刷新间隔由 AUTO_ROUTE_LOG_* 环境变量调整，见 startEventWriter。
func StartAutoRouteLogWriter() {
	startEventWriter(&autoRouteLogs, "auto route log", "AUTO_ROUTE_LOG", model.BatchInsertAutoRouteLogs)
}

// StopAutoRouteLogWriter 停止 writer 并把队列里剩余的留痕写完。
func StopAutoRouteLogWriter() {
	stopEventWriter(&autoRouteLogs)
}

// AutoRouteAttempt 记录一次 auto 请求里对单个候选模型的实际尝试。
type AutoRouteAttempt struct {
	RetryIndex    int                     `json:"retry_index"`
	Route         autorouter.Route        `json:"route"`
	ResolvedModel string                  `json:"resolved_model,omitempty"`
	Ladder        []autorouter.LadderStep `json:"ladder,omitempty"`
	Status        string                  `json:"status"`
	// Failures 是这个模型上失败过的上游请求（含原生重试），按发生顺序最多记
	// maxAutoRouteAttemptFailures 条，其余只计入 FailuresMore。
	Failures     []AutoRouteFailure `json:"failures,omitempty"`
	FailuresMore int                `json:"failures_more,omitempty"`
}

// AutoRouteFailure 是一次失败的上游请求：落到的渠道、状态码、错误码和脱敏后的错误。
type AutoRouteFailure struct {
	ChannelID  int    `json:"channel_id,omitempty"`
	StatusCode int    `json:"status_code,omitempty"`
	Code       string `json:"code,omitempty"`
	Error      string `json:"error"`
}

const (
	AutoRouteAttemptSucceeded = "succeeded"
	AutoRouteAttemptFailed    = "failed"

	maxAutoRouteAttemptFailures   = 8
	maxAutoRouteFailureErrorBytes = 512
)

func (a *AutoRouteAttempt) addFailure(c *gin.Context, statusCode int, code string, err error) {
	if len(a.Failures) >= maxAutoRouteAttemptFailures {
		a.FailuresMore++
		return
	}
	a.Failures = append(a.Failures, AutoRouteFailure{
		ChannelID:  common.GetContextKeyInt(c, constant.ContextKeyChannelId),
		StatusCode: statusCode,
		Code:       code,
		Error:      autoRouteUTF8Prefix(err.Error(), maxAutoRouteFailureErrorBytes),
	})
}

type autoRouteTracker struct {
	initialResult    *autorouter.Result
	initialTrace     *autorouter.Trace
	basePick         *autorouter.Pick
	decisions        []autorouter.DecisionItem
	requestParams    string
	langfuseTraceURL string
	strategyTrace    json.RawMessage
	shadowMu         sync.Mutex
	shadowOrder      []string
	shadows          []AutoShadowSummary
	attempts         []AutoRouteAttempt
	finalResult      *autorouter.Result
	finalErr         error
	recorded         bool
}

func (t *autoRouteTracker) setShadowOrder(order []string) {
	if t == nil || len(order) == 0 {
		return
	}
	t.shadowMu.Lock()
	t.shadowOrder = slices.Clone(order)
	t.shadowMu.Unlock()
}

func (t *autoRouteTracker) addShadowSummary(summary *AutoShadowSummary) {
	if t == nil || summary == nil {
		return
	}
	copied := *summary
	if len(summary.StrategyTrace) > 0 {
		copied.StrategyTrace = append(json.RawMessage(nil), summary.StrategyTrace...)
	}
	t.shadowMu.Lock()
	t.shadows = append(t.shadows, copied)
	t.shadowMu.Unlock()
}

func (t *autoRouteTracker) getShadowSummaries() []AutoShadowSummary {
	if t == nil {
		return nil
	}
	t.shadowMu.Lock()
	defer t.shadowMu.Unlock()
	if len(t.shadows) == 0 {
		return nil
	}
	out := make([]AutoShadowSummary, len(t.shadows))
	for i, item := range t.shadows {
		out[i] = item
		if len(item.StrategyTrace) > 0 {
			out[i].StrategyTrace = append(json.RawMessage(nil), item.StrategyTrace...)
		}
	}
	if len(t.shadowOrder) > 0 {
		orderIdx := make(map[string]int, len(t.shadowOrder))
		for idx, id := range t.shadowOrder {
			orderIdx[id] = idx
		}
		slices.SortStableFunc(out, func(a, b AutoShadowSummary) int {
			ia, oka := orderIdx[a.StrategyID]
			ib, okb := orderIdx[b.StrategyID]
			if oka && okb {
				return ia - ib
			}
			if oka {
				return -1
			}
			if okb {
				return 1
			}
			return 0
		})
	}
	return out
}

// autoRouteDetail 是选路日志里完整的选路过程。Result 与消费日志 admin_info.auto_router
// 里的摘要是同一份数据，详情页可以读同样的字段；Trace 是只属于选路日志的部分。
type autoRouteDetail struct {
	Result           *autorouter.Result        `json:"result,omitempty"`
	Trace            *autorouter.Trace         `json:"trace,omitempty"`
	Decisions        []autorouter.DecisionItem `json:"decisions,omitempty"`
	Attempts         []AutoRouteAttempt        `json:"attempts,omitempty"`
	StrategyTrace    json.RawMessage           `json:"strategy_trace,omitempty"`
	Shadow           *AutoShadowSummary        `json:"shadow,omitempty"`
	Shadows          []AutoShadowSummary       `json:"shadows,omitempty"`
	Error            string                    `json:"error,omitempty"`
	Truncated        *autoRouteTruncation      `json:"truncated,omitempty"`
	LangfuseTraceURL string                    `json:"langfuse_trace_url,omitempty"`
}

func getAutoRouteTracker(c *gin.Context) *autoRouteTracker {
	if c == nil {
		return nil
	}
	raw, ok := c.Get(ginKeyAutoRouteTracker)
	if !ok {
		return nil
	}
	tracker, _ := raw.(*autoRouteTracker)
	return tracker
}

// GetInitialAutoRouterResult 返回本次请求初次选路保存的 Result，供重试时继承任务分类与偏好元数据。
func GetInitialAutoRouterResult(c *gin.Context) *autorouter.Result {
	if tracker := getAutoRouteTracker(c); tracker != nil && tracker.initialResult != nil {
		return tracker.initialResult
	}
	return GetAutoRouterResult(c)
}

func newAutoRouteAttempt(retryIndex int, result *autorouter.Result, ladder []autorouter.LadderStep) AutoRouteAttempt {
	attempt := AutoRouteAttempt{
		RetryIndex:    retryIndex,
		Route:         result.Route,
		ResolvedModel: result.ResolvedModel,
	}
	if len(ladder) > 0 {
		attempt.Ladder = slices.Clone(ladder)
		for i := range attempt.Ladder {
			attempt.Ladder[i].Skipped = slices.Clone(attempt.Ladder[i].Skipped)
		}
	}
	return attempt
}

// BeginAutoRouteLog 在初次选出可用模型后初始化请求级选路追踪器，等真实请求收尾时再一次性落库。
func BeginAutoRouteLog(c *gin.Context, result *autorouter.Result, langfuseTraceURL string) {
	beginAutoRouteLogWithMeta(c, result, langfuseTraceURL, nil, nil, nil)
}

func beginAutoRouteLogWithMeta(c *gin.Context, result *autorouter.Result, langfuseTraceURL string, extraMeta map[string]string, strategyTrace json.RawMessage, decisions []autorouter.DecisionItem) {
	if c == nil || result == nil || autoRouteLogs.Load() == nil || autorouter_setting.GetAutoRouterSetting().RouteLogMode == autorouter_setting.RouteLogOff {
		return
	}
	tracker := &autoRouteTracker{
		initialResult:    result,
		initialTrace:     result.Trace,
		basePick:         result.Pick,
		decisions:        slices.Clone(decisions),
		langfuseTraceURL: langfuseTraceURL,
		strategyTrace:    strategyTrace,
		// 首轮榜单已经保存在顶层 trace。只有重试产生的新榜单才放进 attempts。
		attempts: []AutoRouteAttempt{newAutoRouteAttempt(0, result, nil)},
	}
	var body []byte
	if sess := getAutoRouteSession(c); sess != nil && len(sess.originalBody) > 0 {
		body = sess.originalBody
	} else if storage, err := common.GetBodyStorage(c); err == nil {
		body, _ = storage.Bytes()
	}
	if len(body) > 0 || len(extraMeta) > 0 {
		protocol, _ := AutoRouterProtocol(c.Request.URL.Path)
		tracker.requestParams = autorouter.RequestParamsWithMeta(body, protocol, extraMeta, model.AutoRouteLogParamsMax)
	}
	c.Set(ginKeyAutoRouteTracker, tracker)
}

// AppendAutoRouteRetryAttempt 在自动重试重选出新模型后登记下一轮尝试。
func AppendAutoRouteRetryAttempt(c *gin.Context, result *autorouter.Result, ladder []autorouter.LadderStep) {
	tracker := getAutoRouteTracker(c)
	if tracker == nil || tracker.recorded || result == nil {
		return
	}
	if tracker.basePick == nil && result.Pick != nil {
		tracker.basePick = result.Pick
	}
	tracker.attempts = append(tracker.attempts, newAutoRouteAttempt(len(tracker.attempts), result, ladder))
}

func maskAutoRouteError(c *gin.Context, apiErr *types.NewAPIError) error {
	var upstreamURLs []string
	if c != nil {
		upstreamURLs = common.UpstreamAddresses(c)
	}
	if msg := apiErr.MaskSensitiveError(upstreamURLs...); msg != "" {
		return errors.New(msg)
	}
	return errors.New("upstream request failed")
}

// RecordAutoRouteAttemptOutcome 在单次上游尝试结束后记录当前模型的成败与脱敏错误。
func RecordAutoRouteAttemptOutcome(c *gin.Context, apiErr *types.NewAPIError) {
	tracker := getAutoRouteTracker(c)
	if tracker == nil || tracker.recorded || len(tracker.attempts) == 0 {
		return
	}
	last := &tracker.attempts[len(tracker.attempts)-1]
	if apiErr == nil {
		last.Status = AutoRouteAttemptSucceeded
		if current := GetAutoRouterResult(c); current != nil {
			tracker.finalResult = current
		} else {
			tracker.finalResult = tracker.initialResult
		}
		tracker.finalErr = nil
		return
	}
	last.Status = AutoRouteAttemptFailed
	tracker.finalErr = maskAutoRouteError(c, apiErr)
	last.addFailure(c, apiErr.StatusCode, string(apiErr.GetErrorCode()), tracker.finalErr)
}

// FinishAutoRouteRelay 在 Relay 退出时结算未完成尝试并提交选路日志，重复调用无副作用。
func FinishAutoRouteRelay(c *gin.Context, apiErr *types.NewAPIError) {
	tracker := getAutoRouteTracker(c)
	if tracker == nil || tracker.recorded {
		return
	}
	if apiErr != nil {
		if n := len(tracker.attempts); n > 0 && tracker.attempts[n-1].Status == "" {
			RecordAutoRouteAttemptOutcome(c, apiErr)
		} else if tracker.finalResult == nil && tracker.finalErr == nil {
			tracker.finalErr = maskAutoRouteError(c, apiErr)
		}
	} else if n := len(tracker.attempts); n > 0 && tracker.attempts[n-1].Status == "" {
		if tracker.finalResult != nil {
			tracker.attempts[n-1].Status = AutoRouteAttemptSucceeded
		} else {
			tracker.attempts[n-1].Status = AutoRouteAttemptFailed
			if tracker.finalErr == nil {
				tracker.finalErr = errors.New("request terminated before completion")
			}
			tracker.attempts[n-1].addFailure(c, 0, "", tracker.finalErr)
		}
	}
	commitAutoRouteTracker(c, tracker)
}

// FinalizeAutoRouteLog 在分发中间件退出时兜底尚未进入 Relay 或尚未提交的选路日志。
func FinalizeAutoRouteLog(c *gin.Context) {
	finalizeAutoRouteLog(c, false)
}

// FailAutoRouteLogOnPanic 在请求链路 panic 展开时把尚未结算的选路尝试记为失败。
func FailAutoRouteLogOnPanic(c *gin.Context) {
	finalizeAutoRouteLog(c, true)
}

func finalizeAutoRouteLog(c *gin.Context, panicked bool) {
	tracker := getAutoRouteTracker(c)
	if tracker == nil || tracker.recorded {
		return
	}
	if n := len(tracker.attempts); n > 0 && tracker.attempts[n-1].Status == "" {
		status := 0
		if c != nil && c.Writer != nil {
			status = c.Writer.Status()
		}
		if !panicked && !(c != nil && c.IsAborted()) && (status == 0 || (status >= http.StatusOK && status < http.StatusBadRequest)) {
			RecordAutoRouteAttemptOutcome(c, nil)
		} else {
			tracker.attempts[n-1].Status = AutoRouteAttemptFailed
			errText := "request aborted before upstream execution"
			if panicked {
				errText = "request terminated unexpectedly"
			} else if c != nil && len(c.Errors) > 0 {
				var upstreamURLs []string
				upstreamURLs = common.UpstreamAddresses(c)
				if masked := common.MaskSensitiveInfo(c.Errors.Last().Error(), upstreamURLs...); masked != "" {
					errText = masked
				}
			}
			tracker.finalErr = errors.New(errText)
			tracker.attempts[n-1].addFailure(c, status, "", tracker.finalErr)
		}
	}
	commitAutoRouteTracker(c, tracker)
}

func shouldRecordAutoRoute(judgment string, hasFailure bool, retried bool) bool {
	switch autorouter_setting.GetAutoRouterSetting().RouteLogMode {
	case autorouter_setting.RouteLogAll:
		return true
	case autorouter_setting.RouteLogDecisions:
		return hasFailure || retried ||
			judgment == autorouter.JudgmentLive ||
			judgment == autorouter.JudgmentLiveFailed ||
			judgment == autorouter.JudgmentRemote ||
			judgment == autorouter.JudgmentRemoteFailed
	default:
		return false
	}
}

func commitAutoRouteTracker(c *gin.Context, tracker *autoRouteTracker) {
	tracker.recorded = true
	writer := autoRouteLogs.Load()
	if writer == nil || tracker.initialResult == nil {
		return
	}
	judgment := ""
	if tracker.initialTrace != nil {
		judgment = tracker.initialTrace.Judgment
	}
	succeeded := tracker.finalResult != nil
	// 同一模型的原生重试不新增尝试，但失败过就和换模型一样算重试过。
	retried := len(tracker.attempts) > 1 || (len(tracker.attempts) == 1 && len(tracker.attempts[0].Failures) > 0)
	shadows := tracker.getShadowSummaries()
	hasPluggableEvent := len(shadows) > 0 || tracker.initialResult.FallbackFrom != "" || tracker.initialResult.ExperimentID != ""
	if !shouldRecordAutoRoute(judgment, !succeeded, retried || hasPluggableEvent) {
		return
	}
	resultForLog := *tracker.initialResult
	if succeeded {
		resultForLog = *tracker.finalResult
	}
	// 基准候选表统一挂在顶层 result.pick，前端在一张表里合并展示首轮与后续重试结果。
	resultForLog.Pick = tracker.basePick
	var resolveErr error
	if !succeeded {
		resolveErr = tracker.finalErr
		if resolveErr == nil {
			resolveErr = errors.New("all auto routed attempts failed")
		}
	}
	attempts := tracker.attempts
	if len(attempts) == 1 && !retried && attempts[0].Status == AutoRouteAttemptSucceeded {
		// 一次就成功时，顶层 result 已完整表达这次选路，不再附带 attempts。
		attempts = nil
	}
	entry := buildAutoRouteLogWithExtras(c, &resultForLog, tracker.initialTrace, tracker.decisions, attempts, resolveErr, tracker.langfuseTraceURL, tracker.strategyTrace, shadows)
	entry.RequestParams = tracker.requestParams
	writer.enqueue(entry)
}

// recordAutoRoute 按 route_log_mode 决定这次初次选路失败的 auto 请求要不要留选路日志。
func recordAutoRoute(c *gin.Context, result *autorouter.Result, resolveErr error, langfuseTraceURL string) {
	recordAutoRouteWithMeta(c, result, resolveErr, langfuseTraceURL, nil, nil)
}

func recordAutoRouteWithMeta(c *gin.Context, result *autorouter.Result, resolveErr error, langfuseTraceURL string, extraMeta map[string]string, strategyTrace json.RawMessage) {
	writer := autoRouteLogs.Load()
	if writer == nil || result == nil {
		return
	}
	judgment := ""
	if result.Trace != nil {
		judgment = result.Trace.Judgment
	}
	if !shouldRecordAutoRoute(judgment, resolveErr != nil, result.FallbackFrom != "" || result.ExperimentID != "") {
		return
	}
	writer.enqueue(newAutoRouteLogWithMeta(c, result, resolveErr, langfuseTraceURL, extraMeta, strategyTrace))
}

// newAutoRouteLog 把一次选路的结果整理成日志行。可能被外部影响长度的列先按列宽截断，
// 一行写不进会让整批 INSERT 失败。
func newAutoRouteLog(c *gin.Context, result *autorouter.Result, resolveErr error, langfuseTraceURL string) *model.AutoRouteLog {
	return newAutoRouteLogWithMeta(c, result, resolveErr, langfuseTraceURL, nil, nil)
}

func newAutoRouteLogWithMeta(c *gin.Context, result *autorouter.Result, resolveErr error, langfuseTraceURL string, extraMeta map[string]string, strategyTrace json.RawMessage) *model.AutoRouteLog {
	var trace *autorouter.Trace
	if result != nil {
		trace = result.Trace
	}
	entry := buildAutoRouteLogWithExtras(c, result, trace, nil, nil, resolveErr, langfuseTraceURL, strategyTrace, nil)
	var body []byte
	if sess := getAutoRouteSession(c); sess != nil && len(sess.originalBody) > 0 {
		body = sess.originalBody
	} else if storage, err := common.GetBodyStorage(c); err == nil {
		body, _ = storage.Bytes()
	}
	if len(body) > 0 || len(extraMeta) > 0 {
		protocol, _ := AutoRouterProtocol(c.Request.URL.Path)
		entry.RequestParams = autorouter.RequestParamsWithMeta(body, protocol, extraMeta, model.AutoRouteLogParamsMax)
	}
	return entry
}

func buildAutoRouteLog(c *gin.Context, result *autorouter.Result, trace *autorouter.Trace, attempts []AutoRouteAttempt, resolveErr error, langfuseTraceURL string) *model.AutoRouteLog {
	return buildAutoRouteLogWithExtras(c, result, trace, nil, attempts, resolveErr, langfuseTraceURL, nil, nil)
}

func buildAutoRouteLogWithExtras(c *gin.Context, result *autorouter.Result, trace *autorouter.Trace, decisions []autorouter.DecisionItem, attempts []AutoRouteAttempt, resolveErr error, langfuseTraceURL string, strategyTrace json.RawMessage, shadows []AutoShadowSummary) *model.AutoRouteLog {
	judgment := ""
	if trace != nil {
		judgment = trace.Judgment
	}
	entry := &model.AutoRouteLog{
		CreatedAt:  common.GetTimestamp(),
		RequestId:  truncateStr(c.GetString(common.RequestIdKey), 64),
		UserId:     common.GetContextKeyInt(c, constant.ContextKeyUserId),
		TokenId:    common.GetContextKeyInt(c, constant.ContextKeyTokenId),
		UsingGroup: truncateStr(common.GetContextKeyString(c, constant.ContextKeyUsingGroup), 64),
		Outcome:    model.AutoRouteOutcomeRouted,
		Judgment:   judgment,
		Source:     truncateStr(result.Source, 16),
		Preference: truncateStr(result.Preference, 16),
		Detail:     encodeAutoRouteDetailFull(result, trace, decisions, attempts, resolveErr, langfuseTraceURL, strategyTrace, shadows),
	}
	if result.Decision != nil && result.Decision.TaskType != "" {
		entry.TaskType = truncateStr(result.Decision.TaskType, 64)
	} else if result.Profile != "" {
		entry.TaskType = truncateStr(result.Profile, 64)
	}
	if result.Jev != nil {
		entry.JevLatencyMs = result.Jev.LatencyMs
	} else if result.StrategyLatencyMs > 0 {
		entry.JevLatencyMs = result.StrategyLatencyMs
	}
	if resolveErr != nil {
		entry.Outcome = model.AutoRouteOutcomeFailed
		return entry
	}
	entry.Model = truncateStr(result.Model, 255)
	// 档位写进请求体的模型，档位就是写进去的那个（沿用客户端自己字段时为空）；
	// 其余模型的档位拼在模型名后缀上，裸模型名是服务商的默认档位。
	if result.EffortInBody {
		entry.Effort = truncateStr(result.AppliedEffort, 16)
	} else if suffix, found := strings.CutPrefix(result.ResolvedModel, result.Model+"-"); found {
		entry.Effort = truncateStr(suffix, 16)
	}
	return entry
}
