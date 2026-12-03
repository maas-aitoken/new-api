package service

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/operation_setting"
)

const (
	resourcePoolAlertKindSource = "source"
	// resourcePoolAlertKindGroup is one account group of one Claude channel.
	resourcePoolAlertKindGroup  = "group"
	resourcePoolAlertMaxMention = 512
	// resourcePoolAlertMaxRemaining bounds the Claude remaining credits threshold.
	resourcePoolAlertMaxRemaining = 1e9
)

var resourcePoolAlertProviderLabels = map[string]string{
	model.ResourcePoolClaude: "Claude",
	model.ResourcePoolGPT:    "GPT",
	model.ResourcePoolGemini: "Gemini",
	model.ResourcePoolGrok:   "Grok",
}

// ResourcePoolAlertConfig is what the console reads and writes. WebhookURL is
// masked on the way out; an empty value on the way in keeps the stored one.
// Rules["claude"].Threshold is the Claude remaining credits threshold; the
// other providers' thresholds are water level percentages.
type ResourcePoolAlertConfig struct {
	Enabled           bool                                               `json:"enabled"`
	WebhookURL        string                                             `json:"webhook_url"`
	WebhookConfigured bool                                               `json:"webhook_configured"`
	Mentions          string                                             `json:"mentions"`
	NotifyStart       string                                             `json:"notify_start"`
	NotifyEnd         string                                             `json:"notify_end"`
	Rules             map[string]operation_setting.ResourcePoolAlertRule `json:"rules"`
	// Muted lists the Claude channel groups whose notifications are off.
	// Read only here: SetResourcePoolAlertMute changes it.
	Muted []operation_setting.ResourcePoolAlertMute `json:"muted"`
	// Alerting lists the targets currently reported as past their threshold.
	Alerting []operation_setting.ResourcePoolAlertState `json:"alerting"`
	// UTCOffset is the server time zone the notification period is read in.
	UTCOffset string `json:"utc_offset"`
}

// GetResourcePoolAlertConfig returns the stored configuration for the console.
func GetResourcePoolAlertConfig() ResourcePoolAlertConfig {
	setting := operation_setting.GetResourcePoolAlertSetting()
	config := ResourcePoolAlertConfig{
		Enabled:           setting.Enabled,
		WebhookURL:        MaskWeComGroupBotURL(setting.WebhookURL),
		WebhookConfigured: setting.WebhookURL != "",
		Mentions:          setting.Mentions,
		NotifyStart:       setting.NotifyStart,
		NotifyEnd:         setting.NotifyEnd,
		Rules:             make(map[string]operation_setting.ResourcePoolAlertRule, len(model.ResourcePoolProviders)),
		Muted:             append([]operation_setting.ResourcePoolAlertMute{}, setting.Muted...),
		Alerting:          make([]operation_setting.ResourcePoolAlertState, 0, len(setting.State)),
		UTCOffset:         time.Now().Format("-07:00"),
	}
	for _, provider := range model.ResourcePoolProviders {
		config.Rules[provider] = setting.Rule(provider)
	}
	for _, key := range slices.Sorted(maps.Keys(setting.State)) {
		config.Alerting = append(config.Alerting, setting.State[key])
	}
	return config
}

// resolveResourcePoolAlertWebhook returns the URL to use for a request: the
// submitted one, or the stored one when the console left the field empty or
// echoed the mask back.
func resolveResourcePoolAlertWebhook(submitted string) (string, error) {
	submitted = strings.TrimSpace(submitted)
	if submitted == "" || strings.Contains(submitted, "key=****") {
		return operation_setting.GetResourcePoolAlertSetting().WebhookURL, nil
	}
	if ValidateWeComGroupBotURL(submitted) != nil {
		return "", common.NewMessage("Enter a valid WeCom group bot webhook URL")
	}
	return submitted, nil
}

