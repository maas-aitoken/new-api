package controller

import (
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	taskdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/observability"
	"github.com/QuantumNous/new-api/pkg/attemptlog"
	"github.com/QuantumNous/new-api/pkg/autorouter"
	channelcapacity "github.com/QuantumNous/new-api/pkg/channel_capacity"
	channelmetrics "github.com/QuantumNous/new-api/pkg/channel_metrics"
	pluginruntime "github.com/QuantumNous/new-api/pkg/jsplugin"
	perfmetrics "github.com/QuantumNous/new-api/pkg/perf_metrics"
	"github.com/QuantumNous/new-api/relay"
	"github.com/QuantumNous/new-api/relay/channel/task/taskcommon"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relay/requestplugin"
	"github.com/QuantumNous/new-api/relaykit/dto"
	kitreasoning "github.com/QuantumNous/new-api/relaykit/relayconvert/reasoning"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/autorouter_setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"go.opentelemetry.io/otel/trace"
)

func relayHandler(c *gin.Context, info *relaycommon.RelayInfo) *types.NewAPIError {
	var err *types.NewAPIError
	switch info.RelayMode {
	case relayconstant.RelayModeImagesGenerations, relayconstant.RelayModeImagesEdits:
		err = relay.ImageHelper(c, info)
	case relayconstant.RelayModeAudioSpeech:
		fallthrough
	case relayconstant.RelayModeAudioTranslation:
		fallthrough
	case relayconstant.RelayModeAudioTranscription:
		err = relay.AudioHelper(c, info)
	case relayconstant.RelayModeRerank:
		err = relay.RerankHelper(c, info)
	case relayconstant.RelayModeEmbeddings:
		err = relay.EmbeddingHelper(c, info)
	case relayconstant.RelayModeResponses, relayconstant.RelayModeResponsesCompact:
		err = relay.ResponsesHelper(c, info)
	case relayconstant.RelayModeAlphaSearch:
		err = relay.AlphaSearchHelper(c, info)
	case relayconstant.RelayModeToolsSearch, relayconstant.RelayModeToolsFetch:
		err = relay.DeepSeekToolsHelper(c, info)
	default:
		err = relay.TextHelper(c, info)
	}
	return err
}

// isTextGenerationRelay 表示这次请求会生成文字回答（Chat、Completions、Responses、Claude
// Messages、Gemini generateContent），上游拒答时重试只作用于这些请求。
func isTextGenerationRelay(c *gin.Context, relayFormat types.RelayFormat, info *relaycommon.RelayInfo) bool {
	switch relayFormat {
	case types.RelayFormatOpenAIRealtime:
		return false
	case types.RelayFormatClaude:
		return true
	case types.RelayFormatGemini:
		return !strings.Contains(c.Request.URL.Path, "embed")
	}
	switch info.RelayMode {
	case relayconstant.RelayModeChatCompletions, relayconstant.RelayModeCompletions, relayconstant.RelayModeResponses:
		return true
	}
	return false
}

func geminiRelayHandler(c *gin.Context, info *relaycommon.RelayInfo) *types.NewAPIError {
	var err *types.NewAPIError
	if strings.Contains(c.Request.URL.Path, "embed") {
		err = relay.GeminiEmbeddingHandler(c, info)
	} else {
		err = relay.GeminiHelper(c, info)
	}
	return err
}

