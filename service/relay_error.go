package service

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	kitreasoning "github.com/QuantumNous/new-api/relaykit/relayconvert/reasoning"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/bytedance/gopkg/util/gopool"
	"github.com/gin-gonic/gin"
)

// DecideRelayRetry is the single retry decision for relay attempts. The reason
// is recorded in the request policy decision events of the log details.
func DecideRelayRetry(c *gin.Context, err *types.NewAPIError, retryTimes int) PolicyDecision {
	if err == nil {
		return PolicyDecision{Action: "stop", Reason: "request_completed", Source: "system"}
	}
	clientCancelled := err.GetErrorCode() == types.ErrorCodeClientCancelled || errors.Is(err, context.Canceled)
	if !clientCancelled && c != nil && c.Request != nil {
		clientCancelled = c.Request.Context().Err() != nil
	}
	if clientCancelled {
		return PolicyDecision{Action: "stop", Reason: "client_cancelled", Source: "client"}
	}
	// 客户端已经收到响应正文时不能再重试：下一次尝试会接着写进同一个响应，
	// Claude 客户端会收到第二个 message_start，OpenAI 客户端会把两次回答拼成一段。
	// 心跳是 SSE 注释行，客户端会忽略，所以写出的字节数要扣掉心跳。
	// 先读总字节数再读心跳数：并发的心跳先记数再写，这样只会多扣，不会把心跳当成正文。
	if c != nil {
		bodyBytes := int64(c.Writer.Size())
		if heartbeatBytes, ok := common.GetContextKeyType[*atomic.Int64](c, constant.ContextKeyStreamHeartbeatBytes); ok {
			bodyBytes -= heartbeatBytes.Load()
		}
		if bodyBytes > 0 {
			return PolicyDecision{Action: "stop", Reason: "response_started", Source: "system"}
		}
	}
	if ShouldSkipRetryAfterChannelAffinityFailure(c) {
		source := RequestPolicy(c).SessionModeSource
		if source == "" {
			source = "session_rule"
		}
		return PolicyDecision{Action: "stop", Reason: "strict_session", Source: source}
	}
	if GetChannelConstraints(c).SuppressesRetry() {
		return PolicyDecision{Action: "stop", Reason: "pinned_channel", Source: "channel_constraint"}
	}
	if types.IsChannelError(err) {
		return PolicyDecision{Action: "retry", Reason: "channel_error", Source: "system"}
	}
	if types.IsSkipRetryError(err) {
		return PolicyDecision{Action: "stop", Reason: "non_retryable_error", Source: "system"}
	}
	if retryTimes <= 0 {
		return PolicyDecision{Action: "stop", Reason: "attempt_budget_exhausted", Source: "global"}
	}
	// 上游拒答时重试：网关压着没发的拒答（upstream_refusal），以及上游直接以错误形式返回的拒答
	// （Azure 的 content_filter、Gemini 的 prompt_blocked）。它们是 400，不能靠重试状态码命中。
	if RefusalRetryApplies(c) {
		switch err.GetErrorCode() {
		case types.ErrorCodeUpstreamRefusal, types.ErrorCodePromptBlocked, "content_filter":
			return PolicyDecision{Action: "retry", Reason: "upstream_refusal", Source: "global"}
		}
	}
	code := err.StatusCode
	if code >= 200 && code < 300 {
		return PolicyDecision{Action: "stop", Reason: "system_retry_exclusion", Source: "system"}
	}
	if code < 100 || code > 599 {
		return PolicyDecision{Action: "retry", Reason: "unrecognized_status", Source: "system"}
	}
	if operation_setting.IsAlwaysSkipRetryCode(err.GetErrorCode()) || operation_setting.IsAlwaysSkipRetryStatusCode(code) {
		return PolicyDecision{Action: "stop", Reason: "system_retry_exclusion", Source: "system"}
	}
	if operation_setting.ShouldRetryByStatusCode(code) {
		return PolicyDecision{Action: "retry", Reason: "retry_status_matched", Source: "global"}
	}
	return PolicyDecision{Action: "stop", Reason: "status_not_retryable", Source: "global"}
}

