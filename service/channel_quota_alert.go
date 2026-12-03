package service

import (
	"context"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/setting/operation_setting"
)

const (
	ChannelQuotaAlertKindHourly = "hourly"
	ChannelQuotaAlertKindDaily  = "daily"
)

// ChannelQuotaAlertConfig is what the console reads and writes. WebhookURL is
// masked on the way out; an empty value on the way in keeps the stored one.
// Only WebhookURL and Mentions are written; the limits live in each channel.
type ChannelQuotaAlertConfig struct {
	WebhookURL        string `json:"webhook_url"`
	WebhookConfigured bool   `json:"webhook_configured"`
	Mentions          string `json:"mentions"`
	// Channels lists the channels with an hourly or daily alert switched on.
	Channels []ChannelQuotaAlertChannel `json:"channels"`
	// Alerting lists the channels reported as over a limit in the current
	// hour or day.
	Alerting []operation_setting.ChannelQuotaAlertState `json:"alerting"`
	// DataExportEnabled tells the console whether quota_data, the usage the
	// check reads, is being written at all.
	DataExportEnabled bool `json:"data_export_enabled"`
	// UTCOffset is the server time zone a day is counted in.
	UTCOffset string `json:"utc_offset"`
}

// ChannelQuotaAlertChannel is one channel with an alert switched on, with its
// usage in the current hour and day. A limit of 0 means that period is off.
type ChannelQuotaAlertChannel struct {
	ID          int    `json:"id"`
	Name        string `json:"name"`
	HourlyLimit int64  `json:"hourly_limit"`
	HourlyUsed  int64  `json:"hourly_used"`
	DailyLimit  int64  `json:"daily_limit"`
	DailyUsed   int64  `json:"daily_used"`
}

// channelQuotaAlertLimits returns the limit a channel set for every period,
// leaving out the periods it did not switch on.
func channelQuotaAlertLimits(alert *dto.ChannelQuotaAlert) map[string]int64 {
	limits := make(map[string]int64, 2)
	if alert == nil {
		return limits
	}
	for kind, limit := range map[string]*dto.ChannelQuotaAlertLimit{
		ChannelQuotaAlertKindHourly: alert.Hourly,
		ChannelQuotaAlertKindDaily:  alert.Daily,
	} {
		if limit != nil && limit.Enabled && limit.Limit > 0 {
			limits[kind] = limit.Limit
		}
	}
	return limits
}

// channelQuotaAlertWatch is a channel with at least one alert switched on.
type channelQuotaAlertWatch struct {
	name   string
	limits map[string]int64
}

// loadChannelQuotaAlertWatches returns the channels with an hourly or daily
// alert switched on. The LIKE only narrows the rows down; the setting is
// parsed to decide. It is parsed here instead of through GetSetting, which
// saves the channel back on a parse error while only id, name and setting
// were loaded; an unreadable setting counts as no alert.
func loadChannelQuotaAlertWatches() (map[int]channelQuotaAlertWatch, error) {
	var rows []*model.Channel
	err := model.DB.Select("id", "name", "setting").
		Where("setting LIKE ?", "%quota_alert%").
		Find(&rows).Error
	if err != nil {
		return nil, err
	}
	watches := make(map[int]channelQuotaAlertWatch, len(rows))
	for _, channel := range rows {
		if channel.Setting == nil {
			continue
		}
		var channelSetting dto.ChannelSettings
		if common.UnmarshalJsonStr(*channel.Setting, &channelSetting) != nil {
			continue
		}
		limits := channelQuotaAlertLimits(channelSetting.QuotaAlert)
		if len(limits) > 0 {
			watches[channel.Id] = channelQuotaAlertWatch{name: channel.Name, limits: limits}
		}
	}
	return watches, nil
}

// loadChannelQuotaAlertUsage returns every channel's quota usage since the
// start of each period that some watched channel checks.
func loadChannelQuotaAlertUsage(watches map[int]channelQuotaAlertWatch, periods map[string]int64) (map[string]map[int]int64, error) {
	usage := make(map[string]map[int]int64, 2)
	for _, watch := range watches {
		for kind := range watch.limits {
			if _, loaded := usage[kind]; loaded {
				continue
			}
			used, err := model.GetChannelsQuotaSince(periods[kind])
			if err != nil {
				return nil, err
			}
			usage[kind] = used
		}
	}
	return usage, nil
}

