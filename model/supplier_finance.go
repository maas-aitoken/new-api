package model

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/shopspring/decimal"
)

// Finance ratios rebuild Cloud's per-channel-group reply from the supplier's settled bill.
const (
	SupplierSourceCostDiff = "cost_diff"
	SupplierSourceDiff     = "diff"

	supplierCostDiffModel    = "cost-diff"
	supplierFinanceDiffModel = "finance-diff"
	// Bills from this month on are returned with 6 decimals, earlier ones with 2, as in Cloud.
	supplierFinancePreciseFromMonth = "2026-09"
)

var (
	ErrSupplierFinanceMonth   = errors.New("month must use YYYY-MM format")
	ErrSupplierFinanceChannel = errors.New("channel is required")
	ErrSupplierCostDiffUnset  = errors.New("SUPPLIER_COST_DIFF_ACCOUNT is not configured")
)

// supplierBillClaudeFamilies write their version dots as dashes in bills, like Cloud's monthly bill.
var supplierBillClaudeFamilies = []string{"claude-sonnet", "claude-opus", "claude-haiku"}

type SupplierFinanceModelCost struct {
	Model  string  `json:"model"`
	Ratio  float64 `json:"ratio"` // never set, as in Cloud
	Cost   float64 `json:"cost"`
	Source string  `json:"source"`
	Remark string  `json:"remark"`
}

type SupplierFinanceUserCost struct {
	User                  string                     `json:"user"`
	SecondaryOrganization string                     `json:"secondaryOrganization"`
	TertiaryOrganization  string                     `json:"tertiaryOrganization"`
	Team                  string                     `json:"team"`
	Models                []SupplierFinanceModelCost `json:"models"`
}

// SupplierFinanceRatios keeps the field names and order of Cloud's reply.
type SupplierFinanceRatios struct {
	Month    string                    `json:"month"`
	Data     []SupplierFinanceUserCost `json:"data"`
	Channel  string                    `json:"channel"`
	Currency string                    `json:"currency"`
}

// SupplierBillModelName is the model name a bill reports: Claude series write version dots as
// dashes, claude-opus-4-8x is claude-opus-4-8, and an empty name is unknown.
func SupplierBillModelName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return "unknown"
	}
	lower := strings.ToLower(name)
	for _, family := range supplierBillClaudeFamilies {
		if strings.HasPrefix(lower, family) {
			name = strings.ReplaceAll(name, ".", "-")
			break
		}
	}
	if strings.EqualFold(name, "claude-opus-4-8x") {
		return "claude-opus-4-8"
	}
	return name
}

// GetSupplierFinanceRatios splits the latest settled bill of the supplier whose finance code is
// channel by user, model and source, in the bill's currency (see splitSupplierBill).
func GetSupplierFinanceRatios(month, channel string) (*SupplierFinanceRatios, error) {
	if _, err := parseSupplierMonth(month); err != nil {
		return nil, ErrSupplierFinanceMonth
	}
	channel = strings.ToLower(strings.TrimSpace(channel))
	if channel == "" {
		return nil, ErrSupplierFinanceChannel
	}
	result := &SupplierFinanceRatios{Month: month, Channel: channel, Currency: "CNY", Data: []SupplierFinanceUserCost{}}
	var supplier Supplier
	if err := DB.Where("finance_code = ?", channel).Limit(1).Find(&supplier).Error; err != nil {
		return nil, err
	}
	if supplier.Id == 0 {
		return result, nil
	}
	result.Currency = supplier.Currency
	bill, err := latestSettledSupplierBill(supplier.Id, month)
	if err != nil {
		return nil, err
	}
	if bill.Id == 0 {
		return result, nil
	}
	result.Currency = bill.Currency
	decimals := int32(2)
	if month >= supplierFinancePreciseFromMonth {
		decimals = 6
	}
	split, err := splitSupplierBill(bill, bill.Currency, decimals)
	if err != nil {
		return nil, err
	}
	for _, user := range split.users {
		if len(user.Models) > 0 {
			result.Data = append(result.Data, *user)
		}
	}
	slices.SortFunc(result.Data, func(a, b SupplierFinanceUserCost) int { return strings.Compare(a.User, b.User) })
	return result, nil
}

