package model

import (
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"golang.org/x/sync/singleflight"
)

type ModelAvailability struct {
	ModelName        string  `json:"model_name"`
	SuccessCount     int64   `json:"success_count"`
	StreamErrorCount int64   `json:"stream_error_count"`
	FailedCount      int64   `json:"failed_count"`
	ClientFaultCount int64   `json:"client_fault_count"`
	TotalTokens      int64   `json:"total_tokens"`
	TtftSumMs        int64   `json:"ttft_sum_ms"`
	TtftCount        int64   `json:"ttft_count"`
	LastCalledAt     int64   `json:"last_called_at"`
	BaselineRPM      float64 `json:"baseline_rpm"`
	BaselineTPM      float64 `json:"baseline_tpm"`
}

type ModelAvailabilityWindow struct {
	Minutes              int                 `json:"minutes"`
	StartTimestamp       int64               `json:"start_timestamp"`
	EndTimestamp         int64               `json:"end_timestamp"`
	Models               []ModelAvailability `json:"models"`
	AttemptLogEnabled    bool                `json:"attempt_log_enabled"`
	AttemptLogSampleRate float64             `json:"attempt_log_sample_rate"`
}

const (
	modelAvailabilityCacheTTL     = 30 * time.Second
	modelAvailabilityRetryBackoff = 30 * time.Second
)

type modelAvailabilityCacheEntry struct {
	window     ModelAvailabilityWindow
	expiresAt  time.Time
	retryAfter time.Time
	lastErr    error
}

var (
	modelAvailabilityCacheMu sync.Mutex
	modelAvailabilityCache   = make(map[int]modelAvailabilityCacheEntry)
	modelAvailabilityFlight  singleflight.Group
)

// GetRecentModelAvailability filters a cached, minute-aligned window.
func GetRecentModelAvailability(minutes int, allowedModels map[string]struct{}) (ModelAvailabilityWindow, error) {
	now := time.Now()
	end := now.Unix() / 60 * 60
	window, err := loadRecentModelAvailability(minutes, end, now)
	if err != nil {
		return ModelAvailabilityWindow{}, err
	}

	baselines := getModelUsageBaselines(now)

	// Do not let caller filters mutate the shared cache.
	cachedModels := window.Models
	window.Models = make([]ModelAvailability, 0, len(cachedModels))
	for _, item := range cachedModels {
		if allowedModels != nil {
			if _, allowed := allowedModels[item.ModelName]; !allowed {
				continue
			}
		}
		if baseline, ok := baselines[item.ModelName]; ok {
			item.BaselineRPM = baseline.RPM
			item.BaselineTPM = baseline.TPM
		}
		window.Models = append(window.Models, item)
	}
	return window, nil
}

func loadRecentModelAvailability(minutes int, end int64, now time.Time) (ModelAvailabilityWindow, error) {
	modelAvailabilityCacheMu.Lock()
	entry, cached := modelAvailabilityCache[minutes]
	modelAvailabilityCacheMu.Unlock()
	if cached && now.Before(entry.expiresAt) && entry.window.EndTimestamp == end {
		return entry.window, nil
	}
	if cached && now.Before(entry.retryAfter) {
		if entry.window.EndTimestamp != 0 {
			return entry.window, nil
		}
		if entry.lastErr != nil {
			return ModelAvailabilityWindow{}, entry.lastErr
		}
	}

	key := fmt.Sprintf("%d:%d", minutes, end)
	value, err, _ := modelAvailabilityFlight.Do(key, func() (any, error) {
		modelAvailabilityCacheMu.Lock()
		current, ok := modelAvailabilityCache[minutes]
		modelAvailabilityCacheMu.Unlock()
		if ok && now.Before(current.expiresAt) && current.window.EndTimestamp == end {
			return current.window, nil
		}
		if ok && now.Before(current.retryAfter) {
			if current.window.EndTimestamp != 0 {
				return current.window, nil
			}
			if current.lastErr != nil {
				return ModelAvailabilityWindow{}, current.lastErr
			}
		}

		start := end - int64(minutes)*60
		models, queryErr := queryModelAvailability(start, end)
		if queryErr != nil {
			common.SysError("failed to query model availability: " + queryErr.Error())
			modelAvailabilityCacheMu.Lock()
			stale := modelAvailabilityCache[minutes]
			stale.retryAfter = time.Now().Add(modelAvailabilityRetryBackoff)
			if stale.window.EndTimestamp == 0 {
				stale.lastErr = queryErr
			} else {
				stale.lastErr = nil
			}
			modelAvailabilityCache[minutes] = stale
			modelAvailabilityCacheMu.Unlock()
			if stale.window.EndTimestamp != 0 {
				return stale.window, nil
			}
			return ModelAvailabilityWindow{}, queryErr
		}

		window := ModelAvailabilityWindow{
			Minutes:        minutes,
			StartTimestamp: start,
			EndTimestamp:   end,
			Models:         models,
		}
		modelAvailabilityCacheMu.Lock()
		modelAvailabilityCache[minutes] = modelAvailabilityCacheEntry{
			window:    window,
			expiresAt: time.Now().Add(modelAvailabilityCacheTTL),
		}
		modelAvailabilityCacheMu.Unlock()
		return window, nil
	})
	if err != nil {
		return ModelAvailabilityWindow{}, err
	}
	return value.(ModelAvailabilityWindow), nil
}

// queryModelAvailability aggregates per-attempt outcomes in [startTimestamp, endTimestamp].
func queryModelAvailability(startTimestamp, endTimestamp int64) ([]ModelAvailability, error) {
	models, err := queryRelayAttemptModelAvailability(startTimestamp, endTimestamp)
	if err != nil {
		return nil, err
	}
	sort.Slice(models, func(i, j int) bool {
		return models[i].ModelName < models[j].ModelName
	})
	return models, nil
}
