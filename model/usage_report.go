package model

import (
	"cmp"
	"errors"
	"slices"
	"strings"

	"github.com/samber/lo"
	"gorm.io/gorm"
)

var ErrUsageBillMonth = errors.New("Invalid bill month")

// UsageReportRow is one group of a usage report; ActualMicros, its settled bill share in CNY micros, is set by bill reports only.
type UsageReportRow struct {
	UsageAnalyticsRow
	ActualMicros int64
}

// UsageReportUser is one person's usage with the models it went to.
type UsageReportUser struct {
	UsageReportRow
	Models []UsageReportRow
}

// UsageReport is the usage page in one piece: totals, per model and per person.
type UsageReport struct {
	Summary             UsageAnalyticsSummary
	SummaryActualMicros int64
	// Models carry UserCount, the people who used them.
	Models []UsageReportRow
	Users  []UsageReportUser
}

// usageReportEntry is one person x model figure: usage, or a share of settled bills.
type usageReportEntry struct {
	row    UsageAnalyticsRow
	actual int64
}

// GetUsageReport sums the user x model usage of several platforms ("local" or external names).
// A person is one account on every platform, with the attributes of the first platform listing
// it; user counts are distinct people. Everything is ordered by quota, highest first.
func GetUsageReport(params UsageAnalyticsParams, platforms []string) (*UsageReport, error) {
	entries, err := usageReportEntries(params, platforms)
	if err != nil {
		return nil, err
	}
	return buildUsageReport(entries, false), nil
}

func usageReportEntries(params UsageAnalyticsParams, platforms []string) ([]usageReportEntry, error) {
	entries := make([]usageReportEntry, 0)
	for _, platform := range platforms {
		query := params
		query.GroupBy, query.Platform = UsageAnalyticsGroupUserModel, platform
		result, err := GetUsageAnalytics(query)
		if err != nil {
			return nil, err
		}
		for _, row := range result.Rows {
			entries = append(entries, usageReportEntry{row: row})
		}
	}
	return entries, nil
}

// UsageBillMonthWindow is a bill month's first and last second, the window its bills cover.
func UsageBillMonthWindow(month string) (start, end int64, err error) {
	start, next, err := supplierMonthWindow(month)
	if err != nil {
		return 0, 0, ErrUsageBillMonth
	}
	return start, next - 1, nil
}

// UsageBillMonthSettled tells whether a month is billed: every supplier taking part in
// settlement that had usage or holds a draft has a settled bill, and at least one bill is settled.
func UsageBillMonthSettled(month string) (bool, error) {
	rows, err := GetSupplierSettlementRows(month)
	if err != nil {
		return false, err
	}
	settled := false
	for _, row := range rows {
		if row.Status == SupplierBillSettled {
			settled = true
			continue
		}
		if row.Status != "pending" || row.EstimatedMicros > 0 {
			return false, nil
		}
	}
	return settled, nil
}

