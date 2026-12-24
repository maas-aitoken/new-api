package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/observability"
	"github.com/QuantumNous/new-api/pkg/attemptlog"
	"github.com/QuantumNous/new-api/pkg/autorouter"
	"github.com/QuantumNous/new-api/setting/autorouter_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
)

const (
	ginKeyAutoRouteSession  = "auto_route_session"
	ginKeyAutoAppliedEffort = "auto_applied_effort"

	maxRemoteRouteResponseBytes  = 512 * 1024
	maxShadowTimeoutMs           = 2500
	defaultMiddlewareEffort      = "medium"
	maxRouteSpanInstructionBytes = 1 << 20
	// autorouterdTraceSchema 标识 autorouterd 随响应 trace 交来的完整选路记录。
	autorouterdTraceSchema = "autorouterd.trace/v1"
)

var autoRouterHTTPClient = &http.Client{}

// AutoAppliedEffort 是脱离具体选路算法后的通用推理覆写意图，供下游转换层（如 reasoning_suffix）读取。
type AutoAppliedEffort struct {
	Action autorouter.EffortAction
	Effort string
}

// GetAutoAppliedEffort 返回本轮 Auto 决策写入请求体的推理覆写动作；未经过 Auto 或保持原样时返回零值与 false。
func GetAutoAppliedEffort(c *gin.Context) (AutoAppliedEffort, bool) {
	if c == nil {
		return AutoAppliedEffort{}, false
	}
	if raw, exists := c.Get(ginKeyAutoAppliedEffort); exists {
		if applied, ok := raw.(AutoAppliedEffort); ok && applied.Action != "" {
			return applied, true
		}
	}
	if res := GetAutoRouterResult(c); res != nil && res.EffortAction != "" {
		return AutoAppliedEffort{Action: res.EffortAction, Effort: res.AppliedEffort}, true
	}
	return AutoAppliedEffort{}, false
}

func setAutoAppliedEffort(c *gin.Context, action autorouter.EffortAction, effort string) {
	if c == nil {
		return
	}
	c.Set(ginKeyAutoAppliedEffort, AutoAppliedEffort{Action: action, Effort: effort})
}

// AutoTrafficAssignment 是分流器为单个请求决定的主策略、实验分桶与旁路暗跑目标。
type AutoTrafficAssignment struct {
	StrategyID        string
	ExperimentID      string
	Variant           string
	AssignmentSource  string // "default" | "allowlist" | "experiment"
	FallbackID        string
	ShadowStrategyIDs []string
}

// SelectAutoTrafficAssignment 按「定向白名单 → 万分位一致性哈希实验桶 → 默认主策略」顺序选出策略。
func SelectAutoTrafficAssignment(setting *autorouter_setting.AutoRouterSetting, userID, tokenID int, sessionID string) AutoTrafficAssignment {
	policy := setting.TrafficPolicy
	activeID := setting.EffectiveActiveStrategy()
	fallbackID := strings.TrimSpace(policy.FallbackStrategy)
	if fallbackID == "" {
		fallbackID = autorouter_setting.FallbackDisabled
	}

	assign := AutoTrafficAssignment{
		StrategyID:       activeID,
		AssignmentSource: "default",
		FallbackID:       fallbackID,
	}

	matchedAllowlist := false
	for _, rule := range policy.Allowlist {
		if (userID > 0 && slices.Contains(rule.UserIDs, userID)) ||
			(tokenID > 0 && slices.Contains(rule.TokenIDs, tokenID)) {
			assign.StrategyID = strings.TrimSpace(rule.StrategyID)
			assign.Variant = strings.TrimSpace(rule.Variant)
			assign.AssignmentSource = "allowlist"
			matchedAllowlist = true
			break
		}
	}

	if !matchedAllowlist && policy.Experiment != nil && len(policy.Experiment.Buckets) > 0 {
		exp := policy.Experiment
		unitKey := buildExperimentUnitKey(exp.Unit, userID, tokenID, sessionID)
		if unitKey != "" {
			slot := hashExperimentSlot(exp.ID, exp.Salt, unitKey)
			cursor := 0
			for _, bucket := range exp.Buckets {
				if bucket.WeightBps <= 0 {
					continue
				}
				cursor += bucket.WeightBps
				if slot < cursor {
					assign.StrategyID = strings.TrimSpace(bucket.StrategyID)
					assign.ExperimentID = strings.TrimSpace(exp.ID)
					assign.Variant = strings.TrimSpace(bucket.Variant)
					assign.AssignmentSource = "experiment"
					break
				}
			}
		}
	}

	for _, shadowID := range policy.EffectiveShadowStrategies() {
		if shadowID == assign.StrategyID {
			continue
		}
		if _, exists := setting.LookupStrategy(shadowID); exists {
			assign.ShadowStrategyIDs = append(assign.ShadowStrategyIDs, shadowID)
		}
	}
	return assign
}

func buildExperimentUnitKey(unit string, userID, tokenID int, sessionID string) string {
	switch unit {
	case autorouter_setting.BucketingUnitUser:
		if userID > 0 {
			return "user:" + strconv.Itoa(userID)
		}
	case autorouter_setting.BucketingUnitTokenSession:
		if tokenID > 0 && sessionID != "" {
			return "token_session:" + strconv.Itoa(tokenID) + ":" + sessionID
		}
	}
	if tokenID > 0 {
		return "token:" + strconv.Itoa(tokenID)
	}
	if userID > 0 {
		return "user:" + strconv.Itoa(userID)
	}
	return ""
}

func hashExperimentSlot(expID, salt, unitKey string) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(expID))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(salt))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(unitKey))
	return int(h.Sum32() % 10000)
}

// AutoShadowSummary 记录旁路暗跑策略的单次对比结果，挂进选路日志 detail.shadow。
type AutoShadowSummary struct {
	StrategyID     string          `json:"strategy_id"`
	Model          string          `json:"model,omitempty"`
	EffortMode     string          `json:"effort_mode,omitempty"`
	Effort         string          `json:"effort,omitempty"`
	TaskType       string          `json:"task_type,omitempty"`
	Abstained      bool            `json:"abstained,omitempty"`
	AgreedWithLive bool            `json:"agreed_with_live"`
	LatencyMs      int64           `json:"latency_ms"`
	Error          string          `json:"error,omitempty"`
	StrategyTrace  json.RawMessage `json:"strategy_trace,omitempty"`
}