// latestSettledSupplierBill is the supplier's settled version of month; Id 0 when there is none.
func latestSettledSupplierBill(supplierID int, month string) (SupplierBill, error) {
	var bill SupplierBill
	err := DB.Where("supplier_id = ? AND bill_month = ? AND status = ?", supplierID, month, SupplierBillSettled).Order("version DESC").Limit(1).Find(&bill).Error
	return bill, err
}

// supplierFinancePeople loads the accounts the finance replies name and describe.
func supplierFinancePeople(userIDs []int) (map[int]User, error) {
	ids := slices.DeleteFunc(slices.Clone(userIDs), func(id int) bool { return id <= 0 })
	slices.Sort(ids)
	ids = slices.Compact(ids)
	people := make(map[int]User, len(ids))
	if len(ids) == 0 {
		return people, nil
	}
	var rows []User
	if err := DB.Unscoped().Select("id", "username", "email", "display_name", "secondary_organization", "tertiary_organization", "team").Where("id IN ?", ids).Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		people[row.Id] = row
	}
	return people, nil
}

// supplierFinanceUser names a row in the finance replies: the account's email, else its username;
// a row of an unknown account, such as a remote user, keeps the row's username.
func supplierFinanceUser(people map[int]User, userID int, username string) (string, User, bool) {
	person, known := people[userID]
	if !known {
		return strings.TrimSpace(username), person, false
	}
	return cmp.Or(strings.TrimSpace(person.Email), strings.TrimSpace(person.Username)), person, true
}

func supplierFinanceSource(source string) string {
	if source == SupplierSourceIself {
		return SupplierSourceIself
	}
	return SupplierSourceDirect
}

// supplierBillSplit is a settled bill split by finance user, model and source.
type supplierBillSplit struct {
	allocations []SupplierBillAllocation
	people      map[int]User
	users       map[string]*SupplierFinanceUserCost
}

