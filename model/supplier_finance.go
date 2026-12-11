package model

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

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
// channel by user, model and source, in the bill's currency. Adjustments (one cost_diff row per
// corrected month) and the rounding remainder (finance-diff) go to the configured account, so the
// rows add up to the bill.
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
	var bill SupplierBill
	if err := DB.Where("supplier_id = ? AND bill_month = ? AND status = ?", supplier.Id, month, SupplierBillSettled).Order("version DESC").Limit(1).Find(&bill).Error; err != nil {
		return nil, err
	}
	if bill.Id == 0 {
		return result, nil
	}
	result.Currency = bill.Currency
	var allocations []SupplierBillAllocation
	if err := DB.Where("bill_id = ?", bill.Id).Order("id").Find(&allocations).Error; err != nil {
		return nil, err
	}
	var adjustments []SupplierBillAdjustment
	if err := DB.Where("bill_id = ?", bill.Id).Order("fee_month, id").Find(&adjustments).Error; err != nil {
		return nil, err
	}

	// Allocations hold CNY micros; a USD bill is split in the same proportions.
	toBillCurrency := func(cnyMicros int64) decimal.Decimal {
		amount := decimal.NewFromInt(cnyMicros).Div(decimal.NewFromInt(supplierMicros))
		if bill.Currency == "CNY" || bill.CNYAmountMicros <= 0 {
			return amount
		}
		return amount.Mul(decimal.NewFromInt(bill.AmountMicros)).Div(decimal.NewFromInt(bill.CNYAmountMicros))
	}
	userIDs := make([]int, 0, len(allocations))
	for _, allocation := range allocations {
		if allocation.UserId > 0 {
			userIDs = append(userIDs, allocation.UserId)
		}
	}
	people := make(map[int]User)
	if len(userIDs) > 0 {
		var rows []User
		if err := DB.Unscoped().Select("id", "username", "email", "secondary_organization", "tertiary_organization", "team").Where("id IN ?", userIDs).Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			people[row.Id] = row
		}
	}

	type costKey struct{ user, model, source, remark string }
	amounts := make(map[costKey]decimal.Decimal)
	users := make(map[string]*SupplierFinanceUserCost)
	for _, allocation := range allocations {
		person, known := people[allocation.UserId]
		user := strings.TrimSpace(allocation.Username)
		if known {
			user = cmp.Or(strings.TrimSpace(person.Email), strings.TrimSpace(person.Username))
		}
		if user == "" {
			// Its share stays in the bill total and ends up in the finance-diff row.
			continue
		}
		if users[user] == nil {
			users[user] = &SupplierFinanceUserCost{User: user}
			if known {
				users[user].SecondaryOrganization = strings.TrimSpace(person.SecondaryOrganization)
				users[user].TertiaryOrganization = strings.TrimSpace(person.TertiaryOrganization)
				users[user].Team = strings.TrimSpace(person.Team)
			}
		}
		source := SupplierSourceDirect
		if allocation.Source == SupplierSourceIself {
			source = SupplierSourceIself
		}
		key := costKey{user: user, model: SupplierBillModelName(allocation.ModelName), source: source}
		amounts[key] = amounts[key].Add(toBillCurrency(allocation.ActualMicros))
	}
	for _, adjustment := range adjustments {
		amount := toBillCurrency(adjustment.CNYAmountMicros)
		if adjustment.Currency == bill.Currency {
			amount = decimal.NewFromInt(adjustment.AmountMicros).Div(decimal.NewFromInt(supplierMicros))
		}
		if adjustment.Type == SupplierAdjustmentCredit {
			amount = amount.Neg()
		}
		key := costKey{model: supplierCostDiffModel, source: SupplierSourceCostDiff, remark: fmt.Sprintf("调整%s月差值", adjustment.FeeMonth)}
		amounts[key] = amounts[key].Add(amount)
	}

	decimals := int32(2)
	if month >= supplierFinancePreciseFromMonth {
		decimals = 6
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
		users[key.user].Models = append(users[key.user].Models, row)
	}
	if len(allocations) > 0 {
		total := bill.CNYAmountMicros
		if bill.Currency != "CNY" {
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
		owner := users[account]
		if owner == nil {
			owner = &SupplierFinanceUserCost{User: account}
			users[account] = owner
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

	for _, user := range users {
		if len(user.Models) == 0 {
			continue
		}
		slices.SortFunc(user.Models, func(a, b SupplierFinanceModelCost) int {
			return cmp.Or(strings.Compare(a.Model, b.Model), strings.Compare(a.Source, b.Source), strings.Compare(a.Remark, b.Remark))
		})
		result.Data = append(result.Data, *user)
	}
	slices.SortFunc(result.Data, func(a, b SupplierFinanceUserCost) int { return strings.Compare(a.User, b.User) })
	return result, nil
}
