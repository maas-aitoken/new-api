package model

import (
	"cmp"
	"slices"
	"strings"

	"github.com/shopspring/decimal"
)

// UsageDetailRow is one person x platform x model x channel x source of the finance export, with
// the supplier the channel is bound to. ActualMicros, the settled bill share in CNY micros, is set
// for a bill month only; usage of a channel no bill covers has none.
type UsageDetailRow struct {
	UsageMetrics
	UserID       int    `json:"user_id"`
	Username     string `json:"username"`
	DisplayName  string `json:"display_name"`
	Email        string `json:"email"`
	BusinessUnit string `json:"business_unit"`
	Department   string `json:"department"`
	Team         string `json:"team"`
	Platform     string `json:"platform"`
	ModelName    string `json:"model_name"`
	// Source is direct, iself (made for this person through iSelf) or cost_diff (bill adjustments).
	Source       string `json:"source"`
	ChannelID    int    `json:"channel_id"`
	ChannelName  string `json:"channel_name"`
	SupplierName string `json:"supplier_name"`
	FinanceCode  string `json:"finance_code"`
	ActualMicros int64  `json:"actual_micros"`
}

// UsageDetailParams selects the usage of [Start, End] on Platforms ("local" or external names).
type UsageDetailParams struct {
	Start     int64
	End       int64
	ModelName string
	Org       UsageOrgFilter
	// UserIDs restricts to these accounts; nil means all.
	UserIDs   []int
	Platforms []string
	// Month, when set, is the bill month whose settled shares fill ActualMicros. With every
	// platform the bill adjustments are added as the cost-diff row, as the bill report does.
	Month        string
	AllPlatforms bool
}

type usageDetailKey struct {
	platform string
	userID   int
	// username tells apart external people without a local account (user 0).
	username string
	model    string
	channel  int
	source   string
}

func (row UsageDetailRow) key() usageDetailKey {
	key := usageDetailKey{platform: row.Platform, userID: row.UserID, model: row.ModelName, channel: row.ChannelID, source: row.Source}
	if row.UserID == 0 {
		key.username = row.Username
	}
	return key
}

type usageDetailScan struct {
	UsageMetrics
	UsageAnalyticsUserAttributes
	UserID       int    `gorm:"column:user_id"`
	Username     string `gorm:"column:username"`
	Platform     string `gorm:"column:platform"`
	ModelName    string `gorm:"column:model_name"`
	ChannelID    int    `gorm:"column:channel_id"`
	ChannelName  string `gorm:"column:channel_name"`
	Source       string `gorm:"column:source"`
	ActualMicros int64  `gorm:"column:actual_micros"`
}

func (s usageDetailScan) row() UsageDetailRow {
	return UsageDetailRow{UsageMetrics: s.UsageMetrics, UserID: s.UserID, Username: s.Username, DisplayName: s.DisplayName,
		Email: s.Email, BusinessUnit: s.BusinessUnit, Department: s.Department, Team: s.Team, Platform: s.Platform,
		ModelName: s.ModelName, Source: s.Source, ChannelID: s.ChannelID, ChannelName: s.ChannelName, ActualMicros: s.ActualMicros}
}

// GetUsageDetail lists the usage per person, model, channel and source, the finance export's sheet.
// iSelf usage of this platform moves per channel from the forwarding account to the people it was
// made for, as settlement does; external platforms arrive split by the sync. Ordered by the charge,
// the bill share first for a bill month.
func GetUsageDetail(params UsageDetailParams) ([]UsageDetailRow, error) {
	rows := make([]UsageDetailRow, 0)
	for _, platform := range params.Platforms {
		var (
			platformRows []UsageDetailRow
			err          error
		)
		if platform == PlatformLocal {
			platformRows, err = localUsageDetail(params)
		} else {
			platformRows, err = externalUsageDetail(params, platform)
		}
		if err != nil {
			return nil, err
		}
		rows = append(rows, platformRows...)
	}
	if params.Month != "" {
		var err error
		if rows, err = addUsageDetailBillShares(rows, params); err != nil {
			return nil, err
		}
	}
	if err := addUsageDetailSuppliers(rows); err != nil {
		return nil, err
	}
	slices.SortFunc(rows, func(a, b UsageDetailRow) int {
		return cmp.Or(cmp.Compare(b.ActualMicros, a.ActualMicros), cmp.Compare(b.Quota, a.Quota), cmp.Compare(a.Username, b.Username),
			cmp.Compare(a.UserID, b.UserID), cmp.Compare(a.ModelName, b.ModelName), cmp.Compare(a.Platform, b.Platform),
			cmp.Compare(a.ChannelID, b.ChannelID), cmp.Compare(a.Source, b.Source))
	})
	return rows, nil
}