func Relay(c *gin.Context, relayFormat types.RelayFormat) {

	requestId := c.GetString(common.RequestIdKey)
	//group := common.GetContextKeyString(c, constant.ContextKeyUsingGroup)
	//originalModel := common.GetContextKeyString(c, constant.ContextKeyOriginalModel)

	var (
		newAPIError *types.NewAPIError
		ws          *websocket.Conn
	)

	if relayFormat == types.RelayFormatOpenAIRealtime {
		var err error
		ws, err = upgrader.Upgrade(c.Writer, c.Request, nil)
		if err != nil {
			helper.WssError(c, ws, types.NewError(err, types.ErrorCodeGetChannelFailed, types.ErrOptionWithSkipRetry()).ToOpenAIError())
			return
		}
		defer ws.Close()
	}

	var relayInfo *relaycommon.RelayInfo
	var ingressRecord []relaycommon.RequestPluginRecord
	// Registered first so that it runs last: the request plugins' report
	// hooks receive the request once the client has the whole response and
	// the request has settled.
	defer func() {
		reportErr := newAPIError
		if reportErr == nil && relayInfo != nil {
			reportErr = relayInfo.SettledStreamError
		}
		requestplugin.Report(c, relayFormat, relayInfo, ingressRecord, reportErr)
	}()

	defer func() {
		if newAPIError != nil {
			service.RecordRequestPolicyTermination(c, newAPIError)
			logger.LogError(c, common.LogText("relay error: %s", common.LocalLogPreview(newAPIError.Error())))
			newAPIError.SetMessage(common.MessageWithRequestId(newAPIError.Error(), requestId))
			upstreamURLs := common.UpstreamAddresses(c)
			if relayFormat != types.RelayFormatOpenAIRealtime && c.Writer.Written() &&
				strings.HasPrefix(c.Writer.Header().Get("Content-Type"), "text/event-stream") {
				helper.StreamErrorData(c, relayFormat, newAPIError)
				return
			}
			if relayFormat != types.RelayFormatOpenAIRealtime {
				c.Header("Content-Type", "application/json; charset=utf-8")
			}
			switch relayFormat {
			case types.RelayFormatOpenAIRealtime:
				helper.WssError(c, ws, newAPIError.ToOpenAIError(upstreamURLs...))
			case types.RelayFormatClaude:
				c.JSON(newAPIError.StatusCode, gin.H{
					"type":  "error",
					"error": newAPIError.ToClaudeError(upstreamURLs...),
				})
			default:
				c.JSON(newAPIError.StatusCode, gin.H{
					"error": newAPIError.ToOpenAIError(upstreamURLs...),
				})
			}
		}
	}()
	defer func() {
		finalErr := newAPIError
		if finalErr == nil && relayInfo != nil {
			finalErr = relayInfo.SettledStreamError
		}
		service.FinishAutoRouteRelay(c, finalErr)
	}()

	// Ingress takes the request plugin plan and may patch the stored body
	// before it is parsed. A Realtime session runs its instances on its
	// events instead.
	var ingressSteps []relaycommon.RequestPluginStep
	if relayFormat == types.RelayFormatOpenAIRealtime {
		requestplugin.StartRealtime(c)
	} else if ingressSteps, ingressRecord, newAPIError = requestplugin.Ingress(c, relayFormat); newAPIError != nil {
		// The request reached no channel; its error log shows what the
		// plugins did.
		ingress := &relaycommon.RelayInfo{}
		ingress.SetRequestPluginIngress(ingressSteps, ingressRecord)
		service.RecordRelayErrorLog(c, 0, newAPIError, ingress)
		return
	}

	request, err := helper.GetAndValidateRequest(c, relayFormat)
	if err != nil {
		// Map "request body too large" to 413 so clients can handle it correctly
		if common.IsRequestBodyTooLargeError(err) || errors.Is(err, common.ErrRequestBodyTooLarge) {
			newAPIError = types.NewErrorWithStatusCode(err, types.ErrorCodeReadRequestBodyFailed, http.StatusRequestEntityTooLarge, types.ErrOptionWithSkipRetry())
		} else {
			newAPIError = types.NewError(err, types.ErrorCodeInvalidRequest, types.ErrOptionWithStatusCode(http.StatusBadRequest), types.ErrOptionWithSkipRetry())
		}
		return
	}

	relayInfo, err = relaycommon.GenRelayInfo(c, relayFormat, request, ws)
	if err != nil {
		newAPIError = types.NewError(err, types.ErrorCodeGenRelayInfoFailed)
		return
	}
	relayInfo.SetRequestPluginIngress(ingressSteps, ingressRecord)
	otelRuntime := observability.FromContext(c.Request.Context())
	traceCtx := c.Request.Context()
	var llmSpan trace.Span
	if otelRuntime != nil {
		traceCtx, llmSpan = otelRuntime.StartLLMRequest(traceCtx, relayInfo, request)
		observability.RecordRequestIdentity(c, llmSpan)
		c.Request = c.Request.WithContext(traceCtx)
		// The raw client body keeps unknown fields that DTO round-trips would
		// drop; the client-format strip in RecordClientRequest removes the
		// conversation context so only request parameters remain.
		if storage, storageErr := common.GetBodyStorage(c); storageErr == nil {
			if body, bodyErr := storage.Bytes(); bodyErr == nil {
				otelRuntime.RecordClientRequest(traceCtx, body, relayFormat)
			}
		}
		defer func() {
			if newAPIError == nil {
				otelRuntime.FinishLLM(traceCtx, llmSpan, nil, relayInfo)
				return
			}
			otelRuntime.FinishLLM(traceCtx, llmSpan, newAPIError, relayInfo)
		}()
	}

	defer func() {
		recovered := recover()
		resultErr := newAPIError
		if recovered != nil {
			resultErr = types.NewError(fmt.Errorf("relay panic: %v", recovered), types.ErrorCodeBadResponse)
		}
		if relayFormat != types.RelayFormatOpenAIRealtime {
			perfmetrics.RecordRelayResult(c.Request.Context(), relayInfo, resultErr)
		}
		if recovered != nil {
			panic(recovered)
		}
	}()

	// 上游拒答时重试：每次尝试写给客户端的数据先压着，拒答的尝试才能丢掉重来。
	// 要装在心跳之前，处在最里层，写超时和心跳都包在它外面。「仅 auto」下锁定模型的
	// 请求不装：拒答照原样透传，不重试。
	var responseHold *helper.ResponseHold
	if service.RefusalRetryApplies(c) && isTextGenerationRelay(c, relayFormat, relayInfo) {
		responseHold = helper.InstallResponseHold(c, relayInfo)
	}
	// 开关打开但这个请求不参与拒答重试（「仅 auto」下的锁定模型请求）：拒答透传给
	// 客户端后补一条错误日志，让拒答在使用日志的错误页里也能看到。
	lockedRefusalPassthrough := operation_setting.UpstreamRefusalRetryEnabled && !service.RefusalRetryApplies(c)

	generalSettings := operation_setting.GetGeneralSetting()
	if relayFormat == types.RelayFormatClaude && relayInfo.IsStream && generalSettings.PingIntervalEnabled {
		stopKeepAlive := helper.StartStreamKeepAlive(c, time.Duration(generalSettings.PingIntervalSeconds)*time.Second)
		defer stopKeepAlive()
	}

	// 调用方在进入中继前就已离开时，不再做预扣、选路或上游调用。
	if requestErr := c.Request.Context().Err(); requestErr != nil {
		newAPIError = types.NewErrorWithStatusCode(requestErr, types.ErrorCodeClientCancelled, 499,
			types.ErrOptionWithHideErrMsg("client request cancelled"),
			types.ErrOptionWithSkipRetry(),
			types.ErrOptionWithNoRecordErrorLog())
		return
	}
	if newAPIError = relay.PrepareRequestBilling(c, relayInfo); newAPIError != nil {
		return
	}
	defer func() {
		newAPIError = relay.RefundFailedRequestBilling(c, relayInfo, newAPIError)
	}()

	attemptScope := attemptlog.BeginRequest(attemptlog.FeaturesFrom(
		c,
		requestId,
		relayInfo.UserId,
		relayInfo.TokenId,
		relayFormat,
		c.Request.URL.Path,
		relayInfo.OriginModelName,
		relayInfo.GetEstimatePromptTokens(),
		relayInfo.IsStream,
		relayInfo.RequestTokenCountMeta,
		request,
	))

	retryParam := &service.RetryParam{
		Ctx:         c,
		TokenGroup:  relayInfo.TokenGroup,
		ModelName:   relayInfo.OriginModelName,
		RequestPath: common.NormalizeRelayPath(c.Request.URL.Path),
		Retry:       common.GetPointer(0),
	}
	relayInfo.RetryIndex = 0
	relayInfo.LastError = nil
	autoRouted := common.GetContextKeyBool(c, constant.ContextKeyAutoRouted)
	_, schedulerSelected := common.GetContextKeyType[service.SchedulerChannelSelection](c, constant.ContextKeySchedulerChannelSelection)
	// retryParam counts attempts for the current model. autoRetries counts
	// retries across the request. attemptIndex numbers every attempt.
	autoRetries := 0
	attemptIndex := 0
	switchModel := false
	// modelFailed reports that the latest attempt failed for a reason that
	// counts against its model, as the auto router's success rate counts it.
	modelFailed := false

	for ; retryParam.GetRetry() <= common.RetryTimes || autoRouted; retryParam.IncreaseRetry() {
		// 取消可能发生在预扣之后或两次尝试之间。已有错误保留给最终退款和日志；
		// 尚无错误时补上取消错误，确保预扣按失败请求退回。
		if requestErr := c.Request.Context().Err(); requestErr != nil {
			if newAPIError == nil {
				newAPIError = types.NewErrorWithStatusCode(requestErr, types.ErrorCodeClientCancelled, 499,
					types.ErrOptionWithHideErrMsg("client request cancelled"),
					types.ErrOptionWithSkipRetry(),
					types.ErrOptionWithNoRecordErrorLog())
			}
			break
		}
		relayInfo.StreamStatus = nil
		relayInfo.SettledStreamError = nil
		common.SetContextKey(c, constant.ContextKeyResponseStreamFailureWritten, false)
		relayInfo.PerformanceBusinessRejection = false
		// 拒答原因按尝试记：上一次被改判的拒答不能带进这次成功的消费日志。
		common.SetContextKey(c, constant.ContextKeyAdminRejectReason, "")
		relayInfo.PerformanceOutputTokens = 0
		relayInfo.RetryIndex = attemptIndex
		attemptIndex++
		modelFailed = false
		if switchModel {
			switchModel = false
			nextModel, routeErr := middleware.NextAutoRetryModel(c)
			if routeErr != nil {
				newAPIError = routeErr
				break
			}
			if nextModel == "" {
				break
			}
			relayInfo.OriginModelName = nextModel
			retryParam.ModelName = nextModel
			common.SetContextKey(c, constant.ContextKeyAutoGroupIndex, 0)
			common.SetContextKey(c, constant.ContextKeyAutoGroupRetryIndex, 0)
			request, requestErr := helper.GetAndValidateRequest(c, relayFormat)
			if requestErr != nil {
				newAPIError = types.NewError(requestErr, types.ErrorCodeInvalidRequest, types.ErrOptionWithSkipRetry())
				break
			}
			relayInfo.Request = request
			if billingErr := prepareAutoRetryBilling(c, relayInfo); billingErr != nil {
				newAPIError = billingErr
				break
			}
		}
		channel, channelErr := getChannel(c, relayInfo, retryParam)
		if channelErr != nil {
			logger.LogError(c, channelErr.Error())
			newAPIError = channelErr
			break
		}
		service.AppendUsedChannel(c, channel.Id)
		if billingErr := service.PrepareTieredBillingForSelectedGroup(c, relayInfo); billingErr != nil {
			newAPIError = billingErr
			break
		}
		if relayInfo.TieredBillingSnapshot == nil {
			if billingErr := service.PrepareChannelBilling(c, relayInfo, relayInfo.PriceData.QuotaToPreConsume); billingErr != nil {
				newAPIError = billingErr
				break
			}
		}

		bodyStorage, bodyErr := common.GetBodyStorage(c)
		if bodyErr != nil {
			// Ensure consistent 413 for oversized bodies even when error occurs later (e.g., retry path)
			if common.IsRequestBodyTooLargeError(bodyErr) || errors.Is(bodyErr, common.ErrRequestBodyTooLarge) {
				newAPIError = types.NewErrorWithStatusCode(bodyErr, types.ErrorCodeReadRequestBodyFailed, http.StatusRequestEntityTooLarge, types.ErrOptionWithSkipRetry())
			} else {
				newAPIError = types.NewErrorWithStatusCode(bodyErr, types.ErrorCodeReadRequestBodyFailed, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
			}
			break
		}
		c.Request.Body = io.NopCloser(bodyStorage)

		// 重试共用一个 gin.Context：先清掉上一次尝试记下的用量，否则这次没报用量
		// （比如连不上上游）时会把上一次的 token 数当成这次的。
		service.ResetSchedulerAttemptMetrics(c)
		// <渠道, 上游模型> 的实时用量只统计不拦截。上游名按 model_mapping 链尾算，
		// 与 setting.model_limits 的键一致；绑了容量池的再计进容量池。链的起点是选渠道时
		// 定下的计数名（渠道只列了 gpt-5 时 gpt-5-high 也从 gpt-5 起），与调度器 Catalog
		// 的池一致。defer 兜底：handler panic 时也会结束这次登记；正常路径下面会带着
		// 实际用量先结束，defer 就什么也不做。
		capacityUpstream, _, _ := model.ResolveMappedModel(c.GetString("model_mapping"), common.GetContextKeyString(c, constant.ContextKeyChannelCapacityModel))
		capacityPoolID := 0
		if channelSetting, ok := common.GetContextKeyType[dto.ChannelSettings](c, constant.ContextKeyChannelSetting); ok {
			capacityPoolID = channelSetting.CapacityPoolFor(capacityUpstream)
		}
		capacityLease := channelcapacity.Begin(channel.Id, capacityUpstream, capacityPoolID, relayInfo.GetEstimatePromptTokens())
		defer channelcapacity.Finish(capacityLease, false, 0, 0)
		priceData := relayInfo.PriceData
		attempt := attemptScope.BeginAttempt(c, relayInfo.RetryIndex, attemptlog.ChannelTarget{
			ChannelId:         channel.Id,
			ChannelType:       channel.Type,
			ModelName:         relayInfo.OriginModelName,
			UpstreamModelName: relayInfo.GetUpstreamModelName(),
			UsingGroup:        relayInfo.UsingGroup,
		}, &attemptlog.Pricing{
			ModelRatio:      priceData.ModelRatio,
			CompletionRatio: priceData.CompletionRatio,
			GroupRatio:      priceData.GroupRatioInfo.GroupRatio,
			CacheRatio:      priceData.CacheRatio,
			ModelPrice:      priceData.ModelPrice,
			UsePrice:        priceData.UsePrice,
		})
		// The auto router's success rate counts every attempt on a ranked model,
		// whether auto chose it or the client named it.
		autoModel := service.AutoRankedModel(relayInfo.OriginModelName)
		if autoRoute := service.GetAutoRouterResult(c); common.GetContextKeyBool(c, constant.ContextKeyAutoRouted) && autoRoute != nil {
			autoModel = autoRoute.Route.Model
		}

		// The closure keeps the in-flight counter balanced even when the relay
		// panics, because the deferred decrement still runs while unwinding.
		attemptParentCtx := c.Request.Context()
		attemptCtx := attemptParentCtx
		var attemptSpan trace.Span
		if otelRuntime != nil {
			attemptCtx, attemptSpan = otelRuntime.StartAttempt(attemptParentCtx)
		}
		func() {
			defer func() {
				if recovered := recover(); recovered != nil {
					panicErr := types.NewError(fmt.Errorf("relay panic: %v", recovered), types.ErrorCodeBadResponse)
					attempt.Finish(c, finishInputFor(c, relayInfo, panicErr))
					panic(recovered)
				}
			}()
			c.Request = c.Request.WithContext(attemptCtx)
			defer func() { c.Request = c.Request.WithContext(attemptParentCtx) }()
			channelmetrics.IncInFlight(channel.Id)
			defer channelmetrics.DecInFlight(channel.Id)
			if responseHold != nil {
				responseHold.Begin()
				defer responseHold.Abandon()
			}

			// 若算法策略请求在终态回复末尾插入路由反馈短链，则把尾插包装器挂在 ResponseHold 之内、
			// requestplugin.Reply 之外：内容审查插件只看原始正文，拒答重试丢弃时自动回滚短码。
			var finishAutoFeedback func(bool)
			if service.ShouldInstallAutoFeedbackWriter(c) {
				_, finishAutoFeedback = helper.InstallAutoFeedbackWriter(c, relayFormat, func() string {
					return service.PrepareAutoFeedbackFooter(c)
				})
			}

			// The request plugins' reply checks read the answer this attempt
			// writes; without a reply instance nothing changes.
			finishReply := requestplugin.Reply(c, relayFormat, relayInfo)
			switch relayFormat {
			case types.RelayFormatOpenAIRealtime:
				newAPIError = relay.WssHelper(c, relayInfo)
			case types.RelayFormatClaude:
				newAPIError = relay.ClaudeHelper(c, relayInfo)
			case types.RelayFormatGemini:
				newAPIError = geminiRelayHandler(c, relayInfo)
			default:
				newAPIError = relayHandler(c, relayInfo)
			}
			finishReply()
			if finishAutoFeedback != nil {
				finishAutoFeedback(newAPIError != nil || relayInfo.SettledStreamError != nil)
			}
			if responseHold != nil {
				newAPIError = responseHold.Finish(c, newAPIError)
			}
			if newAPIError != nil || relayInfo.SettledStreamError != nil {
				service.RollbackAutoFeedback(c)
			}
		}()
		if newAPIError != nil && newAPIError.GetErrorCode() == types.ErrorCodeUpstreamRefusal {
			// 被改判的尝试已经照常结算；下一次尝试新开计费会话，最终失败时也不会退掉这次的费用。
			service.CloseSettledAttemptBilling(relayInfo)
		}
		settledStreamErr := relayInfo.SettledStreamError
		attemptOutcomeErr := newAPIError
		if attemptOutcomeErr == nil {
			attemptOutcomeErr = settledStreamErr
		}
		attemptStatus := http.StatusOK
		if attemptOutcomeErr != nil {
			attemptStatus = attemptOutcomeErr.StatusCode
		}
		streamStarted := common.GetContextKeyBool(c, constant.ContextKeySchedulerStreamStarted)
		if !streamStarted {
			streamStarted = relayInfo.IsStream && relayInfo.HasSendResponse()
		}
		if otelRuntime != nil {
			var attemptErr error
			if attemptOutcomeErr != nil {
				attemptErr = attemptOutcomeErr
			}
			var streamStatus *relaycommon.StreamStatus
			if streamStarted {
				streamStatus = relayInfo.StreamStatus
			}
			otelRuntime.FinishAttempt(attemptCtx, attemptSpan, observability.AttemptTarget{
				RetryIndex:    relayInfo.RetryIndex,
				ChannelID:     channel.Id,
				ChannelName:   channel.Name,
				ChannelType:   channel.Type,
				UpstreamModel: relayInfo.UpstreamModelName,
			}, attemptStatus, streamStatus, attemptErr)
		}
		// 这里只用上游实际报的用量：没报输入时保留开始时的估算，
		// 失败且没有任何用量时撤回估算（见 channel_capacity.Finish）。
		channelcapacity.Finish(capacityLease, attemptOutcomeErr == nil,
			common.GetContextKeyInt(c, constant.ContextKeySchedulerInputTokens),
			common.GetContextKeyInt(c, constant.ContextKeySchedulerOutputTokens))

		finishInput := finishInputFor(c, relayInfo, attemptOutcomeErr)
		outcome := attempt.Finish(c, finishInput)
		measuredTtft, sentContent := attempt.TTFTMs()
		judgesModel := attemptJudgesModel(outcome, finishInput.InternalErrCode,
			common.GetContextKeyBool(c, constant.ContextKeyAutoRouted), sentContent, attempt.Elapsed())
		if autoModel != "" && judgesModel {
			ttftMs := int64(-1)
			if sentContent {
				ttftMs = measuredTtft
			}
			autorouter.FinishModelRequest(autoModel, outcome == attemptlog.OutcomeOK, ttftMs)
		}

		if newAPIError == nil {
			if settledStreamErr != nil {
				settledStreamErr = service.NormalizeViolationFeeError(settledStreamErr)
				service.RecordAutoRouteAttemptOutcome(c, settledStreamErr)
				relayInfo.LastError = settledStreamErr
				decision := service.PolicyDecision{Action: "stop", Reason: "response_started", Source: "system"}
				service.RecordPolicyFailure(c, channel.Id, settledStreamErr, decision)
				processChannelError(c, *types.NewChannelError(channel.Id, channel.Type, channel.Name, channel.ChannelInfo.IsMultiKey, common.GetContextKeyString(c, constant.ContextKeyChannelKey), channel.GetAutoBan()), settledStreamErr, relayInfo)
				return
			}
			service.RecordAutoRouteAttemptOutcome(c, nil)
			if relayInfo.RetryIndex > 0 {
				service.RememberAutoRetrySuccess(c)
			}
			if outcome != attemptlog.OutcomeClientCancelled {
				service.ResetChannelModelFailureConsecutive(channel.Id, relayInfo.OriginModelName)
			}
			service.MarkRequestPolicySuccess(c, relayInfo.StreamStatus)
			relayInfo.LastError = nil
			// 「仅 auto」下锁定模型的请求拒答照原样透传（200、照常计费）；补一条错误日志留痕。
			if lockedRefusalPassthrough && relayInfo.PerformanceBusinessRejection && constant.ErrorLogEnabled {
				other := model.NewLogOther()
				other.SetPublic("error_type", "upstream_refusal")
				other.SetPublic("error_code", "upstream_refusal_passthrough")
				other.SetPublic("status_code", http.StatusOK)
				service.AppendRelayLogAdminInfo(c, relayInfo, other)
				startTime := common.GetContextKeyTime(c, constant.ContextKeyRequestStartTime)
				if startTime.IsZero() {
					startTime = time.Now()
				}
				model.RecordErrorLog(c, relayInfo.UserId, channel.Id, relayInfo.OriginModelName, c.GetString("token_name"),
					"upstream refusal passed through without retry: "+common.GetContextKeyString(c, constant.ContextKeyAdminRejectReason),
					relayInfo.TokenId, int(time.Since(startTime).Seconds()), relayInfo.IsStream, relayInfo.UsingGroup, other)
			}
			return
		}

		newAPIError = service.NormalizeViolationFeeError(newAPIError)
		service.RecordAutoRouteAttemptOutcome(c, newAPIError)
		relayInfo.LastError = newAPIError
		// Invalid reasoning settings are the client's own even though the
		// success rate counts the failed conversion against the model.
		modelFailed = judgesModel && !kitreasoning.IsClientError(newAPIError)

		retryTimes := common.RetryTimes - retryParam.GetRetry()
		if autoRouted && schedulerSelected {
			// A Scheduler decision covers one model and channel. Its retries
			// use the auto request's budget on that selection.
			retryTimes = max(retryTimes, 1)
		}
		decision := service.DecideRelayRetry(c, newAPIError, retryTimes)
		if autoRouted {
			if !schedulerSelected {
				// Native retries of this model come first; auto moves to the next
				// model only once native gives up on this one.
				if next, moves := service.AutoNextModelDecision(newAPIError, decision); moves {
					decision, switchModel = next, true
				}
			}
			if decision.Action == "retry" && autoRetries >= autorouter_setting.GetAutoRouterSetting().MaxRetries {
				decision, switchModel = service.PolicyDecision{Action: "stop", Reason: "attempt_budget_exhausted", Source: "auto"}, false
			}
			if decision.Action == "retry" {
				autoRetries++
			}
			if switchModel {
				service.ExcludeAutoModel(c, relayInfo.OriginModelName)
				// The next model starts its own native retries from the top
				// priority tier, with no session binding left from this model.
				retryParam.SetRetry(0)
				retryParam.ResetRetryNextTry()
				service.ResetChannelAffinityAttempt(c)
			}
		}
		service.RecordPolicyFailure(c, channel.Id, newAPIError, decision)
		processChannelError(c, *types.NewChannelError(channel.Id, channel.Type, channel.Name, channel.ChannelInfo.IsMultiKey, common.GetContextKeyString(c, constant.ContextKeyChannelKey), channel.GetAutoBan()), newAPIError, relayInfo)

		if decision.Action != "retry" {
			break
		}
	}
	if newAPIError != nil && modelFailed {
		// The request ended on this model; the conversation's next requests skip it.
		service.ExcludeAutoModel(c, relayInfo.OriginModelName)
	}

	useChannel := c.GetStringSlice("use_channel")
	if len(useChannel) > 1 {
		retryLogStr := common.LogText("retry: %s", strings.Trim(strings.Join(strings.Fields(fmt.Sprint(useChannel)), "->"), "[]"))
		logger.LogInfo(c, retryLogStr)
	}
	if newAPIError != nil {
		// Count final failures under the same logging switch as successes.
		// Realtime requests do not participate in outcome tracking.
		if common.DataExportEnabled && common.LogConsumeEnabled && relayFormat != types.RelayFormatOpenAIRealtime {
			// Match consume-log model names.
			failedModel := relayInfo.OriginModelName
			if strings.HasPrefix(failedModel, "gpt-4-gizmo") {
				failedModel = "gpt-4-gizmo-*"
			} else if strings.HasPrefix(failedModel, "gpt-4o-gizmo") {
				failedModel = "gpt-4o-gizmo-*"
			}
			model.LogQuotaData(model.QuotaDataLogParams{
				UserID:         relayInfo.UserId,
				Username:       c.GetString("username"),
				ModelName:      failedModel,
				CreatedAt:      common.GetTimestamp(),
				UseGroup:       relayInfo.UsingGroup,
				TokenID:        relayInfo.TokenId,
				ChannelID:      common.GetContextKeyInt(c, constant.ContextKeyChannelId),
				NodeName:       common.NodeName,
				IsFinalFailure: true,
			})
		}
	}
}

// CountClaudeTokens implements Anthropic's token-counting utility endpoint.
// It deliberately skips upstream generation and billing; callers use this
// endpoint to size prompts before creating a Message.
func CountClaudeTokens(c *gin.Context) {
	request, err := helper.GetAndValidateClaudeRequest(c)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"type": "error",
			"error": gin.H{
				"type":    "invalid_request_error",
				"message": common.MessageWithRequestId(err.Error(), c.GetString(common.RequestIdKey)),
			},
		})
		return
	}

	info := relaycommon.GenRelayInfoClaude(c, request)
	inputTokens, err := service.CountRequestToken(c, request.GetTokenCountMeta(), info)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"type": "error",
			"error": gin.H{
				"type":    "api_error",
				"message": common.MessageWithRequestId(err.Error(), c.GetString(common.RequestIdKey)),
			},
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{"input_tokens": inputTokens})
}

