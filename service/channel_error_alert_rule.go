package service

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/bytedance/gopkg/util/gopool"
)

const channelErrorAlertRuleKeyPrefix = "channel_error_alert_rule:v1"

// ChannelErrorAlertRuleDisableReasonPrefix starts the status reason of every
// channel an alert rule disables. Alert rule recovery only re-enables channels
// whose current reason carries it, so channels disabled for other causes stay
// with the recovery that owns them.
const ChannelErrorAlertRuleDisableReasonPrefix = "[alert rule: "

// ChannelErrorAlertRuleDisableReason builds the status reason recorded when a
// rule disables a channel.
func ChannelErrorAlertRuleDisableReason(ruleName string, reason string) string {
	return ChannelErrorAlertRuleDisableReasonPrefix + ruleName + "] " + reason
}

type channelErrorAlertRuleStateKey struct {
	ruleName  string
	channelID int
	modelName string
}

type channelErrorAlertRuleState struct {
	failureTimes     []time.Time
	consecutiveCount int
	lastAlertAt      time.Time
}

var channelErrorAlertRuleStates = struct {
	sync.Mutex
	values map[channelErrorAlertRuleStateKey]channelErrorAlertRuleState
}{values: make(map[channelErrorAlertRuleStateKey]channelErrorAlertRuleState)}

// RecordChannelErrorAlertRuleFailure records one matching error for a
// rule/channel/model triple and reports whether either threshold was reached.
// Alert rules are independent of the global circuit breaker switch.
func RecordChannelErrorAlertRuleFailure(rule operation_setting.ChannelErrorAlertRule, channelID int, modelName string) bool {
	if channelID <= 0 || strings.TrimSpace(rule.Name) == "" {
		return false
	}
	window := time.Duration(rule.WindowMinutes) * time.Minute
	if window <= 0 {
		window = time.Duration(operation_setting.DefaultChannelErrorAlertRuleWindowMinutes) * time.Minute
	}
	if common.RedisEnabled && common.RDB != nil {
		reached, err := recordRedisChannelErrorAlertRuleFailure(rule.Name, channelID, modelName, window, rule.Threshold, rule.ConsecutiveThreshold)
		if err == nil {
			return reached
		}
		common.SysLog(fmt.Sprintf("failed to record channel error alert rule failure in Redis: rule=%s, channel_id=%d, model=%s, error=%v", rule.Name, channelID, modelName, err))
	}
	return recordMemoryChannelErrorAlertRuleFailure(rule.Name, channelID, modelName, window, rule.Threshold, rule.ConsecutiveThreshold)
}

func ResetChannelErrorAlertRuleConsecutive(ruleName string, channelID int, modelName string) {
	if channelID <= 0 || strings.TrimSpace(ruleName) == "" {
		return
	}
	if common.RedisEnabled && common.RDB != nil {
		if err := common.RedisDel(redisChannelErrorAlertRuleKey(ruleName, channelID, modelName, "consecutive")); err != nil {
			common.SysLog(fmt.Sprintf("failed to reset channel error alert rule sequence in Redis: rule=%s, channel_id=%d, model=%s, error=%v", ruleName, channelID, modelName, err))
		}
	}
	key := channelErrorAlertRuleStateKey{ruleName: ruleName, channelID: channelID, modelName: modelName}
	channelErrorAlertRuleStates.Lock()
	if state, ok := channelErrorAlertRuleStates.values[key]; ok {
		state.consecutiveCount = 0
		channelErrorAlertRuleStates.values[key] = state
	}
	channelErrorAlertRuleStates.Unlock()
}

// ResetAllChannelErrorAlertRuleConsecutive breaks consecutive sequences for
// every rule on a channel/model pair, e.g. after a successful request.
func ResetAllChannelErrorAlertRuleConsecutive(channelID int, modelName string) {
	if channelID <= 0 {
		return
	}
	rules := operation_setting.GetChannelErrorAlertRules()
	if len(rules) == 0 {
		return
	}

	channelErrorAlertRuleStates.Lock()
	for _, rule := range rules {
		key := channelErrorAlertRuleStateKey{ruleName: rule.Name, channelID: channelID, modelName: modelName}
		if state, ok := channelErrorAlertRuleStates.values[key]; ok {
			state.consecutiveCount = 0
			channelErrorAlertRuleStates.values[key] = state
		}
	}
	channelErrorAlertRuleStates.Unlock()

	if !common.RedisEnabled || common.RDB == nil {
		return
	}
	keys := make([]string, 0, len(rules))
	for _, rule := range rules {
		keys = append(keys, redisChannelErrorAlertRuleKey(rule.Name, channelID, modelName, "consecutive"))
	}
	if err := common.RDB.Del(context.Background(), keys...).Err(); err != nil {
		common.SysLog(fmt.Sprintf("failed to reset channel error alert rule sequences in Redis: channel_id=%d, model=%s, error=%v", channelID, modelName, err))
	}
}

