package autorouter_setting

import (
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/autorouter"
)

const (
	optionPrefix    = "autorouter_setting."
	maxRetriesLimit = 100
)

// ValidateOption 在选项落库前校验 autorouter_setting.* 的合法性。
func ValidateOption(key, value string) error {
	name, ok := strings.CutPrefix(key, optionPrefix)
	if !ok {
		return nil
	}
	switch name {
	case "enabled":
		if _, err := strconv.ParseBool(value); err != nil {
			return common.NewMessage("Must be true or false")
		}
	case "max_retries":
		return integerInRange(value, 0, maxRetriesLimit)
	case "default_preference":
		if !slices.Contains(autorouter.Preferences, value) {
			return common.NewMessage("Unknown preference {{preference}}", map[string]any{"preference": value})
		}
	case "route_log_mode":
		if !slices.Contains(RouteLogModes, value) {
			return common.NewMessage("Unknown routing log mode {{mode}}", map[string]any{"mode": value})
		}
	case "route_log_retention_days":
		return integerInRange(value, 1, MaxRouteLogRetentionDays)
	case "catalog_api_key":
		return plainText(value, 512)
	case "strategy_api_key":
		return validateStrategyAPIKeyMap(value)
	case "strategies":
		return validateStrategiesOption(value)
	case "traffic_policy":
		return validateTrafficPolicyOption(value)
	case "feedback_base_url":
		if strings.TrimSpace(value) == "" {
			return nil
		}
		return validateHTTPURL(value)
	case "feedback_cooldown_seconds":
		return integerInRange(value, 0, MaxFeedbackCooldownSeconds)
	}
	return nil
}

func integerInRange(value string, low, high int) error {
	number, err := strconv.ParseFloat(value, 64)
	if err != nil || number != math.Trunc(number) || number < float64(low) || number > float64(high) {
		return common.NewMessage("Must be an integer between {{min}} and {{max}}", map[string]any{"min": low, "max": high})
	}
	return nil
}

// decodeJSON 拒绝顶层 null，避免切片或字典被解析为空零值但无报错。
func decodeJSON(value string, target any) bool {
	return strings.TrimSpace(value) != "null" && common.UnmarshalJsonStr(value, target) == nil
}

// plainText 校验放入 URL 或 HTTP 头的单行令牌文本。
func plainText(value string, maxLength int) error {
	if len([]rune(value)) > maxLength {
		return common.NewMessage("Must be at most {{max}} characters", map[string]any{"max": maxLength})
	}
	if strings.ContainsFunc(value, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return common.NewMessage("Must not contain spaces or line breaks")
	}
	return nil
}
