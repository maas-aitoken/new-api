package model

import (
	"testing"
	"time"

	"github.com/QuantumNous/new-api/pkg/autorouter"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPercentile95UsesNearestRank(t *testing.T) {
	values := make([]float64, 1440)
	for i := range 100 {
		values[i] = 1
	}
	values[100] = 50
	values[101] = 100

	assert.Equal(t, 1.0, percentile95(values))
	assert.Equal(t, 7.0, percentile95([]float64{7}))
	assert.Equal(t, 0.0, percentile95(nil))
}

func TestQueryModelUsageBaselinesComputesPerMinuteP95(t *testing.T) {
	setupRelayAttemptLogDB(t)
	const end = int64(100000 * 60)
	start := end - modelUsageBaselineWindowMinutes*60
	tokens := int32(100)
	attempts := make([]RelayAttempt, 0, 101)
	for i := 0; i < 100; i++ {
		attempts = append(attempts, RelayAttempt{
			ModelName: "m", CreatedAt: start + int64(i)*60 + 10, Ok: true, InputTokensActual: &tokens,
		})
	}
	// 单分钟尖峰不进 P95。
	for i := 0; i < 50; i++ {
		attempts = append(attempts, RelayAttempt{
			ModelName: "m", CreatedAt: start + 200*60 + 10, Ok: true, InputTokensActual: &tokens,
		})
	}
	require.NoError(t, LOG_DB.Create(&attempts).Error)

	baselines, err := queryModelUsageBaselines(end)
	require.NoError(t, err)
	assert.Equal(t, map[string]autorouter.UsageBaseline{
		"m": {RPM: 1, TPM: 100},
	}, baselines)
}

func TestGetModelUsageCapacitiesUsesTenMinuteUsageOver24hP95(t *testing.T) {
	setupRelayAttemptLogDB(t)
	resetAvailability := func() {
		modelAvailabilityCacheMu.Lock()
		clear(modelAvailabilityCache)
		modelAvailabilityCacheMu.Unlock()
		modelUsageBaselineCacheMu.Lock()
		modelUsageBaselineCache = modelUsageBaselineCacheEntry{}
		modelUsageBaselineCacheMu.Unlock()
	}
	resetAvailability()
	t.Cleanup(resetAvailability)

	now := time.Now().Unix()
	tokens := int32(100)
	attempts := make([]RelayAttempt, 0, 105)
	// 过去 24 小时中 100 个较早的分钟各 1 次请求，形成 P95 基准 1 RPM / 100 TPM。
	for i := 0; i < 100; i++ {
		attempts = append(attempts, RelayAttempt{
			ModelName: "busy", CreatedAt: now - 20*60 - int64(i)*60, Ok: true, InputTokensActual: &tokens,
		})
	}
	// 近 10 分钟 5 次请求：当前 0.5 RPM / 50 TPM，相对基准为一半。
	for i := 0; i < 5; i++ {
		attempts = append(attempts, RelayAttempt{
			ModelName: "busy", CreatedAt: now - 120 - int64(i)*60, Ok: true, InputTokensActual: &tokens,
		})
	}
	require.NoError(t, LOG_DB.Create(&attempts).Error)

	capacities := GetModelUsageCapacities()
	require.Contains(t, capacities, "busy")
	assert.True(t, capacities["busy"].Known)
	assert.InDelta(t, 0.5, capacities["busy"].Score, 0.01)

	// 没有 24 小时基准的模型按 1 处理并标记为未知。
	require.NoError(t, LOG_DB.Create(&RelayAttempt{
		ModelName: "fresh", CreatedAt: now - 60, Ok: true,
	}).Error)
	resetAvailability()
	capacities = GetModelUsageCapacities()
	require.Contains(t, capacities, "fresh")
	assert.False(t, capacities["fresh"].Known)
	assert.Equal(t, 1.0, capacities["fresh"].Score)
}

func TestGetModelUsageBaselinesKeepsCachedValueOnFailure(t *testing.T) {
	setupRelayAttemptLogDB(t)
	reset := func() {
		modelUsageBaselineCacheMu.Lock()
		modelUsageBaselineCache = modelUsageBaselineCacheEntry{}
		modelUsageBaselineCacheMu.Unlock()
	}
	reset()
	t.Cleanup(reset)

	now := time.Now()
	require.NoError(t, LOG_DB.Create(&RelayAttempt{
		ModelName: "m", CreatedAt: now.Unix() - 60, Ok: true,
	}).Error)
	first := getModelUsageBaselines(now)
	require.NotEmpty(t, first)

	require.NoError(t, LOG_DB.Migrator().DropTable(&RelayAttempt{}))
	retryAt := now.Add(modelUsageBaselineCacheTTL + modelUsageBaselineRetryBackoff + time.Second)
	second := getModelUsageBaselines(retryAt)
	assert.Equal(t, first, second)
}