// splitSupplierBill splits bill in currency (CNY or the bill's) with decimals places. Rows of a user,
// model and source are summed and dropped when they round to 0; adjustments (one cost_diff row per
// corrected month) and the rounding remainder (finance-diff) go to the configured account, so the
// rows add up to the bill.
func splitSupplierBill(bill SupplierBill, currency string, decimals int32) (*supplierBillSplit, error) {
	var allocations []SupplierBillAllocation
	if err := DB.Where("bill_id = ?", bill.Id).Order("id").Find(&allocations).Error; err != nil {
		return nil, err
	}
	var adjustments []SupplierBillAdjustment
	if err := DB.Where("bill_id = ?", bill.Id).Order("fee_month, id").Find(&adjustments).Error; err != nil {
		return nil, err
	}
	userIDs := make([]int, 0, len(allocations))
	for _, allocation := range allocations {
		userIDs = append(userIDs, allocation.UserId)
	}
	people, err := supplierFinancePeople(userIDs)
	if err != nil {
		return nil, err
	}
	split := &supplierBillSplit{allocations: allocations, people: people, users: make(map[string]*SupplierFinanceUserCost)}

	// Allocations hold CNY micros; a USD bill is split in the same proportions.
	toCurrency := func(cnyMicros int64) decimal.Decimal {
		amount := decimal.NewFromInt(cnyMicros).Div(decimal.NewFromInt(supplierMicros))
		if currency == "CNY" || bill.CNYAmountMicros <= 0 {
			return amount
		}
		return amount.Mul(decimal.NewFromInt(bill.AmountMicros)).Div(decimal.NewFromInt(bill.CNYAmountMicros))
	}
	type costKey struct{ user, model, source, remark string }
	amounts := make(map[costKey]decimal.Decimal)
	for _, allocation := range allocations {
		user, person, known := supplierFinanceUser(people, allocation.UserId, allocation.Username)
		if user == "" {
			// Its share stays in the bill total and ends up in the finance-diff row.
			continue
		}
		if split.users[user] == nil {
			split.users[user] = &SupplierFinanceUserCost{User: user}
			if known {
				split.users[user].SecondaryOrganization = strings.TrimSpace(person.SecondaryOrganization)
				split.users[user].TertiaryOrganization = strings.TrimSpace(person.TertiaryOrganization)
				split.users[user].Team = strings.TrimSpace(person.Team)
			}
		}
		key := costKey{user: user, model: SupplierBillModelName(allocation.ModelName), source: supplierFinanceSource(allocation.Source)}
		amounts[key] = amounts[key].Add(toCurrency(allocation.ActualMicros))
	}
	for _, adjustment := range adjustments {
		amount := toCurrency(adjustment.CNYAmountMicros)
		if adjustment.Currency == currency {
			amount = decimal.NewFromInt(adjustment.AmountMicros).Div(decimal.NewFromInt(supplierMicros))
		}
		if adjustment.Type == SupplierAdjustmentCredit {
			amount = amount.Neg()
		}
		key := costKey{model: supplierCostDiffModel, source: SupplierSourceCostDiff, remark: fmt.Sprintf("调整%s月差值", adjustment.FeeMonth)}
		amounts[key] = amounts[key].Add(amount)
	}

	scale := math.Pow10(int(decimals))
	allocated := int64(0)
	accountRows := make([]SupplierFinanceModelCost, 0)
	for key, amount := range amounts {
		units := amount.Round(decimals).Shift(decimals).IntPart()
		if units == 0 {
			continue
		}
		row := SupplierFinanceModelCost{Model: key.model, Cost: float64(units) / scale, Source: key.source, Remark: key.remark}
		if key.source == SupplierSourceCostDiff {
			accountRows = append(accountRows, row)
			continue
		}
		allocated += units
		split.users[key.user].Models = append(split.users[key.user].Models, row)
	}
	if len(allocations) > 0 {
		total := bill.CNYAmountMicros
		if currency != "CNY" {
			total = bill.AmountMicros
		}
		// The bill total in units of 10^-decimals, rounded like the rows.
		if difference := decimal.NewFromInt(total).Shift(decimals-6).Round(0).IntPart() - allocated; difference != 0 {
			accountRows = append(accountRows, SupplierFinanceModelCost{Model: supplierFinanceDiffModel, Cost: float64(difference) / scale, Source: SupplierSourceDiff})
		}
	}
	if len(accountRows) > 0 {
		account := SupplierCostDiffAccount()
		if account == "" {
			return nil, ErrSupplierCostDiffUnset
		}
		owner := split.users[account]
		if owner == nil {
			owner = &SupplierFinanceUserCost{User: account}
			split.users[account] = owner
		}
		owner.Models = append(owner.Models, accountRows...)
		// The account may have no usage on this bill; fill the organization its rows lack.
		if owner.SecondaryOrganization == "" || owner.TertiaryOrganization == "" || owner.Team == "" {
			var profile User
			if err := DB.Unscoped().Select("id", "secondary_organization", "tertiary_organization", "team").
				Where("LOWER(email) = ? OR username = ?", strings.ToLower(account), account).Order("id").Limit(1).Find(&profile).Error; err != nil {
				return nil, err
			}
			owner.SecondaryOrganization = cmp.Or(owner.SecondaryOrganization, strings.TrimSpace(profile.SecondaryOrganization))
			owner.TertiaryOrganization = cmp.Or(owner.TertiaryOrganization, strings.TrimSpace(profile.TertiaryOrganization))
			owner.Team = cmp.Or(owner.Team, strings.TrimSpace(profile.Team))
		}
	}
	for _, user := range split.users {
		slices.SortFunc(user.Models, func(a, b SupplierFinanceModelCost) int {
			return cmp.Or(strings.Compare(a.Model, b.Model), strings.Compare(a.Source, b.Source), strings.Compare(a.Remark, b.Remark))
		})
	}
	return split, nil
}

// Cloud's internal monthly report prices the original cost as the list price with tax, or with
// the channel fee on its gpt channel.
const (
	supplierReportTaxRate    = 1.06
	supplierReportGPTFeeRate = 1.05
	supplierReportGPTChannel = "gpt"
	// Usage on channels bound to no supplier is reported under this channel, without cost.
	supplierReportFreeChannel = "free"
)