// autoRouteSession 贯穿单次请求的首选、Relay 循环内换模重试与最终结算回写。
type autoRouteSession struct {
	assignment          AutoTrafficAssignment
	effectiveStrategyID string
	strategyCfg         autorouter_setting.StrategyConfig
	fallbackFrom        string
	fallbackReason      string

	protocol     autorouter.Protocol
	originalBody []byte
	instruction  autorouter.Instruction
	sessionID    string
	// conversationFailed 是会话失败名单里这次请求剔除出候选的模型，见 conversationFailedModels。
	conversationFailed []string

	// routeDecision 是当前落地的决策，queuedDecisions 是同组里还没试过的备选；
	// 两者连同 routeTaskType、routeReusable 记为同轮路由。
	routeDecision     autorouter.DecisionItem
	routeTaskType     string
	routeReusable     bool
	routeRequestID    string
	feedbackRequested bool
	feedbackMeta      json.RawMessage
	feedbackEmitted   bool
	queuedDecisions   []autorouter.DecisionItem
	pendingMemo       json.RawMessage
	strategyTrace     json.RawMessage
}

func getAutoRouteSession(c *gin.Context) *autoRouteSession {
	if c == nil {
		return nil
	}
	raw, ok := c.Get(ginKeyAutoRouteSession)
	if !ok {
		return nil
	}
	sess, _ := raw.(*autoRouteSession)
	return sess
}

