package service

import (
	"strconv"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/autorouter"
	"github.com/alicebob/miniredis/v2"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
)

func useAutoModelMetricsRedis(t *testing.T) *miniredis.Miniredis {
	t.Helper()
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr(), MaxRetries: -1})
	previousEnabled, previousClient := common.RedisEnabled, common.RDB
	common.RedisEnabled, common.RDB = true, client
	t.Cleanup(func() {
		common.RedisEnabled, common.RDB = previousEnabled, previousClient
		_ = client.Close()
	})
	return server
}

func TestAutoModelMetricsSharedStore(t *testing.T) {
	server := useAutoModelMetricsRedis(t)
	store := newAutoModelMetrics()
	autorouter.SetMetrics(store)
	t.Cleanup(func() { autorouter.SetMetrics(autoModelMetricsStore) })

	autorouter.FinishModelRequest("shared", true, 1200)

	assert.Equal(t, map[string]autorouter.MetricSample{
		"shared": {Successes: 1, TtftSumMs: 1200, TtftCount: 1},
	}, store.Snapshot([]string{"shared"}))
	assert.Equal(t, "1", server.HGet(autoModelMetricsKey("shared", "outcomes"), strconv.FormatInt(time.Now().Unix(), 10)+":s"))
	assert.Equal(t, "1200", server.HGet(autoModelMetricsKey("shared", "ttft"), strconv.FormatInt(time.Now().Unix(), 10)+":sum"))
	assert.Equal(t, "1", server.HGet(autoModelMetricsKey("shared", "ttft"), strconv.FormatInt(time.Now().Unix(), 10)+":count"))
}

func TestAutoModelMetricsRedisWindow(t *testing.T) {
	server := useAutoModelMetricsRedis(t)
	store := newAutoModelMetrics()
	now := time.Now().Unix()
	expired := strconv.FormatInt(now-901, 10)
	kept := strconv.FormatInt(now-600, 10)
	server.HSet(autoModelMetricsKey("model", "outcomes"), expired+":s", "8")
	server.HSet(autoModelMetricsKey("model", "outcomes"), kept+":s", "3")

	store.Finish("model", false, -1)

	assert.Equal(t, map[string]autorouter.MetricSample{
		"model": {Successes: 3, Failures: 1},
	}, store.Snapshot([]string{"model"}))
	assert.Empty(t, server.HGet(autoModelMetricsKey("model", "outcomes"), expired+":s"))
}

func TestAutoModelMetricsReadFailureUsesMemory(t *testing.T) {
	server := useAutoModelMetricsRedis(t)
	store := newAutoModelMetrics()
	store.Finish("model", true, 800)
	server.Close()

	assert.Equal(t, map[string]autorouter.MetricSample{
		"model": {Successes: 1, TtftSumMs: 800, TtftCount: 1},
	}, store.Snapshot([]string{"model"}))
}
