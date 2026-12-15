package service

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/autorouter"
	"github.com/go-redis/redis/v8"
)

const (
	autoModelMetricsWindowSeconds = int64(autorouter.MetricsWindow / time.Second)
	autoModelMetricsTTL           = 2 * autorouter.MetricsWindow
)

var autoModelMetricsScript = redis.NewScript(`
local function prune(key)
  local fields = redis.call('HKEYS', key)
  for _, field in ipairs(fields) do
    local second = string.match(field, '^(%d+):')
    if (tonumber(second) or 0) <= tonumber(ARGV[1]) then
      redis.call('HDEL', key, field)
    end
  end
  redis.call('PEXPIRE', key, ARGV[3])
end

prune(KEYS[1])
if ARGV[2] == 'success' then
  redis.call('HINCRBY', KEYS[1], ARGV[4] .. ':s', 1)
else
  redis.call('HINCRBY', KEYS[1], ARGV[4] .. ':f', 1)
end

if tonumber(ARGV[5]) >= 0 then
  prune(KEYS[2])
  redis.call('HINCRBY', KEYS[2], ARGV[4] .. ':sum', ARGV[5])
  redis.call('HINCRBY', KEYS[2], ARGV[4] .. ':count', 1)
end
return 1
`)

type autoModelMetrics struct {
	fallback *autorouter.MemoryMetrics
}

func newAutoModelMetrics() *autoModelMetrics {
	return &autoModelMetrics{fallback: autorouter.NewMemoryMetrics()}
}

func autoModelMetricsKey(model, kind string) string {
	return "autorouter:metrics:{" + model + "}:" + kind
}

func (m *autoModelMetrics) update(model, outcome string, ttftMs int64) {
	if !common.RedisEnabled || common.RDB == nil {
		return
	}
	now := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	err := autoModelMetricsScript.Run(ctx, common.RDB,
		[]string{autoModelMetricsKey(model, "outcomes"), autoModelMetricsKey(model, "ttft")},
		now.Unix()-autoModelMetricsWindowSeconds, outcome, autoModelMetricsTTL.Milliseconds(), now.Unix(), ttftMs).Err()
	if err != nil {
		common.SysError("auto model metrics: " + err.Error())
	}
}

func (m *autoModelMetrics) Finish(model string, success bool, ttftMs int64) {
	m.fallback.Finish(model, success, ttftMs)
	outcome := "success"
	if !success {
		outcome = "failure"
	}
	m.update(model, outcome, ttftMs)
}

func (m *autoModelMetrics) Snapshot(models []string) map[string]autorouter.MetricSample {
	if !common.RedisEnabled || common.RDB == nil {
		return m.fallback.Snapshot(models)
	}
	now := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	type commands struct {
		outcomes *redis.StringStringMapCmd
		ttft     *redis.StringStringMapCmd
	}
	cmds := make(map[string]commands, len(models))
	_, err := common.RDB.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		for _, model := range models {
			cmds[model] = commands{
				outcomes: pipe.HGetAll(ctx, autoModelMetricsKey(model, "outcomes")),
				ttft:     pipe.HGetAll(ctx, autoModelMetricsKey(model, "ttft")),
			}
		}
		return nil
	})
	if err != nil {
		common.SysError("auto model metrics: " + err.Error())
		return m.fallback.Snapshot(models)
	}
	cutoff := now.Unix() - autoModelMetricsWindowSeconds
	result := make(map[string]autorouter.MetricSample, len(models))
	for model, cmd := range cmds {
		var sample autorouter.MetricSample
		for field, value := range cmd.outcomes.Val() {
			second, outcome, found := parseAutoModelOutcome(field)
			if !found || second <= cutoff {
				continue
			}
			if outcome == "s" {
				sample.Successes += redisCount(value)
			} else {
				sample.Failures += redisCount(value)
			}
		}
		for field, value := range cmd.ttft.Val() {
			second, kind, found := parseAutoModelTTFT(field)
			if !found || second <= cutoff {
				continue
			}
			count := redisCount(value)
			if kind == "sum" {
				sample.TtftSumMs += count
			} else {
				sample.TtftCount += count
			}
		}
		if sample.Successes > 0 || sample.Failures > 0 {
			result[model] = sample
		}
	}
	return result
}

func redisCount(value string) int64 {
	count, _ := strconv.ParseInt(value, 10, 64)
	return count
}

func parseAutoModelOutcome(field string) (int64, string, bool) {
	if len(field) < 3 {
		return 0, "", false
	}
	second, err := strconv.ParseInt(field[:len(field)-2], 10, 64)
	outcome := field[len(field)-1:]
	return second, outcome, err == nil && (outcome == "s" || outcome == "f")
}

func parseAutoModelTTFT(field string) (int64, string, bool) {
	if len(field) < 6 {
		return 0, "", false
	}
	separator := strings.LastIndexByte(field, ':')
	if separator <= 0 {
		return 0, "", false
	}
	second, err := strconv.ParseInt(field[:separator], 10, 64)
	kind := field[separator+1:]
	return second, kind, err == nil && (kind == "sum" || kind == "count")
}