// executePluggableAutoModel 执行整流、策略分流、超时/非法自动 Fallback、异步 Shadow 与请求级会话初始化。
func executePluggableAutoModel(c *gin.Context, candidates AutoCandidates) (*autorouter.Result, error) {
	if reqErr := c.Request.Context().Err(); reqErr != nil {
		return nil, reqErr
	}
	setting := autorouter_setting.GetAutoRouterSetting()
	protocol, _ := AutoRouterProtocol(c.Request.URL.Path)
	var rawBody []byte
	if storage, err := common.GetBodyStorage(c); err == nil {
		if body, err := storage.Bytes(); err == nil {
			rawBody = bytes.Clone(body)
		}
	}
	instruction := autorouter.ExtractInstruction(rawBody)
	prefixHashes := attemptlog.ComputePrefixHashes(rawBody, relayFormatFromAutoProtocol(protocol))
	sessionID := resolveAutoSessionIdentity(c, rawBody, instruction, prefixHashes)

	userID := common.GetContextKeyInt(c, constant.ContextKeyUserId)
	tokenID := common.GetContextKeyInt(c, constant.ContextKeyTokenId)
	assign := SelectAutoTrafficAssignment(setting, userID, tokenID, sessionID)

	sess := &autoRouteSession{
		assignment:          assign,
		effectiveStrategyID: assign.StrategyID,
		protocol:            protocol,
		originalBody:        rawBody,
		instruction:         instruction,
		sessionID:           sessionID,
	}
	c.Set(ginKeyAutoRouteSession, sess)
	builtinCfg, _ := setting.LookupStrategy(autorouter_setting.BuiltinStrategyID)
	sess.conversationFailed = conversationFailedModels(c, tokenID, sessionID, discoverStrategyModelPool(builtinCfg, candidates), candidates)

	otelRuntime := observability.FromContext(c.Request.Context())
	routeCtx, routeSpan := otelRuntime.StartAutoRouter(c.Request.Context())

	// 依次尝试分流选中的主策略、配置的外部兜底策略和内置兜底策略：前一个未注册、没有候选、超时、
	// 报错、弃权或没有合法决策时换下一个。fallback_from / fallback_reason 记第一个失败的策略和原因。
	strategyChain := []string{assign.StrategyID, assign.FallbackID, autorouter_setting.BuiltinStrategyID}
	noteFailure := func(id, reason string) {
		if sess.fallbackFrom == "" {
			sess.fallbackFrom, sess.fallbackReason = id, reason
		}
	}

	// 同一条指令的后续请求、子 Agent 与上下文压缩沿用第一个已注册策略记下的同轮路由，不调用策略，
	// 也不跑 Shadow、不留选路日志。
	for _, id := range strategyChain {
		if id == "" || id == autorouter_setting.FallbackDisabled {
			continue
		}
		cfg, ok := setting.LookupStrategy(id)
		if !ok {
			noteFailure(id, "strategy_not_found")
			continue
		}
		sess.effectiveStrategyID, sess.strategyCfg = cfg.ID, cfg
		if result, reused := sess.reuseRoute(c, candidates); reused {
			otelRuntime.FinishObservation(routeSpan, observability.Observation{
				Input:  sess.routeSpanInput(otelRuntime, nil),
				Output: result,
				Metadata: map[string]string{
					"strategy_id":    sess.effectiveStrategyID,
					"judgment":       result.Trace.Judgment,
					"route_model":    result.Model,
					"resolved_model": result.ResolvedModel,
				},
			})
			return result, nil
		}
		break
	}

	type shadowTarget struct {
		id  string
		req *autorouter.RouteRequest
	}
	var shadowSnapshots []shadowTarget
	for _, shadowID := range assign.ShadowStrategyIDs {
		if snap := sess.buildRouteRequest(c, setting, shadowID, candidates, sess.conversationFailed); snap != nil {
			shadowSnapshots = append(shadowSnapshots, shadowTarget{id: shadowID, req: snap})
		}
	}

	requestID := c.GetString(common.RequestIdKey)
	var lastReq *autorouter.RouteRequest
	var lastCfg autorouter_setting.StrategyConfig
	var lastErr error
	tried := map[string]bool{}
	for _, id := range strategyChain {
		if id == "" || id == autorouter_setting.FallbackDisabled || tried[id] {
			continue
		}
		tried[id] = true
		cfg, ok := setting.LookupStrategy(id)
		if !ok {
			noteFailure(id, "strategy_not_found")
			continue
		}
		sess.effectiveStrategyID, sess.strategyCfg = cfg.ID, cfg
		req := sess.buildRouteRequest(c, setting, cfg.ID, candidates, sess.conversationFailed)
		lastReq, lastCfg = req, cfg
		if len(req.Candidates) == 0 {
			noteFailure(cfg.ID, "no_candidates")
			continue
		}

		started := time.Now()
		var resp *autorouter.RouteResponse
		var callErr error
		if cfg.Type == autorouter_setting.StrategyTypeBuiltin {
			builtin := routeBuiltinStrategy(req, candidates.Price, setting.MaxRetries+1)
			resp = &builtin
		} else {
			resp, callErr = callRemoteHTTPStrategy(routeCtx, setting, cfg, requestID, req)
		}
		latencyMs := time.Since(started).Milliseconds()
		validated, reason := sess.validateDecisions(resp, callErr, req.Candidates, candidates)
		if len(validated) > 0 {
			result, err := sess.finalizeRemotePick(c, req, resp, validated, latencyMs, candidates, "")
			if err == nil {
				otelRuntime.FinishObservation(routeSpan, observability.Observation{
					Input:  sess.routeSpanInput(otelRuntime, nil),
					Output: result,
					Metadata: map[string]string{
						"strategy_id":     sess.effectiveStrategyID,
						"experiment_id":   assign.ExperimentID,
						"variant":         assign.Variant,
						"fallback_from":   sess.fallbackFrom,
						"fallback_reason": sess.fallbackReason,
						"route_model":     result.Model,
						"resolved_model":  result.ResolvedModel,
					},
				})
				if tracker := getAutoRouteTracker(c); tracker != nil {
					if langfuseURL := otelRuntime.LangfuseObservationURL(routeSpan); langfuseURL != "" {
						tracker.langfuseTraceURL = langfuseURL
					}
					tracker.setShadowOrder(assign.ShadowStrategyIDs)
				}
				for _, sh := range shadowSnapshots {
					if sh.id != cfg.ID {
						launchShadowStrategy(c, setting, sh.id, sh.req, result.Model)
					}
				}
				return result, nil
			}
			callErr, reason = err, "invalid_decision"
		}
		if reqErr := c.Request.Context().Err(); reqErr != nil {
			otelRuntime.FinishObservation(routeSpan, observability.Observation{Err: reqErr, Input: sess.routeSpanInput(otelRuntime, reqErr)})
			return nil, reqErr
		}
		noteFailure(cfg.ID, reason)
		lastErr = callErr
		if lastErr == nil {
			lastErr = fmt.Errorf("auto strategy %s failed (%s)", cfg.ID, reason)
		}
	}

	if lastReq != nil && len(lastReq.Candidates) == 0 {
		// 内置兜底策略看的是不限候选的完整模型池，它也没有候选时按它的池子解释原因。
		pool := discoverStrategyModelPool(lastCfg, candidates)
		trace := &autorouter.Trace{
			Request:      buildRequestTraceFromPayload(protocol, instruction, false),
			Judgment:     autorouter.JudgmentUnroutable,
			Unroutable:   explainPoolUnroutable(pool, candidates.Why),
			FailedModels: sess.conversationFailed,
		}
		err := errors.New("auto router found no available model for this token and group")
		result := &autorouter.Result{
			Source:         autorouter.SourceRemote,
			Preference:     lastReq.Caller.AutoPreference,
			StrategyID:     lastCfg.ID,
			ExperimentID:   assign.ExperimentID,
			Variant:        assign.Variant,
			FallbackFrom:   sess.fallbackFrom,
			FallbackReason: sess.fallbackReason,
			Trace:          trace,
		}
		otelRuntime.FinishObservation(routeSpan, observability.Observation{Err: err, Input: sess.routeSpanInput(otelRuntime, err), Output: result})
		langfuseURL := otelRuntime.LangfuseObservationURL(routeSpan)
		recordAutoRouteWithMeta(c, result, err, langfuseURL, sess.logMeta(), nil)
		return result, err
	}
	if lastErr == nil {
		lastErr = errors.New("auto router has no usable strategy")
	}
	otelRuntime.FinishObservation(routeSpan, observability.Observation{Err: lastErr, Input: sess.routeSpanInput(otelRuntime, lastErr)})
	langfuseURL := otelRuntime.LangfuseObservationURL(routeSpan)
	return failPluggableRoute(c, assign, sess.effectiveStrategyID, langfuseURL, sess, lastErr)
}

func failPluggableRoute(
	c *gin.Context,
	assign AutoTrafficAssignment,
	strategyID string,
	langfuseURL string,
	sess *autoRouteSession,
	err error,
) (*autorouter.Result, error) {
	protocol, _ := AutoRouterProtocol(c.Request.URL.Path)
	var instr autorouter.Instruction
	if sess != nil {
		instr = sess.instruction
	}
	result := &autorouter.Result{
		Source:       autorouter.SourceRemote,
		StrategyID:   strategyID,
		ExperimentID: assign.ExperimentID,
		Variant:      assign.Variant,
		Trace: &autorouter.Trace{
			Request:  buildRequestTraceFromPayload(protocol, instr, false),
			Judgment: autorouter.JudgmentRemoteFailed,
		},
	}
	var meta map[string]string
	if sess != nil {
		meta = sess.logMeta()
	}
	recordAutoRouteWithMeta(c, result, err, langfuseURL, meta, nil)
	return result, err
}

// ledgerStrategyID 返回会话账本归属的策略。内置兜底策略接手时记在分流选中的策略名下：
// 它读到的上一轮就是真实的上一轮（不管当时是谁选的），可以原样沿用；主策略恢复后看到的上一轮也是真实的。
// 内置策略不写 session_memo，账本里主策略的 memo 会原样保留。
func (s *autoRouteSession) ledgerStrategyID(strategyID string) string {
	if strategyID == autorouter_setting.BuiltinStrategyID && s.assignment.StrategyID != "" {
		return s.assignment.StrategyID
	}
	return strategyID
}