var upgrader = websocket.Upgrader{
	Subprotocols: []string{"realtime", "responses"}, // WS 握手支持的协议，如果有使用 Sec-WebSocket-Protocol，则必须在此声明对应的 Protocol
	CheckOrigin: func(r *http.Request) bool {
		return true // 允许跨域
	},
}

// finishInputFor collects the terminal state of one relay attempt for telemetry.
// It is the single place that knows how to read an attempt's outcome out of the
// relay layer, including the sentinel semantics of FirstResponseTime.
func finishInputFor(c *gin.Context, info *relaycommon.RelayInfo, apiErr *types.NewAPIError) attemptlog.FinishInput {
	in := attemptlog.FinishInput{
		RelayFirstResponseTime: attemptlog.FirstTokenTimeOf(info, info.FirstResponseTime),
		StreamChunks:           info.ReceivedResponseCount,
		UpstreamModelName:      info.GetUpstreamModelName(),
	}

	if info.StreamStatus != nil {
		snapshot := info.StreamStatus.OutcomeSnapshot()
		in.StreamEndReason = string(snapshot.EndReason)
		in.StreamOutcome = string(snapshot.Response)
		in.StreamHasErrors = snapshot.HasErrors
		in.StreamExpectsTerminal = snapshot.ExpectsTerminal
		in.StreamErrorCode = snapshot.ErrorCode
		in.StreamErrorType = snapshot.ErrorType
		in.StreamErrorStatus = snapshot.ErrorStatus
		in.StreamIncompleteReason = snapshot.IncompleteReason
	}

	if apiErr != nil {
		in.Err = apiErr
		in.InternalErrCode = string(apiErr.GetErrorCode())
		in.HTTPStatus = apiErr.StatusCode
		in.ErrMessage = apiErr.Error()
	}

	return in
}

