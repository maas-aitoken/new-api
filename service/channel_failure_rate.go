package service

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relaykit/types"
)

const channelFailureRateKeyPrefix = "channel_failure_rate:v1"

type channelFailureRateEvent struct {
	at     time.Time
	failed bool
}

var channelFailureRateStates = struct {
	sync.Mutex
	values map[int][]channelFailureRateEvent
}{values: make(map[int][]channelFailureRateEvent)}

// channelFailureRateNow is replaced in tests to move the window clock.
var channelFailureRateNow = time.Now

// IsChannelFailureForHealth reports whether an attempt failed because of the
// channel or upstream rather than the client. Client cancellations, local
// rejections, upstream refusals and upstream client-side 4xx answers do not
// count as channel failures.
func IsChannelFailureForHealth(err *types.NewAPIError) bool {
	if err == nil || err.GetErrorCode() == types.ErrorCodeUpstreamRefusal {
		return false
	}
	switch RelayErrorSource(err) {
	case "channel", "transport", "upstream":
	default:
		return false
	}
	status := err.UpstreamStatusCode()
	if status >= 400 && status < 500 &&
		status != 401 && status != 403 && status != 408 && status != 429 {
		return false
	}
	return true
}

func channelFailureRateWindow() time.Duration {
	minutes := common.AutomaticDisableFailureRateWindowMinutes
	if minutes < 1 {
		minutes = 1
	}
	return time.Duration(minutes) * time.Minute
}

func channelFailureRateThreshold() int {
	threshold := common.AutomaticDisableFailureRateThreshold
	if threshold < 1 {
		threshold = 1
	}
	if threshold > 100 {
		threshold = 100
	}
	return threshold
}

func channelFailureRateReached(failures, total, threshold, minAttempts int) bool {
	if total <= 0 {
		return false
	}
	if minAttempts > 0 && total < minAttempts {
		return false
	}
	return failures*100 >= threshold*total
}

// RecordChannelFailureRateResult records one channel attempt result and reports
// whether the configured failure rate gate has been reached, together with the
// counts behind that decision.
func RecordChannelFailureRateResult(channelID int, failed bool) (total int, failures int, reached bool) {
	if channelID <= 0 || !common.AutomaticDisableFailureRateEnabled {
		return 0, 0, false
	}
	window := channelFailureRateWindow()
	threshold := channelFailureRateThreshold()
	minAttempts := max(common.AutomaticDisableFailureRateMinAttempts, 0)
	now := channelFailureRateNow()

	if common.RedisEnabled && common.RDB != nil {
		redisTotal, redisFailures, err := recordRedisChannelFailureRate(channelID, failed, now, window)
		if err == nil {
			total, failures = int(redisTotal), int(redisFailures)
			return total, failures, channelFailureRateReached(failures, total, threshold, minAttempts)
		}
		common.SysLog(fmt.Sprintf("failed to record channel failure rate in Redis: channel_id=%d, error=%v", channelID, err))
	}

	total, failures = recordMemoryChannelFailureRate(channelID, failed, now, window)
	return total, failures, channelFailureRateReached(failures, total, threshold, minAttempts)
}

// ClearChannelFailureRateCounters resets the sliding window of a channel after
// it has been disabled or re-enabled.
func ClearChannelFailureRateCounters(channelID int) {
	if channelID <= 0 {
		return
	}
	channelFailureRateStates.Lock()
	delete(channelFailureRateStates.values, channelID)
	channelFailureRateStates.Unlock()

	if common.RedisEnabled && common.RDB != nil {
		ctx := context.Background()
		if err := common.RDB.Del(ctx, redisChannelFailureRateKey(channelID, "total"), redisChannelFailureRateKey(channelID, "failed")).Err(); err != nil {
			common.SysLog(fmt.Sprintf("failed to clear channel failure rate counters in Redis: channel_id=%d, error=%v", channelID, err))
		}
	}
}

func recordMemoryChannelFailureRate(channelID int, failed bool, now time.Time, window time.Duration) (total int, failures int) {
	channelFailureRateStates.Lock()
	defer channelFailureRateStates.Unlock()

	events := channelFailureRateStates.values[channelID]
	cutoff := now.Add(-window)
	firstRetained := 0
	for firstRetained < len(events) && !events[firstRetained].at.After(cutoff) {
		firstRetained++
	}
	if firstRetained > 0 {
		events = append([]channelFailureRateEvent(nil), events[firstRetained:]...)
	}
	events = append(events, channelFailureRateEvent{at: now, failed: failed})
	channelFailureRateStates.values[channelID] = events

	for _, event := range events {
		total++
		if event.failed {
			failures++
		}
	}
	return total, failures
}

func recordRedisChannelFailureRate(channelID int, failed bool, now time.Time, window time.Duration) (int64, int64, error) {
	nowMilliseconds := now.UnixMilli()
	cutoffMilliseconds := now.Add(-window).UnixMilli()
	failedFlag := "0"
	if failed {
		failedFlag = "1"
	}
	values, err := common.RDB.Eval(
		context.Background(),
		`redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', ARGV[2])
redis.call('ZREMRANGEBYSCORE', KEYS[2], '-inf', ARGV[2])
redis.call('ZADD', KEYS[1], ARGV[1], ARGV[3])
if ARGV[4] == '1' then
  redis.call('ZADD', KEYS[2], ARGV[1], ARGV[3])
end
local ttl = tonumber(ARGV[5])
redis.call('PEXPIRE', KEYS[1], ttl)
redis.call('PEXPIRE', KEYS[2], ttl)
return {redis.call('ZCARD', KEYS[1]), redis.call('ZCARD', KEYS[2])}`,
		[]string{redisChannelFailureRateKey(channelID, "total"), redisChannelFailureRateKey(channelID, "failed")},
		nowMilliseconds,
		cutoffMilliseconds,
		fmt.Sprintf("%d-%s", now.UnixNano(), common.GetRandomString(8)),
		failedFlag,
		(window + time.Minute).Milliseconds(),
	).Slice()
	if err != nil {
		return 0, 0, err
	}
	total, _ := values[0].(int64)
	failures, _ := values[1].(int64)
	return total, failures, nil
}

func redisChannelFailureRateKey(channelID int, kind string) string {
	return fmt.Sprintf("%s:%d:%s", channelFailureRateKeyPrefix, channelID, kind)
}