func (s *autoRouteSession) logMeta() map[string]string {
	meta := map[string]string{}
	if s.effectiveStrategyID != "" {
		meta["_auto_strategy"] = s.effectiveStrategyID
	}
	if s.assignment.ExperimentID != "" {
		meta["_auto_exp"] = s.assignment.ExperimentID
	}
	if s.assignment.Variant != "" {
		meta["_auto_var"] = s.assignment.Variant
	}
	if s.fallbackFrom != "" {
		meta["_auto_fallback"] = s.fallbackFrom
	}
	if len(meta) == 0 {
		return nil
	}
	return meta
}

func explainPoolUnroutable(pool []string, why func(string) string) *autorouter.Unroutable {
	if why == nil || len(pool) == 0 {
		return nil
	}
	counts := make(map[string]int)
	examples := make(map[string][]string)
	for _, m := range pool {
		reason := why(m)
		if reason == "" {
			reason = autorouter.ReasonUnavailable
		}
		counts[reason]++
		if len(examples[reason]) < 5 {
			examples[reason] = append(examples[reason], m)
		}
	}
	if len(counts) == 0 {
		return nil
	}
	reasons := make([]autorouter.ReasonCount, 0, len(counts))
	for reason, count := range counts {
		reasons = append(reasons, autorouter.ReasonCount{
			Reason:   reason,
			Count:    count,
			Examples: examples[reason],
		})
	}
	slices.SortFunc(reasons, func(a, b autorouter.ReasonCount) int {
		if a.Count != b.Count {
			return b.Count - a.Count
		}
		return strings.Compare(a.Reason, b.Reason)
	})
	return &autorouter.Unroutable{Reasons: reasons}
}

func (s *autoRouteSession) buildRouteRequest(
	c *gin.Context,
	setting *autorouter_setting.AutoRouterSetting,
	strategyID string,
	candidates AutoCandidates,
	failedModels []string,
) *autorouter.RouteRequest {
	cfg, ok := setting.LookupStrategy(strategyID)
	if !ok {
		return nil
	}
	tokenID := common.GetContextKeyInt(c, constant.ContextKeyTokenId)
	usingGroup := common.GetContextKeyString(c, constant.ContextKeyUsingGroup)
	userGroup := common.GetContextKeyString(c, constant.ContextKeyUserGroup)

	effectiveGroupRatio := 1.0
	if usingGroup != "" && usingGroup != "auto" {
		if ratio, special := ratio_setting.GetGroupGroupRatio(userGroup, usingGroup); special {
			effectiveGroupRatio = ratio
		} else {
			effectiveGroupRatio = ratio_setting.GetGroupRatio(usingGroup)
		}
	}

	return &autorouter.RouteRequest{
		Version:    autorouter.RouteProtocolVersion,
		Experiment: autorouter.ExperimentContext{TimeoutBudgetMs: cfg.EffectiveTimeoutMs()},
		Caller: autorouter.CallerContext{
			TokenID:             tokenID,
			EffectiveGroupRatio: effectiveGroupRatio,
			AutoPreference:      setting.EffectivePreference(common.GetContextKeyString(c, constant.ContextKeyTokenAutoPreference)),
			FeedbackEligible:    isAutoFeedbackRequestEligible(c, s),
		},
		Instruction:    s.instructionPayload(),
		TurnSignals:    autorouter.TurnSignals{EstimatedInputTokensByFamily: RoutingInputTokensByFamily(c)},
		SessionContext: loadAutoSessionContext(s.ledgerStrategyID(strategyID), tokenID, s.sessionID, s.instruction),
		Candidates:     buildRectifiedCandidates(c, cfg, candidates, failedModels, effectiveGroupRatio),
	}
}

func (s *autoRouteSession) instructionPayload() autorouter.InstructionPayload {
	return autorouter.InstructionPayload{
		Text:         s.instruction.Text,
		Previous:     s.instruction.Previous,
		SessionID:    s.sessionID,
		IsCompaction: s.instruction.Compaction,
	}
}

// routeSpanInput 是选路 span 的输入：本轮指令；不允许导出用户内容时去掉指令原文。
func (s *autoRouteSession) routeSpanInput(otelRuntime *observability.Runtime, err error) map[string]any {
	instruction := s.instructionPayload()
	if otelRuntime.RecordsContent(err) {
		instruction.Text = truncateRouteSpanText(instruction.Text)
		instruction.Previous = truncateRouteSpanText(instruction.Previous)
	} else {
		instruction.Text, instruction.Previous = "", ""
	}
	return map[string]any{"instruction": instruction}
}

func truncateRouteSpanText(text string) string {
	if len(text) <= maxRouteSpanInstructionBytes {
		return text
	}
	text = text[:maxRouteSpanInstructionBytes]
	for i := 0; i < 3 && len(text) > 0 && !utf8.ValidString(text); i++ {
		text = text[:len(text)-1]
	}
	return text
}

