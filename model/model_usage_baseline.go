package model

import (
	"math"
	"sort"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/autorouter"
	"golang.org/x/sync/singleflight"
)

const (
	modelUsageBaselineWindowMinutes = 24 * 60
	modelUsageBaselineCacheTTL      = 5 * time.Minute
	modelUsageBaselineRetryBackoff  = 30 * time.Second
	// ModelCapacityUsageWindowMinutes 是估算当前用量所用的窗口，与模型可用性表默认窗口一致。
	ModelCapacityUsageWindowMinutes = 10
)

// ModelCapacity 是模型级剩余容量估算：容量 = 1 - min(1, max(当前 RPM/基准 RPM, 当前 TPM/基准 TPM))。
type ModelCapacity struct {
	Score float64 `json:"score"`
	Known bool    `json:"known"`
}

type modelUsageBaselineCacheEntry struct {
	baselines  map[string]autorouter.UsageBaseline
	expiresAt  time.Time
	retryAfter time.Time
}

var (
	modelUsageBaselineCacheMu sync.Mutex
	modelUsageBaselineCache   modelUsageBaselineCacheEntry
	modelUsageBaselineFlight  singleflight.Group
)

// GetModelUsageCapacities 返回各模型近 10 分钟平均 RPM/TPM 相对 24 小时每分钟 P95 基准的剩余容量。
// 没有 24 小时基准的模型容量按 1 处理并标记为未知。
func GetModelUsageCapacities() map[string]ModelCapacity {
	now := time.Now()
	window, err := GetRecentModelAvailability(ModelCapacityUsageWindowMinutes, nil)
	if err != nil {
		common.SysError("failed to query model availability for capacity: " + err.Error())
		return nil
	}
	baselines := getModelUsageBaselines(now)

	result := make(map[string]ModelCapacity, len(baselines)+len(window.Models))
	for modelName, baseline := range baselines {
		score, known := autorouter.UsageCapacity(0, 0, baseline)
		result[modelName] = ModelCapacity{Score: score, Known: known}
	}
	minutes := float64(ModelCapacityUsageWindowMinutes)
	for _, row := range window.Models {
		total := row.SuccessCount + row.StreamErrorCount + row.FailedCount + row.ClientFaultCount
		currentRPM := float64(total) / minutes
		currentTPM := float64(row.TotalTokens) / minutes
		baseline, ok := baselines[row.ModelName]
		if !ok {
			result[row.ModelName] = ModelCapacity{Score: 1, Known: false}
			continue
		}
		score, known := autorouter.UsageCapacity(currentRPM, currentTPM, baseline)
		result[row.ModelName] = ModelCapacity{Score: score, Known: known}
	}
	return result
}

// getModelUsageBaselines 返回截至当前分钟整点的过去 24 小时每分钟 P95 用量基准，带缓存。
// 刷新并发时合并为一次查询；查询失败时保留旧值并短暂退避，避免每个请求重复打日志库。
func getModelUsageBaselines(now time.Time) map[string]autorouter.UsageBaseline {
	modelUsageBaselineCacheMu.Lock()
	entry := modelUsageBaselineCache
	modelUsageBaselineCacheMu.Unlock()
	if entry.baselines != nil && now.Before(entry.expiresAt) {
		return entry.baselines
	}
	if now.Before(entry.retryAfter) {
		return entry.baselines
	}

	value, _, _ := modelUsageBaselineFlight.Do("metrics", func() (any, error) {
		modelUsageBaselineCacheMu.Lock()
		current := modelUsageBaselineCache
		modelUsageBaselineCacheMu.Unlock()
		if current.baselines != nil && now.Before(current.expiresAt) {
			return current.baselines, nil
		}
		if now.Before(current.retryAfter) {
			return current.baselines, nil
		}

		end := now.Unix() / 60 * 60
		baselines, err := queryModelUsageBaselines(end)
		if err != nil {
			common.SysError("failed to query model usage baseline: " + err.Error())
			modelUsageBaselineCacheMu.Lock()
			stale := modelUsageBaselineCache
			stale.retryAfter = time.Now().Add(modelUsageBaselineRetryBackoff)
			modelUsageBaselineCache = stale
			modelUsageBaselineCacheMu.Unlock()
			return stale.baselines, nil
		}
		modelUsageBaselineCacheMu.Lock()
		modelUsageBaselineCache = modelUsageBaselineCacheEntry{
			baselines: baselines,
			expiresAt: time.Now().Add(modelUsageBaselineCacheTTL),
		}
		modelUsageBaselineCacheMu.Unlock()
		return baselines, nil
	})
	baselines, _ := value.(map[string]autorouter.UsageBaseline)
	return baselines
}

func queryModelUsageBaselines(endTimestamp int64) (map[string]autorouter.UsageBaseline, error) {
	start := endTimestamp - modelUsageBaselineWindowMinutes*60
	rows, err := QueryRelayAttemptMinuteUsage(start, endTimestamp)
	if err != nil {
		return nil, err
	}
	type buckets struct {
		requests []float64
		tokens   []float64
	}
	byModel := make(map[string]*buckets)
	for _, row := range rows {
		idx := int((row.BucketTs - start) / 60)
		if idx < 0 || idx >= modelUsageBaselineWindowMinutes {
			continue
		}
		b := byModel[row.ModelName]
		if b == nil {
			b = &buckets{
				requests: make([]float64, modelUsageBaselineWindowMinutes),
				tokens:   make([]float64, modelUsageBaselineWindowMinutes),
			}
			byModel[row.ModelName] = b
		}
		b.requests[idx] += float64(row.RequestCount)
		b.tokens[idx] += float64(row.TotalTokens)
	}
	baselines := make(map[string]autorouter.UsageBaseline, len(byModel))
	for modelName, b := range byModel {
		baselines[modelName] = autorouter.UsageBaseline{
			RPM: percentile95(b.requests),
			TPM: percentile95(b.tokens),
		}
	}
	return baselines, nil
}

// percentile95 用最近秩法取 P95。
func percentile95(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	idx := int(math.Ceil(0.95*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}
