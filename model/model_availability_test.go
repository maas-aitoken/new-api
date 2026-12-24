package model

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupRelayAttemptLogDB(t *testing.T) {
	t.Helper()
	db := useSQLiteLogTestDB(t)
	require.NoError(t, db.AutoMigrate(&RelayAttempt{}))
}

func TestQueryModelAvailabilityCountsAttemptOutcomes(t *testing.T) {
	setupRelayAttemptLogDB(t)
	input := int32(10)
	output := int32(5)
	require.NoError(t, LOG_DB.Create(&[]RelayAttempt{
		{ModelName: "m", CreatedAt: 1100, Ok: true, InputTokensActual: &input, OutputTokensActual: &output},
		{ModelName: "m", CreatedAt: 1101, Ok: false, OutcomeCode: "stream_interrupted"},
		{ModelName: "m", CreatedAt: 1102, Ok: false, OutcomeCode: "upstream_5xx"},
		{ModelName: "m", CreatedAt: 1103, Ok: false, OutcomeCode: "invalid_request", InternalErrCode: "400"},
		{ModelName: "m", CreatedAt: 1104, Ok: false, OutcomeCode: "client_cancelled"},
		{ModelName: "m", CreatedAt: 1105, Ok: true, RelayFormat: "openai_realtime"},
		{ModelName: "", CreatedAt: 1200, Ok: true},
	}).Error)

	models, err := queryModelAvailability(1000, 2000)
	require.NoError(t, err)
	assert.Equal(t, []ModelAvailability{{
		ModelName:        "m",
		SuccessCount:     1,
		StreamErrorCount: 1,
		FailedCount:      1,
		ClientFaultCount: 2,
		TotalTokens:      15,
		LastCalledAt:     1104,
	}}, models)
}

func TestQueryModelAvailabilityUsesClosedWindow(t *testing.T) {
	setupRelayAttemptLogDB(t)
	require.NoError(t, LOG_DB.Create(&[]RelayAttempt{
		{ModelName: "m", CreatedAt: 999, Ok: true},
		{ModelName: "m", CreatedAt: 1000, Ok: true},
		{ModelName: "m", CreatedAt: 2000, Ok: false, OutcomeCode: "upstream_5xx"},
		{ModelName: "m", CreatedAt: 2001, Ok: false, OutcomeCode: "upstream_5xx"},
	}).Error)

	models, err := queryModelAvailability(1000, 2000)
	require.NoError(t, err)
	assert.Equal(t, []ModelAvailability{{
		ModelName:    "m",
		SuccessCount: 1,
		FailedCount:  1,
		LastCalledAt: 2000,
	}}, models)
}

func TestQueryModelAvailabilitySplitsInterruptedAndModelFailures(t *testing.T) {
	setupRelayAttemptLogDB(t)
	require.NoError(t, LOG_DB.Create(&[]RelayAttempt{
		{ModelName: "m", CreatedAt: 1500, Ok: false, OutcomeCode: "stream_interrupted"},
		{ModelName: "m", CreatedAt: 1501, Ok: false, OutcomeCode: "stream_interrupted"},
		{ModelName: "m", CreatedAt: 1502, Ok: false, OutcomeCode: "empty_response"},
		{ModelName: "m", CreatedAt: 1503, Ok: false, OutcomeCode: "context_length_exceeded"},
	}).Error)

	models, err := queryModelAvailability(1000, 2000)
	require.NoError(t, err)
	assert.Equal(t, []ModelAvailability{{
		ModelName:        "m",
		StreamErrorCount: 2,
		FailedCount:      1,
		ClientFaultCount: 1,
		LastCalledAt:     1503,
	}}, models)
}