func buildRectifiedCandidates(
	c *gin.Context,
	cfg autorouter_setting.StrategyConfig,
	candidates AutoCandidates,
	failedModels []string,
	effectiveGroupRatio float64,
) []autorouter.CandidateRouteInfo {
	pool := discoverStrategyModelPool(cfg, candidates)
	availableFn := func(name string) bool { return candidates.Serves(name, false) }
	overridableFn := func(name string) bool { return candidates.Serves(name, true) }
	gate := CapabilityGateFromContext(c)

	usingGroup := ""
	if c != nil {
		usingGroup = common.GetContextKeyString(c, constant.ContextKeyUsingGroup)
	}

	prelim := make([]autorouter.CandidateRouteInfo, 0, len(pool))
	previewModels := make([]string, 0, min(len(pool), schedulerPreviewMaxModels))

	for _, base := range pool {
		if base == "" || slices.Contains(failedModels, base) {
			continue
		}
		serving, effortInBody, ok := AutoServingModel(base, defaultMiddlewareEffort, overridableFn)
		if !ok {
			continue
		}
		allowedEfforts := resolveCandidateAllowedEfforts(base, effortInBody, overridableFn, gate, candidates)

		var rawChannels []int
		if candidates.Channels != nil {
			rawChannels = candidates.Channels(serving)
		}
		keptChannels := rawChannels
		if gate != nil {
			keptChannels = gate.KeptChannels(serving, rawChannels, true)
		}

		preselected := 0
		source := autorouter.CostSourceExpected
		if c != nil && usingGroup != "" {
			if preferred, found := PeekPreferredChannelByAffinity(c, serving, usingGroup); found && slices.Contains(keptChannels, preferred) {
				preselected = preferred
				source = autorouter.CostSourceAffinity
			}
		}
		if preselected == 0 && len(keptChannels) == 1 {
			preselected = keptChannels[0]
		}

		var ratioOverride *float64
		if candidates.GroupRatio != nil {
			if r := candidates.GroupRatio(base); r > 0 && math.Abs(r-effectiveGroupRatio) > 1e-9 {
				val := r
				ratioOverride = &val
			}
		}

		prelim = append(prelim, autorouter.CandidateRouteInfo{
			Model:                 base,
			AllowedEfforts:        allowedEfforts,
			AllowsClientReasoning: autorouter.ModelAvailable(base, availableFn),
			AllowedChannelIDs:     slices.Clone(keptChannels),
			PreselectedChannelID:  preselected,
			ChannelSource:         source,
			GroupRatioOverride:    ratioOverride,
		})
		if cfg.NeedSchedulerPreview && len(previewModels) < schedulerPreviewMaxModels {
			previewModels = append(previewModels, base)
		}
	}

	if cfg.NeedSchedulerPreview && candidates.Costs != nil && len(previewModels) > 0 {
		costs, _ := candidates.Costs(previewModels, defaultMiddlewareEffort, true)
		filtered := prelim[:0]
		for _, item := range prelim {
			if cost, found := costs[item.Model]; found {
				if cost.Excluded {
					continue
				}
				if cost.ChannelID > 0 {
					item.PreselectedChannelID = cost.ChannelID
				}
				if cost.Source != "" {
					item.ChannelSource = cost.Source
				}
			}
			filtered = append(filtered, item)
		}
		prelim = filtered
	}
	return prelim
}

func discoverStrategyModelPool(
	cfg autorouter_setting.StrategyConfig,
	candidates AutoCandidates,
) []string {
	if len(cfg.CandidateModels) > 0 {
		seen := make(map[string]bool, len(cfg.CandidateModels))
		out := make([]string, 0, len(cfg.CandidateModels))
		for _, m := range cfg.CandidateModels {
			m = strings.TrimSpace(m)
			if m != "" && !seen[m] {
				seen[m] = true
				out = append(out, m)
			}
		}
		return out
	}

	seen := make(map[string]bool)
	var out []string
	if candidates.AllModels != nil {
		for _, m := range candidates.AllModels() {
			m = strings.TrimSpace(m)
			if m == "" || m == autorouter.AutoModel || seen[m] {
				continue
			}
			seen[m] = true
			out = append(out, m)
		}
	}
	return out
}

func resolveCandidateAllowedEfforts(
	baseModel string,
	effortInBody bool,
	overridableFn func(string) bool,
	gate *CapabilityGate,
	candidates AutoCandidates,
) []string {
	if effortInBody {
		var chIDs []int
		if candidates.Channels != nil {
			chIDs = candidates.Channels(baseModel)
		}
		support := gate.EffortSupport(baseModel, chIDs)
		var out []string
		for _, eff := range autorouter.Efforts() {
			clamped, action := support.Clamp(eff)
			if action == autorouter.EffortSet && clamped == eff {
				out = append(out, eff)
			}
		}
		return out
	}
	var variants []string
	for _, eff := range autorouter.Efforts() {
		if overridableFn(baseModel + "-" + eff) {
			variants = append(variants, eff)
		}
	}
	return variants
}

func resolveStrategyRouteURL(rawEndpoint string) string {
	parsed, err := url.Parse(strings.TrimSpace(rawEndpoint))
	if err != nil {
		return rawEndpoint
	}
	if parsed.Path == "" || parsed.Path == "/" {
		parsed.Path = "/v1/route"
		return parsed.String()
	}
	return parsed.String()
}

func callRemoteHTTPStrategy(
	parentCtx context.Context,
	setting *autorouter_setting.AutoRouterSetting,
	cfg autorouter_setting.StrategyConfig,
	requestID string,
	req *autorouter.RouteRequest,
) (*autorouter.RouteResponse, error) {
	if req == nil {
		return nil, errors.New("nil route request")
	}
	payload, err := common.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal route request: %w", err)
	}
	ctx, cancel := context.WithTimeout(parentCtx, time.Duration(cfg.EffectiveTimeoutMs())*time.Millisecond)
	defer cancel()

	targetURL := resolveStrategyRouteURL(cfg.Endpoint)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("create strategy request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if requestID != "" {
		httpReq.Header.Set("X-Request-Id", requestID)
	}
	if apiKey := setting.ResolveStrategyAPIKey(cfg); apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}

	httpResp, err := autoRouterHTTPClient.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer httpResp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(httpResp.Body, maxRemoteRouteResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("read strategy response: %w", err)
	}
	if httpResp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("strategy %s returned HTTP %d", cfg.ID, httpResp.StatusCode)
	}
	var out autorouter.RouteResponse
	if err := common.Unmarshal(respBytes, &out); err != nil {
		return nil, fmt.Errorf("decode strategy response: %w", err)
	}
	if len(out.SessionMemo) > autorouter.MaxSessionMemoBytes {
		out.SessionMemo = nil
	}
	return &out, nil
}

