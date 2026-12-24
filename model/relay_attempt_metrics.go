package model

import (
	"fmt"
	"strconv"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"gorm.io/gorm"
)

// RelayAttemptPerfBucket is one hourly bucket of model performance aggregated
// from relay_attempts. Only attempts attributable to the model are counted:
// caller faults are excluded from every counter.
type RelayAttemptPerfBucket struct {
	ModelName      string `gorm:"column:model_name"`
	Group          string `gorm:"column:perf_group"`
	BucketTs       int64  `gorm:"column:bucket_ts"`
	RequestCount   int64  `gorm:"column:request_count"`
	SuccessCount   int64  `gorm:"column:success_count"`
	TotalLatencyMs int64  `gorm:"column:total_latency_ms"`
	TtftSumMs      int64  `gorm:"column:ttft_sum_ms"`
	TtftCount      int64  `gorm:"column:ttft_count"`
	OutputTokens   int64  `gorm:"column:output_tokens"`
	GenerationMs   int64  `gorm:"column:generation_ms"`
}

// AutoAttemptMetric is a model's scored attempt outcomes for the auto router's
// success-rate window.
type AutoAttemptMetric struct {
	ModelName string `gorm:"column:model_name"`
	Successes int64  `gorm:"column:successes"`
	Failures  int64  `gorm:"column:failures"`
	TtftSumMs int64  `gorm:"column:ttft_sum_ms"`
	TtftCount int64  `gorm:"column:ttft_count"`
}

func relayAttemptBucketExpr(column string, bucketSeconds int64) (string, bool) {
	if bucketSeconds <= 0 {
		bucketSeconds = 3600
	}
	size := strconv.FormatInt(bucketSeconds, 10)
	switch common.LogDatabaseType() {
	case common.DatabaseTypeSQLite, common.DatabaseTypePostgreSQL:
		return "(" + column + " / " + size + ") * " + size, true
	case common.DatabaseTypeMySQL:
		return "CAST(FLOOR(" + column + " / " + size + ") * " + size + " AS SIGNED)", true
	case common.DatabaseTypeClickHouse:
		return "intDiv(" + column + ", " + size + ") * " + size, true
	default:
		return "", false
	}
}

// relayAttemptMetricReadDB excludes realtime sessions, whose long-lived
// connection duration would distort availability and performance metrics.
func relayAttemptMetricReadDB() *gorm.DB {
	return relayAttemptReadDB().Where("relay_format <> ?", types.RelayFormatOpenAIRealtime)
}

// RelayAttemptMinuteUsage 是一个模型在某一分钟内的请求数和 token 数。
type RelayAttemptMinuteUsage struct {
	ModelName    string `gorm:"column:model_name"`
	BucketTs     int64  `gorm:"column:bucket_ts"`
	RequestCount int64  `gorm:"column:request_count"`
	TotalTokens  int64  `gorm:"column:total_tokens"`
}

// QueryRelayAttemptMinuteUsage aggregates every logged attempt into one-minute
// buckets per model over [startTimestamp, endTimestamp). Counts and tokens use
// the same definition as the model availability table.
func QueryRelayAttemptMinuteUsage(startTimestamp, endTimestamp int64) ([]RelayAttemptMinuteUsage, error) {
	bucketExpr, ok := relayAttemptBucketExpr("created_at", 60)
	if !ok {
		return nil, fmt.Errorf("relay attempt metrics unsupported on log database type: %s", common.LogDatabaseType())
	}
	var rows []RelayAttemptMinuteUsage
	err := relayAttemptMetricReadDB().
		Select("model_name, "+bucketExpr+" AS bucket_ts, "+
			"COUNT(*) AS request_count, "+
			"COALESCE(SUM(COALESCE(input_tokens_actual, 0) + COALESCE(output_tokens_actual, 0)), 0) AS total_tokens").
		Where("created_at >= ? AND created_at < ?", startTimestamp, endTimestamp).
		Where("model_name <> ''").
		Group("model_name, " + bucketExpr).
		Scan(&rows).Error
	return rows, err
}

// relayAttemptClientFaultExpr returns a SQL boolean expression matching
// attempts whose outcome is a caller fault. It mirrors attemptlog.JudgesModel
// using only persisted attempt fields.
func relayAttemptClientFaultExpr() string {
	const autoRouted = "COALESCE(auto_routed, false)"
	return "((outcome_code = 'invalid_request' AND COALESCE(internal_err_code, '') <> 'model_not_found' AND " + autoRouted + " = false) " +
		"OR (outcome_code = 'client_cancelled' AND NOT (" + autoRouted + " = true AND ttft_ms IS NULL AND total_ms >= 60000)) " +
		"OR outcome_code IN ('context_length_exceeded', 'quota_exhausted'))"
}