func TestGetRecentModelAvailabilityFiltersAfterCache(t *testing.T) {
	setupRelayAttemptLogDB(t)
	resetCache := func() {
		modelAvailabilityCacheMu.Lock()
		clear(modelAvailabilityCache)
		modelAvailabilityCacheMu.Unlock()
	}
	resetCache()
	t.Cleanup(resetCache)

	createdAt := time.Now().Unix() - 120
	require.NoError(t, LOG_DB.Create(&[]RelayAttempt{
		{ModelName: "m-a", CreatedAt: createdAt, Ok: true},
		{ModelName: "m-b", CreatedAt: createdAt, Ok: false, OutcomeCode: "upstream_5xx"},
	}).Error)

	subset, err := GetRecentModelAvailability(10, map[string]struct{}{"m-a": {}})
	require.NoError(t, err)
	assert.Equal(t, 10, subset.Minutes)
	assert.Equal(t, int64(600), subset.EndTimestamp-subset.StartTimestamp)
	assert.Zero(t, subset.EndTimestamp%60)
	assert.Equal(t, []ModelAvailability{{ModelName: "m-a", SuccessCount: 1, LastCalledAt: createdAt}}, subset.Models)

	empty, err := GetRecentModelAvailability(10, map[string]struct{}{})
	require.NoError(t, err)
	assert.NotNil(t, empty.Models)
	assert.Empty(t, empty.Models)

	// Caller filters must not alter the shared cache.
	all, err := GetRecentModelAvailability(10, nil)
	require.NoError(t, err)
	assert.Equal(t, []ModelAvailability{
		{ModelName: "m-a", SuccessCount: 1, LastCalledAt: createdAt},
		{ModelName: "m-b", FailedCount: 1, LastCalledAt: createdAt},
	}, all.Models)
}

func TestQueryModelAvailabilityAggregatesTTFT(t *testing.T) {
	setupRelayAttemptLogDB(t)
	ttft1, ttft2, ttft3 := int64(100), int64(300), int64(0)
	require.NoError(t, LOG_DB.Create(&[]RelayAttempt{
		{ModelName: "m", CreatedAt: 1100, Ok: true, TtftMs: &ttft1},
		{ModelName: "m", CreatedAt: 1101, Ok: false, OutcomeCode: "stream_interrupted", TtftMs: &ttft2},
		{ModelName: "m", CreatedAt: 1102, Ok: true, TtftMs: &ttft3},
		{ModelName: "m", CreatedAt: 1103, Ok: true},
	}).Error)

	models, err := queryModelAvailability(1000, 2000)
	require.NoError(t, err)
	require.Len(t, models, 1)
	assert.Equal(t, int64(400), models[0].TtftSumMs)
	assert.Equal(t, int64(3), models[0].TtftCount)
}

func TestQueryModelAvailabilityTreatsLegacyNullAutoRoutedAsFalse(t *testing.T) {
	setupRelayAttemptLogDB(t)
	require.NoError(t, LOG_DB.Create(&[]RelayAttempt{
		{ModelName: "legacy", CreatedAt: 1100, Ok: false, OutcomeCode: "invalid_request", InternalErrCode: "400"},
		{ModelName: "legacy", CreatedAt: 1101, Ok: false, OutcomeCode: "client_cancelled", TotalMs: 60000},
	}).Error)
	require.NoError(t, LOG_DB.Exec("UPDATE relay_attempts SET auto_routed = NULL").Error)

	models, err := queryModelAvailability(1000, 2000)
	require.NoError(t, err)
	assert.Equal(t, []ModelAvailability{{
		ModelName:        "legacy",
		ClientFaultCount: 2,
		LastCalledAt:     1101,
	}}, models)
}

func TestGetRecentModelAvailabilityKeepsStaleWindowOnFailure(t *testing.T) {
	setupRelayAttemptLogDB(t)
	resetCache := func() {
		modelAvailabilityCacheMu.Lock()
		clear(modelAvailabilityCache)
		modelAvailabilityCacheMu.Unlock()
	}
	resetCache()
	t.Cleanup(resetCache)

	createdAt := time.Now().Unix() - 60
	require.NoError(t, LOG_DB.Create(&RelayAttempt{
		ModelName: "m", CreatedAt: createdAt, Ok: true,
	}).Error)
	first, err := GetRecentModelAvailability(10, nil)
	require.NoError(t, err)
	require.Len(t, first.Models, 1)

	require.NoError(t, LOG_DB.Migrator().DropTable(&RelayAttempt{}))
	stale, err := loadRecentModelAvailability(10, first.EndTimestamp+60, time.Now().Add(time.Minute))
	require.NoError(t, err)
	assert.Equal(t, first.EndTimestamp, stale.EndTimestamp)
	assert.Equal(t, first.Models, stale.Models)
}