// GetUsageBillReport is GetUsageReport over a bill month with each group's settled bill share, ordered by
// it; with every platform, bill adjustments go to SupplierCostDiffAccount as "cost-diff" (skipped while unset).
func GetUsageBillReport(params UsageAnalyticsParams, platforms []string, month string, allPlatforms bool) (*UsageReport, error) {
	start, end, err := UsageBillMonthWindow(month)
	if err != nil {
		return nil, err
	}
	params.Start, params.End = start, end
	entries, err := usageReportEntries(params, platforms)
	if err != nil {
		return nil, err
	}

	settledBills := DB.Table("supplier_bills").Select("id").Where("bill_month = ? AND status = ?", month, SupplierBillSettled)
	query := DB.Table("supplier_bill_allocations").
		Joins("LEFT JOIN users ON users.id = supplier_bill_allocations.user_id").
		Where("supplier_bill_allocations.bill_id IN (?) AND supplier_bill_allocations.platform IN ?", settledBills, platforms)
	if params.UserID > 0 {
		query = query.Where("supplier_bill_allocations.user_id = ?", params.UserID)
	}
	if params.UserIDs != nil {
		query = query.Where("supplier_bill_allocations.user_id IN ?", params.UserIDs)
	}
	if !params.Org.IsZero() {
		query = params.Org.apply(query)
	}
	var shares []struct {
		UsageAnalyticsUserAttributes
		UserID    int    `gorm:"column:user_id"`
		Username  string `gorm:"column:username"`
		ModelName string `gorm:"column:model_name"`
		Actual    int64  `gorm:"column:actual"`
	}
	err = query.Select("supplier_bill_allocations.user_id AS user_id, supplier_bill_allocations.username AS username, " +
		"supplier_bill_allocations.model_name AS model_name, " + usageUserAttributesSelect + ", " +
		"COALESCE(SUM(supplier_bill_allocations.actual_micros), 0) AS actual").
		Group("supplier_bill_allocations.user_id, supplier_bill_allocations.username, supplier_bill_allocations.model_name").
		Scan(&shares).Error
	if err != nil {
		return nil, err
	}
	for _, share := range shares {
		entries = append(entries, usageReportEntry{row: share.UsageAnalyticsUserAttributes.row(share.UserID, share.Username, share.ModelName), actual: share.Actual})
	}

	if allPlatforms {
		diff, err := usageBillCostDiff(params, settledBills)
		if err != nil {
			return nil, err
		}
		if diff != nil {
			entries = append(entries, *diff)
		}
	}
	return buildUsageReport(entries, true), nil
}

// usageBillCostDiff is the net adjustment of the settled bills as the "cost-diff" model of
// SupplierCostDiffAccount; nil while the account is unset, the net is zero or params cannot see it.
func usageBillCostDiff(params UsageAnalyticsParams, settledBills *gorm.DB) (*usageReportEntry, error) {
	account := SupplierCostDiffAccount()
	if account == "" {
		return nil, nil
	}
	var adjustments []SupplierBillAdjustment
	if err := DB.Where("bill_id IN (?)", settledBills).Find(&adjustments).Error; err != nil {
		return nil, err
	}
	total := int64(0)
	for _, adjustment := range adjustments {
		if adjustment.Type == SupplierAdjustmentCredit {
			total -= adjustment.CNYAmountMicros
		} else {
			total += adjustment.CNYAmountMicros
		}
	}
	if total == 0 {
		return nil, nil
	}
	var owner User
	if err := DB.Unscoped().Where("LOWER(email) = ? OR username = ?", strings.ToLower(account), account).Order("id").Limit(1).Find(&owner).Error; err != nil {
		return nil, err
	}
	visible := params.UserID == 0 && params.UserIDs == nil
	if owner.Id > 0 {
		visible = (params.UserID == 0 || params.UserID == owner.Id) && (params.UserIDs == nil || slices.Contains(params.UserIDs, owner.Id))
	}
	if !visible || !params.Org.Matches(owner.SecondaryOrganization, owner.TertiaryOrganization, owner.Team) {
		return nil, nil
	}
	attributes := UsageAnalyticsUserAttributes{DisplayName: owner.DisplayName, Email: owner.Email,
		BusinessUnit: owner.SecondaryOrganization, Department: owner.TertiaryOrganization, Team: owner.Team}
	return &usageReportEntry{row: attributes.row(owner.Id, cmp.Or(owner.Username, account), supplierCostDiffModel), actual: total}, nil
}

// UsageAnalyticsUserAttributes are the account columns of usageUserAttributesSelect.
type UsageAnalyticsUserAttributes struct {
	DisplayName  string `gorm:"column:display_name"`
	Avatar       string `gorm:"column:avatar"`
	Email        string `gorm:"column:email"`
	UserStatus   int    `gorm:"column:user_status"`
	BusinessUnit string `gorm:"column:business_unit"`
	Department   string `gorm:"column:department"`
	Team         string `gorm:"column:team"`
	OrgPath      string `gorm:"column:org_path"`
}

