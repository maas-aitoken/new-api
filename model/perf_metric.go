package model

import (
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// PerfMetricSourceTask identifies samples recorded by async task flows.
// Relay attempts are not stored here; their metrics come from relay_attempts.
const PerfMetricSourceTask = "task"

// PerfMetric stores aggregated performance metrics for the model square.
// Relay samples are served from relay_attempts; this table holds task samples.
type PerfMetric struct {
	Id             int    `json:"id" gorm:"primaryKey"`
	ModelName      string `json:"model_name" gorm:"size:128;uniqueIndex:idx_perf_model_group_bucket,priority:1"`
	Group          string `json:"group" gorm:"column:group;size:64;uniqueIndex:idx_perf_model_group_bucket,priority:2"`
	BucketTs       int64  `json:"bucket_ts" gorm:"uniqueIndex:idx_perf_model_group_bucket,priority:3;index:idx_perf_bucket_ts"`
	Source         string `json:"source" gorm:"size:32;index:idx_perf_source"`
	RequestCount   int64  `json:"-" gorm:"default:0"`
	SuccessCount   int64  `json:"-" gorm:"default:0"`
	TotalLatencyMs int64  `json:"-" gorm:"default:0"`
	TtftSumMs      int64  `json:"-" gorm:"default:0"`
	TtftCount      int64  `json:"-" gorm:"default:0"`
	OutputTokens   int64  `json:"-" gorm:"default:0"`
	GenerationMs   int64  `json:"-" gorm:"default:0"`
}

// perfMetricUpsertExpr adds the new sample to an existing task bucket, but
// replaces a legacy bucket whose counts mixed relay and task samples.
func perfMetricUpsertExpr(column string) string {
	return "CASE WHEN COALESCE(perf_metrics.source, '') = ? THEN perf_metrics." + column + " + ? ELSE ? END"
}

func (PerfMetric) TableName() string {
	return "perf_metrics"
}

func UpsertPerfMetric(metric *PerfMetric) error {
	if metric == nil || metric.RequestCount == 0 {
		return nil
	}
	if metric.Source == "" {
		metric.Source = PerfMetricSourceTask
	}
	// source is assigned last: MySQL evaluates ON DUPLICATE KEY UPDATE
	// assignments left to right, and the counter expressions read the old
	// source to decide between adding and replacing.
	updates := clause.Set{
		{Column: clause.Column{Name: "request_count"}, Value: gorm.Expr(perfMetricUpsertExpr("request_count"), metric.Source, metric.RequestCount, metric.RequestCount)},
		{Column: clause.Column{Name: "success_count"}, Value: gorm.Expr(perfMetricUpsertExpr("success_count"), metric.Source, metric.SuccessCount, metric.SuccessCount)},
		{Column: clause.Column{Name: "total_latency_ms"}, Value: gorm.Expr(perfMetricUpsertExpr("total_latency_ms"), metric.Source, metric.TotalLatencyMs, metric.TotalLatencyMs)},
		{Column: clause.Column{Name: "ttft_sum_ms"}, Value: gorm.Expr(perfMetricUpsertExpr("ttft_sum_ms"), metric.Source, metric.TtftSumMs, metric.TtftSumMs)},
		{Column: clause.Column{Name: "ttft_count"}, Value: gorm.Expr(perfMetricUpsertExpr("ttft_count"), metric.Source, metric.TtftCount, metric.TtftCount)},
		{Column: clause.Column{Name: "output_tokens"}, Value: gorm.Expr(perfMetricUpsertExpr("output_tokens"), metric.Source, metric.OutputTokens, metric.OutputTokens)},
		{Column: clause.Column{Name: "generation_ms"}, Value: gorm.Expr(perfMetricUpsertExpr("generation_ms"), metric.Source, metric.GenerationMs, metric.GenerationMs)},
		{Column: clause.Column{Name: "source"}, Value: metric.Source},
	}
	return DB.Clauses(clause.OnConflict{
		Columns: []clause.Column{
			{Name: "model_name"},
			{Name: "group"},
			{Name: "bucket_ts"},
		},
		DoUpdates: updates,
	}).Create(metric).Error
}

func GetPerfMetrics(modelName string, group string, startTs int64, endTs int64) ([]PerfMetric, error) {
	var metrics []PerfMetric
	query := DB.Model(&PerfMetric{}).
		Where("model_name = ? AND bucket_ts >= ? AND bucket_ts <= ? AND source = ?", modelName, startTs, endTs, PerfMetricSourceTask)
	if group != "" {
		query = query.Where(commonGroupCol+" = ?", group)
	}
	err := query.Order("bucket_ts ASC").Find(&metrics).Error
	return metrics, err
}

type PerfMetricSummary struct {
	ModelName      string `json:"model_name"`
	RequestCount   int64  `json:"request_count"`
	SuccessCount   int64  `json:"success_count"`
	TotalLatencyMs int64  `json:"total_latency_ms"`
	OutputTokens   int64  `json:"output_tokens"`
	GenerationMs   int64  `json:"generation_ms"`
}

type PerfMetricSummaryBucket struct {
	ModelName      string `json:"model_name"`
	BucketTs       int64  `json:"bucket_ts"`
	RequestCount   int64  `json:"request_count"`
	SuccessCount   int64  `json:"success_count"`
	TotalLatencyMs int64  `json:"total_latency_ms"`
	OutputTokens   int64  `json:"output_tokens"`
	GenerationMs   int64  `json:"generation_ms"`
}

func GetPerfMetricsSummaryAll(startTs int64, endTs int64, groups []string) ([]PerfMetricSummary, error) {
	var summaries []PerfMetricSummary
	query := DB.Model(&PerfMetric{}).
		Select("model_name, SUM(request_count) as request_count, SUM(success_count) as success_count, SUM(total_latency_ms) as total_latency_ms, SUM(output_tokens) as output_tokens, SUM(generation_ms) as generation_ms").
		Where("bucket_ts >= ? AND bucket_ts <= ? AND source = ?", startTs, endTs, PerfMetricSourceTask)
	if groups != nil {
		if len(groups) == 0 {
			return summaries, nil
		}
		query = query.Where(commonGroupCol+" IN ?", groups)
	}
	err := query.
		Group("model_name").
		Having("SUM(request_count) > 0").
		Find(&summaries).Error
	return summaries, err
}

func GetPerfMetricsSummaryBucketsAll(startTs int64, endTs int64, groups []string) ([]PerfMetricSummaryBucket, error) {
	return getPerfMetricsSummaryBuckets(startTs, endTs, groups, nil)
}

func GetPerfMetricsSummaryBucketsForModels(startTs int64, endTs int64, groups, models []string) ([]PerfMetricSummaryBucket, error) {
	if models != nil && len(models) == 0 {
		return nil, nil
	}
	return getPerfMetricsSummaryBuckets(startTs, endTs, groups, models)
}

func getPerfMetricsSummaryBuckets(startTs int64, endTs int64, groups, models []string) ([]PerfMetricSummaryBucket, error) {
	var summaries []PerfMetricSummaryBucket
	query := DB.Model(&PerfMetric{}).
		Select("model_name, bucket_ts, SUM(request_count) as request_count, SUM(success_count) as success_count, SUM(total_latency_ms) as total_latency_ms, SUM(output_tokens) as output_tokens, SUM(generation_ms) as generation_ms").
		Where("bucket_ts >= ? AND bucket_ts <= ? AND source = ?", startTs, endTs, PerfMetricSourceTask)
	if groups != nil {
		if len(groups) == 0 {
			return summaries, nil
		}
		query = query.Where(commonGroupCol+" IN ?", groups)
	}
	if len(models) > 0 {
		query = query.Where("model_name IN ?", models)
	}
	err := query.
		Group("model_name, bucket_ts").
		Having("SUM(request_count) > 0").
		Order("bucket_ts ASC").
		Find(&summaries).Error
	return summaries, err
}

// GetRecentPerfMetricSuccessBuckets reads the latest nonempty hours within
// the supplied history window, independently of the summary's reporting window.
func GetRecentPerfMetricSuccessBuckets(modelName string, startTs int64, endTs int64, groups []string, limit int) ([]PerfMetricSummaryBucket, error) {
	if modelName == "" || limit <= 0 || (groups != nil && len(groups) == 0) {
		return nil, nil
	}
	const hourBucket = "bucket_ts - (bucket_ts % 3600)"
	query := DB.Model(&PerfMetric{}).
		Select("model_name, "+hourBucket+" AS bucket_ts, SUM(request_count) AS request_count, SUM(success_count) AS success_count").
		Where("model_name = ? AND bucket_ts >= ? AND bucket_ts <= ? AND request_count > 0 AND source = ?", modelName, startTs, endTs, PerfMetricSourceTask)
	if groups != nil {
		query = query.Where(commonGroupCol+" IN ?", groups)
	}
	var buckets []PerfMetricSummaryBucket
	err := query.Group("model_name, " + hourBucket).
		Order("bucket_ts DESC").Limit(limit).Find(&buckets).Error
	return buckets, err
}

func DeletePerfMetricsBefore(cutoffTs int64) error {
	if cutoffTs <= 0 {
		return nil
	}
	return DB.Where("bucket_ts < ?", cutoffTs).Delete(&PerfMetric{}).Error
}

func PerfMetricStartTime(hours int) int64 {
	if hours <= 0 {
		hours = 24
	}
	return time.Now().Add(-time.Duration(hours) * time.Hour).Unix()
}