// SupplierFinanceReportDetail keeps the field names, order and types of Cloud's internal monthly
// report: counts are decimal strings, amounts CNY with 2 decimals.
type SupplierFinanceReportDetail struct {
	ModelName        string  `json:"modelName"`
	RequestTotal     string  `json:"requestTotal"`
	TokenTotal       string  `json:"tokenTotal"`
	Cost             float64 `json:"cost"`
	Source           string  `json:"source"`
	OriginalCost     float64 `json:"originalCost"`
	Remark           string  `json:"remark"`
	PromptTokens     string  `json:"promptTokens"`
	CompletionTokens string  `json:"completionTokens"`
	CacheWriteTokens string  `json:"cacheWriteTokens"`
	CacheReadTokens  string  `json:"cacheReadTokens"`
}

type SupplierFinanceReportUser struct {
	Username         string                        `json:"username"`
	Email            string                        `json:"email"`
	Department       string                        `json:"department"`
	RequestTotal     string                        `json:"requestTotal"`
	TokenTotal       string                        `json:"tokenTotal"`
	Business         string                        `json:"business"`
	Cost             float64                       `json:"cost"`
	Detail           []SupplierFinanceReportDetail `json:"detail"`
	OriginalCost     float64                       `json:"originalCost"`
	PromptTokens     string                        `json:"promptTokens"`
	CompletionTokens string                        `json:"completionTokens"`
	CacheWriteTokens string                        `json:"cacheWriteTokens"`
	CacheReadTokens  string                        `json:"cacheReadTokens"`
}

type SupplierFinanceReportChannel struct {
	Channel string                      `json:"channel"`
	Users   []SupplierFinanceReportUser `json:"users"`
}

// supplierReportUsageRow holds the requests and tokens of a user and model on a supplier's channel,
// supplier 0 for a channel bound to none. Prompt is the input without cache reads and writes, so the
// four token counts are disjoint; Tokens is the total of rows that lack them (external platforms
// report only the total). ListQuota, the list price in quota, prices usage without a bill.
type supplierReportUsageRow struct {
	SupplierId int
	ChannelId  int
	UserId     int
	Username   string
	ModelName  string
	Source     string
	Requests   int64
	Prompt     int64
	Completion int64
	CacheWrite int64
	CacheRead  int64
	Tokens     int64
	ListQuota  int64
}

