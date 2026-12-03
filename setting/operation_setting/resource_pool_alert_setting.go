package operation_setting

import (
	"maps"
	"slices"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/config"
)

const (
	// ResourcePoolAlertOptionPrefix prefixes every option key of this setting.
	ResourcePoolAlertOptionPrefix = "resource_pool_alert."

	DefaultResourcePoolAlertThreshold   = 80.0
	DefaultResourcePoolAlertNotifyStart = "09:00"
	DefaultResourcePoolAlertNotifyEnd   = "21:00"
	// DefaultResourcePoolClaudeRemaining is the default Claude threshold: a
	// channel group is reported once its remaining credits drop below it.
	DefaultResourcePoolClaudeRemaining = 2000.0
)

// resourcePoolAlertClaude matches model.ResourcePoolClaude, which this
// package cannot import.
const resourcePoolAlertClaude = "claude"

// ResourcePoolAlertRule is the water level threshold of one provider.
type ResourcePoolAlertRule struct {
	Enabled   bool    `json:"enabled"`
	Threshold float64 `json:"threshold"`
}

// ResourcePoolAlertState is one target that was reported as past its
// threshold and has not been reported as recovered yet. SourceId / Name are
// the channel. Claude targets are one account group of one channel: Group is
// the account group, and Remaining / Total / Accounts / Disabled its credits
// and accounts.
type ResourcePoolAlertState struct {
	Provider  string  `json:"provider"`
	Kind      string  `json:"kind"`
	SourceId  int64   `json:"source_id,omitempty"`
	Name      string  `json:"name"`
	Group     string  `json:"group,omitempty"`
	Level     float64 `json:"level"`
	Remaining float64 `json:"remaining,omitempty"`
	Total     float64 `json:"total,omitempty"`
	Accounts  int     `json:"accounts,omitempty"`
	Disabled  int     `json:"disabled,omitempty"`
	Since     int64   `json:"since"`
}

// ResourcePoolAlertSetting configures the hourly water level check of the
// resource pools and its WeCom group bot notifications. State is written by
// the check itself, not by the console.
type ResourcePoolAlertSetting struct {
	Enabled bool `json:"enabled"`
	// WebhookURL is the full WeCom group bot URL, key included.
	WebhookURL string `json:"webhook_url"`
	// Mentions lists mobile numbers, user IDs or @all, separated by commas.
	Mentions string `json:"mentions"`
	// NotifyStart / NotifyEnd bound the daily period ("HH:MM", server time
	// zone) in which the check runs. Equal values mean all day.
	NotifyStart string `json:"notify_start"`
	NotifyEnd   string `json:"notify_end"`
	// Rules holds the water level percentage of GPT / Gemini / Grok. The
	// Claude entry is not read: Claude uses ClaudeRemaining.
	Rules map[string]ResourcePoolAlertRule `json:"rules"`
	// ClaudeRemaining is the Claude threshold in credits: every account
	// group of every Claude channel is reported once its remaining credits
	// drop below it. Disabled accounts count as fully used.
	ClaudeRemaining float64                           `json:"claude_remaining"`
	State           map[string]ResourcePoolAlertState `json:"state"`
	// Muted lists the Claude channel groups the check skips. It is written
	// by the mute toggle, not by the configuration form.
	Muted []ResourcePoolAlertMute `json:"muted"`
}

// ResourcePoolAlertMute is one account group of one Claude channel whose
// notifications are switched off.
type ResourcePoolAlertMute struct {
	SourceId int64  `json:"source_id"`
	Group    string `json:"group"`
}

// IsMuted reports whether the group of the Claude channel is muted.
func (s ResourcePoolAlertSetting) IsMuted(sourceId int64, group string) bool {
	return slices.Contains(s.Muted, ResourcePoolAlertMute{SourceId: sourceId, Group: group})
}

var resourcePoolAlertSetting = ResourcePoolAlertSetting{
	NotifyStart: DefaultResourcePoolAlertNotifyStart,
	NotifyEnd:   DefaultResourcePoolAlertNotifyEnd,
	Rules:       map[string]ResourcePoolAlertRule{},
	State:       map[string]ResourcePoolAlertState{},
}

func init() {
	config.GlobalConfig.Register("resource_pool_alert", &resourcePoolAlertSetting)
}

// GetResourcePoolAlertSetting returns a copy of the setting. The option sync
// replaces the maps under OptionMapRWMutex, so the copy is taken under it.
func GetResourcePoolAlertSetting() ResourcePoolAlertSetting {
	common.OptionMapRWMutex.RLock()
	defer common.OptionMapRWMutex.RUnlock()
	setting := resourcePoolAlertSetting
	setting.Rules = maps.Clone(setting.Rules)
	setting.State = maps.Clone(setting.State)
	setting.Muted = slices.Clone(setting.Muted)
	if _, ok := ParseResourcePoolAlertClock(setting.NotifyStart); !ok {
		setting.NotifyStart = DefaultResourcePoolAlertNotifyStart
	}
	if _, ok := ParseResourcePoolAlertClock(setting.NotifyEnd); !ok {
		setting.NotifyEnd = DefaultResourcePoolAlertNotifyEnd
	}
	return setting
}

// Rule returns the provider's rule, with the default threshold when none or
// an invalid one is stored. Claude's threshold is ClaudeRemaining, in credits.
func (s ResourcePoolAlertSetting) Rule(provider string) ResourcePoolAlertRule {
	rule := s.Rules[provider]
	if provider == resourcePoolAlertClaude {
		rule.Threshold = s.ClaudeRemaining
		if rule.Threshold <= 0 {
			rule.Threshold = DefaultResourcePoolClaudeRemaining
		}
		return rule
	}
	if rule.Threshold <= 0 || rule.Threshold > 100 {
		rule.Threshold = DefaultResourcePoolAlertThreshold
	}
	return rule
}

// InNotifyWindow reports whether now falls in the daily notification period.
// Both ends are inclusive, and a start after the end crosses midnight.
func (s ResourcePoolAlertSetting) InNotifyWindow(now time.Time) bool {
	start, startOk := ParseResourcePoolAlertClock(s.NotifyStart)
	end, endOk := ParseResourcePoolAlertClock(s.NotifyEnd)
	if !startOk || !endOk || start == end {
		return true
	}
	minute := now.Hour()*60 + now.Minute()
	if start < end {
		return minute >= start && minute <= end
	}
	return minute >= start || minute <= end
}

// ParseResourcePoolAlertClock parses "HH:MM" into minutes since midnight.
func ParseResourcePoolAlertClock(value string) (int, bool) {
	at, err := time.Parse("15:04", value)
	if err != nil {
		return 0, false
	}
	return at.Hour()*60 + at.Minute(), true
}
