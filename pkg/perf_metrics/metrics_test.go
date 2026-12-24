package perfmetrics

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupPerfMetricsTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	oldDB, oldLogDB, oldPath, oldMaster := model.DB, model.LOG_DB, common.SQLitePath, common.IsMasterNode
	oldMainType, oldLogType := common.MainDatabaseType(), common.LogDatabaseType()
	oldSQLDSN, hadSQLDSN := os.LookupEnv("SQL_DSN")
	oldLogDSN, hadLogDSN := os.LookupEnv("LOG_SQL_DSN")
	common.SQLitePath = filepath.Join(t.TempDir(), "perf.db")
	common.IsMasterNode = false
	require.NoError(t, os.Setenv("SQL_DSN", "local"))
	require.NoError(t, os.Unsetenv("LOG_SQL_DSN"))
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	t.Cleanup(func() {
		if model.DB != nil {
			if sqlDB, err := model.DB.DB(); err == nil {
				_ = sqlDB.Close()
			}
		}
		model.DB, model.LOG_DB = oldDB, oldLogDB
		common.SQLitePath, common.IsMasterNode = oldPath, oldMaster
		common.SetDatabaseTypes(oldMainType, oldLogType)
		if hadSQLDSN {
			_ = os.Setenv("SQL_DSN", oldSQLDSN)
		} else {
			_ = os.Unsetenv("SQL_DSN")
		}
		if hadLogDSN {
			_ = os.Setenv("LOG_SQL_DSN", oldLogDSN)
		} else {
			_ = os.Unsetenv("LOG_SQL_DSN")
		}
	})
	require.NoError(t, model.InitDB())
	if model.LOG_DB == nil {
		model.LOG_DB = model.DB
	}
	db := model.DB
	require.NoError(t, db.Migrator().DropTable(&model.PerfMetric{}, &model.RelayAttempt{}))
	require.NoError(t, db.AutoMigrate(&model.PerfMetric{}, &model.RelayAttempt{}))
	return db
}

func TestQueryWindowIncludesCurrentHour(t *testing.T) {
	now := time.Date(2026, 9, 14, 12, 37, 0, 0, time.UTC)
	start, end := queryWindow(now, 24)
	assert.Equal(t, time.Date(2026, 9, 13, 13, 0, 0, 0, time.UTC).Unix(), start)
	assert.Equal(t, now.Unix(), end)
}

func TestHourlySuccessSeriesWeightsSmallerBuckets(t *testing.T) {
	points := recentSuccessSeries(map[int64]counters{
		3600: {requestCount: 100, successCount: 100},
		3900: {requestCount: 1},
		7200: {requestCount: 1, successCount: 1},
	})
	assert.Equal(t, []SuccessRatePoint{{Ts: 3600, SuccessRate: 99.01}, {Ts: 7200, SuccessRate: 100}}, points)
}

func TestRecentHistoryRejectsOversizedModelLists(t *testing.T) {
	_, err := QuerySummaryAll(24, nil, make([]string, 51)...)
	require.EqualError(t, err, "Invalid parameters")
}

