package operation_setting

import (
	"maps"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/config"
)

// ChannelQuotaAlertOptionPrefix prefixes every option key of this setting.
const ChannelQuotaAlertOptionPrefix = "channel_quota_alert."

// ChannelQuotaAlertState is one channel that was reported as over its limit in
// the current hour or day. Period is the start of that hour or day (Unix
// seconds); the channel is reported again only in a later period.
type ChannelQuotaAlertState struct {
	Kind        string `json:"kind"`
	ChannelID   int    `json:"channel_id"`
	ChannelName string `json:"channel_name"`
	Used        int64  `json:"used"`
	Limit       int64  `json:"limit"`
	Period      int64  `json:"period"`
	Since       int64  `json:"since"`
}

// ChannelQuotaAlertSetting is the WeCom group bot every channel quota alert
// goes to. Whether a channel is checked and its hourly and daily limits are
// set per channel in channel.setting.quota_alert. State is written by the
// check itself, not by the console.
type ChannelQuotaAlertSetting struct {
	// WebhookURL is the full WeCom group bot URL, key included.
	WebhookURL string `json:"webhook_url"`
	// Mentions lists mobile numbers, user IDs or @all, separated by |.
	Mentions string                            `json:"mentions"`
	State    map[string]ChannelQuotaAlertState `json:"state"`
}

var channelQuotaAlertSetting = ChannelQuotaAlertSetting{
	State: map[string]ChannelQuotaAlertState{},
}

func init() {
	config.GlobalConfig.Register("channel_quota_alert", &channelQuotaAlertSetting)
}

// GetChannelQuotaAlertSetting returns a copy of the setting. The option sync
// replaces the map under OptionMapRWMutex, so the copy is taken under it.
func GetChannelQuotaAlertSetting() ChannelQuotaAlertSetting {
	common.OptionMapRWMutex.RLock()
	defer common.OptionMapRWMutex.RUnlock()
	setting := channelQuotaAlertSetting
	setting.State = maps.Clone(setting.State)
	return setting
}