// GetChannelQuotaAlertConfig returns the stored configuration for the console,
// with the channels being watched and their current usage.
func GetChannelQuotaAlertConfig() (ChannelQuotaAlertConfig, error) {
	setting := operation_setting.GetChannelQuotaAlertSetting()
	now := time.Now()
	config := ChannelQuotaAlertConfig{
		WebhookURL:        MaskWeComGroupBotURL(setting.WebhookURL),
		WebhookConfigured: setting.WebhookURL != "",
		Mentions:          setting.Mentions,
		Channels:          []ChannelQuotaAlertChannel{},
		Alerting:          make([]operation_setting.ChannelQuotaAlertState, 0, len(setting.State)),
		DataExportEnabled: common.DataExportEnabled,
		UTCOffset:         now.Format("-07:00"),
	}
	periods := channelQuotaAlertPeriods(now)
	for _, key := range slices.Sorted(maps.Keys(setting.State)) {
		state := setting.State[key]
		if state.Period == periods[state.Kind] {
			config.Alerting = append(config.Alerting, state)
		}
	}
	watches, err := loadChannelQuotaAlertWatches()
	if err != nil {
		return config, err
	}
	usage, err := loadChannelQuotaAlertUsage(watches, periods)
	if err != nil {
		return config, err
	}
	for _, id := range slices.Sorted(maps.Keys(watches)) {
		watch := watches[id]
		config.Channels = append(config.Channels, ChannelQuotaAlertChannel{
			ID:          id,
			Name:        watch.name,
			HourlyLimit: watch.limits[ChannelQuotaAlertKindHourly],
			HourlyUsed:  usage[ChannelQuotaAlertKindHourly][id],
			DailyLimit:  watch.limits[ChannelQuotaAlertKindDaily],
			DailyUsed:   usage[ChannelQuotaAlertKindDaily][id],
		})
	}
	return config, nil
}

// resolveChannelQuotaAlertWebhook returns the URL to use for a request: the
// submitted one, or the stored one when the console left the field empty or
// echoed the mask back.
func resolveChannelQuotaAlertWebhook(submitted string) (string, error) {
	submitted = strings.TrimSpace(submitted)
	if submitted == "" || strings.Contains(submitted, "key=****") {
		return operation_setting.GetChannelQuotaAlertSetting().WebhookURL, nil
	}
	if ValidateWeComGroupBotURL(submitted) != nil {
		return "", common.NewMessage("Enter a valid WeCom group bot webhook URL")
	}
	return submitted, nil
}

// SaveChannelQuotaAlertConfig validates and stores the webhook and mentions.
func SaveChannelQuotaAlertConfig(config ChannelQuotaAlertConfig) error {
	webhookURL, err := resolveChannelQuotaAlertWebhook(config.WebhookURL)
	if err != nil {
		return err
	}
	if webhookURL == "" {
		return common.NewMessage("Set the webhook URL before enabling alerts")
	}
	mentions := strings.TrimSpace(config.Mentions)
	if len(mentions) > resourcePoolAlertMaxMention {
		return common.NewMessage("Value is too large")
	}
	prefix := operation_setting.ChannelQuotaAlertOptionPrefix
	return model.UpdateOptionsBulk(map[string]string{
		prefix + "webhook_url": webhookURL,
		prefix + "mentions":    mentions,
	})
}

// SendChannelQuotaAlertTest posts a test message so the administrator can
// verify the webhook before relying on it. An empty URL uses the stored one.
func SendChannelQuotaAlertTest(ctx context.Context, submittedURL string, mentions string) error {
	webhookURL, err := resolveChannelQuotaAlertWebhook(submittedURL)
	if err != nil {
		return err
	}
	if webhookURL == "" {
		return common.NewMessage("Set the webhook URL before enabling alerts")
	}
	content := i18n.Translate("", i18n.MsgChannelQuotaAlertTest, map[string]any{"Site": common.SystemName})
	return SendWeComGroupBotText(ctx, webhookURL, content, mentions)
}

// ChannelQuotaAlertDue reports whether the check should run: a webhook is set
// and quota_data is being written. Whether any channel is watched is only
// known after reading the channels, which the check itself does.
func ChannelQuotaAlertDue() bool {
	return operation_setting.GetChannelQuotaAlertSetting().WebhookURL != "" && common.DataExportEnabled
}

// ChannelQuotaAlertInterval follows the quota_data flush interval: checking
// more often would only read the same numbers again.
func ChannelQuotaAlertInterval() time.Duration {
	return time.Duration(max(common.DataExportInterval, 1)) * time.Minute
}