// clientGiveUpWait is how long a client waits without seeing any content
// before its cancellation counts against the model. Over 98% of successful
// attempts have shown content by then: a stream its first content, a
// non-stream request its whole answer.
const clientGiveUpWait = 60 * time.Second

// attemptJudgesModel reports whether an attempt's outcome says how the model
// serves auto requests, which is what the auto router's success rate predicts:
// a failure counts when another model could have served the same request.
func attemptJudgesModel(outcome, internalErrCode string, autoRouted, sentContent bool, elapsed time.Duration) bool {
	switch outcome {
	case attemptlog.OutcomeInvalidRequest:
		// A channel without the model rejects every request for it.
		if internalErrCode == string(types.ErrorCodeModelNotFound) {
			return true
		}
		// auto writes the model and its reasoning into the request, so a model
		// that rejects one auto request rejects the next. A client that names
		// the model writes them for that model itself.
		return autoRouted
	case attemptlog.OutcomeClientCancelled:
		// Waiting this long without seeing anything is giving up on the model;
		// leaving earlier or after content arrived is the client's own choice.
		return autoRouted && !sentContent && elapsed >= clientGiveUpWait
	case attemptlog.OutcomeContextLengthExceeded, attemptlog.OutcomeQuotaExhausted:
		return false
	}
	return true
}