// localUsageDetail moves this platform's recorded iSelf usage of each channel and model from the
// forwarding account to its applicant, capped like settlement at what the account has here. The
// forwarding accounts are read whatever the scope, which is applied to the rows afterwards.
func localUsageDetail(params UsageDetailParams) ([]UsageDetailRow, error) {
	modelName := strings.TrimSpace(params.ModelName)
	// Hours are whole, so the inclusive end takes the hour it starts.
	usage, err := IselfHourlyUsages(PlatformLocal, params.Start, params.End+1)
	if err != nil {
		return nil, err
	}
	type moveKey struct {
		forwarder        int
		applicant, model string
		channel          int
	}
	moves := make(map[moveKey]UsageMetrics)
	order := make([]moveKey, 0)
	applicants := make([]string, 0)
	forwarders := make([]int, 0)
	for _, hour := range usage {
		if modelName != "" && hour.ModelName != modelName {
			continue
		}
		key := moveKey{int(hour.ForwarderID), hour.Applicant, hour.ModelName, hour.ChannelID}
		move, seen := moves[key]
		if !seen {
			order = append(order, key)
			applicants = append(applicants, hour.Applicant)
			if !slices.Contains(forwarders, key.forwarder) {
				forwarders = append(forwarders, key.forwarder)
			}
		}
		move.add(UsageMetrics{RequestCount: hour.Count, Quota: hour.Quota, ListQuota: hour.Quota + hour.ListQuotaDelta,
			TokenUsed: hour.InputTokens + hour.CompletionTokens, InputTokens: hour.InputTokens, CompletionTokens: hour.CompletionTokens,
			CacheReadTokens: hour.CacheReadTokens, CacheWriteTokens: hour.CacheWriteTokens, LastCalledAt: hour.LastCalledAt})
		moves[key] = move
	}

	query := DB.Table("quota_data").
		Joins(usageUsersJoin).
		Joins("LEFT JOIN channels ON channels.id = quota_data.channel_id").
		Where("quota_data.created_at >= ? AND quota_data.created_at <= ?", params.Start, params.End)
	if params.UserIDs != nil {
		query = query.Where("quota_data.user_id IN ?", append(slices.Clone(params.UserIDs), forwarders...))
	}
	if modelName != "" {
		query = query.Where("quota_data.model_name = ?", modelName)
	}
	var scanned []usageDetailScan
	err = query.
		Select("quota_data.user_id AS user_id, quota_data.username AS username, quota_data.model_name AS model_name, " +
			"quota_data.channel_id AS channel_id, COALESCE(MAX(channels.name), '') AS channel_name, " +
			usageUserAttributesSelect + ", " + usageMetricsSelect).
		Group("quota_data.user_id, quota_data.username, quota_data.model_name, quota_data.channel_id").
		Scan(&scanned).Error
	if err != nil {
		return nil, err
	}
	rows := make([]UsageDetailRow, 0, len(scanned))
	index := make(map[usageDetailKey]int, len(scanned))
	for _, scan := range scanned {
		scan.Platform, scan.Source = PlatformLocal, SupplierSourceDirect
		rows = mergeUsageDetailRow(rows, index, scan.row())
	}

	owners, err := resolveIselfOwners(applicants)
	if err != nil {
		return nil, err
	}
	for _, key := range order {
		owner, ok := owners[key.applicant]
		if !ok || owner.UserID == key.forwarder {
			continue
		}
		i, ok := index[usageDetailKey{platform: PlatformLocal, userID: key.forwarder, model: key.model, channel: key.channel, source: SupplierSourceDirect}]
		if !ok {
			continue
		}
		move := moves[key]
		forwarder := &rows[i]
		if move.Quota > forwarder.Quota && move.Quota > 0 {
			// A move the account cannot cover in full takes the same share of its list price.
			move.ListQuota = decimal.NewFromInt(move.ListQuota).Mul(decimal.NewFromInt(max(forwarder.Quota, 0))).Div(decimal.NewFromInt(move.Quota)).IntPart()
			move.Quota = max(forwarder.Quota, 0)
		}
		move.ListQuota = max(min(move.ListQuota, forwarder.ListQuota), 0)
		if move.Quota <= 0 && move.ListQuota <= 0 {
			continue
		}
		forwarder.UsageMetrics.subtract(move)
		rows = mergeUsageDetailRow(rows, index, UsageDetailRow{UsageMetrics: move, UserID: owner.UserID, Username: owner.Username,
			DisplayName: owner.DisplayName, Email: owner.Email, BusinessUnit: owner.BusinessUnit, Department: owner.Department, Team: owner.Team,
			Platform: PlatformLocal, ModelName: key.model, Source: SupplierSourceIself, ChannelID: key.channel, ChannelName: forwarder.ChannelName})
	}
	scope := usageScope{UserIDs: params.UserIDs, Org: params.Org}
	return slices.DeleteFunc(rows, func(row UsageDetailRow) bool {
		visible := scope.covers(iselfOwner{UserID: row.UserID, Username: row.Username, BusinessUnit: row.BusinessUnit, Department: row.Department, Team: row.Team})
		return !visible || (row.RequestCount <= 0 && row.Quota <= 0 && row.ListQuota <= 0)
	}), nil
}