// ShouldSendChannelErrorAlert deduplicates alerts per rule/channel/model within
// the configured cooldown window.
func ShouldSendChannelErrorAlert(rule operation_setting.ChannelErrorAlertRule, channelID int, modelName string) bool {
	if channelID <= 0 || strings.TrimSpace(rule.Name) == "" {
		return false
	}
	cooldown := time.Duration(rule.AlertCooldownMinutes) * time.Minute
	if cooldown <= 0 {
		cooldown = time.Duration(operation_setting.DefaultChannelErrorAlertRuleAlertCooldownMinutes) * time.Minute
	}
	if common.RedisEnabled && common.RDB != nil {
		allowed, err := common.RDB.Eval(
			context.Background(),
			`if redis.call('SET', KEYS[1], '1', 'NX', 'PX', ARGV[1]) then return 1 end
return 0`,
			[]string{redisChannelErrorAlertRuleKey(rule.Name, channelID, modelName, "cooldown")},
			cooldown.Milliseconds(),
		).Int64()
		if err == nil {
			return allowed == 1
		}
		common.SysLog(fmt.Sprintf("failed to check channel error alert cooldown in Redis: rule=%s, channel_id=%d, model=%s, error=%v", rule.Name, channelID, modelName, err))
	}

	now := time.Now()
	key := channelErrorAlertRuleStateKey{ruleName: rule.Name, channelID: channelID, modelName: modelName}
	channelErrorAlertRuleStates.Lock()
	defer channelErrorAlertRuleStates.Unlock()
	state := channelErrorAlertRuleStates.values[key]
	if !state.lastAlertAt.IsZero() && now.Sub(state.lastAlertAt) < cooldown {
		return false
	}
	state.lastAlertAt = now
	channelErrorAlertRuleStates.values[key] = state
	return true
}

// EvaluateChannelErrorAlertRules records failures for matching alert rules,
// resets consecutive counters for rules that did not match, sends cooldown
// deduplicated alerts, and reports:
//   - matched: whether at least one alert rule matched this error (callers use
//     this to suppress whole-channel auto-disable);
//   - disableReason: non-empty when an alert_and_disable rule reached its
//     threshold and the caller should disable the whole channel with it.
func EvaluateChannelErrorAlertRules(channelID int, channelName string, modelName string, err *types.NewAPIError, reason string, canDisableChannel bool) (bool, string) {
	if err == nil || !operation_setting.GetMonitorSetting().ChannelErrorAlertRulesEnabled {
		return false, ""
	}
	matchedRules := operation_setting.MatchChannelErrorAlertRules(channelID, err)
	allRules := operation_setting.GetChannelErrorAlertRules()
	matchedNames := make(map[string]struct{}, len(matchedRules))
	for _, rule := range matchedRules {
		matchedNames[rule.Name] = struct{}{}
	}
	for _, rule := range allRules {
		if _, ok := matchedNames[rule.Name]; !ok {
			ResetChannelErrorAlertRuleConsecutive(rule.Name, channelID, modelName)
		}
	}
	if len(matchedRules) == 0 {
		return false, ""
	}

	allowDisable := operation_setting.GetMonitorSetting().ChannelErrorAlertRulesAllowDisable
	disableReason := ""
	for _, rule := range matchedRules {
		if !RecordChannelErrorAlertRuleFailure(rule, channelID, modelName) {
			continue
		}
		disablesChannel := allowDisable && rule.DisablesChannel() && canDisableChannel
		if disablesChannel && disableReason == "" {
			disableReason = ChannelErrorAlertRuleDisableReason(rule.Name, reason)
		}
		// Disabling is logged every time; plain alerts follow the cooldown so a
		// failing channel does not flood the event log or the bot.
		sendAlert := ShouldSendChannelErrorAlert(rule, channelID, modelName)
		if !sendAlert && !disablesChannel {
			continue
		}
		alertRule := rule
		statusCode := err.UpstreamStatusCode()
		gopool.Go(func() {
			recordChannelErrorAlertRuleEvent(alertRule, channelID, channelName, modelName, statusCode, reason, disablesChannel)
			if sendAlert {
				notifyChannelErrorAlertWeCom(alertRule, channelID, channelName, modelName, statusCode, reason, disablesChannel)
			}
		})
	}
	return true, disableReason
}