func getChannel(c *gin.Context, info *relaycommon.RelayInfo, retryParam *service.RetryParam) (*model.Channel, *types.NewAPIError) {
	_, schedulerSelected := common.GetContextKeyType[service.SchedulerChannelSelection](c, constant.ContextKeySchedulerChannelSelection)
	if info.ChannelMeta == nil && (info.RetryIndex == 0 || !schedulerSelected) {
		autoBan := c.GetBool("auto_ban")
		autoBanInt := 1
		if !autoBan {
			autoBanInt = 0
		}
		channel := &model.Channel{
			Id:      c.GetInt("channel_id"),
			Type:    c.GetInt("channel_type"),
			Name:    c.GetString("channel_name"),
			AutoBan: &autoBanInt,
		}
		service.RequestPolicy(c).BeginAttempt(channel, info.UsingGroup)
		return channel, nil
	}
	channel, selectGroup, err := service.CacheGetRandomSatisfiedChannel(retryParam)
	if err != nil {
		return nil, types.NewError(errors.New(i18n.T(c, i18n.MsgRelayRetryGetChannelFailed, map[string]any{"Group": selectGroup, "Model": info.OriginModelName, "Error": err.Error()})), types.ErrorCodeGetChannelFailed, types.ErrOptionWithSkipRetry())
	}
	if channel == nil {
		return nil, types.NewError(errors.New(i18n.T(c, i18n.MsgRelayRetryNoAvailableChannel, map[string]any{"Group": selectGroup, "Model": info.OriginModelName})), types.ErrorCodeGetChannelFailed, types.ErrOptionWithSkipRetry())
	}

	info.PriceData.GroupRatioInfo = helper.HandleGroupRatio(c, info)

	service.RequestPolicy(c).BeginAttempt(channel, selectGroup)
	newAPIError := middleware.SetupContextForSelectedChannel(c, channel, info.OriginModelName)
	if newAPIError != nil {
		return nil, newAPIError
	}
	return channel, nil
}

func processChannelError(c *gin.Context, channelError types.ChannelError, err *types.NewAPIError, relayInfo *relaycommon.RelayInfo) {
	service.ProcessChannelError(c, channelError, err, relayInfo)
}

func RelayMidjourney(c *gin.Context) {
	policy := service.RequestPolicy(c)
	defer func() {
		if policy.Attempts > 0 && !policy.Successful {
			service.RecordRequestPolicyTermination(c, types.NewErrorWithStatusCode(errors.New("Midjourney submission failed"), types.ErrorCodeBadResponseStatusCode, http.StatusBadGateway, types.ErrOptionWithSkipRetry()))
		}
	}()
	var relayInfo *relaycommon.RelayInfo
	var reportErr *types.NewAPIError
	// Registered first so that it runs last: the request plugins' report
	// hooks receive a submission once the client has the response.
	defer func() {
		requestplugin.Report(c, types.RelayFormatMjProxy, relayInfo, nil, reportErr)
	}()
	relayInfo, err := relaycommon.GenRelayInfo(c, types.RelayFormatMjProxy, nil, nil)

	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"description": fmt.Sprintf("failed to generate relay info: %s", err.Error()),
			"type":        "upstream_error",
			"code":        4,
		})
		return
	}

	var mjErr *taskdto.MidjourneyResponse
	switch relayInfo.RelayMode {
	case relayconstant.RelayModeMidjourneyNotify:
		mjErr = relay.RelayMidjourneyNotify(c)
	case relayconstant.RelayModeMidjourneyTaskFetch, relayconstant.RelayModeMidjourneyTaskFetchByCondition:
		mjErr = relay.RelayMidjourneyTask(c, relayInfo.RelayMode)
	case relayconstant.RelayModeMidjourneyTaskImageSeed:
		mjErr = relay.RelayMidjourneyTaskImageSeed(c)
	default:
		if reportErr = midjourneyRequestPlugins(c, relayInfo); reportErr != nil {
			code := constant.MjRequestError
			if reportErr.StatusCode >= http.StatusInternalServerError {
				code = constant.MjErrorUnknown
			}
			c.JSON(reportErr.StatusCode, gin.H{
				"description": common.MessageWithRequestId(reportErr.Error(), c.GetString(common.RequestIdKey)),
				"type":        string(reportErr.GetErrorCode()),
				"code":        code,
			})
			return
		}
		if relayInfo.RelayMode == relayconstant.RelayModeSwapFace {
			mjErr = relay.RelaySwapFace(c, relayInfo)
		} else {
			mjErr = relay.RelayMidjourneySubmit(c, relayInfo)
		}
	}
	//err = relayMidjourneySubmit(c, relayMode)
	log.Println(mjErr)
	if mjErr != nil {
		policy.Successful = false
		statusCode := http.StatusBadRequest
		if mjErr.Code == 30 {
			mjErr.Result = i18n.T(c, i18n.MsgRelayGroupSaturated)
			statusCode = http.StatusTooManyRequests
		}
		reportErr = types.NewErrorWithStatusCode(fmt.Errorf("%s %s", mjErr.Description, mjErr.Result), types.ErrorCodeBadResponseStatusCode, statusCode)
		c.JSON(statusCode, gin.H{
			"description": fmt.Sprintf("%s %s", mjErr.Description, mjErr.Result),
			"type":        "upstream_error",
			"code":        mjErr.Code,
		})
		channelId := c.GetInt("channel_id")
		logger.LogError(c, common.LogText("relay error (channel #%d, status code %d): %s", channelId, statusCode, fmt.Sprintf("%s %s", mjErr.Description, mjErr.Result)))
	}
}

// midjourneyRequestPlugins runs the request plugins of a Midjourney
// submission on its client body before the body is read: the request's
// ingress, then the late ingress of its channel. A Midjourney submission
// has one attempt, so the late record stays with the request's. A stop is
// written to the error log.
func midjourneyRequestPlugins(c *gin.Context, relayInfo *relaycommon.RelayInfo) *types.NewAPIError {
	_, steps, record, apiErr := requestplugin.SubmitIngress(c, types.RelayFormatMjProxy, common.GetContextKeyString(c, constant.ContextKeyOriginalModel))
	relayInfo.SetRequestPluginIngress(steps, record)
	channelID := 0
	if apiErr == nil {
		relayInfo.InitChannelMeta(c)
		channelID = relayInfo.ChannelId
		_, apiErr = requestplugin.TaskAttempt(c, relayInfo)
		relayInfo.SetRequestPluginIngress(relayInfo.RequestPluginSteps, relayInfo.RequestPluginRecord)
	}
	if apiErr != nil {
		service.RecordRelayErrorLog(c, channelID, apiErr, relayInfo)
	}
	return apiErr
}

func RelayNotImplemented(c *gin.Context) {
	err := types.OpenAIError{
		Message: "API not implemented",
		Type:    "new_api_error",
		Param:   "",
		Code:    "api_not_implemented",
	}
	c.JSON(http.StatusNotImplemented, gin.H{
		"error": err,
	})
}

func RelayNotFound(c *gin.Context) {
	// The web fallback may already have applied static-asset cache headers.
	// A missing API or asset can appear after an upgrade; never cache its 404.
	c.Header("Cache-Control", "no-store, no-cache, must-revalidate, private, max-age=0")
	c.Header("Pragma", "no-cache")
	c.Header("Expires", "0")
	err := types.OpenAIError{
		Message: fmt.Sprintf("Invalid URL (%s %s)", c.Request.Method, c.Request.URL.Path),
		Type:    "invalid_request_error",
		Param:   "",
		Code:    "",
	}
	c.JSON(http.StatusNotFound, gin.H{
		"error": err,
	})
}

