package operation_setting

import (
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relaykit/types"
)

const (
	ChannelErrorAlertRuleActionAlert             = "alert"
	ChannelErrorAlertRuleActionAlertAndDisable   = "alert_and_disable"
	DefaultChannelErrorAlertRuleWindowMinutes    = 5
	DefaultChannelErrorAlertRuleAlertCooldownMin = 10

	// DefaultChannelErrorAlertRuleAlertCooldownMinutes is the default alert dedup window.
	DefaultChannelErrorAlertRuleAlertCooldownMinutes = DefaultChannelErrorAlertRuleAlertCooldownMin

	MaxChannelErrorAlertRules = 100
)

type ChannelErrorAlertRule struct {
	Name                 string   `json:"name"`
	ChannelIDs           []int    `json:"channel_ids"`
	StatusCodes          string   `json:"status_codes"`
	Keywords             []string `json:"keywords"`
	WindowMinutes        int      `json:"window_minutes"`
	Threshold            int      `json:"threshold"`
	ConsecutiveThreshold int      `json:"consecutive_threshold"`
	Action               string   `json:"action"`
	AlertCooldownMinutes int      `json:"alert_cooldown_minutes"`

	statusRanges []StatusCodeRange
}

func (r ChannelErrorAlertRule) DisablesChannel() bool {
	return r.Action == ChannelErrorAlertRuleActionAlertAndDisable
}

// ParseChannelErrorAlertRules validates and normalizes the JSON array stored in
// monitor_setting.channel_error_alert_rules. It returns the parsed rules and the
// canonical JSON string that should be persisted.
func ParseChannelErrorAlertRules(raw string) ([]ChannelErrorAlertRule, string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return []ChannelErrorAlertRule{}, "", nil
	}

	var rules []ChannelErrorAlertRule
	if err := common.UnmarshalJsonStr(raw, &rules); err != nil {
		return nil, "", fmt.Errorf("invalid channel error alert rules JSON: %w", err)
	}
	if len(rules) > MaxChannelErrorAlertRules {
		return nil, "", fmt.Errorf("channel error alert rules cannot exceed %d", MaxChannelErrorAlertRules)
	}

	seenNames := make(map[string]struct{}, len(rules))
	normalizedRules := make([]ChannelErrorAlertRule, 0, len(rules))
	for i, rule := range rules {
		normalized, err := normalizeChannelErrorAlertRule(rule)
		if err != nil {
			return nil, "", fmt.Errorf("channel error alert rule #%d: %w", i+1, err)
		}
		if _, exists := seenNames[normalized.Name]; exists {
			return nil, "", fmt.Errorf("duplicate channel error alert rule name: %s", normalized.Name)
		}
		seenNames[normalized.Name] = struct{}{}
		normalizedRules = append(normalizedRules, normalized)
	}

	encoded, err := common.Marshal(normalizedRules)
	if err != nil {
		return nil, "", fmt.Errorf("failed to encode channel error alert rules: %w", err)
	}
	return normalizedRules, string(encoded), nil
}