// SaveResourcePoolAlertConfig validates and stores the configuration. While
// alerts stay on, the alert state is left alone and the next check reconciles
// it with the new rules. Turning alerts off clears it, so turning them back on
// reports every target that is above its threshold at that point.
func SaveResourcePoolAlertConfig(config ResourcePoolAlertConfig) error {
	webhookURL, err := resolveResourcePoolAlertWebhook(config.WebhookURL)
	if err != nil {
		return err
	}
	if config.Enabled && webhookURL == "" {
		return common.NewMessage("Set the webhook URL before enabling alerts")
	}
	for _, clock := range []string{config.NotifyStart, config.NotifyEnd} {
		if _, ok := operation_setting.ParseResourcePoolAlertClock(clock); !ok {
			return common.NewMessage("Enter a time in HH:MM format")
		}
	}
	mentions := strings.TrimSpace(config.Mentions)
	if len(mentions) > resourcePoolAlertMaxMention {
		return common.NewMessage("Value is too large")
	}
	rules := make(map[string]operation_setting.ResourcePoolAlertRule, len(model.ResourcePoolProviders))
	for _, provider := range model.ResourcePoolProviders {
		rule, ok := config.Rules[provider]
		if !ok {
			rule = operation_setting.GetResourcePoolAlertSetting().Rule(provider)
		}
		if provider == model.ResourcePoolClaude {
			if rule.Threshold <= 0 || rule.Threshold > resourcePoolAlertMaxRemaining {
				return common.NewMessage("Enter a remaining credits threshold greater than 0")
			}
		} else if rule.Threshold <= 0 || rule.Threshold > 100 {
			return common.NewMessage("Enter a percentage between 0 and 100")
		}
		rules[provider] = rule
	}
	claudeRemaining := rules[model.ResourcePoolClaude].Threshold
	rulesJSON, err := common.Marshal(rules)
	if err != nil {
		return err
	}
	prefix := operation_setting.ResourcePoolAlertOptionPrefix
	values := map[string]string{
		prefix + "enabled":          strconv.FormatBool(config.Enabled),
		prefix + "webhook_url":      webhookURL,
		prefix + "mentions":         mentions,
		prefix + "notify_start":     config.NotifyStart,
		prefix + "notify_end":       config.NotifyEnd,
		prefix + "rules":            string(rulesJSON),
		prefix + "claude_remaining": strconv.FormatFloat(claudeRemaining, 'f', -1, 64),
	}
	if !config.Enabled {
		values[prefix+"state"] = "{}"
	}
	return model.UpdateOptionsBulk(values)
}

// SetResourcePoolAlertMute switches the notifications of one account group of
// one Claude channel off or on. Muting also forgets the group's alert, so it
// leaves the alerting list at once and sends no recovery notice; unmuting
// lets the next check report it again if it is still below the threshold.
func SetResourcePoolAlertMute(sourceId int64, group string, muted bool) error {
	group = strings.TrimSpace(group)
	if sourceId <= 0 || len(group) > resourcePoolAlertMaxMention {
		return common.NewMessage("Invalid parameters")
	}
	setting := operation_setting.GetResourcePoolAlertSetting()
	target := operation_setting.ResourcePoolAlertMute{SourceId: sourceId, Group: group}
	list := slices.DeleteFunc(setting.Muted, func(item operation_setting.ResourcePoolAlertMute) bool {
		return item == target
	})
	if muted {
		// A source that no longer exists can still be unmuted, but not muted.
		source, err := model.GetResourcePoolSourceById(sourceId)
		if err != nil {
			return err
		}
		if source == nil || source.Provider != model.ResourcePoolClaude {
			return common.NewMessage("Invalid parameters")
		}
		list = append(list, target)
	}
	slices.SortFunc(list, func(a, b operation_setting.ResourcePoolAlertMute) int {
		return cmp.Or(cmp.Compare(a.SourceId, b.SourceId), cmp.Compare(a.Group, b.Group))
	})
	mutedJSON, err := common.Marshal(list)
	if err != nil {
		return err
	}
	prefix := operation_setting.ResourcePoolAlertOptionPrefix
	values := map[string]string{prefix + "muted": string(mutedJSON)}
	key := resourcePoolAlertKey(model.ResourcePoolClaude, resourcePoolAlertKindGroup, strconv.FormatInt(sourceId, 10)+"/"+group)
	if _, alerting := setting.State[key]; muted && alerting {
		delete(setting.State, key)
		stateJSON, err := common.Marshal(setting.State)
		if err != nil {
			return err
		}
		values[prefix+"state"] = string(stateJSON)
	}
	return model.UpdateOptionsBulk(values)
}