func recordChannelErrorAlertRuleEvent(rule operation_setting.ChannelErrorAlertRule, channelID int, channelName string, modelName string, statusCode int, reason string, disablesChannel bool) {
	event := model.ChannelModelEventRuleAlert
	action := "alerting"
	if disablesChannel {
		event = model.ChannelModelEventRuleChannelDisabled
		action = "disabling channel"
	}
	common.SysLog(common.LogText("channel error alert rule %q matched channel %q (#%d) model %q, %s, status code: %d, reason: %s", rule.Name, channelName, channelID, modelName, action, statusCode, common.LocalLogPreview(reason)))
	eventModel := modelName
	if strings.TrimSpace(eventModel) == "" {
		eventModel = "-"
	}
	if err := model.RecordChannelModelEvent(&model.ChannelModelEvent{
		ChannelId: channelID, ChannelName: channelName, Model: eventModel, Event: event, StatusCode: statusCode,
		Reason: fmt.Sprintf("[%s] %s", rule.Name, reason),
	}); err != nil {
		common.SysError("failed to record channel error alert rule event: " + err.Error())
	}
}

func notifyChannelErrorAlertWeCom(rule operation_setting.ChannelErrorAlertRule, channelID int, channelName string, modelName string, statusCode int, reason string, disablesChannel bool) {
	title := "[渠道告警]"
	if disablesChannel {
		title = "[渠道禁用]"
	}
	content := fmt.Sprintf(
		"%s\n站点：%s\n渠道：%s (#%d)\n模型：%s\n规则：%s\n状态码：%d\n原因：%s\n时间：%s",
		title, common.SystemName, channelName, channelID, modelName, rule.Name, statusCode, common.LocalLogPreview(reason), time.Now().Format(time.DateTime),
	)
	if err := NotifyChannelErrorAlertWeComBot(content); err != nil {
		common.SysError("failed to send channel error alert WeCom notification: " + err.Error())
	}
}

func ClearChannelErrorAlertRuleStatesByChannelIDs(channelIDs []int) error {
	if len(channelIDs) == 0 {
		return nil
	}
	cleared := make(map[int]struct{}, len(channelIDs))
	for _, channelID := range channelIDs {
		cleared[channelID] = struct{}{}
	}
	channelErrorAlertRuleStates.Lock()
	for key := range channelErrorAlertRuleStates.values {
		if _, ok := cleared[key.channelID]; ok {
			delete(channelErrorAlertRuleStates.values, key)
		}
	}
	channelErrorAlertRuleStates.Unlock()

	if !common.RedisEnabled || common.RDB == nil || len(operation_setting.GetChannelErrorAlertRules()) == 0 {
		return nil
	}
	ctx := context.Background()
	for _, channelID := range channelIDs {
		pattern := fmt.Sprintf("%s:%d:*", channelErrorAlertRuleKeyPrefix, channelID)
		if err := deleteRedisKeysByPattern(ctx, pattern); err != nil {
			return err
		}
	}
	return nil
}

func ClearChannelErrorAlertRuleStates(channelID int, modelName string) error {
	if channelID <= 0 {
		return nil
	}
	channelErrorAlertRuleStates.Lock()
	for key := range channelErrorAlertRuleStates.values {
		if key.channelID == channelID && key.modelName == modelName {
			delete(channelErrorAlertRuleStates.values, key)
		}
	}
	channelErrorAlertRuleStates.Unlock()

	rules := operation_setting.GetChannelErrorAlertRules()
	if !common.RedisEnabled || common.RDB == nil || len(rules) == 0 {
		return nil
	}
	keys := make([]string, 0, len(rules)*3)
	for _, rule := range rules {
		for _, kind := range []string{"window", "consecutive", "cooldown"} {
			keys = append(keys, redisChannelErrorAlertRuleKey(rule.Name, channelID, modelName, kind))
		}
	}
	return common.RDB.Del(context.Background(), keys...).Err()
}

func ClearAllChannelErrorAlertRuleStates() error {
	channelErrorAlertRuleStates.Lock()
	channelErrorAlertRuleStates.values = make(map[channelErrorAlertRuleStateKey]channelErrorAlertRuleState)
	channelErrorAlertRuleStates.Unlock()

	if !common.RedisEnabled || common.RDB == nil || len(operation_setting.GetChannelErrorAlertRules()) == 0 {
		return nil
	}
	return deleteRedisKeysByPattern(context.Background(), channelErrorAlertRuleKeyPrefix+":*")
}