// RelayTaskPluginEndpoint keeps unclaimed shared-endpoint traffic on its
// existing handler while claimed requests enter the generation-pinned
// host-owned protocol bridge.
func RelayTaskPluginEndpoint(c *gin.Context, fallback gin.HandlerFunc) {
	pinnedValue, exists := c.Get(pluginruntime.ContextKeyPinnedEndpoint)
	if !exists {
		fallback(c)
		return
	}
	pinned, ok := pinnedValue.(pluginruntime.PinnedEndpoint)
	if !ok || pinned.Plugin == nil || pinned.Generation == nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"error": gin.H{
				"message": "Task protocol request failed",
				"type":    "new_api_error",
				"code":    "task_protocol_error",
			},
		})
		return
	}
	switch pinned.Protocol {
	case "openai_responses":
		serveTaskPluginProtocol(c, pinned, defaultPluginProtocolBridgeDeps())
	case pluginruntime.ProtocolOpenAIImage:
		serveTaskPluginImageProtocol(c, pinned, defaultPluginProtocolBridgeDeps())
	default:
		fallback(c)
	}
}

func RelayTaskFetch(c *gin.Context) {
	relayInfo, err := relaycommon.GenRelayInfo(c, types.RelayFormatTask, nil, nil)
	if err != nil {
		c.JSON(http.StatusInternalServerError, &taskdto.TaskError{
			Code:       "gen_relay_info_failed",
			Message:    err.Error(),
			StatusCode: http.StatusInternalServerError,
		})
		return
	}
	if taskErr := relay.RelayTaskFetch(c, relayInfo.RelayMode); taskErr != nil {
		respondTaskError(c, taskErr)
	}
}

type taskSubmissionOutcome struct {
	Result    *relay.TaskSubmitResult
	Task      *model.Task
	RelayInfo *relaycommon.RelayInfo
}

func RelayTask(c *gin.Context) {
	var relayInfo *relaycommon.RelayInfo
	var taskErr *taskdto.TaskError
	// Registered first so that it runs last: the request plugins' report
	// hooks receive the submission once the client has the response.
	defer func() {
		requestplugin.Report(c, types.RelayFormatTask, relayInfo, nil, taskReportError(taskErr))
	}()
	relayInfo, err := relaycommon.GenRelayInfo(c, types.RelayFormatTask, nil, nil)
	if err != nil {
		respondTaskSubmissionError(c, &taskdto.TaskError{
			Code:       "gen_relay_info_failed",
			Message:    err.Error(),
			StatusCode: http.StatusInternalServerError,
		})
		return
	}
	if action := c.GetString("task_action"); action != "" {
		relayInfo.Action = action
	}

	if taskErr = relay.ResolveOriginTask(c, relayInfo); taskErr != nil {
		respondTaskSubmissionError(c, taskErr)
		return
	}
	if taskErr = relay.ApplyOriginTaskAffinity(c, relayInfo); taskErr != nil {
		respondTaskSubmissionError(c, taskErr)
		return
	}

	var outcome *taskSubmissionOutcome
	outcome, taskErr = executeTaskSubmission(c, relayInfo)
	if taskErr != nil {
		respondTaskSubmissionError(c, taskErr)
		return
	}
	presentTaskSubmission(c, outcome)
}

// taskReportError is the error a task submission's client received, as the
// request plugins' report record shows it; nil when it succeeded.
func taskReportError(taskErr *taskdto.TaskError) *types.NewAPIError {
	if taskErr == nil {
		return nil
	}
	err := taskErr.Error
	if err == nil {
		err = errors.New(taskErr.Message)
	}
	return types.NewErrorWithStatusCode(err, types.ErrorCode(taskErr.Code), taskErr.StatusCode)
}

// executeTaskSubmission owns the retry, billing, and persistence lifecycle.
// It deliberately performs no client response writes so JSON and protocol
// presenters share the same durable task barrier. Its cancellation semantics
// come from c.Request.Context: native task endpoints use the client context,
// while the Responses bridge supplies an independently bounded context.
func executeTaskSubmission(c *gin.Context, relayInfo *relaycommon.RelayInfo) (*taskSubmissionOutcome, *taskdto.TaskError) {
	return executeTaskSubmissionWith(c, relayInfo, relay.RelayTaskSubmit)
}

type taskSubmitAttempt func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *taskdto.TaskError)