func (s *autoRouteSession) validateDecisions(
	resp *autorouter.RouteResponse,
	callErr error,
	eligible []autorouter.CandidateRouteInfo,
	candidates AutoCandidates,
) ([]autorouter.DecisionItem, string) {
	if callErr != nil {
		if errors.Is(callErr, context.DeadlineExceeded) {
			return nil, "strategy_timeout"
		}
		return nil, "strategy_error"
	}
	if resp == nil {
		return nil, "empty_response"
	}
	if resp.Abstain {
		return nil, "abstained"
	}
	byModel := make(map[string]autorouter.CandidateRouteInfo, len(eligible))
	for _, c := range eligible {
		byModel[c.Model] = c
	}

	valid := make([]autorouter.DecisionItem, 0, len(resp.Decisions))
	seen := make(map[string]bool, len(resp.Decisions))
	for _, item := range resp.Decisions {
		modelName := strings.TrimSpace(item.Model)
		cand, exists := byModel[modelName]
		if !exists || seen[modelName] {
			continue
		}
		mode := strings.TrimSpace(item.EffortMode)
		effort := strings.TrimSpace(item.Effort)
		if mode == "" {
			if effort != "" {
				mode = autorouter.EffortModeSet
			} else {
				mode = autorouter.EffortModeKeepClient
			}
		}
		item.Model = modelName
		item.EffortMode = mode
		item.Effort = effort
		if (mode == autorouter.EffortModeKeepClient && !cand.AllowsClientReasoning) || !autoDecisionServable(item, candidates) {
			continue
		}
		seen[modelName] = true
		valid = append(valid, item)
	}
	if len(valid) == 0 {
		return nil, "invalid_decision"
	}
	return valid, ""
}

// autoDecisionServable 判断一条决策按它的推理处置方式能否在本次请求落地：保留客户端推理参数时
// 按客户端原样的请求判定，写入或移除推理参数时按改写后的变体判定。
func autoDecisionServable(item autorouter.DecisionItem, candidates AutoCandidates) bool {
	availableFn := func(name string) bool { return candidates.Serves(name, false) }
	overridableFn := func(name string) bool { return candidates.Serves(name, true) }
	var ok bool
	switch item.EffortMode {
	case autorouter.EffortModeKeepClient:
		_, _, ok = AutoServingModel(item.Model, "", availableFn)
	case autorouter.EffortModeStrip:
		_, _, ok = AutoServingModel(item.Model, "none", overridableFn)
	case autorouter.EffortModeSet:
		if item.Effort != "" && !slices.Contains(autorouter.Efforts(), item.Effort) {
			return false
		}
		_, _, ok = AutoServingModel(item.Model, item.Effort, overridableFn)
	}
	return ok
}

func (s *autoRouteSession) materializeDecision(
	c *gin.Context,
	item autorouter.DecisionItem,
	taskType string,
	preference string,
	latencyMs int64,
	pick *autorouter.Pick,
	candidates AutoCandidates,
) (*autorouter.Result, bool) {
	availableFn := func(name string) bool { return candidates.Serves(name, false) }
	overridableFn := func(name string) bool { return candidates.Serves(name, true) }

	serves := overridableFn
	effortOverride := true
	desiredEffort := item.Effort
	switch item.EffortMode {
	case autorouter.EffortModeKeepClient:
		serves = availableFn
		effortOverride = false
		desiredEffort = ""
	case autorouter.EffortModeStrip:
		desiredEffort = "none"
	}

	resolved, effortInBody, ok := AutoServingModel(item.Model, desiredEffort, serves)
	if !ok {
		return nil, false
	}

	source := autorouter.SourceRemote
	if s.strategyCfg.Type == autorouter_setting.StrategyTypeBuiltin {
		source = autorouter.SourceDefault
		if item.Reason == builtinReasonPreviousTurn {
			source = autorouter.SourceInherit
		}
	}
	res := &autorouter.Result{
		Route: autorouter.Route{
			Profile: taskType,
			Model:   item.Model,
			Effort:  desiredEffort,
		},
		ResolvedModel:     resolved,
		Source:            source,
		Preference:        preference,
		StrategyID:        s.effectiveStrategyID,
		ExperimentID:      s.assignment.ExperimentID,
		Variant:           s.assignment.Variant,
		FallbackFrom:      s.fallbackFrom,
		FallbackReason:    s.fallbackReason,
		StrategyLatencyMs: latencyMs,
		EffortInBody:      effortInBody,
		EffortOverride:    effortOverride,
		Pick:              pick,
	}
	if taskType != "" {
		res.Decision = &autorouter.Decision{TaskType: taskType}
	}

	if effortInBody {
		gate := CapabilityGateFromContext(c)
		switch item.EffortMode {
		case autorouter.EffortModeKeepClient:
			res.EffortAction = autorouter.EffortKeep
		case autorouter.EffortModeStrip:
			res.EffortAction = autorouter.EffortStrip
			res.AppliedEffort = ""
			gate.OverrideReasoning(autorouter.EffortStrip, "")
		case autorouter.EffortModeSet:
			var chIDs []int
			if candidates.Channels != nil {
				chIDs = candidates.Channels(resolved)
			}
			support := gate.EffortSupport(resolved, chIDs)
			target := desiredEffort
			if target == "" {
				target = defaultMiddlewareEffort
			}
			res.AppliedEffort, res.EffortAction = support.Clamp(target)
			gate.OverrideReasoning(res.EffortAction, res.AppliedEffort)
		}
	}
	setAutoAppliedEffort(c, res.EffortAction, res.AppliedEffort)
	s.routeDecision = item
	s.routeTaskType = taskType
	return res, true
}

func buildPickFromStrategyDecisions(decisions []autorouter.DecisionItem) *autorouter.Pick {
	if len(decisions) == 0 {
		return nil
	}
	hasScore := false
	for _, d := range decisions {
		if d.Score != nil {
			hasScore = true
			break
		}
	}
	if !hasScore && len(decisions) <= 1 {
		return nil
	}
	band := make([]autorouter.Candidate, 0, len(decisions))
	for _, d := range decisions {
		cand := autorouter.Candidate{Model: d.Model}
		if d.Score != nil && !math.IsNaN(*d.Score) && !math.IsInf(*d.Score, 0) {
			cand.Score = *d.Score
			cand.Utility = *d.Score
		}
		band = append(band, cand)
	}
	return &autorouter.Pick{
		Chosen: decisions[0].Model,
		Band:   band,
	}
}