func deleteRedisKeysByPattern(ctx context.Context, pattern string) error {
	cursor := uint64(0)
	for {
		keys, nextCursor, err := common.RDB.Scan(ctx, cursor, pattern, 100).Result()
		if err != nil {
			return err
		}
		if len(keys) > 0 {
			if err := common.RDB.Del(ctx, keys...).Err(); err != nil {
				return err
			}
		}
		cursor = nextCursor
		if cursor == 0 {
			return nil
		}
	}
}

func redisChannelErrorAlertRuleKey(ruleName string, channelID int, modelName string, kind string) string {
	return fmt.Sprintf("%s:%d:%s:%s:%s", channelErrorAlertRuleKeyPrefix, channelID, common.Sha1([]byte(modelName)), common.Sha1([]byte(ruleName)), kind)
}

func recordRedisChannelErrorAlertRuleFailure(ruleName string, channelID int, modelName string, window time.Duration, windowThreshold int, consecutiveThreshold int) (bool, error) {
	now := time.Now()
	windowMilliseconds := window.Milliseconds()
	windowCount := int64(0)
	if windowThreshold > 0 {
		count, err := common.RDB.Eval(
			context.Background(),
			`redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', ARGV[1])
redis.call('ZADD', KEYS[1], ARGV[2], ARGV[3])
redis.call('PEXPIRE', KEYS[1], ARGV[4])
local count = redis.call('ZCARD', KEYS[1])
local limit = tonumber(ARGV[5])
if count > limit then
  redis.call('ZREMRANGEBYRANK', KEYS[1], 0, count - limit - 1)
  count = limit
end
return count`,
			[]string{redisChannelErrorAlertRuleKey(ruleName, channelID, modelName, "window")},
			now.Add(-window).UnixMilli(),
			now.UnixMilli(),
			fmt.Sprintf("%d-%s", now.UnixNano(), common.GetRandomString(8)),
			windowMilliseconds,
			windowThreshold,
		).Int64()
		if err != nil {
			return false, err
		}
		windowCount = count
	}
	consecutiveCount := int64(0)
	if consecutiveThreshold > 0 {
		count, err := common.RDB.Eval(
			context.Background(),
			`local count = tonumber(redis.call('GET', KEYS[1]) or '0')
if tonumber(ARGV[2]) <= 0 or count < tonumber(ARGV[2]) then
  count = redis.call('INCR', KEYS[1])
end
redis.call('PEXPIRE', KEYS[1], ARGV[1])
return count`,
			[]string{redisChannelErrorAlertRuleKey(ruleName, channelID, modelName, "consecutive")},
			windowMilliseconds,
			consecutiveThreshold,
		).Int64()
		if err != nil {
			return false, err
		}
		consecutiveCount = count
	}
	return (windowThreshold > 0 && windowCount >= int64(windowThreshold)) ||
		(consecutiveThreshold > 0 && consecutiveCount >= int64(consecutiveThreshold)), nil
}

func recordMemoryChannelErrorAlertRuleFailure(ruleName string, channelID int, modelName string, window time.Duration, windowThreshold int, consecutiveThreshold int) bool {
	now := time.Now()
	channelErrorAlertRuleStates.Lock()
	defer channelErrorAlertRuleStates.Unlock()

	key := channelErrorAlertRuleStateKey{ruleName: ruleName, channelID: channelID, modelName: modelName}
	state := channelErrorAlertRuleStates.values[key]
	cutoff := now.Add(-window)
	firstRetained := 0
	for firstRetained < len(state.failureTimes) && !state.failureTimes[firstRetained].After(cutoff) {
		firstRetained++
	}
	if firstRetained > 0 {
		state.failureTimes = append([]time.Time(nil), state.failureTimes[firstRetained:]...)
		if len(state.failureTimes) == 0 {
			state.consecutiveCount = 0
		}
	}
	state.failureTimes = append(state.failureTimes, now)
	if windowThreshold > 0 && len(state.failureTimes) > windowThreshold {
		state.failureTimes = state.failureTimes[len(state.failureTimes)-windowThreshold:]
	}
	if consecutiveThreshold <= 0 || state.consecutiveCount < consecutiveThreshold {
		state.consecutiveCount++
	}
	reached := (windowThreshold > 0 && len(state.failureTimes) >= windowThreshold) ||
		(consecutiveThreshold > 0 && state.consecutiveCount >= consecutiveThreshold)
	channelErrorAlertRuleStates.values[key] = state
	return reached
}