// AutoNextModelDecision decides whether an auto request continues with another
// model once native gave its decision for the failed attempt. Within one model
// auto keeps the native retry policy unchanged, so a native retry stays on the
// model and keeps its prompt cache. Only when native gives up because this model
// has no way forward does auto move on: the model's attempt budget is used up, a
// strict session pins it to the failed channel, or the upstream answered with a
// status outside the retry rules (often a request the model cannot handle, such
// as an unsupported tool parameter). A refusal moves on at once, because the same
// model refuses the same request again. So does a request the chosen model's
// channel cannot carry: its adaptor cannot convert the request, which another
// model's channel may; invalid reasoning settings are the client's and stay
// rejected. Local rejections, cancellations, a started response and pinned
// channels stop the request as native does.
func AutoNextModelDecision(err *types.NewAPIError, native PolicyDecision) (PolicyDecision, bool) {
	next := PolicyDecision{Action: "retry", Reason: "auto_next_model", Source: "auto"}
	if err == nil {
		return native, false
	}
	switch native.Reason {
	case "upstream_refusal", "attempt_budget_exhausted", "strict_session":
		return next, true
	case "status_not_retryable":
		if err.GetErrorType() != types.ErrorTypeNewAPIError {
			return next, true
		}
	case "non_retryable_error":
		switch err.GetErrorCode() {
		case types.ErrorCodeConvertRequestFailed, types.ErrorCodeInvalidApiType:
			if !kitreasoning.IsClientError(err) {
				return next, true
			}
		}
	}
	return native, false
}

func ShouldRetryRelayError(c *gin.Context, openaiErr *types.NewAPIError, retryTimes int) bool {
	return DecideRelayRetry(c, openaiErr, retryTimes).Action == "retry"
}

// RefusalRetryApplies 表示这个请求参不参与上游拒答重试：开关要打开，且没开「仅 auto」
// 或者该请求是智能路由（auto）。锁定模型的请求在「仅 auto」下保持原有行为：
// 拒答照原样透传给客户端，不重试。
func RefusalRetryApplies(c *gin.Context) bool {
	if !operation_setting.UpstreamRefusalRetryEnabled {
		return false
	}
	if operation_setting.UpstreamRefusalRetryAutoOnly && !common.GetContextKeyBool(c, constant.ContextKeyAutoRouted) {
		return false
	}
	return true
}