// mergeUsageDetailRow adds row to the row of its key (an account renamed within the range has a
// quota_data row per name), or appends it.
func mergeUsageDetailRow(rows []UsageDetailRow, index map[usageDetailKey]int, row UsageDetailRow) []UsageDetailRow {
	if i, ok := index[row.key()]; ok {
		rows[i].UsageMetrics.add(row.UsageMetrics)
		rows[i].ActualMicros += row.ActualMicros
		return rows
	}
	index[row.key()] = len(rows)
	return append(rows, row)
}

// externalUsageDetail reads the synced flow, the only external usage that keeps its channel, as
// settlement does; it carries requests, quota and total tokens, without their breakdown or outcomes.
func externalUsageDetail(params UsageDetailParams, platform string) ([]UsageDetailRow, error) {
	query := DB.Table("external_flow_data").
		Joins("LEFT JOIN users ON users.id = external_flow_data.local_user_id AND users.deleted_at IS NULL").
		Where("external_flow_data.platform = ? AND external_flow_data.window_start >= ? AND external_flow_data.window_start <= ?", platform, params.Start, params.End)
	if params.UserIDs != nil {
		query = query.Where("external_flow_data.local_user_id IN ?", params.UserIDs)
	}
	if modelName := strings.TrimSpace(params.ModelName); modelName != "" {
		query = query.Where("external_flow_data.model_name = ?", modelName)
	}
	var scanned []usageDetailScan
	// The applicant is grouped as stored; any applicant marks the row as iSelf usage.
	err := params.Org.apply(query).
		Select("external_flow_data.local_user_id AS user_id, MAX(external_flow_data.remote_username) AS username, " +
			"external_flow_data.model_name AS model_name, external_flow_data.remote_channel_id AS channel_id, " +
			"MAX(external_flow_data.remote_channel_name) AS channel_name, external_flow_data.iself_applicant AS source, " +
			externalUsageUserAttributesSelect + ", " +
			"COALESCE(SUM(external_flow_data.count), 0) AS request_count, COALESCE(SUM(external_flow_data.quota), 0) AS quota, " +
			"COALESCE(SUM(external_flow_data.quota + external_flow_data.list_quota_delta), 0) AS list_quota, " +
			"COALESCE(SUM(external_flow_data.token_used), 0) AS token_used, COALESCE(MAX(external_flow_data.window_end), 0) AS last_called_at").
		Group("external_flow_data.local_user_id, external_flow_data.model_name, external_flow_data.remote_channel_id, external_flow_data.iself_applicant").
		Scan(&scanned).Error
	if err != nil {
		return nil, err
	}
	rows := make([]UsageDetailRow, 0, len(scanned))
	index := make(map[usageDetailKey]int, len(scanned))
	for _, scan := range scanned {
		scan.Platform = platform
		if scan.Source == "" {
			scan.Source = SupplierSourceDirect
		} else {
			scan.Source = SupplierSourceIself
		}
		rows = mergeUsageDetailRow(rows, index, scan.row())
	}
	return rows, nil
}