func (a UsageAnalyticsUserAttributes) row(userID int, username, modelName string) UsageAnalyticsRow {
	return UsageAnalyticsRow{UserID: &userID, Username: &username, ModelName: &modelName, DisplayName: &a.DisplayName,
		Avatar: &a.Avatar, Email: &a.Email, UserStatus: &a.UserStatus, BusinessUnit: &a.BusinessUnit,
		Department: &a.Department, Team: &a.Team, OrgPath: &a.OrgPath}
}

// buildUsageReport groups person x model entries into totals, models and people; byActual orders
// by the bill share instead of quota and counts people with a share as users.
func buildUsageReport(entries []usageReportEntry, byActual bool) *UsageReport {
	type person struct {
		userID   int
		username string
	}
	type modelUsage struct {
		row    UsageReportRow
		people map[person]bool
	}
	type personUsage struct {
		row    UsageReportRow
		models map[string]*UsageReportRow
	}
	report := &UsageReport{}
	models := make(map[string]*modelUsage)
	people := make(map[person]*personUsage)
	activePeople := make(map[person]bool)
	for _, entry := range entries {
		row := entry.row
		// Accounts are matched by id; rows without a local account by name.
		who := person{userID: lo.FromPtr(row.UserID)}
		if who.userID == 0 {
			who.username = lo.FromPtr(row.Username)
		}
		modelName := lo.FromPtr(row.ModelName)
		report.Summary.UsageMetrics.add(row.UsageMetrics)
		report.SummaryActualMicros += entry.actual

		m, ok := models[modelName]
		if !ok {
			m = &modelUsage{row: UsageReportRow{UsageAnalyticsRow: UsageAnalyticsRow{ModelName: &modelName}}, people: make(map[person]bool)}
			models[modelName] = m
		}
		m.row.UsageMetrics.add(row.UsageMetrics)
		m.row.ActualMicros += entry.actual

		p, ok := people[who]
		if !ok {
			p = &personUsage{row: UsageReportRow{UsageAnalyticsRow: row}, models: make(map[string]*UsageReportRow)}
			p.row.UsageMetrics, p.row.Platform, p.row.ModelName = UsageMetrics{}, nil, nil
			people[who] = p
		}
		p.row.UsageMetrics.add(row.UsageMetrics)
		p.row.ActualMicros += entry.actual
		personModel, ok := p.models[modelName]
		if !ok {
			personModel = &UsageReportRow{UsageAnalyticsRow: UsageAnalyticsRow{ModelName: &modelName}}
			p.models[modelName] = personModel
		}
		personModel.UsageMetrics.add(row.UsageMetrics)
		personModel.ActualMicros += entry.actual

		if row.RequestCount > 0 || (byActual && entry.actual != 0) {
			m.people[who] = true
			activePeople[who] = true
		}
	}
	report.Summary.ActiveUsers = int64(len(activePeople))

	order := func(a, b UsageReportRow) int {
		byAmount := cmp.Compare(b.Quota, a.Quota)
		if byActual {
			byAmount = cmp.Or(cmp.Compare(b.ActualMicros, a.ActualMicros), byAmount)
		}
		return cmp.Or(byAmount, cmp.Compare(lo.FromPtr(a.ModelName), lo.FromPtr(b.ModelName)),
			cmp.Compare(lo.FromPtr(a.Username), lo.FromPtr(b.Username)), cmp.Compare(lo.FromPtr(a.UserID), lo.FromPtr(b.UserID)))
	}
	for _, m := range models {
		userCount := int64(len(m.people))
		m.row.UserCount = &userCount
		report.Models = append(report.Models, m.row)
		if m.row.RequestCount > 0 || (byActual && m.row.ActualMicros != 0) {
			report.Summary.ModelCount++
		}
	}
	slices.SortFunc(report.Models, order)
	for _, p := range people {
		user := UsageReportUser{UsageReportRow: p.row}
		for _, row := range p.models {
			user.Models = append(user.Models, *row)
		}
		slices.SortFunc(user.Models, order)
		report.Users = append(report.Users, user)
	}
	slices.SortFunc(report.Users, func(a, b UsageReportUser) int { return order(a.UsageReportRow, b.UsageReportRow) })
	return report
}