// SendResourcePoolAlertTest posts a test message so the administrator can
// verify the webhook before relying on it. An empty URL uses the stored one.
func SendResourcePoolAlertTest(ctx context.Context, submittedURL string, mentions string) error {
	webhookURL, err := resolveResourcePoolAlertWebhook(submittedURL)
	if err != nil {
		return err
	}
	if webhookURL == "" {
		return common.NewMessage("Set the webhook URL before enabling alerts")
	}
	content := i18n.Translate("", i18n.MsgResourcePoolAlertTest, map[string]any{"Site": common.SystemName})
	return SendWeComGroupBotText(ctx, webhookURL, content, mentions)
}

// ResourcePoolAlertDue reports whether the hourly check should run at now:
// alerts are on, a webhook and at least one provider rule are set, and now is
// inside the notification period. Nothing is checked outside the period, so
// a level that crossed its threshold overnight is reported by the first check
// of the next period if it still holds.
func ResourcePoolAlertDue(now time.Time) bool {
	setting := operation_setting.GetResourcePoolAlertSetting()
	if !setting.Enabled || setting.WebhookURL == "" || !setting.InNotifyWindow(now) {
		return false
	}
	return slices.ContainsFunc(model.ResourcePoolProviders, func(provider string) bool {
		return setting.Rule(provider).Enabled
	})
}

// ResourcePoolAlertInterval makes the check due once per wall-clock hour: the
// scheduler runs a task when its last run is older than the interval, and the
// time elapsed in the current hour makes that "the last run was before this
// hour began". A restart or a failed poll therefore does not shift later runs.
func ResourcePoolAlertInterval(now time.Time) time.Duration {
	return time.Duration(now.Minute())*time.Minute + time.Duration(now.Second()+1)*time.Second
}

func resourcePoolAlertKey(provider string, kind string, id string) string {
	return provider + "/" + kind + "/" + id
}

// resourcePoolLevel is the water level of one window pool (GPT / Gemini /
// Grok) source, 0–100: the average 7d usage of the accounts whose numbers are
// current. ok is false when no account reports usage.
func resourcePoolLevel(accounts []*model.ResourcePoolAccount, now time.Time) (level float64, ok bool) {
	sum, live := 0.0, 0
	for _, account := range accounts {
		view := capacityAccountOf(account, true)
		stale := view.status == "error" || view.status == "unauthorized" || view.status == "banned"
		if !view.enabled || stale || view.windowExpired(now) {
			continue
		}
		sum += view.used
		live++
	}
	if live == 0 {
		return 0, false
	}
	return sum / float64(live), true
}