// addUsageDetailBillShares fills the settled bill shares of params.Month; a share without usage
// in the rows (another platform's account) becomes a row of its own.
func addUsageDetailBillShares(rows []UsageDetailRow, params UsageDetailParams) ([]UsageDetailRow, error) {
	settledBills := DB.Table("supplier_bills").Select("id").Where("bill_month = ? AND status = ?", params.Month, SupplierBillSettled)
	query := DB.Table("supplier_bill_allocations").
		Joins("LEFT JOIN users ON users.id = supplier_bill_allocations.user_id").
		Where("supplier_bill_allocations.bill_id IN (?) AND supplier_bill_allocations.platform IN ?", settledBills, params.Platforms)
	if params.UserIDs != nil {
		query = query.Where("supplier_bill_allocations.user_id IN ?", params.UserIDs)
	}
	if modelName := strings.TrimSpace(params.ModelName); modelName != "" {
		query = query.Where("supplier_bill_allocations.model_name = ?", modelName)
	}
	var shares []usageDetailScan
	err := params.Org.apply(query).
		Select("supplier_bill_allocations.platform AS platform, supplier_bill_allocations.user_id AS user_id, " +
			"MAX(supplier_bill_allocations.username) AS username, supplier_bill_allocations.model_name AS model_name, " +
			"supplier_bill_allocations.channel_id AS channel_id, MAX(supplier_bill_allocations.channel_name) AS channel_name, " +
			"supplier_bill_allocations.source AS source, " + usageUserAttributesSelect + ", " +
			"COALESCE(SUM(supplier_bill_allocations.actual_micros), 0) AS actual_micros").
		Group("supplier_bill_allocations.platform, supplier_bill_allocations.user_id, supplier_bill_allocations.model_name, " +
			"supplier_bill_allocations.channel_id, supplier_bill_allocations.source").
		Scan(&shares).Error
	if err != nil {
		return nil, err
	}
	index := make(map[usageDetailKey]int, len(rows))
	for i, row := range rows {
		index[row.key()] = i
	}
	for _, share := range shares {
		row := share.row()
		if i, ok := index[row.key()]; ok {
			rows[i].ActualMicros += row.ActualMicros
			continue
		}
		index[row.key()] = len(rows)
		rows = append(rows, row)
	}
	if !params.AllPlatforms || (params.ModelName != "" && params.ModelName != supplierCostDiffModel) {
		return rows, nil
	}
	diff, err := usageBillCostDiff(UsageAnalyticsParams{UserIDs: params.UserIDs, Org: params.Org}, settledBills)
	if err != nil || diff == nil {
		return rows, err
	}
	return append(rows, UsageDetailRow{UserID: *diff.row.UserID, Username: *diff.row.Username, DisplayName: *diff.row.DisplayName,
		Email: *diff.row.Email, BusinessUnit: *diff.row.BusinessUnit, Department: *diff.row.Department, Team: *diff.row.Team,
		ModelName: supplierCostDiffModel, Source: SupplierSourceCostDiff, ActualMicros: diff.actual}), nil
}

// addUsageDetailSuppliers names the supplier and finance code of each row's channel.
func addUsageDetailSuppliers(rows []UsageDetailRow) error {
	var bound []struct {
		Platform    string  `gorm:"column:platform"`
		ChannelID   int     `gorm:"column:channel_id"`
		Name        string  `gorm:"column:name"`
		FinanceCode *string `gorm:"column:finance_code"`
	}
	err := DB.Table("supplier_channels").
		Select("supplier_channels.platform AS platform, supplier_channels.channel_id AS channel_id, suppliers.name AS name, suppliers.finance_code AS finance_code").
		Joins("JOIN suppliers ON suppliers.id = supplier_channels.supplier_id AND suppliers.deleted_at IS NULL").
		Scan(&bound).Error
	if err != nil {
		return err
	}
	type supplier struct{ name, code string }
	byChannel := make(map[SupplierChannelRef]supplier, len(bound))
	for _, channel := range bound {
		code := ""
		if channel.FinanceCode != nil {
			code = *channel.FinanceCode
		}
		byChannel[SupplierChannelRef{Platform: channel.Platform, ChannelId: channel.ChannelID}] = supplier{channel.Name, code}
	}
	for i := range rows {
		if found, ok := byChannel[SupplierChannelRef{Platform: rows[i].Platform, ChannelId: rows[i].ChannelID}]; ok {
			rows[i].SupplierName, rows[i].FinanceCode = found.name, found.code
		}
	}
	return nil
}
