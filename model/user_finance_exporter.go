package model

import (
	"cmp"
	"slices"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

const maxFinanceExportersPerSave = 500

// UserFinanceExporter may export the usage details (the finance sheet) of the usage pages for
// the people it can see; administrators and viewers of every business unit may without a row.
type UserFinanceExporter struct {
	Id        int   `json:"id"`
	UserId    int   `json:"user_id" gorm:"not null;uniqueIndex"`
	CreatedAt int64 `json:"created_at" gorm:"type:bigint;not null"`
	UpdatedBy int   `json:"updated_by" gorm:"not null"`
}

// FinanceExporter is a granted account as the permission settings list it.
type FinanceExporter struct {
	Id          int    `json:"id"`
	Username    string `json:"username"`
	DisplayName string `json:"display_name"`
	OrgStr      string `json:"org_str"`
	Status      int    `json:"status"`
	CreatedAt   int64  `json:"created_at"`
}

// ListFinanceExporters pages the granted accounts, latest first; the keyword matches the username or
// display name case-insensitively. Deleted accounts are left out.
func ListFinanceExporters(keyword string, startIdx, num int) ([]FinanceExporter, int64, error) {
	var rows []FinanceExporter
	err := DB.Table("user_finance_exporters").
		Select("users.id AS id, users.username AS username, users.display_name AS display_name, users.org_str AS org_str, " +
			"users.status AS status, user_finance_exporters.created_at AS created_at").
		Joins("JOIN users ON users.id = user_finance_exporters.user_id AND users.deleted_at IS NULL").
		Scan(&rows).Error
	if err != nil {
		return nil, 0, err
	}
	needle := strings.ToLower(strings.TrimSpace(keyword))
	rows = slices.DeleteFunc(rows, func(row FinanceExporter) bool {
		return !strings.Contains(strings.ToLower(row.Username), needle) && !strings.Contains(strings.ToLower(row.DisplayName), needle)
	})
	slices.SortFunc(rows, func(a, b FinanceExporter) int {
		return cmp.Or(cmp.Compare(b.CreatedAt, a.CreatedAt), cmp.Compare(b.Id, a.Id))
	})
	total := int64(len(rows))
	from := min(max(startIdx, 0), len(rows))
	return rows[from:min(from+max(num, 0), len(rows))], total, nil
}

// AddFinanceExporters grants the accounts; those already granted keep their grant.
func AddFinanceExporters(userIds []int, updatedBy int) error {
	if len(userIds) == 0 || len(userIds) > maxFinanceExportersPerSave {
		return common.NewMessage("Invalid parameters")
	}
	ids := make([]int, 0, len(userIds))
	for _, id := range userIds {
		if id <= 0 {
			return common.NewMessage("Invalid user ID")
		}
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return DB.Transaction(func(tx *gorm.DB) error {
		var found int64
		if err := tx.Model(&User{}).Where("id IN ?", ids).Count(&found).Error; err != nil {
			return err
		}
		if found != int64(len(ids)) {
			return common.NewMessage("Some selected people do not exist or have been deleted")
		}
		var granted []int
		if err := tx.Model(&UserFinanceExporter{}).Where("user_id IN ?", ids).Pluck("user_id", &granted).Error; err != nil {
			return err
		}
		now := common.GetTimestamp()
		rows := make([]UserFinanceExporter, 0, len(ids))
		for _, id := range ids {
			if !slices.Contains(granted, id) {
				rows = append(rows, UserFinanceExporter{UserId: id, CreatedAt: now, UpdatedBy: updatedBy})
			}
		}
		if len(rows) == 0 {
			return nil
		}
		return tx.CreateInBatches(rows, 200).Error
	})
}

func RemoveFinanceExporter(userId int) error {
	return DB.Where("user_id = ?", userId).Delete(&UserFinanceExporter{}).Error
}

func IsFinanceExporter(userId int) (bool, error) {
	var count int64
	err := DB.Model(&UserFinanceExporter{}).Where("user_id = ?", userId).Count(&count).Error
	return count > 0, err
}