// resourcePoolWaterLevels lists the targets of one provider that report a
// level. GPT / Gemini / Grok have one target per source that polled
// successfully, judged by water level. Claude has one target per account
// group of every source that polled successfully, judged by remaining
// credits: the unused credits of its enabled accounts. A disabled account has
// used up its quota, so it adds its limit to the total and nothing to the
// remaining credits. unknown reports whether a target that is missing from
// the result is missing because its source could not be polled (as opposed to
// the target being gone, having no accounts left or no longer being
// monitored).
func resourcePoolWaterLevels(provider string, result *ResourcePoolResult, now time.Time) (
	levels map[string]operation_setting.ResourcePoolAlertState,
	unknown func(key string, state operation_setting.ResourcePoolAlertState) bool,
) {
	bySource := make(map[int64][]*model.ResourcePoolAccount)
	for _, account := range result.Accounts {
		bySource[account.SourceId] = append(bySource[account.SourceId], account)
	}

	levels = make(map[string]operation_setting.ResourcePoolAlertState)
	failed := make(map[int64]bool)
	for _, source := range result.Sources {
		if source.Status == "failed" {
			failed[source.SourceId] = true
		}
		if source.Status != "success" {
			continue
		}
		sourceId := strconv.FormatInt(source.SourceId, 10)
		name := cmp.Or(source.SourceName, source.SourceEndpoint)
		if provider != model.ResourcePoolClaude {
			if level, ok := resourcePoolLevel(bySource[source.SourceId], now); ok {
				levels[resourcePoolAlertKey(provider, resourcePoolAlertKindSource, sourceId)] = operation_setting.ResourcePoolAlertState{
					Provider: provider,
					Kind:     resourcePoolAlertKindSource,
					SourceId: source.SourceId,
					Name:     name,
					Level:    level,
				}
			}
			continue
		}
		for _, account := range bySource[source.SourceId] {
			group := resourcePoolAccountGroup(account, account.SourceGroup)
			key := resourcePoolAlertKey(provider, resourcePoolAlertKindGroup, sourceId+"/"+group)
			target, ok := levels[key]
			if !ok {
				target = operation_setting.ResourcePoolAlertState{
					Provider: provider,
					Kind:     resourcePoolAlertKindGroup,
					SourceId: source.SourceId,
					Name:     name,
					Group:    group,
				}
			}
			limit := max(account.UsageLimit, 0)
			target.Total += limit
			target.Accounts++
			if account.Enabled {
				target.Remaining += max(limit-max(account.UsageCurrent, 0), 0)
			} else {
				target.Disabled++
			}
			levels[key] = target
		}
	}
	for key, target := range levels {
		if target.Kind != resourcePoolAlertKindGroup {
			continue
		}
		// A group whose accounts report no limit has nothing to judge.
		if target.Total <= 0 {
			delete(levels, key)
			continue
		}
		target.Level = min(max((target.Total-target.Remaining)/target.Total*100, 0), 100)
		levels[key] = target
	}
	unknown = func(key string, state operation_setting.ResourcePoolAlertState) bool {
		return failed[state.SourceId]
	}
	return levels, unknown
}

// resourcePoolAlertBreached reports whether a target is past its provider's
// threshold: Claude groups below the remaining credits, the window pools at
// or above the water level.
func resourcePoolAlertBreached(target operation_setting.ResourcePoolAlertState, threshold float64) bool {
	if target.Provider == model.ResourcePoolClaude {
		return target.Remaining < threshold
	}
	return target.Level >= threshold
}

// resourcePoolAlertChange is one target that crossed its threshold.
type resourcePoolAlertChange struct {
	operation_setting.ResourcePoolAlertState
	Threshold float64 `json:"threshold"`
}

// CheckResourcePoolWaterLevels compares every monitored target with its
// provider's threshold and notifies the WeCom group bot about the targets
// that went past it and the ones that came back. A target stays silent while
// it remains past the threshold. The alert state is saved only after the
// notification went out, so a failed send is retried by the next check.
func CheckResourcePoolWaterLevels(ctx context.Context) (map[string]any, error) {
	setting := operation_setting.GetResourcePoolAlertSetting()
	now := time.Now()
	state := setting.State
	if state == nil {
		state = make(map[string]operation_setting.ResourcePoolAlertState)
	}
	var exceeded, recovered []resourcePoolAlertChange
	var failedProviders []string
	checked, dropped, refreshed := 0, 0, 0

	for _, provider := range model.ResourcePoolProviders {
		rule := setting.Rule(provider)
		var levels map[string]operation_setting.ResourcePoolAlertState
		unknown := func(string, operation_setting.ResourcePoolAlertState) bool { return false }
		if rule.Enabled {
			result, err := GetResourcePoolUsage(provider, true)
			if err != nil {
				// Without a poll nothing is known; keep the provider's state.
				failedProviders = append(failedProviders, provider)
				continue
			}
			levels, unknown = resourcePoolWaterLevels(provider, result, now)
		}
		// A muted group is not judged; the loop below drops its alert
		// without a recovery notice.
		maps.DeleteFunc(levels, func(_ string, target operation_setting.ResourcePoolAlertState) bool {
			return target.Kind == resourcePoolAlertKindGroup && setting.IsMuted(target.SourceId, strings.TrimSpace(target.Group))
		})
		checked += len(levels)
		for _, key := range slices.Sorted(maps.Keys(levels)) {
			target := levels[key]
			previous, alerting := state[key]
			breached := resourcePoolAlertBreached(target, rule.Threshold)
			switch {
			case breached && !alerting:
				target.Since = now.Unix()
				state[key] = target
				exceeded = append(exceeded, resourcePoolAlertChange{target, rule.Threshold})
			case breached:
				// Still past the threshold: no notice, but the console shows
				// the latest numbers.
				target.Since = previous.Since
				if target != previous {
					state[key] = target
					refreshed++
				}
			case alerting:
				delete(state, key)
				recovered = append(recovered, resourcePoolAlertChange{target, rule.Threshold})
			}
		}
		// A target that is gone (source removed or disabled, group emptied,
		// rule switched off, or stored by an older version) is dropped without
		// a recovery notice; one whose source could not be polled is kept.
		for key, target := range state {
			if _, ok := levels[key]; ok || target.Provider != provider || unknown(key, target) {
				continue
			}
			delete(state, key)
			dropped++
		}
	}

	summary := map[string]any{
		"checked":   checked,
		"alerting":  len(state),
		"exceeded":  exceeded,
		"recovered": recovered,
	}
	if len(failedProviders) > 0 {
		summary["failed_providers"] = failedProviders
	}
	if len(exceeded)+len(recovered) > 0 {
		for _, content := range resourcePoolAlertMessages(exceeded, recovered, now) {
			if err := SendWeComGroupBotText(ctx, setting.WebhookURL, content, setting.Mentions); err != nil {
				return summary, err
			}
		}
	}
	if len(exceeded)+len(recovered)+dropped+refreshed > 0 {
		stateJSON, err := common.Marshal(state)
		if err != nil {
			return summary, err
		}
		if err := model.UpdateOption(operation_setting.ResourcePoolAlertOptionPrefix+"state", string(stateJSON)); err != nil {
			return summary, err
		}
	}
	return summary, nil
}