// channelQuotaAlertPeriods returns the start of the current hour and day. The
// day starts at local midnight, rounded down to the hour quota_data buckets
// by (they are aligned to whole hours since the Unix epoch).
func channelQuotaAlertPeriods(now time.Time) map[string]int64 {
	hour := now.Unix() - now.Unix()%3600
	midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).Unix()
	return map[string]int64{
		ChannelQuotaAlertKindHourly: hour,
		ChannelQuotaAlertKindDaily:  midnight - midnight%3600,
	}
}

// CheckChannelQuotaUsage compares the quota every watched channel used in the
// current hour and day with its own limit and notifies the WeCom group bot
// about the channels that went over it. A channel is reported once per period
// and limit. The alert state is saved only after the notification went out,
// so a failed send is retried by the next check.
func CheckChannelQuotaUsage(ctx context.Context) (map[string]any, error) {
	setting := operation_setting.GetChannelQuotaAlertSetting()
	now := time.Now()
	periods := channelQuotaAlertPeriods(now)
	watches, err := loadChannelQuotaAlertWatches()
	if err != nil {
		return nil, err
	}
	usage, err := loadChannelQuotaAlertUsage(watches, periods)
	if err != nil {
		return nil, err
	}

	state := setting.State
	if state == nil {
		state = make(map[string]operation_setting.ChannelQuotaAlertState)
	}
	changed := false
	// An alert is done with once its period is over, or the channel switched
	// that check off, was deleted or changed its limit (a new limit is
	// checked afresh).
	for key, alert := range state {
		if alert.Period != periods[alert.Kind] || watches[alert.ChannelID].limits[alert.Kind] != alert.Limit {
			delete(state, key)
			changed = true
		}
	}

	var exceeded []operation_setting.ChannelQuotaAlertState
	for _, kind := range []string{ChannelQuotaAlertKindHourly, ChannelQuotaAlertKindDaily} {
		for _, id := range slices.Sorted(maps.Keys(watches)) {
			watch := watches[id]
			limit := watch.limits[kind]
			used := usage[kind][id]
			key := kind + "/" + strconv.Itoa(id)
			if limit <= 0 || used <= limit {
				continue
			}
			if _, alerting := state[key]; alerting {
				continue
			}
			alert := operation_setting.ChannelQuotaAlertState{
				Kind:        kind,
				ChannelID:   id,
				ChannelName: watch.name,
				Used:        used,
				Limit:       limit,
				Period:      periods[kind],
				Since:       now.Unix(),
			}
			state[key] = alert
			exceeded = append(exceeded, alert)
		}
	}

	summary := map[string]any{
		"channels": len(watches),
		"alerting": len(state),
		"exceeded": exceeded,
	}
	for _, content := range channelQuotaAlertMessages(exceeded, now) {
		if err := SendWeComGroupBotText(ctx, setting.WebhookURL, content, setting.Mentions); err != nil {
			return summary, err
		}
	}
	if len(exceeded) == 0 && !changed {
		return summary, nil
	}
	stateJSON, err := common.Marshal(state)
	if err != nil {
		return summary, err
	}
	return summary, model.UpdateOption(operation_setting.ChannelQuotaAlertOptionPrefix+"state", string(stateJSON))
}

// channelQuotaAlertMessages renders the notification, split so that every
// message stays within the WeCom text limit. No channel over its limit means
// no message.
func channelQuotaAlertMessages(exceeded []operation_setting.ChannelQuotaAlertState, now time.Time) []string {
	if len(exceeded) == 0 {
		return nil
	}
	header := i18n.Translate("", i18n.MsgChannelQuotaAlertHeader, map[string]any{
		"Site": common.SystemName,
		"Time": now.Format(time.DateTime),
	})
	messages := []string{header}
	for _, alert := range exceeded {
		key := i18n.MsgChannelQuotaAlertHourly
		if alert.Kind == ChannelQuotaAlertKindDaily {
			key = i18n.MsgChannelQuotaAlertDaily
		}
		text := i18n.Translate("", key, map[string]any{
			"Name":  alert.ChannelName,
			"Id":    alert.ChannelID,
			"Used":  quotaAmountText(alert.Used),
			"Limit": quotaAmountText(alert.Limit),
		})
		last := len(messages) - 1
		if len(messages[last])+1+len(text) > weComGroupBotTextLimit && messages[last] != header {
			messages = append(messages, header)
			last++
		}
		messages[last] += "\n" + text
	}
	return messages
}