func ProcessChannelError(c *gin.Context, channelError types.ChannelError, err *types.NewAPIError, relayInfo *relaycommon.RelayInfo) {
	if err == nil {
		return
	}
	// 调用方取消既不是渠道故障，也不是渠道恢复信号：失败计数和连续失败序列都保持不变。
	if err.GetErrorCode() == types.ErrorCodeClientCancelled || errors.Is(err, context.Canceled) {
		return
	}
	// 用户渠道限流在发送前拦下的请求没有到达上游：不计渠道失败，也不当作恢复信号。
	if IsUserChannelRPMError(err) {
		RecordRelayErrorLog(c, channelError.ChannelId, err, relayInfo)
		return
	}
	upstreamURLs := common.UpstreamAddresses(c)
	logger.LogError(c, common.LogText("channel error (channel #%d, status code: %d): %s", channelError.ChannelId, err.StatusCode, common.LocalLogPreview(err.MaskSensitiveErrorWithStatusCode(upstreamURLs...))))
	modelName := c.GetString("original_model")
	if modelName == "" {
		modelName = c.GetString("model")
	}
	reason := err.MaskSensitiveErrorWithStatusCode(upstreamURLs...)
	breakerEnabled := operation_setting.IsChannelModelCircuitBreakerEnabled()
	alertRuleMatched, alertRuleDisableReason := EvaluateChannelErrorAlertRules(
		channelError.ChannelId, channelError.ChannelName, modelName, err, reason,
		channelError.AutoBan,
	)
	modelCircuitMatched := breakerEnabled && channelError.AutoBan && modelName != "" && IsChannelModelFailureMatch(err)
	if alertRuleDisableReason == "" && modelCircuitMatched {
		if RecordChannelModelFailure(channelError.ChannelId, modelName) {
			gopool.Go(func() {
				DisableChannelModel(channelError.ChannelId, modelName, channelError.ChannelName, reason, err.UpstreamStatusCode(), channelError.AutoBan)
			})
		}
	}
	if alertRuleDisableReason != "" {
		gopool.Go(func() {
			DisableChannel(channelError, alertRuleDisableReason)
		})
	}
	if !modelCircuitMatched && !alertRuleMatched && ShouldDisableChannel(err) && channelError.AutoBan {
		gopool.Go(func() {
			DisableChannel(channelError, reason)
		})
	}
	if modelName != "" && !modelCircuitMatched {
		ResetChannelModelFailureConsecutive(channelError.ChannelId, modelName)
	}
	// Health checks pass no relay info and are not part of the channel's request failure rate.
	if relayInfo != nil && channelError.AutoBan && common.AutomaticDisableFailureRateEnabled && IsChannelFailureForHealth(err) {
		total, failures, reached := RecordChannelFailureRateResult(channelError.ChannelId, true)
		if reached {
			ClearChannelFailureRateCounters(channelError.ChannelId)
			reason := fmt.Sprintf("channel failure rate %d%% (%d/%d attempts within %d minutes) reached the %d%% gate",
				failures*100/total, failures, total, common.AutomaticDisableFailureRateWindowMinutes, channelFailureRateThreshold())
			if common.AutomaticDisableFailureRateMinAttempts > 0 {
				reason += fmt.Sprintf(" with at least %d attempts", common.AutomaticDisableFailureRateMinAttempts)
			}
			gopool.Go(func() {
				DisableChannel(channelError, reason)
			})
		}
	}

	RecordRelayErrorLog(c, channelError.ChannelId, err, relayInfo)
}

// RecordRelayErrorLog writes the error log of a failed relay request when
// error logs are on. channelId is 0 for a request that reached no channel.
func RecordRelayErrorLog(c *gin.Context, channelId int, err *types.NewAPIError, relayInfo *relaycommon.RelayInfo) {
	if !constant.ErrorLogEnabled || !types.IsRecordErrorLog(err) {
		return
	}
	userId := c.GetInt("id")
	tokenName := c.GetString("token_name")
	modelName := c.GetString("original_model")
	tokenId := c.GetInt("token_id")
	userGroup := c.GetString("group")
	other := model.NewLogOther()
	if c.Request != nil && c.Request.URL != nil {
		other.SetPublic("request_path", c.Request.URL.Path)
	}
	other.SetPublic("error_type", err.GetErrorType())
	other.SetPublic("error_code", err.GetErrorCode())
	other.SetPublic("status_code", err.StatusCode)
	AppendRelayLogAdminInfo(c, relayInfo, other)
	appendRequestPluginRecord(relayInfo, other)
	AppendResponseModelLogInfo(relayInfo, other)
	AppendTaskPluginContextAuditInfo(c, other)
	startTime := common.GetContextKeyTime(c, constant.ContextKeyRequestStartTime)
	if startTime.IsZero() {
		startTime = time.Now()
	}
	useTimeSeconds := int(time.Since(startTime).Seconds())
	model.RecordErrorLog(c, userId, channelId, modelName, tokenName, err.MaskSensitiveErrorWithStatusCode(common.UpstreamAddresses(c)...), tokenId, useTimeSeconds, common.GetContextKeyBool(c, constant.ContextKeyIsStream), userGroup, other)
}