// queryRelayAttemptModelAvailability aggregates attempt outcomes by the model
// each attempt requested. Success, interrupted and model-side failure counts
// cover model-scored attempts; caller faults are reported separately so they
// can be excluded from availability.
func queryRelayAttemptModelAvailability(startTimestamp, endTimestamp int64) ([]ModelAvailability, error) {
	var rows []ModelAvailability
	const streamInterrupted = "stream_interrupted"
	clientFault := relayAttemptClientFaultExpr()
	modelScored := "NOT (" + clientFault + ")"
	err := relayAttemptMetricReadDB().
		Select("model_name, "+
			"COALESCE(SUM(CASE WHEN ok = true THEN 1 ELSE 0 END), 0) AS success_count, "+
			"COALESCE(SUM(CASE WHEN ok = false AND "+modelScored+" AND outcome_code = '"+streamInterrupted+"' THEN 1 ELSE 0 END), 0) AS stream_error_count, "+
			"COALESCE(SUM(CASE WHEN ok = false AND "+modelScored+" AND outcome_code <> '"+streamInterrupted+"' THEN 1 ELSE 0 END), 0) AS failed_count, "+
			"COALESCE(SUM(CASE WHEN "+clientFault+" THEN 1 ELSE 0 END), 0) AS client_fault_count, "+
			"COALESCE(SUM(COALESCE(input_tokens_actual, 0) + COALESCE(output_tokens_actual, 0)), 0) AS total_tokens, "+
			"COALESCE(SUM(CASE WHEN ttft_ms IS NOT NULL THEN COALESCE(ttft_ms, 0) ELSE 0 END), 0) AS ttft_sum_ms, "+
			"COALESCE(SUM(CASE WHEN ttft_ms IS NOT NULL THEN 1 ELSE 0 END), 0) AS ttft_count, "+
			"MAX(created_at) AS last_called_at").
		Where("created_at >= ? AND created_at <= ?", startTimestamp, endTimestamp).
		Where("model_name <> ''").
		Group("model_name").
		Scan(&rows).Error
	return rows, err
}

// QueryAutoAttemptMetrics aggregates model-scored attempts by the model each
// attempt requested. Client faults are excluded so the result has the same
// meaning as the auto router's success rate.
func QueryAutoAttemptMetrics(startTimestamp, endTimestamp int64, models []string) ([]AutoAttemptMetric, error) {
	if models != nil && len(models) == 0 {
		return nil, nil
	}
	query := relayAttemptMetricReadDB().
		Select("model_name, "+
			"COALESCE(SUM(CASE WHEN ok = true THEN 1 ELSE 0 END), 0) AS successes, "+
			"COALESCE(SUM(CASE WHEN ok = false THEN 1 ELSE 0 END), 0) AS failures, "+
			"COALESCE(SUM(CASE WHEN ttft_ms IS NOT NULL THEN COALESCE(ttft_ms, 0) ELSE 0 END), 0) AS ttft_sum_ms, "+
			"COALESCE(SUM(CASE WHEN ttft_ms IS NOT NULL THEN 1 ELSE 0 END), 0) AS ttft_count").
		Where("created_at >= ? AND created_at <= ?", startTimestamp, endTimestamp).
		Where("model_name <> ''").
		Where("NOT (" + relayAttemptClientFaultExpr() + ")")
	if len(models) > 0 {
		query = query.Where("model_name IN ?", models)
	}
	var rows []AutoAttemptMetric
	err := query.Group("model_name").Scan(&rows).Error
	return rows, err
}

// QueryRelayAttemptPerfBuckets aggregates model-scored attempts into
// bucketSeconds-wide buckets by model and group. A nil groups slice means all
// groups; an empty non-nil slice means none. The same convention applies to
// models.
func QueryRelayAttemptPerfBuckets(startTimestamp, endTimestamp, bucketSeconds int64, groups, models []string) ([]RelayAttemptPerfBucket, error) {
	if (groups != nil && len(groups) == 0) || (models != nil && len(models) == 0) {
		return nil, nil
	}
	bucketExpr, ok := relayAttemptBucketExpr("created_at", bucketSeconds)
	if !ok {
		return nil, fmt.Errorf("relay attempt metrics unsupported on log database type: %s", common.LogDatabaseType())
	}
	query := relayAttemptMetricReadDB().
		Select("model_name, using_group AS perf_group, "+bucketExpr+" AS bucket_ts, "+
			"COUNT(*) AS request_count, "+
			"COALESCE(SUM(CASE WHEN ok = true THEN 1 ELSE 0 END), 0) AS success_count, "+
			"COALESCE(SUM(total_ms), 0) AS total_latency_ms, "+
			"COALESCE(SUM(CASE WHEN is_stream = true AND ttft_ms IS NOT NULL THEN COALESCE(ttft_ms, 0) ELSE 0 END), 0) AS ttft_sum_ms, "+
			"COALESCE(SUM(CASE WHEN is_stream = true AND ttft_ms IS NOT NULL THEN 1 ELSE 0 END), 0) AS ttft_count, "+
			"COALESCE(SUM(CASE WHEN COALESCE(output_tokens_actual, 0) > 0 THEN output_tokens_actual ELSE 0 END), 0) AS output_tokens, "+
			"COALESCE(SUM(CASE WHEN COALESCE(output_tokens_actual, 0) > 0 THEN "+
			"CASE WHEN is_stream = true AND ttft_ms IS NOT NULL AND total_ms > COALESCE(ttft_ms, 0) THEN total_ms - COALESCE(ttft_ms, 0) ELSE total_ms END "+
			"ELSE 0 END), 0) AS generation_ms").
		Where("created_at >= ? AND created_at <= ?", startTimestamp, endTimestamp).
		Where("NOT (" + relayAttemptClientFaultExpr() + ")").
		Where("model_name <> ''")
	if groups != nil {
		query = query.Where("using_group IN ?", groups)
	}
	if len(models) > 0 {
		query = query.Where("model_name IN ?", models)
	}
	var rows []RelayAttemptPerfBucket
	err := query.Group("model_name, using_group, " + bucketExpr).Scan(&rows).Error
	return rows, err
}