// supplierReportUsage sums the requests and tokens in [start, end) on the suppliers' bound channels
// and on channels bound to no supplier, with the users, models and sources of supplierUsage, so they
// line up with the bill's allocations. Channels of other suppliers are left out.
func supplierReportUsage(supplierIDs []int, start, end int64) ([]supplierReportUsageRow, error) {
	cacheWrite := "CASE WHEN quota_data.cache_write_tokens > 0 THEN quota_data.cache_write_tokens ELSE quota_data.cache_creation_tokens END"
	var rows []supplierReportUsageRow
	if err := DB.Table("quota_data").Select("COALESCE(supplier_channels.supplier_id, 0) AS supplier_id, quota_data.channel_id AS channel_id, quota_data.user_id AS user_id, "+
		"quota_data.username AS username, quota_data.model_name AS model_name, COALESCE(SUM(quota_data.count),0) AS requests, "+
		"COALESCE(SUM(quota_data.input_tokens),0) AS prompt, COALESCE(SUM(quota_data.completion_tokens),0) AS completion, "+
		"COALESCE(SUM("+cacheWrite+"),0) AS cache_write, COALESCE(SUM(quota_data.cache_read_tokens),0) AS cache_read, COALESCE(SUM(quota_data.token_used),0) AS tokens, "+
		"COALESCE(SUM(quota_data.quota + quota_data.list_quota_delta),0) AS list_quota").
		Joins("LEFT JOIN supplier_channels ON supplier_channels.channel_id = quota_data.channel_id AND supplier_channels.platform = ?", PlatformLocal).
		Where("(supplier_channels.supplier_id IN ? OR supplier_channels.supplier_id IS NULL) AND quota_data.created_at >= ? AND quota_data.created_at < ?", supplierIDs, start, end).
		Where("LOWER(TRIM(COALESCE(quota_data.username, ''))) <> ?", supplierTestAccount).
		Group("supplier_channels.supplier_id, quota_data.channel_id, quota_data.user_id, quota_data.username, quota_data.model_name").
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	for i := range rows {
		rows[i].Source = SupplierSourceDirect
	}
	rows, err := splitLocalIselfReportUsage(rows, start, end)
	if err != nil {
		return nil, err
	}
	var external []supplierReportUsageRow
	if err := DB.Table("external_flow_data").Select("COALESCE(supplier_channels.supplier_id, 0) AS supplier_id, external_flow_data.remote_channel_id AS channel_id, "+
		"external_flow_data.local_user_id AS user_id, external_flow_data.remote_username AS username, external_flow_data.model_name AS model_name, "+
		"external_flow_data.iself_applicant AS source, COALESCE(SUM(external_flow_data.count),0) AS requests, COALESCE(SUM(external_flow_data.token_used),0) AS tokens, "+
		"COALESCE(SUM(external_flow_data.quota + external_flow_data.list_quota_delta),0) AS list_quota").
		Joins("LEFT JOIN supplier_channels ON supplier_channels.platform = external_flow_data.platform AND supplier_channels.channel_id = external_flow_data.remote_channel_id").
		Where("(supplier_channels.supplier_id IN ? OR supplier_channels.supplier_id IS NULL) AND external_flow_data.window_start >= ? AND external_flow_data.window_start < ?", supplierIDs, start, end).
		Where("LOWER(TRIM(external_flow_data.remote_username)) <> ?", supplierTestAccount).
		Group("supplier_channels.supplier_id, external_flow_data.platform, external_flow_data.remote_channel_id, external_flow_data.local_user_id, " +
			"external_flow_data.remote_username, external_flow_data.model_name, external_flow_data.iself_applicant").
		Scan(&external).Error; err != nil {
		return nil, err
	}
	for i := range external {
		// Source holds the iSelf applicant here, empty for the person's own usage.
		if external[i].Source == "" {
			external[i].Source = SupplierSourceDirect
		} else {
			external[i].Source = SupplierSourceIself
		}
	}
	rows = append(rows, external...)
	for i := range rows {
		// Input tokens include the cache reads and writes.
		rows[i].Prompt = max(rows[i].Prompt-rows[i].CacheRead-rows[i].CacheWrite, 0)
	}
	return rows, nil
}