func executeTaskSubmissionWith(
	c *gin.Context,
	relayInfo *relaycommon.RelayInfo,
	submit taskSubmitAttempt,
) (*taskSubmissionOutcome, *taskdto.TaskError) {
	policy := service.RequestPolicy(c)
	diagnostics := newTaskPluginSubmitDiagnostics(c)
	diagnostics.start(relayInfo)
	var result *relay.TaskSubmitResult
	var taskErr *taskdto.TaskError
	durable := false
	stage := "start"
	defer func() {
		// The client of a relayed event stream already holds the vendor's
		// work, so the submission is billed instead of refunded.
		if !durable && relayInfo.Billing != nil && !c.Writer.Written() {
			diagnostics.refund(stage)
			relayInfo.Billing.Refund(c)
		}
	}()
	stage = "before_attempt"
	if requestErr := c.Request.Context().Err(); requestErr != nil {
		diagnostics.cancelled("before_attempt", 0)
		return nil, service.TaskErrorWrapperLocal(requestErr, "request_cancelled", http.StatusRequestTimeout)
	}

	// The request plugins' ingress runs once, on the client body, before the
	// submission is validated, priced or reserved; a changed body is decoded
	// again.
	stage = "request_plugins"
	var format types.RelayFormat = types.RelayFormatTask
	if pinnedValue, exists := c.Get(pluginruntime.ContextKeyPinnedEndpoint); exists {
		if pinned, ok := pinnedValue.(pluginruntime.PinnedEndpoint); ok && (pinned.Protocol == string(types.RelayFormatOpenAIResponses) || pinned.Protocol == pluginruntime.ProtocolOpenAIImage) {
			format = types.RelayFormat(pinned.Protocol)
		}
	}
	ingressModel := relayInfo.OriginModelName
	if ingressModel == "" {
		ingressModel = common.GetContextKeyString(c, constant.ContextKeyOriginalModel)
	}
	changed, ingressSteps, ingressRecord, ingressErr := requestplugin.SubmitIngress(c, format, ingressModel)
	relayInfo.SetRequestPluginIngress(ingressSteps, ingressRecord)
	if ingressErr != nil {
		// The submission reached no channel and reserved nothing; its error
		// log shows what the plugins did.
		service.RecordRelayErrorLog(c, 0, ingressErr, relayInfo)
		taskErr = requestplugin.TaskError(ingressErr)
		diagnostics.failed(stage, "request_plugin", taskErr, false)
		return nil, taskErr
	}
	if changed {
		if taskErr = middleware.RefreshTaskPluginRequest(c); taskErr != nil {
			diagnostics.failed(stage, "request_decode", taskErr, false)
			return nil, taskErr
		}
	}

	retryParam := &service.RetryParam{
		Ctx:         c,
		TokenGroup:  relayInfo.TokenGroup,
		ModelName:   relayInfo.OriginModelName,
		RequestPath: common.NormalizeRelayPath(c.Request.URL.Path),
		Retry:       common.GetPointer(0),
	}

	for ; retryParam.GetRetry() <= common.RetryTimes; retryParam.IncreaseRetry() {
		relayInfo.RetryIndex = retryParam.GetRetry()
		relayInfo.RuntimeHeadersOverride = nil
		relayInfo.UseRuntimeHeadersOverride = false

		stage = "select_channel"
		if requestErr := c.Request.Context().Err(); requestErr != nil {
			diagnostics.cancelled("before_attempt", retryParam.GetRetry()+1)
			taskErr = service.TaskErrorWrapperLocal(requestErr, "request_cancelled", http.StatusRequestTimeout)
			break
		}
		var channel *model.Channel

		if lockedCh, ok := relayInfo.LockedChannel.(*model.Channel); ok && lockedCh != nil {
			channel = lockedCh
			policy.BeginAttempt(channel, relayInfo.UsingGroup)
			if retryParam.GetRetry() > 0 {
				if setupErr := middleware.SetupContextForSelectedChannel(c, channel, relayInfo.OriginModelName); setupErr != nil {
					taskErr = service.TaskErrorWrapperLocal(setupErr.Err, "setup_locked_channel_failed", http.StatusInternalServerError)
					break
				}
			}
		} else {
			var channelErr *types.NewAPIError
			channel, channelErr = getChannel(c, relayInfo, retryParam)
			if channelErr != nil {
				logger.LogError(c, channelErr.Error())
				taskErr = service.TaskErrorWrapperLocal(channelErr.Err, "get_channel_failed", channelErr.StatusCode)
				break
			}
		}
		diagnostics.attempt(retryParam.GetRetry()+1, channel, relayInfo.LockedChannel != nil)

		service.AppendUsedChannel(c, channel.Id)
		bodyStorage, bodyErr := common.GetBodyStorage(c)
		if bodyErr != nil {
			stage = "read_body"
			if common.IsRequestBodyTooLargeError(bodyErr) || errors.Is(bodyErr, common.ErrRequestBodyTooLarge) {
				taskErr = service.TaskErrorWrapperLocal(bodyErr, "read_request_body_failed", http.StatusRequestEntityTooLarge)
			} else {
				taskErr = service.TaskErrorWrapperLocal(bodyErr, "read_request_body_failed", http.StatusBadRequest)
			}
			break
		}
		c.Request.Body = io.NopCloser(bodyStorage)

		stage = "submit"
		result, taskErr = submit(c, relayInfo)
		if requestErr := c.Request.Context().Err(); requestErr != nil {
			diagnostics.cancelled("after_submit", retryParam.GetRetry()+1)
			taskErr = service.TaskErrorWrapperLocal(requestErr, "request_cancelled", http.StatusRequestTimeout)
			break
		}
		if taskErr == nil {
			diagnostics.attemptSucceeded(retryParam.GetRetry()+1, result)
			break
		}

		taskAPIError := taskSubmissionAPIError(taskErr)
		relayInfo.LastError = taskAPIError
		decision := decideTaskRetry(c, taskErr, common.RetryTimes-retryParam.GetRetry())
		service.RecordPolicyFailure(c, channel.Id, taskAPIError, decision)
		if !taskErr.LocalError {
			processChannelError(c,
				*types.NewChannelError(channel.Id, channel.Type, channel.Name, channel.ChannelInfo.IsMultiKey,
					common.GetContextKeyString(c, constant.ContextKeyChannelKey), channel.GetAutoBan()),
				taskAPIError,
				relayInfo)
		} else if requestplugin.Stopped(taskErr) {
			// A request plugin stopped the attempt; its error log shows what
			// the plugins did.
			service.RecordRelayErrorLog(c, channel.Id, taskReportError(taskErr), relayInfo)
		}

		willRetry := decision.Action == "retry"
		diagnostics.attemptFailed(retryParam.GetRetry()+1, channel, taskErr, willRetry)
		if !willRetry {
			break
		}
	}

	useChannel := c.GetStringSlice("use_channel")
	if len(useChannel) > 1 {
		retryLogStr := common.LogText("retry: %s", strings.Trim(strings.Join(strings.Fields(fmt.Sprint(useChannel)), "->"), "[]"))
		logger.LogInfo(c, retryLogStr)
	}

	if taskErr != nil {
		diagnostics.failed(stage, "task_error", taskErr, false)
		return nil, taskErr
	}
	if result == nil {
		taskErr = service.TaskErrorWrapperLocal(errors.New("task submission returned no result"), "task_submit_failed", http.StatusInternalServerError)
		diagnostics.failed("submit", "missing_result", taskErr, false)
		return nil, taskErr
	}
	if requestErr := c.Request.Context().Err(); requestErr != nil {
		diagnostics.cancelled("before_reserve", retryParam.GetRetry()+1)
		return nil, service.TaskErrorWrapperLocal(requestErr, "request_cancelled", http.StatusRequestTimeout)
	}

	// Reserve any submit-time upward billing adjustment before persistence.
	// This keeps insertion failures fully refundable while ensuring settlement
	// after the barrier normally has a zero positive delta. A relayed event
	// stream is billed even when this reserve fails: settlement then charges
	// past the available quota, as it does for any usage above its reservation.
	if relayInfo.Billing != nil {
		stage = "reserve"
		diagnostics.reserve("reserve_start", result.Quota)
		if reserveErr := relayInfo.Billing.Reserve(result.Quota); reserveErr != nil {
			common.SysError(common.LogText("reserve adjusted task billing error: %s", reserveErr.Error()))
			if !c.Writer.Written() {
				taskErr = service.TaskErrorWrapperLocal(errors.New("insufficient quota for adjusted task cost"), string(types.ErrorCodeInsufficientUserQuota), http.StatusForbidden)
				diagnostics.failed("reserve", "insufficient_quota", taskErr, false)
				return nil, taskErr
			}
		} else {
			diagnostics.reserve("reserve_complete", result.Quota)
		}
	}
	if requestErr := c.Request.Context().Err(); requestErr != nil {
		diagnostics.cancelled("before_insert", retryParam.GetRetry()+1)
		return nil, service.TaskErrorWrapperLocal(requestErr, "request_cancelled", http.StatusRequestTimeout)
	}

	stage = "insert"
	task := model.InitTask(result.Platform, relayInfo)
	task.PrivateData.Execution = service.TaskExecutionSnapshotFromContext(c)
	task.PrivateData.UpstreamTaskID = result.UpstreamTaskID
	task.PrivateData.BillingSource = relayInfo.BillingSource
	task.PrivateData.SubscriptionId = relayInfo.SubscriptionId
	task.PrivateData.TokenId = relayInfo.TokenId
	task.PrivateData.NodeName = common.NodeName
	task.PrivateData.BillingContext = &model.TaskBillingContext{
		ModelPrice:      relayInfo.PriceData.ModelPrice,
		GroupRatio:      relayInfo.PriceData.GroupRatioInfo.GroupRatio,
		ModelRatio:      relayInfo.PriceData.ModelRatio,
		OtherRatios:     relayInfo.PriceData.OtherRatios(),
		OriginModelName: relayInfo.OriginModelName,
		PerCallBilling:  common.StringsContains(constant.TaskPricePatches, relayInfo.OriginModelName) || relayInfo.PriceData.UsePrice,
		TieredSnapshot:  relayInfo.TieredBillingSnapshot,
		CostMultiplier:  service.ChannelBillingMultiplier(c, relayInfo),
	}
	task.Quota = result.Quota
	task.Data = result.TaskData
	if len(result.PluginState) > 0 {
		task.PrivateData.PluginState = result.PluginState
	}
	// A request plugin instance that may report the task gets it once, at
	// its final state.
	task.PrivateData.RequestPlugins = requestplugin.TaskReport(c, relayInfo)
	task.Action = relayInfo.Action
	if immediate := result.Immediate; immediate != nil {
		task.Status = model.TaskStatus(immediate.Status)
		task.Progress = immediate.Progress
		if immediate.Status == model.TaskStatusSuccess || immediate.Status == model.TaskStatusFailure {
			task.FinishTime = time.Now().Unix()
		}
		if immediate.Status == model.TaskStatusFailure {
			task.FailReason = immediate.Reason
		}
		if immediate.Url != "" {
			task.PrivateData.ResultURL = immediate.Url
		} else if immediate.Status == model.TaskStatusSuccess {
			task.PrivateData.ResultURL = taskcommon.BuildProxyURL(task.TaskID)
		}
	}
	// The presenter reads the in-memory snapshot. Asynchronous tasks also
	// need it in storage for polling and retrieval.
	var insertOmits []string
	immediateTerminal := result.Immediate != nil && (result.Immediate.Status == model.TaskStatusSuccess || result.Immediate.Status == model.TaskStatusFailure)
	if pluginruntime.DiscardsImmediateResult(c) {
		if immediateTerminal {
			task.PrivateData.ResultDiscarded = true
			insertOmits = append(insertOmits, "data")
		} else if pinned, ok := common.GetContextKeyType[pluginruntime.PinnedRoute](c, pluginruntime.ContextKeyPinnedRoute); ok {
			logger.LogWarn(c, common.LogText("task plugin route %s %s declares retainResult: false but returned an asynchronous result; retaining task %s", pinned.Route.Method, pinned.Route.Path, task.TaskID))
		}
	}
	diagnostics.insertStart(task)
	if insertErr := task.InsertWithContext(c.Request.Context(), insertOmits...); insertErr != nil {
		common.SysError(common.LogText("insert task error: %s", insertErr.Error()))
		taskErr = service.TaskErrorWrapperLocal(errors.New("failed to persist task"), "task_insert_failed", http.StatusInternalServerError)
		diagnostics.failed("insert", "database_error", taskErr, false)
		// The client of a relayed event stream already holds the vendor's
		// work, so it is settled and logged without a task row.
		if c.Writer.Written() {
			if settleErr := service.SettleBilling(c, relayInfo, result.Quota); settleErr != nil {
				common.SysError(common.LogText("settle task billing error: %s", settleErr.Error()))
				return nil, taskErr
			}
			service.LogTaskConsumption(c, relayInfo, task)
		}
		return nil, taskErr
	}
	durable = true
	requestplugin.TaskCreated(c)
	if immediateTerminal {
		// Reported once settled, whatever the settlement did.
		defer requestplugin.ReportTask(task)
	}
	stage = "settle"
	diagnostics.durable(task)
	diagnostics.settleStart(task, result.Quota)

	if settleErr := service.SettleBilling(c, relayInfo, result.Quota); settleErr != nil {
		common.SysError(common.LogText("settle task billing error: %s", settleErr.Error()))
		taskErr = service.TaskErrorWrapperLocal(errors.New("failed to settle task billing"), "task_billing_settlement_failed", http.StatusInternalServerError)
		diagnostics.failed("settle", "billing_error", taskErr, true)
		return nil, taskErr
	}
	perfmetrics.RecordImmediateTaskResult(relayInfo, result.Immediate)
	if task.Status != model.TaskStatusFailure {
		service.MarkRequestPolicySuccess(c, nil)
	} else {
		policy.AddEvent(service.PolicyEvent{Decision: service.PolicyDecision{Action: "stop", Reason: "task_failed", Source: "upstream"}})
	}
	service.LogTaskConsumption(c, relayInfo, task)
	diagnostics.complete(task, result.Quota)

	return &taskSubmissionOutcome{Result: result, Task: task, RelayInfo: relayInfo}, nil
}

