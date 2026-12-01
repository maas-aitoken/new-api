package service

import (
	"context"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setupChannelQuotaAlertTest reuses the resource pool alert fixture (options
// table, captured bot messages) and gives the test an empty channel quota
// alert setting and empty quota_data and channels tables.
func setupChannelQuotaAlertTest(t *testing.T) *[]weComGroupBotMessage {
	t.Helper()
	sent, _ := setupResourcePoolAlertTest(t)
	require.NoError(t, model.DB.AutoMigrate(&model.QuotaData{}))

	stored := config.GlobalConfig.Get("channel_quota_alert").(*operation_setting.ChannelQuotaAlertSetting)
	common.OptionMapRWMutex.Lock()
	previous := *stored
	*stored = operation_setting.ChannelQuotaAlertSetting{}
	common.OptionMapRWMutex.Unlock()
	t.Cleanup(func() {
		require.NoError(t, model.DB.Exec("DELETE FROM quota_data").Error)
		require.NoError(t, model.DB.Exec("DELETE FROM channels").Error)
		common.OptionMapRWMutex.Lock()
		*stored = previous
		common.OptionMapRWMutex.Unlock()
	})
	return sent
}

func seedChannelQuotaUsage(t *testing.T, channelID int, setting string, quota int, createdAt int64) {
	t.Helper()
	channel := &model.Channel{Id: channelID, Name: "ch-" + string(rune('a'+channelID)), Key: "k"}
	if setting != "" {
		channel.Setting = &setting
	}
	require.NoError(t, model.DB.Save(channel).Error)
	require.NoError(t, model.DB.Create(&model.QuotaData{ChannelID: channelID, Quota: quota, CreatedAt: createdAt}).Error)
}

func TestChannelQuotaAlertConfigRoundTrip(t *testing.T) {
	setupChannelQuotaAlertTest(t)

	require.Error(t, SaveChannelQuotaAlertConfig(ChannelQuotaAlertConfig{}), "a webhook is required")
	require.Error(t, SaveChannelQuotaAlertConfig(ChannelQuotaAlertConfig{WebhookURL: "https://example.com/hook"}))
	assert.False(t, ChannelQuotaAlertDue())

	require.NoError(t, SaveChannelQuotaAlertConfig(ChannelQuotaAlertConfig{WebhookURL: testWeComWebhook, Mentions: " @all "}))
	seedChannelQuotaUsage(t, 1, `{"quota_alert":{"hourly":{"enabled":true,"limit":100},"daily":{"limit":900}}}`, 40, time.Now().Unix())
	seedChannelQuotaUsage(t, 2, `{"quota_alert":{"daily":{"limit":900}}}`, 40, time.Now().Unix())
	got, err := GetChannelQuotaAlertConfig()
	require.NoError(t, err)
	assert.True(t, got.WebhookConfigured)
	assert.NotContains(t, got.WebhookURL, "bot-key-12345678")
	assert.Equal(t, "@all", got.Mentions)
	assert.Equal(t, []ChannelQuotaAlertChannel{{ID: 1, Name: "ch-b", HourlyLimit: 100, HourlyUsed: 40}}, got.Channels,
		"only switched-on periods count; channel 2 has none")
	assert.True(t, ChannelQuotaAlertDue())

	// Echoing the masked URL back keeps the stored one.
	got.Mentions = ""
	require.NoError(t, SaveChannelQuotaAlertConfig(got))
	assert.Equal(t, testWeComWebhook, operation_setting.GetChannelQuotaAlertSetting().WebhookURL)
	assert.Empty(t, operation_setting.GetChannelQuotaAlertSetting().Mentions)
}

func TestCheckChannelQuotaUsageNotifiesOncePerPeriod(t *testing.T) {
	sent := setupChannelQuotaAlertTest(t)
	require.NoError(t, SaveChannelQuotaAlertConfig(ChannelQuotaAlertConfig{WebhookURL: testWeComWebhook}))
	now := time.Now()
	periods := channelQuotaAlertPeriods(now)
	hour := periods[ChannelQuotaAlertKindHourly]
	earlierToday := periods[ChannelQuotaAlertKindDaily] < hour

	// Channel 1 watches the hour, channel 2 watches it with a higher limit,
	// channel 3 watches the day only, channel 4 watches nothing.
	seedChannelQuotaUsage(t, 1, `{"quota_alert":{"hourly":{"enabled":true,"limit":100}}}`, 150, hour)
	seedChannelQuotaUsage(t, 2, `{"quota_alert":{"hourly":{"enabled":true,"limit":500}}}`, 300, hour)
	seedChannelQuotaUsage(t, 3, `{"quota_alert":{"hourly":{"limit":1},"daily":{"enabled":true,"limit":1000}}}`, 50, hour)
	seedChannelQuotaUsage(t, 4, "", 99999, hour)
	if earlierToday {
		// Usage earlier today counts for the day but not for the hour.
		require.NoError(t, model.DB.Create(&model.QuotaData{ChannelID: 3, Quota: 5000, CreatedAt: hour - 3600}).Error)
	}
	// Yesterday's usage is never counted.
	require.NoError(t, model.DB.Create(&model.QuotaData{ChannelID: 2, Quota: 99999, CreatedAt: periods[ChannelQuotaAlertKindDaily] - 3600}).Error)

	summary, err := CheckChannelQuotaUsage(context.Background())
	require.NoError(t, err)
	exceeded := summary["exceeded"].([]operation_setting.ChannelQuotaAlertState)
	var keys []string
	for _, alert := range exceeded {
		keys = append(keys, alert.Kind+"/"+alert.ChannelName)
	}
	want := []string{"hourly/ch-b"}
	if earlierToday {
		want = append(want, "daily/ch-d")
	}
	assert.Equal(t, want, keys)
	require.Len(t, *sent, 1)
	assert.Contains(t, (*sent)[0].Text.Content, "渠道用量超额告警")
	assert.Contains(t, (*sent)[0].Text.Content, "ch-b（#1）本小时已用")
	got, err := GetChannelQuotaAlertConfig()
	require.NoError(t, err)
	assert.Len(t, got.Alerting, len(want))

	// Still over the limit in the same period: no second message.
	_, err = CheckChannelQuotaUsage(context.Background())
	require.NoError(t, err)
	assert.Len(t, *sent, 1)

	// A new limit is checked afresh: still over 120, so reported again.
	require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", 1).
		Update("setting", `{"quota_alert":{"hourly":{"enabled":true,"limit":120}}}`).Error)
	_, err = CheckChannelQuotaUsage(context.Background())
	require.NoError(t, err)
	require.Len(t, *sent, 2)
	assert.Contains(t, (*sent)[1].Text.Content, "ch-b（#1）")

	// Switching the check off drops the alert.
	require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", 1).Update("setting", `{}`).Error)
	summary, err = CheckChannelQuotaUsage(context.Background())
	require.NoError(t, err)
	assert.Equal(t, len(want)-1, summary["alerting"])
	assert.Len(t, *sent, 2)
}

func TestChannelSettingsValidateQuotaAlert(t *testing.T) {
	for setting, ok := range map[string]bool{
		`{"quota_alert":{"hourly":{"enabled":true,"limit":10},"daily":{}}}`: true,
		`{"quota_alert":{}}`:                                    true,
		`{"quota_alert":{"daily":{"limit":0}}}`:                 true,
		`{"quota_alert":{"daily":{"enabled":true}}}`:            false,
		`{"quota_alert":{"hourly":{"limit":-5}}}`:               false,
		`{"quota_alert":{"hourly":{"limit":9007199254740993}}}`: false,
	} {
		channel := &model.Channel{Setting: &setting}
		if ok {
			assert.NoError(t, channel.ValidateSettings(), setting)
		} else {
			assert.Error(t, channel.ValidateSettings(), setting)
		}
	}
}
