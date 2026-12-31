package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
)

type channelErrorAlertRecoverySummary struct {
	Tested    int `json:"tested"`
	Succeeded int `json:"succeeded"`
	Failed    int `json:"failed"`
	Recovered int `json:"recovered"`
}

// channelAlertRecoveryProbe tests one channel and reports whether it answered
// successfully, with the failure reason otherwise.
type channelAlertRecoveryProbe func(ctx context.Context, channel *model.Channel) (bool, string)

// runChannelErrorAlertRecoveryTask probes the channels alert rules disabled
// and re-enables a channel after enough consecutive successful probes. Only a
// single-key channel whose current status reason was written by an alert rule
// is probed; channels disabled for other causes keep the recovery that owns
// them. Probe results are stored as rule events, which carry the consecutive
// success count from one run to the next.
func runChannelErrorAlertRecoveryTask(ctx context.Context, probe channelAlertRecoveryProbe, report func(processed, total int)) (channelErrorAlertRecoverySummary, error) {
	summary := channelErrorAlertRecoverySummary{}
	setting := operation_setting.GetMonitorSetting()
	if !setting.ChannelErrorAlertRulesEnabled || !setting.ChannelErrorAlertRecoveryEnabled {
		return summary, nil
	}
	channels, err := model.GetAutoDisabledChannels()
	if err != nil {
		return summary, err
	}
	now := common.GetTimestamp()
	delay := int64(max(setting.ChannelErrorAlertRecoveryDelayMinutes, 0)) * 60
	interval := int64(max(setting.ChannelErrorAlertRecoveryIntervalMinutes, 1)) * 60
	threshold := max(setting.ChannelErrorAlertRecoverySuccessThreshold, 1)

	due := make([]*model.Channel, 0)
	previousSuccesses := make(map[int]int)
	for _, channel := range channels {
		if channel.ChannelInfo.IsMultiKey {
			continue
		}
		info := channel.GetOtherInfo()
		reason, _ := info["status_reason"].(string)
		if !strings.HasPrefix(reason, service.ChannelErrorAlertRuleDisableReasonPrefix) {
			continue
		}
		// other_info is decoded from JSON, so the timestamp arrives as float64.
		disabledAt := int64(0)
		if value, ok := info["status_time"].(float64); ok {
			disabledAt = int64(value)
		}
		if now-disabledAt < delay {
			continue
		}
		latest, err := model.GetLatestChannelRuleEvent(channel.Id)
		if err != nil {
			return summary, err
		}
		probedSinceDisable := latest != nil && latest.CreatedAt >= disabledAt &&
			(latest.Event == model.ChannelModelEventRuleProbeSuccess || latest.Event == model.ChannelModelEventRuleProbeFailed)
		if probedSinceDisable && now-latest.CreatedAt < interval {
			continue
		}
		if probedSinceDisable && latest.Event == model.ChannelModelEventRuleProbeSuccess {
			previousSuccesses[channel.Id] = latest.SuccessCount
		}
		due = append(due, channel)
	}
	if report != nil {
		report(0, len(due))
	}

	for i, channel := range due {
		if ctx.Err() != nil {
			break
		}
		succeeded, failureReason := probe(ctx, channel)
		if ctx.Err() != nil {
			break
		}
		summary.Tested++
		event := model.ChannelModelEvent{ChannelId: channel.Id, ChannelName: channel.Name, Model: "-"}
		if succeeded {
			summary.Succeeded++
			event.Event = model.ChannelModelEventRuleProbeSuccess
			event.SuccessCount = previousSuccesses[channel.Id] + 1
		} else {
			summary.Failed++
			event.Event = model.ChannelModelEventRuleProbeFailed
			event.Reason = failureReason
		}
		if err := model.RecordChannelModelEvent(&event); err != nil {
			common.SysError("failed to record channel error alert recovery probe event: " + err.Error())
		}
		if succeeded && event.SuccessCount >= threshold {
			recoverChannelDisabledByAlertRule(channel, event.SuccessCount)
			summary.Recovered++
		}
		if report != nil {
			report(i+1, len(due))
		}
	}
	return summary, nil
}

func recoverChannelDisabledByAlertRule(channel *model.Channel, successCount int) {
	service.EnableChannel(channel.Id, "", channel.Name)
	// Stale window counts would disable the channel again on its first error.
	if err := service.ClearChannelErrorAlertRuleStatesByChannelIDs([]int{channel.Id}); err != nil {
		common.SysError("failed to clear channel error alert rule state after recovery: " + err.Error())
	}
	common.SysLog(common.LogText("channel %q (#%d) disabled by an alert rule recovered after %d successful probes", channel.Name, channel.Id, successCount))
	if err := model.RecordChannelModelEvent(&model.ChannelModelEvent{
		ChannelId: channel.Id, ChannelName: channel.Name, Model: "-",
		Event: model.ChannelModelEventRuleChannelRecovered, SuccessCount: successCount,
	}); err != nil {
		common.SysError("failed to record channel error alert recovery event: " + err.Error())
	}
	content := fmt.Sprintf(
		"[渠道恢复]\n站点：%s\n渠道：%s (#%d)\n连续成功次数：%d\n时间：%s",
		common.SystemName, channel.Name, channel.Id, successCount, time.Now().Format(time.DateTime),
	)
	if err := service.NotifyChannelErrorAlertWeComBot(content); err != nil {
		common.SysError("failed to send channel error alert recovery WeCom notification: " + err.Error())
	}
}

// probeChannelForAlertRecovery sends one automatic channel test request.
func probeChannelForAlertRecovery(ctx context.Context, channel *model.Channel) (bool, string) {
	testModel := channelHealthCheckModel(channel)
	if testModel == "" {
		return false, "no model to probe"
	}
	testUserID, err := resolveChannelTestUserID(nil)
	if err != nil {
		return false, err.Error()
	}
	result := testChannel(ctx, channel, testUserID, testModel, "", shouldUseStreamForAutomaticChannelTest(channel))
	if result.localErr != nil {
		return false, result.localErr.Error()
	}
	if result.newAPIError != nil {
		return false, result.newAPIError.ErrorWithStatusCode()
	}
	return true, ""
}