func (s *autoRouteSession) finalizeRemotePick(
	c *gin.Context,
	req *autorouter.RouteRequest,
	resp *autorouter.RouteResponse,
	validated []autorouter.DecisionItem,
	latencyMs int64,
	candidates AutoCandidates,
	langfuseURL string,
) (*autorouter.Result, error) {
	pick := buildPickFromStrategyDecisions(validated)
	res, ok := s.materializeDecision(c, validated[0], strings.TrimSpace(resp.TaskType), req.Caller.AutoPreference, latencyMs, pick, candidates)
	if !ok {
		return nil, errors.New("selected auto candidate is not servable")
	}
	s.queuedDecisions = validated[1:]
	s.routeReusable = resp.Reusable
	s.routeRequestID = c.GetString(common.RequestIdKey)
	s.feedbackRequested = resp.Feedback != nil && resp.Feedback.Request
	if s.feedbackRequested {
		s.feedbackMeta = trimFeedbackMeta(resp.Feedback.Meta)
	} else {
		s.feedbackMeta = nil
	}
	s.feedbackEmitted = false
	s.pendingMemo = resp.SessionMemo
	s.strategyTrace = resp.Trace

	// autorouterd 判定延续上一个任务，或模型选择沿用了上一轮路由，网关也落在该模型上时，这次选路沿用了会话路由。
	judgment := autorouter.JudgmentRemote
	var record struct {
		Schema string `json:"schema"`
		Trace  struct {
			Continuation *autorouter.Continuation `json:"continuation"`
			Ladder       []autorouter.LadderStep  `json:"ladder"`
		} `json:"trace"`
	}
	if common.Unmarshal(resp.Trace, &record) == nil && record.Schema == autorouterdTraceSchema {
		inherited := slices.ContainsFunc(record.Trace.Ladder, func(step autorouter.LadderStep) bool {
			return step.Outcome == autorouter.OutcomeInherited && step.Model == res.Model
		})
		continuation := record.Trace.Continuation
		if inherited || (continuation != nil && continuation.Continued && continuation.Previous == res.Model) {
			judgment = autorouter.JudgmentSession
		}
	}
	res.Trace = &autorouter.Trace{
		Request:  buildRequestTraceFromPayload(s.protocol, s.instruction, false),
		Judgment: judgment,
		Ladder: []autorouter.LadderStep{{
			Profile: resp.TaskType,
			Models:  len(req.Candidates),
			Outcome: autorouter.OutcomeCompared,
			Model:   res.Model,
			Skipped: skippedAutoModels(req, candidates, s.conversationFailed),
		}},
		FailedModels: s.conversationFailed,
	}
	beginAutoRouteLogWithMeta(c, res, langfuseURL, s.logMeta(), s.strategyTrace, validated)
	c.Set(ginKeyAutoRouterResult, res)
	common.SetContextKey(c, constant.ContextKeyAutoRouted, true)
	// 选路时先乐观写下同轮路由与会话账本；换模重试成功后按实际回答的模型改写。
	if s.instruction.Text != "" {
		s.rememberRoute(c)
	}
	recordAutoSessionTurn(c)
	return res, nil
}

func skippedAutoModels(req *autorouter.RouteRequest, candidates AutoCandidates, failedModels []string) []autorouter.Skipped {
	if req == nil || candidates.AllModels == nil {
		return nil
	}
	eligible := make(map[string]struct{}, len(req.Candidates))
	for _, candidate := range req.Candidates {
		eligible[candidate.Model] = struct{}{}
	}
	failed := make(map[string]struct{}, len(failedModels))
	for _, model := range failedModels {
		failed[model] = struct{}{}
	}
	skipped := make([]autorouter.Skipped, 0)
	for _, model := range candidates.AllModels() {
		if _, ok := eligible[model]; ok {
			continue
		}
		reason := ""
		if _, ok := failed[model]; ok {
			reason = "conversation_failed"
		} else if candidates.Why != nil {
			reason = candidates.Why(model)
		}
		if reason == "" {
			reason = autorouter.ReasonUnavailable
		}
		skipped = append(skipped, autorouter.Skipped{Model: model, Reason: reason})
	}
	return skipped
}

func buildRequestTraceFromPayload(protocol autorouter.Protocol, instruction autorouter.Instruction, truncated bool) autorouter.RequestTrace {
	return autorouter.RequestTrace{
		Protocol:      protocol,
		Agent:         instruction.Agent,
		HumanTurns:    instruction.HumanTurns,
		Session:       instruction.Session != "",
		TextRunes:     utf8.RuneCountInString(instruction.Text),
		PreviousRunes: utf8.RuneCountInString(instruction.Previous),
		Truncated:     truncated,
	}
}

// launchShadowStrategy 在独立后台协程执行旁路暗跑策略，只写对比日志，绝不阻塞或影响正式请求。
func launchShadowStrategy(
	c *gin.Context,
	setting *autorouter_setting.AutoRouterSetting,
	shadowID string,
	shadowReq *autorouter.RouteRequest,
	liveModel string,
) {
	tracker := getAutoRouteTracker(c)
	shadowCfg, ok := setting.LookupStrategy(shadowID)
	if !ok || shadowCfg.Type != autorouter_setting.StrategyTypeRemoteHTTP || shadowReq == nil {
		return
	}
	timeoutMs := min(shadowCfg.EffectiveTimeoutMs(), maxShadowTimeoutMs)
	shadowCfg.TimeoutMs = timeoutMs
	shadowReq.Experiment.TimeoutBudgetMs = timeoutMs
	requestID := c.GetString(common.RequestIdKey)

	go func() {
		defer func() {
			_ = recover()
		}()
		started := time.Now()
		resp, err := callRemoteHTTPStrategy(context.Background(), setting, shadowCfg, requestID, shadowReq)
		latency := time.Since(started).Milliseconds()
		summary := &AutoShadowSummary{
			StrategyID: shadowID,
			LatencyMs:  latency,
		}
		if err != nil {
			summary.Error = err.Error()
		} else if resp != nil {
			summary.Abstained = resp.Abstain
			summary.TaskType = strings.TrimSpace(resp.TaskType)
			summary.StrategyTrace = resp.Trace
			if len(resp.Decisions) > 0 {
				top := resp.Decisions[0]
				summary.Model = top.Model
				summary.EffortMode = top.EffortMode
				summary.Effort = top.Effort
				summary.AgreedWithLive = top.Model != "" && top.Model == liveModel
			}
		}
		if tracker != nil {
			tracker.addShadowSummary(summary)
		}
	}()
}

