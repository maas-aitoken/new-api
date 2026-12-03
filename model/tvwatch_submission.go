package model

import (
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	TvWatchStatusPending         = "pending"
	TvWatchStatusSubmitted       = "submitted"
	TvWatchStatusIgnored         = "ignored"
	TvWatchStatusSkippedExisting = "skipped_existing"
	TvWatchStatusFailed          = "failed"
)

// TvWatchSubmission 记录主库中每个 <渠道ID, 规范化上游模型名> 的纯度提测状态，
// 用复合唯一索引保证同一渠道指向同一上游模型的多个对外别名绝不重复触发提测。
// 该表只落在主库（SQLite / MySQL / PostgreSQL），不改动任何 ClickHouse 日志表结构。
type TvWatchSubmission struct {
	Id              int    `json:"id"`
	ChannelId       int    `json:"channel_id" gorm:"not null;uniqueIndex:uk_tvwatch_channel_upstream,priority:1;index"`
	ChannelName     string `json:"channel_name" gorm:"type:varchar(128)"`
	ExternalModel   string `json:"external_model" gorm:"type:varchar(180);not null;index"`
	UpstreamModel   string `json:"upstream_model" gorm:"type:varchar(180);not null;uniqueIndex:uk_tvwatch_channel_upstream,priority:2;index"`
	Status          string `json:"status" gorm:"type:varchar(32);not null;index"`
	SubmissionId    string `json:"submission_id,omitempty" gorm:"type:varchar(64)"`
	Attempts        int    `json:"attempts"`
	ReadyAt         int64  `json:"ready_at" gorm:"type:bigint;index"`
	SubmittedAt     int64  `json:"submitted_at,omitempty" gorm:"type:bigint"`
	LastError       string `json:"last_error,omitempty" gorm:"type:text"`
	TriggerActorId  int    `json:"trigger_actor_id,omitempty"`
	TriggerUsername string `json:"trigger_username,omitempty" gorm:"type:varchar(64)"`
	CreatedAt       int64  `json:"created_at" gorm:"type:bigint;index"`
	UpdatedAt       int64  `json:"updated_at" gorm:"type:bigint"`
}

type TvWatchSubmissionFilter struct {
	Status    string
	ChannelId int
	Keyword   string
}

func truncateRunes(s string, maxChars int) string {
	if maxChars <= 0 || len(s) <= maxChars {
		return s
	}
	runes := []rune(s)
	if len(runes) <= maxChars {
		return s
	}
	return string(runes[:maxChars])
}

func (row *TvWatchSubmission) normalizeLengths() {
	row.ChannelName = truncateRunes(strings.TrimSpace(row.ChannelName), 128)
	row.ExternalModel = truncateRunes(strings.TrimSpace(row.ExternalModel), 180)
	row.UpstreamModel = truncateRunes(strings.TrimSpace(row.UpstreamModel), 180)
	row.Status = truncateRunes(strings.TrimSpace(row.Status), 32)
	row.SubmissionId = truncateRunes(strings.TrimSpace(row.SubmissionId), 64)
	row.TriggerUsername = truncateRunes(strings.TrimSpace(row.TriggerUsername), 64)
}

func GetAllTvWatchSubmissions() ([]TvWatchSubmission, error) {
	var rows []TvWatchSubmission
	if err := DB.Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// InsertTvWatchSubmissionsIgnoreDuplicates 批量插入新发现的渠道模型状态行，遇到唯一键冲突时静默跳过，
// 兼容 SQLite / MySQL / PostgreSQL（PostgreSQL 单条绑定参数上限 65535，按 100 行分批）。
func InsertTvWatchSubmissionsIgnoreDuplicates(rows []TvWatchSubmission) (int, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	for i := range rows {
		rows[i].normalizeLengths()
	}
	inserted := 0
	const batchSize = 100
	for start := 0; start < len(rows); start += batchSize {
		end := min(start+batchSize, len(rows))
		batch := rows[start:end]
		tx := DB.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "channel_id"}, {Name: "upstream_model"}},
			DoNothing: true,
		}).Create(&batch)
		if tx.Error != nil {
			return inserted, tx.Error
		}
		inserted += int(tx.RowsAffected)
	}
	return inserted, nil
}

func GetDueTvWatchSubmissions(now int64) ([]TvWatchSubmission, error) {
	var rows []TvWatchSubmission
	err := DB.Where("status = ? AND ready_at <= ?", TvWatchStatusPending, now).
		Order("ready_at ASC, id ASC").
		Find(&rows).Error
	return rows, err
}

func NextPendingTvWatchReadyAt() (int64, error) {
	var row TvWatchSubmission
	err := DB.Select("ready_at").
		Where("status = ? AND ready_at > 0", TvWatchStatusPending).
		Order("ready_at ASC").
		Take(&row).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return 0, nil
		}
		return 0, err
	}
	return row.ReadyAt, nil
}

func GetTvWatchSubmissionById(id int) (*TvWatchSubmission, error) {
	var row TvWatchSubmission
	if err := DB.First(&row, id).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

func GetTvWatchSubmissionByPair(channelId int, upstreamModel string) (*TvWatchSubmission, error) {
	var row TvWatchSubmission
	err := DB.Where("channel_id = ? AND upstream_model = ?", channelId, upstreamModel).Take(&row).Error
	if err != nil {
		return nil, err
	}
	return &row, nil
}

func SaveTvWatchSubmission(row *TvWatchSubmission) error {
	row.normalizeLengths()
	return DB.Save(row).Error
}

func DeleteTvWatchSubmission(id int) error {
	return DB.Delete(&TvWatchSubmission{}, id).Error
}

func ListTvWatchSubmissions(filter TvWatchSubmissionFilter, offset, limit int) ([]TvWatchSubmission, int64, error) {
	query := DB.Model(&TvWatchSubmission{})
	if status := strings.TrimSpace(filter.Status); status != "" {
		query = query.Where("status = ?", status)
	}
	if filter.ChannelId > 0 {
		query = query.Where("channel_id = ?", filter.ChannelId)
	}
	if kw := strings.TrimSpace(filter.Keyword); kw != "" {
		like := "%" + kw + "%"
		query = query.Where("channel_name LIKE ? OR external_model LIKE ? OR upstream_model LIKE ? OR submission_id LIKE ?", like, like, like, like)
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var items []TvWatchSubmission
	if err := query.Order("updated_at DESC, id DESC").Offset(offset).Limit(limit).Find(&items).Error; err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

func GetTvWatchSubmissionStatusCounts() (map[string]int64, error) {
	type countRow struct {
		Status string
		Count  int64
	}
	var rows []countRow
	if err := DB.Model(&TvWatchSubmission{}).
		Select("status, COUNT(*) AS count").
		Group("status").
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	counts := map[string]int64{
		TvWatchStatusPending:         0,
		TvWatchStatusSubmitted:       0,
		TvWatchStatusIgnored:         0,
		TvWatchStatusSkippedExisting: 0,
		TvWatchStatusFailed:          0,
	}
	for _, r := range rows {
		counts[r.Status] = r.Count
	}
	return counts, nil
}
