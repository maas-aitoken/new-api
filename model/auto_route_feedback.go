package model

import (
	"context"
	"strings"

	"github.com/QuantumNous/new-api/common"
)

const (
	AutoRouteFeedbackRatingUp   = 1
	AutoRouteFeedbackRatingDown = -1

	autoRouteFeedbackInsertChunk = 50
)

// AutoRouteFeedback 记录用户点击响应末尾反馈短链后确认提交的路由效果评价。
// 独立成表存于日志库（ClickHouse / SQLite / MySQL / PostgreSQL），不混入 auto_route_logs；
// 追加写语义（用户改选或补标签会追加新行），读取按 created_at 倒序取最新一条。
type AutoRouteFeedback struct {
	Id        int64 `json:"id" gorm:"primaryKey"`
	CreatedAt int64 `json:"created_at" gorm:"bigint;index"`
	// RouteRequestId 是第 1 步真正调策略写 auto_route_logs 时的 request_id（用于与 auto_route_logs 关联）。
	RouteRequestId string `json:"route_request_id" gorm:"type:varchar(64);index"`
	// AnswerRequestId 是实际输出终态回答并附带反馈链接的那次请求 request_id（单步对话与 RouteRequestId 相同）。
	AnswerRequestId string `json:"answer_request_id" gorm:"type:varchar(64);index"`
	ShortCode       string `json:"short_code" gorm:"type:varchar(32);index"`
	UserId          int    `json:"user_id" gorm:"index"`
	TokenId         int    `json:"token_id" gorm:"index"`
	UsingGroup      string `json:"using_group" gorm:"type:varchar(64)"`
	StrategyId      string `json:"strategy_id" gorm:"type:varchar(64);index"`
	ExperimentId    string `json:"experiment_id" gorm:"type:varchar(64)"`
	Variant         string `json:"variant" gorm:"type:varchar(64)"`
	Model           string `json:"model" gorm:"type:varchar(255);index"`
	Effort          string `json:"effort" gorm:"type:varchar(16)"`
	TaskType        string `json:"task_type" gorm:"type:varchar(64)"`
	Preference      string `json:"preference" gorm:"type:varchar(16)"`
	// Rating: 1=满意，-1=不佳。
	Rating int `json:"rating" gorm:"index"`
	// Tags 是用户点选的快捷原因标签（JSON 字符串数组）。
	Tags string `json:"tags" gorm:"type:text"`
	// Comment 是用户填写的可选备注文本。
	Comment string `json:"comment" gorm:"type:text"`
	// Meta 是策略在 RouteResponse.feedback.meta 中原样透传的诊断元数据（JSON）。
	Meta string `json:"meta" gorm:"type:text"`
}

// BatchInsertAutoRouteFeedbacks 向日志库批量追加用户路由反馈记录。
func BatchInsertAutoRouteFeedbacks(rows []*AutoRouteFeedback) error {
	if len(rows) == 0 || LOG_DB == nil {
		return nil
	}
	return LOG_DB.CreateInBatches(rows, autoRouteFeedbackInsertChunk).Error
}

// GetLatestAutoRouteFeedbacksByRouteRequestIds 批量查询一组选路请求 ID 各自最新的用户反馈。
func GetLatestAutoRouteFeedbacksByRouteRequestIds(routeRequestIds []string) (map[string]AutoRouteFeedback, error) {
	if len(routeRequestIds) == 0 || LOG_DB == nil {
		return nil, nil
	}
	seen := make(map[string]bool, len(routeRequestIds))
	ids := make([]string, 0, len(routeRequestIds))
	for _, id := range routeRequestIds {
		id = strings.TrimSpace(id)
		if id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	order := "created_at DESC, id DESC"
	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		order = "created_at DESC, route_request_id DESC"
	}
	var rows []AutoRouteFeedback
	if err := autoRouteFeedbackReadDB().Where("route_request_id IN ?", ids).Order(order).Find(&rows).Error; err != nil {
		return nil, err
	}
	latest := make(map[string]AutoRouteFeedback, len(rows))
	for _, row := range rows {
		if _, exists := latest[row.RouteRequestId]; !exists {
			latest[row.RouteRequestId] = row
		}
	}
	return latest, nil
}

// GetLatestAutoRouteFeedbackByRequestId 按选路单或最终回答单 request_id 查询最新一条用户反馈。
func GetLatestAutoRouteFeedbackByRequestId(requestId string) (AutoRouteFeedback, bool, error) {
	requestId = strings.TrimSpace(requestId)
	if requestId == "" || LOG_DB == nil {
		return AutoRouteFeedback{}, false, nil
	}
	order := "created_at DESC, id DESC"
	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		order = "created_at DESC, route_request_id DESC"
	}
	var rows []AutoRouteFeedback
	err := autoRouteFeedbackReadDB().
		Where("route_request_id = ? OR answer_request_id = ?", requestId, requestId).
		Order(order).
		Limit(1).
		Find(&rows).Error
	if err != nil {
		return AutoRouteFeedback{}, false, err
	}
	if len(rows) == 0 {
		return AutoRouteFeedback{}, false, nil
	}
	return rows[0], true, nil
}

// CleanupAutoRouteFeedbacks 分块删除 before 之前的反馈记录（ClickHouse 靠表 TTL 过期）。
func CleanupAutoRouteFeedbacks(ctx context.Context, before int64) (int64, error) {
	return purgeBefore[AutoRouteFeedback](ctx, "AUTO_ROUTE_LOG_CLEANUP_CHUNK", before)
}

// HasAutoRouteFeedbacksBefore 报告是否还有 before 之前的反馈记录。
func HasAutoRouteFeedbacksBefore(before int64) bool {
	return hasRowsBefore[AutoRouteFeedback](before)
}
