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
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/autorouter_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
)

const (
	ginKeyAutoRouteSession  = "auto_route_session"
	ginKeyAutoAppliedEffort = "auto_applied_effort"

	maxRemoteRouteResponseBytes = 512 * 1024
	maxShadowTimeoutMs          = 2500
)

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
	StrategyID       string
	ExperimentID     string
	Variant          string
	AssignmentSource string // "default" | "allowlist" | "experiment"
	FallbackID       string
	ShadowStrategyID string
}

// SelectAutoTrafficAssignment 按「定向白名单 → 万分位一致性哈希实验桶 → 默认主策略」顺序选出策略。
func SelectAutoTrafficAssignment(setting *autorouter_setting.AutoRouterSetting, userID, tokenID int, sessionID string) AutoTrafficAssignment {
	policy := setting.TrafficPolicy
	activeID := strings.TrimSpace(policy.ActiveStrategy)
	if activeID == "" {
		activeID = autorouter_setting.StrategyBuiltin
	}
	fallbackID := strings.TrimSpace(policy.FallbackStrategy)
	if fallbackID == "" {
		fallbackID = autorouter_setting.StrategyBuiltin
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

	if _, exists := setting.LookupStrategy(assign.StrategyID); !exists {
		if assign.FallbackID != autorouter_setting.FallbackDisabled {
			assign.StrategyID = autorouter_setting.StrategyBuiltin
		}
	}

	if shadowID := strings.TrimSpace(policy.ShadowStrategy); shadowID != "" && shadowID != assign.StrategyID {
		if _, exists := setting.LookupStrategy(shadowID); exists {
			assign.ShadowStrategyID = shadowID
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

func usesPluggableGovernance(setting *autorouter_setting.AutoRouterSetting) bool {
	if setting == nil {
		return false
	}
	tp := setting.TrafficPolicy
	if tp.ActiveStrategy != "" && tp.ActiveStrategy != autorouter_setting.StrategyBuiltin {
		return true
	}
	if tp.ShadowStrategy != "" || len(tp.Allowlist) > 0 || tp.Experiment != nil {
		return true
	}
	return false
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

	protocol         autorouter.Protocol
	originalBody     []byte
	instruction      autorouter.Instruction
	sessionID        string
	sessionKeySource string
	prefixHashes     attemptlog.PrefixHashes
	totalPromptBytes int

	queuedDecisions []autorouter.DecisionItem
	failedAttempts  []autorouter.FailedAttempt
	pendingMemo     json.RawMessage
	strategyTrace   json.RawMessage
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
	setting := autorouter_setting.GetAutoRouterSetting()
	protocol, _ := AutoRouterProtocol(c.Request.URL.Path)
	var rawBody []byte
	if storage, err := common.GetBodyStorage(c); err == nil {
		if body, err := storage.Bytes(); err == nil {
			rawBody = bytes.Clone(body)
		}
	}
	instruction := autorouter.ExtractInstruction(rawBody)
	relayFormat := relayFormatFromAutoProtocol(protocol)
	prefixHashes, totalPromptBytes := attemptlog.ComputePrefixHashesWithSize(rawBody, relayFormat)
	sessionID, sessionSource := resolveAutoSessionIdentity(c, rawBody, instruction, prefixHashes)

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
		sessionKeySource:    sessionSource,
		prefixHashes:        prefixHashes,
		totalPromptBytes:    totalPromptBytes,
	}
	c.Set(ginKeyAutoRouteSession, sess)

	// 选中内置策略且无需实验特殊处理时，复用原生内置实现并补齐实验标签与可选 Shadow。
	if assign.StrategyID == autorouter_setting.StrategyBuiltin {
		sess.strategyCfg = autorouter_setting.BuiltinStrategyConfig()
		if assign.ShadowStrategyID != "" {
			shadowReq := sess.buildRouteRequest(c, setting, assign.ShadowStrategyID, autorouter.RunModeShadow, candidates, nil, nil)
			var shadowSnapshot *autorouter.RouteRequest
			if shadowReq != nil {
				copied := *shadowReq
				shadowSnapshot = &copied
			}
			res, err := resolveBuiltinAutoModel(c, candidates, assign, "", "", nil)
			if err == nil && shadowSnapshot != nil {
				launchShadowStrategy(c, setting, assign.ShadowStrategyID, shadowSnapshot, res.Model)
			}
			return res, err
		}
		return resolveBuiltinAutoModel(c, candidates, assign, "", "", nil)
	}

	primaryCfg, exists := setting.LookupStrategy(assign.StrategyID)
	if !exists {
		if assign.FallbackID == autorouter_setting.FallbackDisabled {
			return failPluggableRoute(c, assign, "", "", nil, errors.New("configured auto strategy not found: "+assign.StrategyID))
		}
		sess.effectiveStrategyID = autorouter_setting.StrategyBuiltin
		sess.strategyCfg = autorouter_setting.BuiltinStrategyConfig()
		sess.fallbackFrom = assign.StrategyID
		sess.fallbackReason = "strategy_not_found"
		return resolveBuiltinAutoModel(c, candidates, assign, assign.StrategyID, "strategy_not_found", nil)
	}
	sess.strategyCfg = primaryCfg

	otelRuntime := observability.FromContext(c.Request.Context())
	routeCtx, routeSpan := otelRuntime.StartAutoRouter(c.Request.Context())

	req := sess.buildRouteRequest(c, setting, primaryCfg.ID, autorouter.RunModeLive, candidates, nil, nil)
	if len(req.Candidates) == 0 {
		policy := setting.Policy(req.Caller.AutoPreference)
		trace := &autorouter.Trace{
			Request:    buildRequestTraceFromPayload(protocol, instruction, false),
			Judgment:   autorouter.JudgmentUnroutable,
			Unroutable: policy.ExplainUnroutable(candidates.Why),
		}
		err := errors.New("auto router found no available model for this token and group")
		result := &autorouter.Result{
			Source:       autorouter.SourceRemote,
			Preference:   req.Caller.AutoPreference,
			StrategyID:   primaryCfg.ID,
			ExperimentID: assign.ExperimentID,
			Variant:      assign.Variant,
			Trace:        trace,
		}
		otelRuntime.FinishObservation(routeSpan, observability.Observation{Err: err, Output: result})
		langfuseURL := otelRuntime.LangfuseObservationURL(routeSpan)
		recordAutoRouteWithMeta(c, result, err, langfuseURL, sess.logMeta(), nil)
		return result, err
	}

	var shadowSnapshot *autorouter.RouteRequest
	if assign.ShadowStrategyID != "" {
		shadowSnapshot = sess.buildRouteRequest(c, setting, assign.ShadowStrategyID, autorouter.RunModeShadow, candidates, nil, nil)
	}

	started := time.Now()
	resp, callErr := callRemoteHTTPStrategy(routeCtx, setting, primaryCfg, req)
	latencyMs := time.Since(started).Milliseconds()

	validated, fallbackReason := sess.validateDecisions(resp, callErr, req.Candidates, candidates)
	if len(validated) == 0 {
		// 主策略超时、故障、弃权或没有返回任何合法可行模型：按配置执行自动 Fallback。
		if assign.FallbackID != autorouter_setting.FallbackDisabled && assign.FallbackID != primaryCfg.ID {
			otelRuntime.FinishObservation(routeSpan, observability.Observation{
				Err: callErr,
				Metadata: map[string]string{
					"strategy_id":     primaryCfg.ID,
					"fallback_to":     assign.FallbackID,
					"fallback_reason": fallbackReason,
				},
			})
			sess.fallbackFrom = primaryCfg.ID
			sess.fallbackReason = fallbackReason
			if fallbackCfg, ok := setting.LookupStrategy(assign.FallbackID); ok && fallbackCfg.Type == autorouter_setting.StrategyTypeRemoteHTTP {
				sess.effectiveStrategyID = fallbackCfg.ID
				sess.strategyCfg = fallbackCfg
				fbReq := sess.buildRouteRequest(c, setting, fallbackCfg.ID, autorouter.RunModeLive, candidates, nil, nil)
				fbStart := time.Now()
				fbResp, fbErr := callRemoteHTTPStrategy(c.Request.Context(), setting, fallbackCfg, fbReq)
				fbLatency := time.Since(fbStart).Milliseconds()
				if fbValid, _ := sess.validateDecisions(fbResp, fbErr, fbReq.Candidates, candidates); len(fbValid) > 0 {
					res, err := sess.finalizeRemotePick(c, fbReq, fbResp, fbValid, fbLatency, candidates, "")
					if err == nil && shadowSnapshot != nil {
						launchShadowStrategy(c, setting, assign.ShadowStrategyID, shadowSnapshot, res.Model)
					}
					return res, err
				}
			}
			// 最终回退到进程内 builtin 基线，确保线上请求不断流。
			sess.effectiveStrategyID = autorouter_setting.StrategyBuiltin
			sess.strategyCfg = autorouter_setting.BuiltinStrategyConfig()
			res, err := resolveBuiltinAutoModel(c, candidates, assign, primaryCfg.ID, fallbackReason, nil)
			if err == nil && shadowSnapshot != nil {
				launchShadowStrategy(c, setting, assign.ShadowStrategyID, shadowSnapshot, res.Model)
			}
			return res, err
		}

		// 显式关闭兜底（fallback_strategy = "none"）时直接返回失败。
		if callErr == nil {
			callErr = fmt.Errorf("auto strategy %s failed (%s)", primaryCfg.ID, fallbackReason)
		}
		otelRuntime.FinishObservation(routeSpan, observability.Observation{Err: callErr})
		langfuseURL := otelRuntime.LangfuseObservationURL(routeSpan)
		return failPluggableRoute(c, assign, primaryCfg.ID, langfuseURL, sess, callErr)
	}

	langfuseURL := ""
	result, err := sess.finalizeRemotePick(c, req, resp, validated, latencyMs, candidates, langfuseURL)
	otelRuntime.FinishObservation(routeSpan, observability.Observation{
		Err:    err,
		Output: result,
		Metadata: map[string]string{
			"strategy_id":    sess.effectiveStrategyID,
			"experiment_id":  assign.ExperimentID,
			"variant":        assign.Variant,
			"route_model":    result.Model,
			"resolved_model": result.ResolvedModel,
		},
	})
	langfuseURL = otelRuntime.LangfuseObservationURL(routeSpan)
	if tracker := getAutoRouteTracker(c); tracker != nil && langfuseURL != "" {
		tracker.langfuseTraceURL = langfuseURL
	}
	if err == nil && shadowSnapshot != nil {
		launchShadowStrategy(c, setting, assign.ShadowStrategyID, shadowSnapshot, result.Model)
	}
	return result, err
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

func (s *autoRouteSession) logMeta() map[string]string {
	meta := map[string]string{}
	if s.effectiveStrategyID != "" && (s.effectiveStrategyID != autorouter_setting.StrategyBuiltin || s.assignment.ExperimentID != "" || s.fallbackFrom != "" || s.assignment.ShadowStrategyID != "") {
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

func (s *autoRouteSession) buildRouteRequest(
	c *gin.Context,
	setting *autorouter_setting.AutoRouterSetting,
	strategyID string,
	runMode string,
	candidates AutoCandidates,
	failedModels []string,
	retryState *autorouter.RetryState,
) *autorouter.RouteRequest {
	cfg, ok := setting.LookupStrategy(strategyID)
	if !ok {
		return nil
	}
	nowMs := time.Now().UnixMilli()
	tokenID := common.GetContextKeyInt(c, constant.ContextKeyTokenId)
	userID := common.GetContextKeyInt(c, constant.ContextKeyUserId)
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

	pref := common.GetContextKeyString(c, constant.ContextKeyTokenAutoPreference)
	policy := setting.Policy(pref)

	channelRoutingMode := ""
	if rp, hasRP := common.GetContextKeyType[*dto.RoutingPreference](c, constant.ContextKeyTokenRoutingPreference); hasRP && rp != nil {
		channelRoutingMode = strings.TrimSpace(rp.Mode)
	}

	var needsSummary autorouter.NeedsSummary
	isStream := false
	var maxOut *int64
	var temp *float64
	gate := CapabilityGateFromContext(c)
	if gate != nil && gate.needs != nil {
		n := gate.needs
		isStream = n.Stream
		maxOut = n.MaxOutputTokens
		temp = n.Temperature
		needsSummary = autorouter.NeedsSummary{
			InputModalities:       slices.Clone(n.InputModalities),
			MediaCounts:           n.MediaCounts,
			HasTools:              n.ToolsCount > 0 || len(n.BuiltinTools) > 0,
			ToolsCount:            n.ToolsCount,
			ToolChoiceMode:        n.ToolChoiceMode,
			JSONMode:              n.JSONMode,
			JSONSchema:            n.JSONSchema,
			ClientReasoningEffort: n.ReasoningEffort,
		}
	}

	windowSpec := cfg.EffectiveMessagesWindow()
	inspection := autorouter.InspectAndSanitizePrompt(s.originalBody, s.protocol, windowSpec)

	sessCtx, sysUnchanged, toolsUnchanged, matchedBytes := buildSessionAndPrefixSignals(
		strategyID, tokenID, s.sessionID, s.instruction, s.prefixHashes, s.totalPromptBytes, nowMs,
	)

	rectified := buildRectifiedCandidates(
		c, setting, cfg, gate, candidates, failedModels, effectiveGroupRatio, sessCtx, sysUnchanged, toolsUnchanged,
	)

	return &autorouter.RouteRequest{
		Version:   autorouter.RouteProtocolVersion,
		RequestID: c.GetString(common.RequestIdKey),
		Experiment: autorouter.ExperimentContext{
			RunMode:         runMode,
			StrategyID:      strategyID,
			ExperimentID:    s.assignment.ExperimentID,
			Variant:         s.assignment.Variant,
			TimeoutBudgetMs: cfg.EffectiveTimeoutMs(),
		},
		Caller: autorouter.CallerContext{
			Protocol:              s.protocol,
			UserID:                userID,
			TokenID:               tokenID,
			UsingGroup:            usingGroup,
			EffectiveGroupRatio:   effectiveGroupRatio,
			AutoPreference:        policy.Preference,
			ChannelRoutingMode:    channelRoutingMode,
			IsStream:              isStream,
			ClientMaxOutputTokens: maxOut,
			ClientTemperature:     temp,
		},
		Instruction: autorouter.InstructionPayload{
			Text:             s.instruction.Text,
			Previous:         s.instruction.Previous,
			SessionID:        s.sessionID,
			SessionKeySource: s.sessionKeySource,
			HumanTurns:       s.instruction.HumanTurns,
			IsAgent:          s.instruction.Agent,
			IsAuxiliary:      s.instruction.Auxiliary,
		},
		TurnSignals: autorouter.TurnSignals{
			IsToolResultTurn:             inspection.IsToolResultTurn,
			HasSignedThinkingBlocks:      inspection.HasSignedThinkingBlocks,
			ClientCacheControl:           inspection.ClientCacheControl,
			SystemUnchanged:              sysUnchanged,
			ToolsUnchanged:               toolsUnchanged,
			MatchedPrefixBytes:           matchedBytes,
			TotalPromptBytes:             s.totalPromptBytes,
			EstimatedInputTokensByFamily: RoutingInputTokensByFamily(c),
		},
		Needs:          needsSummary,
		SessionContext: sessCtx,
		Messages:       inspection.Messages,
		Candidates:     rectified,
		RetryState:     retryState,
	}
}

func buildRectifiedCandidates(
	c *gin.Context,
	setting *autorouter_setting.AutoRouterSetting,
	cfg autorouter_setting.StrategyConfig,
	gate *CapabilityGate,
	candidates AutoCandidates,
	failedModels []string,
	effectiveGroupRatio float64,
	sessCtx *autorouter.SessionContext,
	sysUnchanged *bool,
	toolsUnchanged *bool,
) []autorouter.CandidateRouteInfo {
	pool := discoverStrategyModelPool(setting, cfg, candidates)
	availableFn := func(name string) bool { return candidates.Serves(name, false) }
	overridableFn := func(name string) bool { return candidates.Serves(name, true) }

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
		serving, effortInBody, ok := AutoServingModel(base, setting.DefaultEffort, overridableFn)
		if !ok {
			continue
		}
		allowsClient := autorouter.ModelAvailable(base, availableFn)
		allowedEfforts := resolveCandidateAllowedEfforts(base, effortInBody, overridableFn, gate, candidates)

		var rawChannels []int
		if candidates.Channels != nil {
			rawChannels = candidates.Channels(serving)
		}
		keptChannels := rawChannels
		if gate != nil {
			keptChannels = gate.KeptChannels(serving, rawChannels, true)
		}

		affinityCh := 0
		if c != nil && usingGroup != "" {
			if preferred, found := PeekPreferredChannelByAffinity(c, serving, usingGroup); found && slices.Contains(keptChannels, preferred) {
				affinityCh = preferred
			}
		}

		preselected := 0
		source := autorouter.CostSourceExpected
		if affinityCh > 0 {
			preselected = affinityCh
			source = autorouter.CostSourceAffinity
		} else if len(keptChannels) == 1 {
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
			AllowsClientReasoning: allowsClient,
			AllowedChannelIDs:     slices.Clone(keptChannels),
			PreselectedChannelID:  preselected,
			AffinityChannelID:     affinityCh,
			ChannelSource:         source,
			GroupRatioOverride:    ratioOverride,
		})
		if cfg.NeedSchedulerPreview && len(previewModels) < schedulerPreviewMaxModels {
			previewModels = append(previewModels, base)
		}
	}

	if cfg.NeedSchedulerPreview && candidates.Costs != nil && len(previewModels) > 0 {
		costs, _ := candidates.Costs(previewModels, setting.DefaultEffort, true)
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

	for i := range prelim {
		prelim[i].HotCacheReachable = isHotCacheReachable(
			prelim[i].Model,
			prelim[i].PreselectedChannelID,
			prelim[i].AffinityChannelID,
			sessCtx,
			sysUnchanged,
			toolsUnchanged,
		)
	}
	return prelim
}

func discoverStrategyModelPool(
	setting *autorouter_setting.AutoRouterSetting,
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
	add := func(name string) {
		name = strings.TrimSpace(name)
		if name == "" || name == autorouter.AutoModel || seen[name] {
			return
		}
		seen[name] = true
		out = append(out, name)
	}

	ranking := setting.Ranking()
	for _, m := range ranking.DefaultModels {
		add(m)
	}
	for _, profile := range autorouter.RankingProfiles() {
		for _, m := range ranking.TaskModels[profile] {
			add(m)
		}
	}
	if candidates.AllModels != nil {
		for _, m := range candidates.AllModels() {
			add(m)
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
	if req.RequestID != "" {
		httpReq.Header.Set("X-Request-Id", req.RequestID)
	}
	if apiKey := setting.ResolveStrategyAPIKey(cfg); apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}

	httpResp, err := autoRouterClient.Do(httpReq)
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
	availableFn := func(name string) bool { return candidates.Serves(name, false) }
	overridableFn := func(name string) bool { return candidates.Serves(name, true) }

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
		if !autorouter.ValidEffortMode(mode) {
			continue
		}
		switch mode {
		case autorouter.EffortModeKeepClient:
			if !cand.AllowsClientReasoning {
				continue
			}
			if _, _, ok := AutoServingModel(modelName, "", availableFn); !ok {
				continue
			}
		case autorouter.EffortModeStrip:
			if _, _, ok := AutoServingModel(modelName, "none", overridableFn); !ok {
				continue
			}
		case autorouter.EffortModeSet:
			if effort != "" && !slices.Contains(autorouter.Efforts(), effort) {
				continue
			}
			if _, _, ok := AutoServingModel(modelName, effort, overridableFn); !ok {
				continue
			}
		}
		item.Model = modelName
		item.EffortMode = mode
		item.Effort = effort
		seen[modelName] = true
		valid = append(valid, item)
	}
	if len(valid) == 0 {
		return nil, "invalid_decision"
	}
	return valid, ""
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

	res := &autorouter.Result{
		Route: autorouter.Route{
			Profile: taskType,
			Model:   item.Model,
			Effort:  desiredEffort,
		},
		ResolvedModel:     resolved,
		Source:            autorouter.SourceRemote,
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
				target = autorouter_setting.GetAutoRouterSetting().DefaultEffort
			}
			res.AppliedEffort, res.EffortAction = support.Clamp(target)
			gate.OverrideReasoning(res.EffortAction, res.AppliedEffort)
		}
	}
	setAutoAppliedEffort(c, res.EffortAction, res.AppliedEffort)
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
	s.pendingMemo = resp.SessionMemo
	s.strategyTrace = resp.Trace

	res.Trace = &autorouter.Trace{
		Request:  buildRequestTraceFromPayload(s.protocol, s.instruction, false),
		Judgment: autorouter.JudgmentRemote,
		Ladder: []autorouter.LadderStep{{
			Profile: resp.TaskType,
			Models:  len(req.Candidates),
			Outcome: autorouter.OutcomeCompared,
			Model:   res.Model,
		}},
	}
	beginAutoRouteLogWithMeta(c, res, langfuseURL, s.logMeta(), s.strategyTrace)
	c.Set(ginKeyAutoRouterResult, res)
	common.SetContextKey(c, constant.ContextKeyAutoRouted, true)
	// 先写入乐观路由与 Memo（与内置 rememberAutoRoute 同理），结算完成时按同一 request_id 原地补齐真实用量。
	RecordAutoSessionSuccess(c, attemptlog.AttemptSummary{}, 0)
	return res, nil
}

func buildRequestTraceFromPayload(protocol autorouter.Protocol, instruction autorouter.Instruction, truncated bool) autorouter.RequestTrace {
	return autorouter.RequestTrace{
		Protocol:      protocol,
		Auxiliary:     instruction.Auxiliary,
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

	go func() {
		defer func() {
			_ = recover()
		}()
		started := time.Now()
		resp, err := callRemoteHTTPStrategy(context.Background(), setting, shadowCfg, shadowReq)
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
			tracker.setShadowSummary(summary)
		}
	}()
}

// RecordAutoAttemptFailure 在单次上游尝试失败时记录结构化失败现场，供 RerouteOnRetry 策略读取。
func RecordAutoAttemptFailure(c *gin.Context, summary attemptlog.AttemptSummary, apiErr *types.NewAPIError) {
	sess := getAutoRouteSession(c)
	if sess == nil || apiErr == nil {
		return
	}
	current := GetAutoRouterResult(c)
	modelName, resolved, effort := "", "", ""
	if current != nil {
		modelName = current.Model
		resolved = current.ResolvedModel
		effort = current.AppliedEffort
		if effort == "" {
			effort = current.Effort
		}
	}
	status := summary.HTTPStatus
	if status == 0 {
		status = apiErr.StatusCode
	}
	sess.failedAttempts = append(sess.failedAttempts, autorouter.FailedAttempt{
		Model:          modelName,
		ResolvedModel:  resolved,
		Effort:         effort,
		ChannelID:      summary.ChannelID,
		HTTPStatus:     status,
		ErrorCode:      string(apiErr.GetErrorCode()),
		IsRefusal:      apiErr.GetErrorCode() == types.ErrorCodeUpstreamRefusal,
		SentFirstToken: summary.SentFirstToken,
		LatencyMs:      summary.TotalLatencyMs,
	})
}

// RecordAutoSessionSuccess 在请求成功结算后把本轮真实用量、KV-Cache 命中、延迟与策略 Memo 写入会话账本。
func RecordAutoSessionSuccess(c *gin.Context, summary attemptlog.AttemptSummary, retryCount int) {
	if c == nil || !common.GetContextKeyBool(c, constant.ContextKeyAutoRouted) {
		return
	}
	result := GetAutoRouterResult(c)
	if result == nil || result.Model == "" {
		return
	}
	tokenID := common.GetContextKeyInt(c, constant.ContextKeyTokenId)
	sess := getAutoRouteSession(c)

	strategyID := autorouter_setting.StrategyBuiltin
	var instruction autorouter.Instruction
	sessionID := ""
	var prefix attemptlog.PrefixHashes
	var memo json.RawMessage

	if sess != nil {
		if sess.effectiveStrategyID != "" {
			strategyID = sess.effectiveStrategyID
		}
		instruction = sess.instruction
		sessionID = sess.sessionID
		prefix = sess.prefixHashes
		memo = sess.pendingMemo
	} else {
		var body []byte
		if storage, err := common.GetBodyStorage(c); err == nil {
			body, _ = storage.Bytes()
		}
		instruction = autorouter.ExtractInstruction(body)
		protocol, _ := AutoRouterProtocol(c.Request.URL.Path)
		prefix, _ = attemptlog.ComputePrefixHashesWithSize(body, relayFormatFromAutoProtocol(protocol))
		sessionID, _ = resolveAutoSessionIdentity(c, body, instruction, prefix)
	}
	if instruction.Auxiliary {
		return
	}

	prevRec, found := loadAutoSessionLedger(strategyID, tokenID, sessionID, instruction)
	requestID := c.GetString(common.RequestIdKey)
	var costUSD float64
	if common.QuotaPerUnit > 0 && summary.CostActualQuota > 0 {
		costUSD = float64(summary.CostActualQuota) / common.QuotaPerUnit
	}

	// 同一个 request_id 先做过乐观或计费前置写入时，基于它之前的累计计数原地刷新，避免重复累加轮数与花费。
	inPlaceRefresh := found && prevRec.LastTurn != nil && requestID != "" && prevRec.LastTurn.RequestID == requestID
	turnCount := prevRec.TurnCount + 1
	consecutive := 1
	switches := prevRec.ModelSwitchCount
	sameStep := 1
	cumCost := prevRec.CumulativeCostUSD + costUSD
	if inPlaceRefresh {
		turnCount = max(prevRec.TurnCount, 1)
		consecutive = max(prevRec.ConsecutiveTurnsOnModel, 1)
		sameStep = max(prevRec.SameInstructionStep, 1)
		cumCost = prevRec.CumulativeCostUSD - prevRec.LastTurn.ActualCostUSD + costUSD
		if prevRec.LastTurn.Model != "" && prevRec.LastTurn.Model != result.Model {
			switches++
			consecutive = 1
		}
		if !summary.UsageKnown {
			summary.InputTokens = prevRec.LastTurn.InputTokens
			summary.CachedTokens = prevRec.LastTurn.CachedTokens
			summary.CacheCreationTokens = prevRec.LastTurn.CacheCreationTokens
			summary.OutputTokens = prevRec.LastTurn.OutputTokens
			summary.ReasoningTokens = prevRec.LastTurn.ReasoningTokens
			costUSD = prevRec.LastTurn.ActualCostUSD
			cumCost = prevRec.CumulativeCostUSD
		}
	} else if found && prevRec.LastTurn != nil {
		if prevRec.LastTurn.Model == result.Model {
			consecutive = prevRec.ConsecutiveTurnsOnModel + 1
		} else if prevRec.LastTurn.Model != "" {
			switches++
		}
		if instruction.Text != "" && instruction.Text == prevRec.LastInstruction {
			sameStep = prevRec.SameInstructionStep + 1
		}
	}
	if len(memo) == 0 && len(prevRec.StrategyMemo) > 0 {
		memo = prevRec.StrategyMemo
	}

	effortMode := autorouter.EffortModeKeepClient
	appliedEffort := result.Effort
	switch result.EffortAction {
	case autorouter.EffortSet:
		effortMode = autorouter.EffortModeSet
		if result.AppliedEffort != "" {
			appliedEffort = result.AppliedEffort
		}
	case autorouter.EffortStrip:
		effortMode = autorouter.EffortModeStrip
		appliedEffort = ""
	default:
		if result.EffortOverride && result.Effort != "" {
			effortMode = autorouter.EffortModeSet
		}
	}

	taskType := result.Profile
	if result.Decision != nil && result.Decision.TaskType != "" {
		taskType = result.Decision.TaskType
	}
	channelID := summary.ChannelID
	if channelID <= 0 {
		channelID = common.GetContextKeyInt(c, constant.ContextKeyChannelId)
	}

	newRec := autoSessionLedgerRecord{
		TurnCount:               turnCount,
		LastInstruction:         instruction.Text,
		SameInstructionStep:     sameStep,
		ConsecutiveTurnsOnModel: consecutive,
		ModelSwitchCount:        switches,
		CumulativeCostUSD:       cumCost,
		LastTurn: &autorouter.LastTurnLedger{
			RequestID:           requestID,
			CompletedAtMs:       time.Now().UnixMilli(),
			Model:               result.Model,
			ResolvedModel:       result.ResolvedModel,
			Effort:              appliedEffort,
			EffortMode:          effortMode,
			ChannelID:           channelID,
			TaskType:            taskType,
			Classified:          result.Decision.Classified() || taskType != "",
			InputTokens:         summary.InputTokens,
			CachedTokens:        summary.CachedTokens,
			CacheCreationTokens: summary.CacheCreationTokens,
			OutputTokens:        summary.OutputTokens,
			ReasoningTokens:     summary.ReasoningTokens,
			ActualCostUSD:       costUSD,
			TtftMs:              summary.TtftMs,
			TotalLatencyMs:      summary.TotalLatencyMs,
			Tps:                 summary.Tps,
			FinishReason:        common.GetContextKeyString(c, constant.ContextKeyFinishReason),
			RetryCount:          retryCount,
		},
		LastPrefix:   prefix,
		StrategyMemo: memo,
	}
	saveAutoSessionLedger(strategyID, tokenID, sessionID, instruction, newRec)
}

func (s *autoRouteSession) resolveRemoteRetry(c *gin.Context, candidates AutoCandidates, failed []string) (*autorouter.Result, bool) {
	setting := autorouter_setting.GetAutoRouterSetting()
	pref := setting.Policy(common.GetContextKeyString(c, constant.ContextKeyTokenAutoPreference)).Preference

	// 首轮已返回 Top-K 备选且策略未要求每次按报错动态重算：直接在内存队列里 0ms 顺延下一个。
	if !s.strategyCfg.RerouteOnRetry {
		for len(s.queuedDecisions) > 0 {
			nextItem := s.queuedDecisions[0]
			s.queuedDecisions = s.queuedDecisions[1:]
			if slices.Contains(failed, nextItem.Model) {
				continue
			}
			taskType := ""
			if initRes := GetInitialAutoRouterResult(c); initRes != nil {
				taskType = initRes.Profile
			}
			res, ok := s.materializeDecision(c, nextItem, taskType, pref, 0, nil, candidates)
			if !ok {
				continue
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

	retryState := &autorouter.RetryState{
		AttemptIndex:   max(len(s.failedAttempts), 1),
		FailedAttempts: slices.Clone(s.failedAttempts),
	}
	req := s.buildRouteRequest(c, setting, s.effectiveStrategyID, autorouter.RunModeLive, candidates, failed, retryState)
	if req == nil || len(req.Candidates) == 0 {
		return nil, false
	}
	started := time.Now()
	resp, err := callRemoteHTTPStrategy(c.Request.Context(), setting, s.strategyCfg, req)
	latency := time.Since(started).Milliseconds()
	validated, _ := s.validateDecisions(resp, err, req.Candidates, candidates)
	if len(validated) == 0 {
		return nil, false
	}
	s.queuedDecisions = validated[1:]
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