// splitLocalIselfReportUsage moves this platform's iSelf requests and tokens per channel from the
// forwarding account to iself rows of the people they were made for, as splitLocalIselfSupplierUsage
// moves their quota.
func splitLocalIselfReportUsage(rows []supplierReportUsageRow, start, end int64) ([]supplierReportUsageRow, error) {
	if len(rows) == 0 {
		return rows, nil
	}
	usage, err := IselfHourlyUsages(PlatformLocal, start, end)
	if err != nil || len(usage) == 0 {
		return rows, err
	}
	applicants := make([]string, 0, len(usage))
	for _, hour := range usage {
		applicants = append(applicants, hour.Applicant)
	}
	owners, err := resolveIselfOwners(applicants)
	if err != nil {
		return nil, err
	}
	type accountKey struct {
		channel int
		model   string
		user    int
	}
	type rowKey struct {
		channel          int
		model            string
		user             int
		username, source string
	}
	// A forwarding account renamed within the month has a row per name; the first one gives.
	forwarderAt := make(map[accountKey]int, len(rows))
	rowAt := make(map[rowKey]int, len(rows))
	for i, row := range rows {
		rowAt[rowKey{row.ChannelId, row.ModelName, row.UserId, row.Username, row.Source}] = i
		if _, ok := forwarderAt[accountKey{row.ChannelId, row.ModelName, row.UserId}]; !ok {
			forwarderAt[accountKey{row.ChannelId, row.ModelName, row.UserId}] = i
		}
	}
	for _, hour := range usage {
		owner, ok := owners[hour.Applicant]
		if !ok || owner.UserID == int(hour.ForwarderID) || strings.EqualFold(owner.Username, supplierTestAccount) {
			continue
		}
		i, ok := forwarderAt[accountKey{hour.ChannelID, hour.ModelName, int(hour.ForwarderID)}]
		if !ok {
			continue
		}
		target := rowKey{hour.ChannelID, hour.ModelName, owner.UserID, owner.Username, SupplierSourceIself}
		j, ok := rowAt[target]
		if !ok {
			j = len(rows)
			rowAt[target] = j
			rows = append(rows, supplierReportUsageRow{SupplierId: rows[i].SupplierId, ChannelId: hour.ChannelID, UserId: owner.UserID, Username: owner.Username, ModelName: hour.ModelName, Source: SupplierSourceIself})
		}
		from, to := &rows[i], &rows[j]
		// The forwarder's tokens hold input plus output, like the dashboard total of quota_data.
		for _, field := range []struct {
			from, to *int64
			amount   int64
		}{
			{&from.Requests, &to.Requests, hour.Count},
			{&from.Prompt, &to.Prompt, hour.InputTokens},
			{&from.Completion, &to.Completion, hour.CompletionTokens},
			{&from.CacheWrite, &to.CacheWrite, hour.CacheWriteTokens},
			{&from.CacheRead, &to.CacheRead, hour.CacheReadTokens},
			{&from.Tokens, &to.Tokens, hour.InputTokens + hour.CompletionTokens},
			{&from.ListQuota, &to.ListQuota, hour.Quota + hour.ListQuotaDelta},
		} {
			moved := max(min(field.amount, *field.from), 0)
			*field.from -= moved
			*field.to += moved
		}
	}
	return rows, nil
}

// newSupplierReportUser describes the report user email: the display name, the organization path
// as department and its first part as business.
func newSupplierReportUser(email string, person User, known bool) *SupplierFinanceReportUser {
	user := &SupplierFinanceReportUser{Email: email, Username: email}
	if prefix, _, ok := strings.Cut(email, "@"); ok && prefix != "" {
		user.Username = prefix
	}
	if !known {
		return user
	}
	user.Username = cmp.Or(strings.TrimSpace(person.DisplayName), strings.TrimSpace(person.Username), user.Username)
	parts := make([]string, 0, 3)
	for _, part := range []string{person.SecondaryOrganization, person.TertiaryOrganization, person.Team} {
		if part = strings.TrimSpace(part); part != "" {
			parts = append(parts, part)
		}
	}
	user.Department = strings.Join(parts, "/")
	user.Business, _, _ = strings.Cut(user.Department, "/")
	return user
}

