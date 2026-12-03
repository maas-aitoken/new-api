package model

import (
	"fmt"
	"strings"

	"github.com/QuantumNous/new-api/common"
)

// MinuteUsageParams selects the logs behind GetMinuteUsage.
type MinuteUsageParams struct {
	Start     int64
	End       int64
	ModelName string
	// UserID > 0 restricts the usage to one user, iSelf requests attributed like the hourly charts.
	UserID int
	// TokenID > 0 keeps only the traffic of that API key.
	TokenID int
	// Iself keeps only the iSelf traffic made for UserID, whichever account recorded it.
	Iself bool
}

// MinuteUsagePoint has the fields of a /api/data/self chart row, per minute.
type MinuteUsagePoint struct {
	ModelName string `json:"model_name" gorm:"column:model_name"`
	// CreatedAt is the start of the minute.
	CreatedAt int64 `json:"created_at" gorm:"column:minute_bucket"`
	Count     int64 `json:"count" gorm:"column:request_count"`
	Quota     int64 `json:"quota" gorm:"column:quota"`
	TokenUsed int64 `json:"token_used" gorm:"column:token_used"`
}

// GetMinuteUsage totals consumption logs per minute and model. The hourly
// quota_data cannot answer ranges shorter than an hour, so this reads logs.
func GetMinuteUsage(params MinuteUsageParams) ([]MinuteUsagePoint, error) {
	var minuteExpr string
	switch common.LogDatabaseType() {
	case common.DatabaseTypeMySQL:
		minuteExpr = "(logs.created_at DIV 60) * 60"
	case common.DatabaseTypeClickHouse:
		minuteExpr = "intDiv(logs.created_at, 60) * 60"
	case common.DatabaseTypePostgreSQL, common.DatabaseTypeSQLite:
		minuteExpr = "(logs.created_at / 60) * 60"
	default:
		return nil, fmt.Errorf("unsupported log database type: %s", common.LogDatabaseType())
	}

	// Columns are qualified: ClickHouse substitutes select aliases into WHERE.
	query := logReadTableDB().
		Where("logs.type = ?", LogTypeConsume).
		Where("logs.created_at >= ? AND logs.created_at <= ?", params.Start, params.End)
	if modelName := strings.TrimSpace(params.ModelName); modelName != "" {
		query = query.Where("logs.model_name = ?", modelName)
	}
	if params.TokenID > 0 {
		query = query.Where("logs.token_id = ?", params.TokenID)
	}
	scope := usageScope{UserID: params.UserID}
	if params.Iself {
		condition, args, err := iselfOwnLogFilter(params.UserID)
		if err != nil {
			return nil, err
		}
		query = query.Where(condition, args...)
	} else if !scope.IsZero() {
		condition, args, err := iselfAttributedLogFilter(scope, params.Start, params.End, params.ModelName)
		if err != nil {
			return nil, err
		}
		query = query.Where(condition, args...)
	}

	points := make([]MinuteUsagePoint, 0)
	err := query.
		Select(minuteExpr + " AS minute_bucket, logs.model_name AS model_name, COUNT(*) AS request_count, " +
			"COALESCE(SUM(logs.quota), 0) AS quota, COALESCE(SUM(logs.prompt_tokens + logs.completion_tokens), 0) AS token_used").
		Group(minuteExpr + ", logs.model_name").
		Order("minute_bucket ASC, model_name ASC").
		Scan(&points).Error
	if err != nil {
		return nil, err
	}
	return points, nil
}