// recordAutoSessionTurn 把本次请求当前落地的路由和策略 Memo 写进会话账本，下一次真正选路时交给策略：
// 选路后先写一次，换模重试成功后按实际回答的模型再写一次。
func recordAutoSessionTurn(c *gin.Context) {
	sess := getAutoRouteSession(c)
	result := GetAutoRouterResult(c)
	if sess == nil || result == nil || result.Model == "" {
		return
	}
	tokenID := common.GetContextKeyInt(c, constant.ContextKeyTokenId)
	strategyID := sess.ledgerStrategyID(sess.effectiveStrategyID)
	memo := sess.pendingMemo
	if len(memo) == 0 {
		if prev, found := loadAutoSessionLedger(strategyID, tokenID, sess.sessionID, sess.instruction); found {
			memo = prev.StrategyMemo
		}
	}

	effortMode := autorouter.EffortModeKeepClient
	effort := result.Effort
	switch result.EffortAction {
	case autorouter.EffortSet:
		effortMode = autorouter.EffortModeSet
		if result.AppliedEffort != "" {
			effort = result.AppliedEffort
		}
	case autorouter.EffortStrip:
		effortMode = autorouter.EffortModeStrip
		effort = ""
	default:
		if result.EffortOverride && result.Effort != "" {
			effortMode = autorouter.EffortModeSet
		}
	}
	taskType := result.Profile
	if result.Decision != nil && result.Decision.TaskType != "" {
		taskType = result.Decision.TaskType
	}
	saveAutoSessionLedger(strategyID, tokenID, sess.sessionID, sess.instruction, autoSessionLedgerRecord{
		LastTurn: &autorouter.LastTurnLedger{
			Model:      result.Model,
			Effort:     effort,
			EffortMode: effortMode,
			TaskType:   taskType,
			Classified: result.Decision.Classified() || taskType != "",
		},
		StrategyMemo: memo,
	})
}

func (s *autoRouteSession) resolveRemoteRetry(c *gin.Context, candidates AutoCandidates, failed []string) (*autorouter.Result, bool) {
	setting := autorouter_setting.GetAutoRouterSetting()
	pref := setting.EffectivePreference(common.GetContextKeyString(c, constant.ContextKeyTokenAutoPreference))

	// 首轮已返回 Top-K 备选且策略未要求每次按报错动态重算：直接在内存队列里 0ms 顺延下一个。
	if !s.strategyCfg.RerouteOnRetry {
		for len(s.queuedDecisions) > 0 {
			nextItem := s.queuedDecisions[0]
			s.queuedDecisions = s.queuedDecisions[1:]
			if slices.Contains(failed, nextItem.Model) {
				continue
			}
			initRes := GetInitialAutoRouterResult(c)
			taskType := ""
			if initRes != nil {
				taskType = initRes.Profile
			}
			res, ok := s.materializeDecision(c, nextItem, taskType, pref, 0, nil, candidates)
			if !ok {
				continue
			}
			// 顺延不调用策略，来源沿用首次落地的路由（策略选出或复用同轮路由）。
			if initRes != nil {
				res.Source = initRes.Source
			}
			AppendAutoRouteRetryAttempt(c, res, []autorouter.LadderStep{{
				Profile: taskType,
				Outcome: autorouter.OutcomeFirstAvailable,
				Model:   res.Model,
			}})
			c.Set(ginKeyAutoRouterResult, res)
			return res, true
		}
		return nil, false
	}

	req := s.buildRouteRequest(c, setting, s.effectiveStrategyID, candidates, failed)
	if req == nil || len(req.Candidates) == 0 {
		return nil, false
	}
	started := time.Now()
	resp, err := callRemoteHTTPStrategy(c.Request.Context(), setting, s.strategyCfg, c.GetString(common.RequestIdKey), req)
	latency := time.Since(started).Milliseconds()
	validated, _ := s.validateDecisions(resp, err, req.Candidates, candidates)
	if len(validated) == 0 {
		return nil, false
	}
	if getAutoRouteTracker(c) == nil {
		// 复用同轮路由的请求没有选路日志；这次重新调用了策略，补建一条，复用的那次尝试已经失败。
		beginAutoRouteLogWithMeta(c, GetAutoRouterResult(c), "", s.logMeta(), nil, nil)
		if tracker := getAutoRouteTracker(c); tracker != nil {
			tracker.attempts[0].Status = AutoRouteAttemptFailed
		}
	}
	s.queuedDecisions = validated[1:]
	s.routeReusable = resp.Reusable
	s.routeRequestID = c.GetString(common.RequestIdKey)
	if resp.Feedback != nil && resp.Feedback.Request {
		s.feedbackRequested = true
		s.feedbackMeta = trimFeedbackMeta(resp.Feedback.Meta)
		s.feedbackEmitted = false
	}
	if len(resp.SessionMemo) > 0 {
		s.pendingMemo = resp.SessionMemo
	}
	res, ok := s.materializeDecision(c, validated[0], strings.TrimSpace(resp.TaskType), pref, latency, nil, candidates)
	if !ok {
		return nil, false
	}
	AppendAutoRouteRetryAttempt(c, res, []autorouter.LadderStep{{
		Profile: strings.TrimSpace(resp.TaskType),
		Models:  len(req.Candidates),
		Outcome: autorouter.OutcomeCompared,
		Model:   res.Model,
	}})
	c.Set(ginKeyAutoRouterResult, res)
	return res, true
}