// GetSupplierFinanceReport rebuilds Cloud's internal monthly report: a channel per supplier with a
// finance code and a settled bill of month, plus free for the usage on channels bound to no supplier
// (merged into a supplier coded free), sorted by name. Each user carries the bill split in CNY cents
// like the finance ratios, the original cost and the requests and tokens of the month. A month without
// any settled bill has no report yet.
func GetSupplierFinanceReport(month string) ([]SupplierFinanceReportChannel, error) {
	if _, err := parseSupplierMonth(month); err != nil {
		return nil, ErrSupplierFinanceMonth
	}
	result := []SupplierFinanceReportChannel{}
	var suppliers []Supplier
	if err := DB.Where("finance_code IS NOT NULL AND finance_code <> ?", "").Find(&suppliers).Error; err != nil {
		return nil, err
	}
	slices.SortFunc(suppliers, func(a, b Supplier) int { return strings.Compare(*a.FinanceCode, *b.FinanceCode) })
	bills := make(map[int]SupplierBill, len(suppliers))
	supplierIDs := make([]int, 0, len(suppliers))
	for _, supplier := range suppliers {
		bill, err := latestSettledSupplierBill(supplier.Id, month)
		if err != nil {
			return nil, err
		}
		if bill.Id != 0 {
			bills[supplier.Id] = bill
			supplierIDs = append(supplierIDs, supplier.Id)
		}
	}
	if len(supplierIDs) == 0 {
		return result, nil
	}
	start, end, err := supplierMonthWindow(month)
	if err != nil {
		return nil, err
	}
	usage, err := supplierReportUsage(supplierIDs, start, end)
	if err != nil {
		return nil, err
	}
	userIDs := make([]int, 0, len(usage))
	usageBySupplier := make(map[int][]supplierReportUsageRow, len(supplierIDs))
	for _, row := range usage {
		userIDs = append(userIDs, row.UserId)
		usageBySupplier[row.SupplierId] = append(usageBySupplier[row.SupplierId], row)
	}
	people, err := supplierFinancePeople(userIDs)
	if err != nil {
		return nil, err
	}
	freeReported := false
	for _, supplier := range suppliers {
		bill, ok := bills[supplier.Id]
		if !ok {
			continue
		}
		split, err := splitSupplierBill(bill, "CNY", 2)
		if err != nil {
			return nil, err
		}
		rows := usageBySupplier[supplier.Id]
		if *supplier.FinanceCode == supplierReportFreeChannel {
			rows = append(rows, usageBySupplier[0]...)
			freeReported = true
		}
		channel, err := supplierReportChannel(*supplier.FinanceCode, split, rows, people)
		if err != nil {
			return nil, err
		}
		if len(channel.Users) > 0 {
			result = append(result, channel)
		}
	}
	if !freeReported && len(usageBySupplier[0]) > 0 {
		channel, err := supplierReportChannel(supplierReportFreeChannel, nil, usageBySupplier[0], people)
		if err != nil {
			return nil, err
		}
		result = append(result, channel)
		slices.SortFunc(result, func(a, b SupplierFinanceReportChannel) int { return strings.Compare(a.Channel, b.Channel) })
	}
	return result, nil
}