func normalizeChannelErrorAlertRule(rule ChannelErrorAlertRule) (ChannelErrorAlertRule, error) {
	normalized := ChannelErrorAlertRule{
		Name:                 strings.TrimSpace(rule.Name),
		StatusCodes:          strings.TrimSpace(rule.StatusCodes),
		WindowMinutes:        rule.WindowMinutes,
		Threshold:            rule.Threshold,
		ConsecutiveThreshold: rule.ConsecutiveThreshold,
		Action:               strings.TrimSpace(rule.Action),
		AlertCooldownMinutes: rule.AlertCooldownMinutes,
	}
	if normalized.Name == "" {
		return ChannelErrorAlertRule{}, fmt.Errorf("name is required")
	}

	if len(rule.ChannelIDs) > 0 {
		seenIDs := make(map[int]struct{}, len(rule.ChannelIDs))
		for _, channelID := range rule.ChannelIDs {
			if channelID <= 0 {
				return ChannelErrorAlertRule{}, fmt.Errorf("invalid channel id: %d", channelID)
			}
			seenIDs[channelID] = struct{}{}
		}
		channelIDs := make([]int, 0, len(seenIDs))
		for channelID := range seenIDs {
			channelIDs = append(channelIDs, channelID)
		}
		sort.Ints(channelIDs)
		normalized.ChannelIDs = channelIDs
	}

	statusRanges, err := ParseHTTPStatusCodeRanges(normalized.StatusCodes)
	if err != nil {
		return ChannelErrorAlertRule{}, fmt.Errorf("invalid status codes: %w", err)
	}
	normalized.statusRanges = statusRanges
	normalized.StatusCodes = statusCodeRangesToString(statusRanges)

	normalized.Keywords = normalizeAlertRuleStrings(rule.Keywords)

	if len(normalized.statusRanges) == 0 && len(normalized.Keywords) == 0 {
		return ChannelErrorAlertRule{}, fmt.Errorf("at least one of status_codes or keywords is required")
	}
	if normalized.WindowMinutes < 0 {
		return ChannelErrorAlertRule{}, fmt.Errorf("window_minutes cannot be negative")
	}
	if normalized.WindowMinutes == 0 {
		normalized.WindowMinutes = DefaultChannelErrorAlertRuleWindowMinutes
	}
	if normalized.Threshold < 0 {
		return ChannelErrorAlertRule{}, fmt.Errorf("threshold cannot be negative")
	}
	if normalized.ConsecutiveThreshold < 0 {
		return ChannelErrorAlertRule{}, fmt.Errorf("consecutive_threshold cannot be negative")
	}
	if normalized.Threshold == 0 && normalized.ConsecutiveThreshold == 0 {
		return ChannelErrorAlertRule{}, fmt.Errorf("threshold or consecutive_threshold must be greater than 0")
	}
	if normalized.Action == "" {
		normalized.Action = ChannelErrorAlertRuleActionAlert
	}
	switch normalized.Action {
	case ChannelErrorAlertRuleActionAlert, ChannelErrorAlertRuleActionAlertAndDisable:
	default:
		return ChannelErrorAlertRule{}, fmt.Errorf("invalid action: %s", normalized.Action)
	}
	if normalized.AlertCooldownMinutes < 0 {
		return ChannelErrorAlertRule{}, fmt.Errorf("alert_cooldown_minutes cannot be negative")
	}
	if normalized.AlertCooldownMinutes == 0 {
		normalized.AlertCooldownMinutes = DefaultChannelErrorAlertRuleAlertCooldownMinutes
	}
	return normalized, nil
}

func normalizeAlertRuleStrings(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(values))
	normalized := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.ToLower(strings.TrimSpace(value))
		if value == "" {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		normalized = append(normalized, value)
	}
	return normalized
}

var channelErrorAlertRuleCache = struct {
	sync.RWMutex
	raw   string
	rules []ChannelErrorAlertRule
}{}

func GetChannelErrorAlertRules() []ChannelErrorAlertRule {
	if !GetMonitorSetting().ChannelErrorAlertRulesEnabled {
		return nil
	}
	raw := GetMonitorSetting().ChannelErrorAlertRules
	channelErrorAlertRuleCache.RLock()
	if channelErrorAlertRuleCache.raw == raw {
		rules := channelErrorAlertRuleCache.rules
		channelErrorAlertRuleCache.RUnlock()
		return rules
	}
	channelErrorAlertRuleCache.RUnlock()

	rules, _, err := ParseChannelErrorAlertRules(raw)
	if err != nil {
		rules = nil
	}
	channelErrorAlertRuleCache.Lock()
	channelErrorAlertRuleCache.raw = raw
	channelErrorAlertRuleCache.rules = rules
	channelErrorAlertRuleCache.Unlock()
	return rules
}

func MatchChannelErrorAlertRules(channelID int, err *types.NewAPIError) []ChannelErrorAlertRule {
	if err == nil {
		return nil
	}
	errorCode := err.GetErrorCode()
	if errorCode == types.ErrorCodeUpstreamRefusal || errorCode == types.ErrorCodeClientCancelled {
		return nil
	}
	rules := GetChannelErrorAlertRules()
	if len(rules) == 0 {
		return nil
	}
	matched := make([]ChannelErrorAlertRule, 0, len(rules))
	for _, rule := range rules {
		if !channelErrorAlertRuleMatches(rule, channelID, err) {
			continue
		}
		matched = append(matched, rule)
	}
	return matched
}

func channelErrorAlertRuleMatches(rule ChannelErrorAlertRule, channelID int, err *types.NewAPIError) bool {
	if len(rule.ChannelIDs) > 0 && !containsChannelID(rule.ChannelIDs, channelID) {
		return false
	}
	if len(rule.statusRanges) > 0 && !MatchStatusCodeRanges(rule.statusRanges, err.UpstreamStatusCode()) {
		return false
	}
	if len(rule.Keywords) > 0 {
		message := strings.ToLower(err.Error())
		keywordMatched := false
		for _, keyword := range rule.Keywords {
			if keyword != "" && strings.Contains(message, strings.ToLower(keyword)) {
				keywordMatched = true
				break
			}
		}
		if !keywordMatched {
			return false
		}
	}
	return true
}

func containsChannelID(channelIDs []int, channelID int) bool {
	index := sort.SearchInts(channelIDs, channelID)
	return index < len(channelIDs) && channelIDs[index] == channelID
}