// resourcePoolAlertMessages renders the notification, split so that every
// message stays within the WeCom text limit.
func resourcePoolAlertMessages(exceeded []resourcePoolAlertChange, recovered []resourcePoolAlertChange, now time.Time) []string {
	header := i18n.Translate("", i18n.MsgResourcePoolAlertHeader, map[string]any{
		"Site": common.SystemName,
		"Time": now.Format(time.DateTime),
	})
	credits := func(value float64) string {
		return strconv.FormatFloat(math.Round(value*100)/100, 'f', -1, 64)
	}
	line := func(exceeded bool, change resourcePoolAlertChange) string {
		label := cmp.Or(resourcePoolAlertProviderLabels[change.Provider], change.Provider)
		if change.Kind == resourcePoolAlertKindGroup {
			key := i18n.MsgResourcePoolAlertRemainingRecovered
			if exceeded {
				key = i18n.MsgResourcePoolAlertRemainingExceeded
			}
			return i18n.Translate("", key, map[string]any{
				"Target": i18n.Translate("", i18n.MsgResourcePoolAlertTargetGroup, map[string]any{
					"Provider": label,
					"Name":     cmp.Or(change.Name, "-"),
					"Group":    cmp.Or(change.Group, "-"),
				}),
				"Remaining": credits(change.Remaining),
				"Total":     credits(change.Total),
				"Accounts":  change.Accounts,
				"Disabled":  change.Disabled,
				"Threshold": credits(change.Threshold),
			})
		}
		key := i18n.MsgResourcePoolAlertRecovered
		if exceeded {
			key = i18n.MsgResourcePoolAlertExceeded
		}
		return i18n.Translate("", key, map[string]any{
			"Target": i18n.Translate("", i18n.MsgResourcePoolAlertTargetWindow, map[string]any{
				"Provider": label,
				"Name":     cmp.Or(change.Name, "-"),
			}),
			"Level":     fmt.Sprintf("%.1f", change.Level),
			"Threshold": strconv.FormatFloat(change.Threshold, 'f', -1, 64),
		})
	}
	lines := make([]string, 0, len(exceeded)+len(recovered))
	for _, change := range exceeded {
		lines = append(lines, line(true, change))
	}
	for _, change := range recovered {
		lines = append(lines, line(false, change))
	}

	messages := []string{header}
	for _, text := range lines {
		last := len(messages) - 1
		if len(messages[last])+1+len(text) > weComGroupBotTextLimit && messages[last] != header {
			messages = append(messages, header)
			last++
		}
		messages[last] += "\n" + text
	}
	return messages
}