func TestQueryMergesRelayAttemptsAndTaskMetrics(t *testing.T) {
	db := setupPerfMetricsTestDB(t)
	now := time.Now()
	createdAt := now.Unix() - 10
	ttft := int64(100)
	inputTokens := int32(10)
	outputTokens := int32(50)
	require.NoError(t, db.Create(&[]model.RelayAttempt{
		{ModelName: "relay-model", UsingGroup: "a", CreatedAt: createdAt, Ok: true, IsStream: true, TtftMs: &ttft, TotalMs: 1100, InputTokensActual: &inputTokens, OutputTokensActual: &outputTokens},
		{ModelName: "relay-model", UsingGroup: "a", CreatedAt: createdAt, Ok: false, OutcomeCode: "upstream_5xx", TotalMs: 200},
		// Caller faults are excluded from model performance.
		{ModelName: "relay-model", UsingGroup: "a", CreatedAt: createdAt, Ok: false, OutcomeCode: "invalid_request", InternalErrCode: "400"},
		// A different group must not leak into a group-restricted query.
		{ModelName: "relay-model", UsingGroup: "b", CreatedAt: createdAt, Ok: false, OutcomeCode: "upstream_5xx"},
	}).Error)

	// Legacy rows with no source are not task metrics and must be ignored.
	require.NoError(t, db.Create(&model.PerfMetric{ModelName: "legacy-model", Group: "a", BucketTs: now.Unix() - now.Unix()%3600, RequestCount: 100, SuccessCount: 100, TotalLatencyMs: 100000}).Error)
	// A task sample is stored with source=task and merged with relay metrics.
	require.NoError(t, model.UpsertPerfMetric(&model.PerfMetric{
		ModelName: "task-model", Group: "a", BucketTs: now.Unix() - now.Unix()%3600,
		RequestCount: 1, SuccessCount: 1, TotalLatencyMs: 2000, Source: model.PerfMetricSourceTask,
	}))

	groups := []string{"a"}
	got, err := Query(QueryParams{Model: "relay-model", Hours: 24, AllowedGroups: groups})
	require.NoError(t, err)
	require.NotNil(t, got.Summary)
	assert.Equal(t, int64(650), got.Summary.AvgLatencyMs)
	assert.InDelta(t, 50.0, got.Summary.SuccessRate, 0.01)
	assert.InDelta(t, 50.0, got.Summary.AvgTps, 0.01)
	require.Len(t, got.Groups, 1)
	assert.Equal(t, "a", got.Groups[0].Group)
	assert.Equal(t, int64(100), got.Groups[0].AvgTtftMs)

	summary, err := QuerySummaryAll(24, groups)
	require.NoError(t, err)
	models := map[string]ModelSummary{}
	for _, item := range summary.Models {
		models[item.ModelName] = item
	}
	assert.NotContains(t, models, "legacy-model")
	assert.Contains(t, models, "relay-model")
	assert.Contains(t, models, "task-model")
	assert.Equal(t, 50.0, models["relay-model"].SuccessRate)

	denied, err := Query(QueryParams{Model: "relay-model", Hours: 24, AllowedGroups: []string{}})
	require.NoError(t, err)
	assert.Nil(t, denied.Summary)
}

func TestRecordTaskResultWritesTaskSample(t *testing.T) {
	db := setupPerfMetricsTestDB(t)
	now := time.Now().Unix()
	RecordTaskResult(&model.Task{
		Status:     model.TaskStatusSuccess,
		Group:      "a",
		SubmitTime: now - 120,
		StartTime:  now - 100,
		FinishTime: now,
		Properties: model.Properties{OriginModelName: "video-model"},
	}, &relaycommon.TaskInfo{TotalTokens: 5000})

	var rows []model.PerfMetric
	require.NoError(t, db.Where("model_name = ?", "video-model").Find(&rows).Error)
	require.Len(t, rows, 1)
	assert.Equal(t, model.PerfMetricSourceTask, rows[0].Source)
	assert.Equal(t, int64(1), rows[0].RequestCount)
	assert.Equal(t, int64(1), rows[0].SuccessCount)
	assert.Equal(t, int64(120000), rows[0].TotalLatencyMs)
	assert.Equal(t, int64(5000), rows[0].OutputTokens)
}

func TestRecordImmediateTaskResultWritesSuccessOnly(t *testing.T) {
	db := setupPerfMetricsTestDB(t)
	info := &relaycommon.RelayInfo{OriginModelName: "image-model", UsingGroup: "a", StartTime: time.Now().Add(-2 * time.Second)}
	RecordImmediateTaskResult(info, relaycommon.FailTaskInfo("boom"))
	RecordImmediateTaskResult(info, &relaycommon.TaskInfo{Status: model.TaskStatusInProgress})
	RecordImmediateTaskResult(info, nil)
	RecordImmediateTaskResult(info, &relaycommon.TaskInfo{Status: model.TaskStatusSuccess, TotalTokens: 4096})

	var rows []model.PerfMetric
	require.NoError(t, db.Where("model_name = ?", "image-model").Find(&rows).Error)
	require.Len(t, rows, 1)
	assert.Equal(t, model.PerfMetricSourceTask, rows[0].Source)
	assert.Equal(t, int64(1), rows[0].RequestCount)
	assert.Equal(t, int64(1), rows[0].SuccessCount)
	assert.Equal(t, int64(4096), rows[0].OutputTokens)
}