// supplierReportChannel joins a bill split in CNY cents (nil: no bill) with the usage per user, model
// and source. A detail's original cost is its list price with Cloud's tax (gpt: fee), from the bill's
// allocations or, for usage on channels bound to no supplier, from the usage itself, and never below
// its cost; a user's amounts add up the rounded details.
func supplierReportChannel(channel string, split *supplierBillSplit, usage []supplierReportUsageRow, people map[int]User) (SupplierFinanceReportChannel, error) {
	if split == nil {
		split = &supplierBillSplit{}
	}
	people = maps.Clone(people)
	maps.Copy(people, split.people)
	type detailKey struct{ user, model, source string }
	type detailSum struct {
		usage     supplierReportUsageRow
		listQuota int64
		cost      float64
		remark    string
	}
	users := make(map[string]*SupplierFinanceReportUser)
	details := make(map[detailKey]*detailSum)
	detail := func(user, model, source string) *detailSum {
		key := detailKey{user: user, model: model, source: source}
		if details[key] == nil {
			details[key] = &detailSum{}
		}
		return details[key]
	}
	for _, row := range usage {
		user, person, known := supplierFinanceUser(people, row.UserId, row.Username)
		if user == "" {
			continue
		}
		if users[user] == nil {
			users[user] = newSupplierReportUser(user, person, known)
		}
		sum := detail(user, SupplierBillModelName(row.ModelName), row.Source)
		tokens := row.Prompt + row.Completion + row.CacheWrite + row.CacheRead
		if tokens <= 0 {
			tokens = row.Tokens
		}
		sum.usage.Requests += row.Requests
		sum.usage.Prompt += row.Prompt
		sum.usage.Completion += row.Completion
		sum.usage.CacheWrite += row.CacheWrite
		sum.usage.CacheRead += row.CacheRead
		sum.usage.Tokens += tokens
		if row.SupplierId == 0 {
			sum.listQuota += row.ListQuota
		}
	}
	for _, allocation := range split.allocations {
		user, person, known := supplierFinanceUser(people, allocation.UserId, allocation.Username)
		if user == "" {
			continue
		}
		if users[user] == nil {
			users[user] = newSupplierReportUser(user, person, known)
		}
		detail(user, SupplierBillModelName(allocation.ModelName), supplierFinanceSource(allocation.Source)).listQuota += allocation.ListQuotaMicros
	}
	for user, costs := range split.users {
		if len(costs.Models) == 0 {
			continue
		}
		if users[user] == nil {
			// The account of the adjustments may have no usage on this bill.
			var profile User
			if err := DB.Unscoped().Select("id", "username", "email", "display_name", "secondary_organization", "tertiary_organization", "team").
				Where("LOWER(email) = ? OR username = ?", strings.ToLower(user), user).Order("id").Limit(1).Find(&profile).Error; err != nil {
				return SupplierFinanceReportChannel{}, err
			}
			users[user] = newSupplierReportUser(user, profile, profile.Id != 0)
		}
		for _, cost := range costs.Models {
			sum := detail(user, cost.Model, cost.Source)
			// Cloud's report keys by user, model and source, so the cost_diff row of each corrected
			// month adds up here and keeps every month in the remark.
			sum.cost = supplierReportRound(sum.cost + cost.Cost)
			if cost.Remark != "" {
				remarks := []string{cost.Remark}
				if sum.remark != "" {
					remarks = append(strings.Split(sum.remark, "；"), cost.Remark)
				}
				slices.Sort(remarks)
				sum.remark = strings.Join(slices.Compact(remarks), "；")
			}
		}
	}

	feeRate := supplierReportTaxRate
	if channel == supplierReportGPTChannel {
		feeRate = supplierReportGPTFeeRate
	}
	count := func(value int64) string { return strconv.FormatInt(value, 10) }
	totals := make(map[string]*supplierReportUsageRow, len(users))
	for key, sum := range details {
		user := users[key.user]
		originalCost := supplierReportRound(float64(sum.listQuota) / common.QuotaPerUnit * feeRate * operation_setting.USDExchangeRate)
		originalCost = max(originalCost, sum.cost)
		user.Detail = append(user.Detail, SupplierFinanceReportDetail{
			ModelName: key.model, RequestTotal: count(sum.usage.Requests), TokenTotal: count(sum.usage.Tokens), Cost: sum.cost,
			Source: key.source, OriginalCost: originalCost, Remark: sum.remark, PromptTokens: count(sum.usage.Prompt),
			CompletionTokens: count(sum.usage.Completion), CacheWriteTokens: count(sum.usage.CacheWrite), CacheReadTokens: count(sum.usage.CacheRead),
		})
		user.Cost += sum.cost
		user.OriginalCost += originalCost
		if totals[key.user] == nil {
			totals[key.user] = &supplierReportUsageRow{}
		}
		total := totals[key.user]
		total.Requests += sum.usage.Requests
		total.Prompt += sum.usage.Prompt
		total.Completion += sum.usage.Completion
		total.CacheWrite += sum.usage.CacheWrite
		total.CacheRead += sum.usage.CacheRead
		total.Tokens += sum.usage.Tokens
	}
	result := SupplierFinanceReportChannel{Channel: channel}
	for email, user := range users {
		slices.SortFunc(user.Detail, func(a, b SupplierFinanceReportDetail) int {
			return cmp.Or(strings.Compare(a.ModelName, b.ModelName), strings.Compare(a.Source, b.Source))
		})
		user.Cost = supplierReportRound(user.Cost)
		user.OriginalCost = max(supplierReportRound(user.OriginalCost), user.Cost)
		total := totals[email]
		user.RequestTotal, user.TokenTotal = count(total.Requests), count(total.Tokens)
		user.PromptTokens, user.CompletionTokens = count(total.Prompt), count(total.Completion)
		user.CacheWriteTokens, user.CacheReadTokens = count(total.CacheWrite), count(total.CacheRead)
		result.Users = append(result.Users, *user)
	}
	slices.SortFunc(result.Users, func(a, b SupplierFinanceReportUser) int { return strings.Compare(a.Email, b.Email) })
	return result, nil
}

// supplierReportRound rounds to cents like Cloud's report.
func supplierReportRound(value float64) float64 {
	return math.Round(value*100) / 100
}