func presentTaskSubmission(c *gin.Context, outcome *taskSubmissionOutcome) {
	diagnostics := newTaskPluginSubmitDiagnostics(c)
	// A native route that relayed the vendor's event stream has answered.
	if c.Writer.Written() {
		diagnostics.present(outcome.Task, "native_stream")
		return
	}
	otherRatios := outcome.RelayInfo.PriceData.OtherRatios()
	if otherRatios == nil {
		otherRatios = map[string]float64{}
	}
	if ratiosJSON, err := common.Marshal(otherRatios); err == nil {
		c.Header("X-New-Api-Other-Ratios", string(ratiosJSON))
	}
	if pinnedValue, exists := c.Get(pluginruntime.ContextKeyPinnedRoute); exists {
		if pinned, ok := pinnedValue.(pluginruntime.PinnedRoute); ok && pinned.Plugin != nil && pinned.Route.Render != "" {
			view, err := service.BuildTaskPluginView(outcome.Task)
			requestValue, _ := c.Get(pluginruntime.ContextKeyRouteRequest)
			requestContext, _ := requestValue.(pluginruntime.RouteRequestContext)
			if err == nil {
				viewValue, valueErr := taskPluginProtocolJSONValue(view)
				if valueErr == nil {
					if body, callErr := pinned.Plugin.Engine.CallPath(c.Request.Context(), "native", []string{pinned.Route.Render}, requestContext.JSValue(), viewValue); callErr == nil {
						if replyErr := middleware.WriteNativeReply(c, http.StatusOK, body); replyErr == nil {
							diagnostics.present(outcome.Task, "native_presenter")
							return
						} else {
							logger.LogError(c, common.LogText("task plugin native submit presenter failed: %s", replyErr.Error()))
						}
					} else {
						logger.LogError(c, common.LogText("task plugin native submit presenter failed: %s", callErr.Error()))
					}
				} else {
					logger.LogError(c, common.LogText("encode task plugin native submit view failed: %s", valueErr.Error()))
				}
			} else {
				logger.LogError(c, common.LogText("build task plugin native submit view failed: %s", err.Error()))
			}
		}
	}
	if pinnedValue, exists := c.Get(pluginruntime.ContextKeyPinnedEndpoint); exists {
		if pinned, ok := pinnedValue.(pluginruntime.PinnedEndpoint); ok && pinned.Protocol == "openai_video" && pinned.Operation.Name == "create" {
			diagnostics.present(outcome.Task, "openai_video_create")
			c.JSON(http.StatusOK, outcome.Task.ToOpenAIVideo())
			return
		}
	}
	createdAt := outcome.Task.CreatedAt
	if createdAt == 0 {
		createdAt = outcome.Task.SubmitTime
	}
	diagnostics.present(outcome.Task, "host_fallback")
	c.JSON(http.StatusOK, map[string]any{
		"id":         outcome.Task.TaskID,
		"task_id":    outcome.Task.TaskID,
		"status":     "queued",
		"model":      outcome.RelayInfo.OriginModelName,
		"created_at": createdAt,
	})
}

func respondTaskSubmissionError(c *gin.Context, taskErr *taskdto.TaskError) {
	service.RecordRequestPolicyTermination(c, taskSubmissionAPIError(taskErr))
	newTaskPluginSubmitDiagnostics(c).presentError(taskErr)
	// The client of a relayed event stream already has the vendor's events,
	// including any error event; nothing can follow them.
	if c.Writer.Written() {
		return
	}
	if middleware.RespondTaskPluginError(c, taskErr) {
		return
	}
	respondTaskError(c, taskErr)
}

// respondTaskError 统一输出 Task 错误响应（含 429 限流提示改写）
func respondTaskError(c *gin.Context, taskErr *taskdto.TaskError) {
	if taskErr.StatusCode == http.StatusTooManyRequests {
		taskErr.Message = i18n.T(c, i18n.MsgRelayGroupUpstreamSaturated)
	}
	c.JSON(taskErr.StatusCode, taskErr)
}

// taskSubmissionAPIError adapts a task error for the shared relay error paths.
// TaskError.Error is nil for many local rejections, so fall back to the message.
func taskSubmissionAPIError(taskErr *taskdto.TaskError) *types.NewAPIError {
	err := taskErr.Error
	if err == nil {
		err = errors.New(taskErr.Message)
	}
	return types.NewOpenAIError(err, types.ErrorCodeBadResponseStatusCode, taskErr.StatusCode)
}

// decideTaskRetry is the single retry decision for task submissions. The
// reason is recorded in the request policy decision events of the log details.
func decideTaskRetry(c *gin.Context, taskErr *taskdto.TaskError, retryTimes int) service.PolicyDecision {
	stop := service.PolicyDecision{Action: "stop", Source: "system"}
	retry := service.PolicyDecision{Action: "retry", Reason: "retry_status_matched", Source: "system"}
	switch {
	case taskErr == nil:
		stop.Reason = "request_completed"
	case taskErr.NoRetry:
		stop.Reason = "task_accepted"
	case requestplugin.Stopped(taskErr):
		stop.Reason, stop.Source = "local_rejection", "plugin"
	case service.ShouldSkipRetryAfterChannelAffinityFailure(c):
		stop.Reason, stop.Source = "strict_session", "session_rule"
		if source := service.RequestPolicy(c).SessionModeSource; source != "" {
			stop.Source = source
		}
	case retryTimes <= 0:
		stop.Reason, stop.Source = "attempt_budget_exhausted", "global"
	case service.GetChannelConstraints(c).SuppressesRetry():
		stop.Reason, stop.Source = "pinned_channel", "channel_constraint"
	case taskErr.StatusCode == http.StatusTooManyRequests, taskErr.StatusCode == 307:
		return retry
	case taskErr.StatusCode/100 == 5:
		// 超时不重试
		if operation_setting.IsAlwaysSkipRetryStatusCode(taskErr.StatusCode) {
			stop.Reason = "system_retry_exclusion"
			break
		}
		return retry
	case taskErr.StatusCode == http.StatusBadRequest, taskErr.StatusCode == 408:
		// azure处理超时不重试
		stop.Reason = "status_not_retryable"
	case taskErr.LocalError:
		stop.Reason = "local_rejection"
	case taskErr.StatusCode/100 == 2:
		stop.Reason = "system_retry_exclusion"
	default:
		return retry
	}
	return stop
}