func TestUpsertPerfMetricReplacesLegacyCountsWithTaskSample(t *testing.T) {
	db := setupPerfMetricsTestDB(t)
	bucket := time.Now().Unix() - time.Now().Unix()%3600
	legacy := &model.PerfMetric{
		ModelName: "task-model", Group: "a", BucketTs: bucket,
		RequestCount: 100, SuccessCount: 50,
	}
	require.NoError(t, db.Create(legacy).Error)
	require.NoError(t, model.UpsertPerfMetric(&model.PerfMetric{
		ModelName: "task-model", Group: "a", BucketTs: bucket,
		RequestCount: 1, SuccessCount: 1, Source: model.PerfMetricSourceTask,
	}))

	var row model.PerfMetric
	require.NoError(t, db.First(&row, legacy.Id).Error)
	assert.Equal(t, model.PerfMetricSourceTask, row.Source)
	assert.Equal(t, int64(1), row.RequestCount)
	assert.Equal(t, int64(1), row.SuccessCount)

	require.NoError(t, model.UpsertPerfMetric(&model.PerfMetric{
		ModelName: "task-model", Group: "a", BucketTs: bucket,
		RequestCount: 1, SuccessCount: 1, Source: model.PerfMetricSourceTask,
	}))
	require.NoError(t, db.First(&row, legacy.Id).Error)
	assert.Equal(t, int64(2), row.RequestCount)
	assert.Equal(t, int64(2), row.SuccessCount)
}

func TestQueryAlignsRelayBucketsWithConfiguredBucketTime(t *testing.T) {
	db := setupPerfMetricsTestDB(t)
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{"perf_metrics_setting.bucket_time": "5min"}))
	t.Cleanup(func() {
		_ = config.GlobalConfig.LoadFromDB(map[string]string{"perf_metrics_setting.bucket_time": "hour"})
	})
	now := time.Now().Unix()
	bucket := now - now%300 - 300
	require.NoError(t, db.Create(&model.RelayAttempt{
		ModelName: "bucket-model", UsingGroup: "a", CreatedAt: bucket, Ok: true,
	}).Error)
	require.NoError(t, model.UpsertPerfMetric(&model.PerfMetric{
		ModelName: "bucket-model", Group: "a", BucketTs: bucket,
		RequestCount: 1, SuccessCount: 1, Source: model.PerfMetricSourceTask,
	}))

	got, err := Query(QueryParams{Model: "bucket-model", Hours: 2, AllowedGroups: []string{"a"}})
	require.NoError(t, err)
	require.Len(t, got.Series, 1)
	assert.Equal(t, bucket, got.Series[0].Ts)
}

func TestQueryIgnoresNonStreamTTFTForTps(t *testing.T) {
	db := setupPerfMetricsTestDB(t)
	now := time.Now().Unix()
	ttft := int64(100)
	outputTokens := int32(100)
	require.NoError(t, db.Create(&model.RelayAttempt{
		ModelName: "image-model", UsingGroup: "a", CreatedAt: now - 10,
		Ok: true, IsStream: false, TtftMs: &ttft, TotalMs: 1000,
		OutputTokensActual: &outputTokens,
	}).Error)

	got, err := Query(QueryParams{Model: "image-model", Hours: 1, AllowedGroups: []string{"a"}})
	require.NoError(t, err)
	require.NotNil(t, got.Summary)
	require.Len(t, got.Groups, 1)
	assert.Zero(t, got.Groups[0].AvgTtftMs)
	assert.InDelta(t, 100.0, got.Summary.AvgTps, 0.01)
}
