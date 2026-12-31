package model

import (
	"context"
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/clickhouse"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func newSupplierSQLite(t *testing.T, name string) func() {
	previousDB, previousLog := DB, LOG_DB
	db, err := gorm.Open(sqlite.Open("file:"+name+"?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	DB = db
	require.NoError(t, DB.AutoMigrate(&Supplier{}, &SupplierChannel{}, &SupplierBill{}, &SupplierBillAdjustment{}, &SupplierBillAllocation{}, &SupplierOperationLog{}, &QuotaData{}, &Channel{}, &ExternalFlowData{}, &ExternalChannelCapability{}, &ExternalUsageSyncState{}, &User{}, &IselfHourlyUsage{}, &IselfHourlyFill{}))
	return func() { DB, LOG_DB = previousDB, previousLog }
}

func TestSupplierBillVersionAndAdjustmentRules(t *testing.T) {
	previousDB := DB
	t.Cleanup(func() { DB = previousDB })
	db, err := gorm.Open(sqlite.Open("file:supplier-billing-test?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	DB = db
	require.NoError(t, DB.AutoMigrate(&Supplier{}, &SupplierChannel{}, &SupplierBill{}, &SupplierBillAdjustment{}, &SupplierBillAllocation{}, &SupplierOperationLog{}, &QuotaData{}, &Channel{}, &ExternalFlowData{}, &ExternalChannelCapability{}, &ExternalUsageSyncState{}, &IselfHourlyUsage{}, &IselfHourlyFill{}))
	require.NoError(t, DB.AutoMigrate(&Supplier{}, &SupplierChannel{}, &SupplierBill{}, &SupplierBillAdjustment{}, &SupplierBillAllocation{}, &SupplierOperationLog{}, &QuotaData{}, &Channel{}, &ExternalFlowData{}, &ExternalChannelCapability{}, &ExternalUsageSyncState{}, &IselfHourlyUsage{}, &IselfHourlyFill{}))
	require.True(t, DB.Migrator().HasTable(&QuotaData{}))

	supplier := &Supplier{Name: "Azure Procurement", Type: SupplierTypeThirdParty, SettlementMethod: SupplierSettlementMonthly, Currency: "CNY"}
	require.NoError(t, CreateSupplier(supplier))
	require.NoError(t, DB.Create(&Channel{Id: 10, Name: "fixture-channel", Models: "gpt", Status: common.ChannelStatusEnabled}).Error)
	require.NoError(t, DB.Create(&SupplierChannel{SupplierId: supplier.Id, ChannelId: 10}).Error)
	require.NoError(t, DB.Create(&QuotaData{ChannelID: 10, ModelName: "gpt", Quota: 500000, Count: 1, CreatedAt: mustSupplierMonthTimestamp("2026-11")}).Error)
	settlementRows, err := GetSupplierSettlementRows("2026-11")
	require.NoError(t, err)
	require.Len(t, settlementRows, 1)
	require.Equal(t, int64(7_300_000), settlementRows[0].EstimatedMicros)

	draft := &SupplierBill{SupplierId: supplier.Id, BillMonth: "2026-11", Currency: "CNY", AmountMicros: 100_000_000, RateMicros: supplierMicros}
	saved, err := SaveSupplierBillDraft(*draft, 0, false)
	require.NoError(t, err)
	require.Equal(t, SupplierBillDraft, saved.Status)
	require.NoError(t, DB.Model(&QuotaData{}).Where("channel_id = ?", 10).Updates(map[string]any{"quota": 1_000_000}).Error)
	draftRows, err := GetSupplierSettlementRows("2026-11")
	require.NoError(t, err)
	require.Equal(t, int64(14_600_000), draftRows[0].EstimatedMicros)
	require.NoError(t, AddSupplierBillAdjustment(supplier.Id, saved.Id, SupplierBillAdjustment{FeeMonth: "2026-10", Type: SupplierAdjustmentCharge, Currency: "CNY", AmountMicros: 1_000_000, RateMicros: supplierMicros, Reason: "late invoice"}))
	require.ErrorIs(t, AddSupplierBillAdjustment(supplier.Id, saved.Id, SupplierBillAdjustment{FeeMonth: "2026-11", Type: SupplierAdjustmentCharge, Currency: "CNY", AmountMicros: 1_000_000, RateMicros: supplierMicros, Reason: "invalid month"}), ErrSupplierFeeMonth)
	require.NoError(t, confirmSupplierBill(supplier.Id, saved.Id, 1, 1))
	require.NoError(t, DB.Model(&QuotaData{}).Where("channel_id = ?", 10).Updates(map[string]any{"quota": 2_000_000}).Error)
	settledRows, err := GetSupplierSettlementRows("2026-11")
	require.NoError(t, err)
	require.Equal(t, saved.Id, settledRows[0].BillId)
	require.Equal(t, int64(14_600_000), settledRows[0].EstimatedMicros)
	var firstAllocation SupplierBillAllocation
	require.NoError(t, DB.Where("bill_id = ?", saved.Id).First(&firstAllocation).Error)
	require.NotEqual(t, firstAllocation.EstimatedMicros, firstAllocation.ActualMicros)
	require.ErrorIs(t, AddSupplierBillAdjustment(supplier.Id, saved.Id, SupplierBillAdjustment{FeeMonth: "2026-10", Type: SupplierAdjustmentCharge, Currency: "CNY", AmountMicros: 1_000_000, RateMicros: supplierMicros, Reason: "locked"}), ErrSupplierBillSettled)
	_, err = SaveSupplierBillDraft(SupplierBill{SupplierId: supplier.Id, BillMonth: "2026-11", Currency: "CNY", AmountMicros: 120_000_000, RateMicros: supplierMicros}, 1, false)
	require.ErrorIs(t, err, ErrSupplierBillSettled)
	revised, err := SaveSupplierBillDraft(SupplierBill{SupplierId: supplier.Id, BillMonth: "2026-11", Currency: "CNY", AmountMicros: 120_000_000, RateMicros: supplierMicros}, 1, true)
	require.NoError(t, err)
	require.Equal(t, 2, revised.Version)
	revisionRows, err := GetSupplierSettlementRows("2026-11")
	require.NoError(t, err)
	require.Equal(t, saved.Id, revisionRows[0].BillId)
	require.Equal(t, int64(100_000_000), revisionRows[0].AmountMicros)
	require.Equal(t, revised.Id, revisionRows[0].RevisionDraftId)
	require.NoError(t, confirmSupplierBill(supplier.Id, revised.Id, revised.Version, 1))
	var old SupplierBill
	require.NoError(t, DB.First(&old, saved.Id).Error)
	require.Equal(t, SupplierBillSuperseded, old.Status)
	var allocationTotal int64
	require.NoError(t, DB.Model(&SupplierBillAllocation{}).Where("bill_id = ?", revised.Id).Select("COALESCE(SUM(actual_micros), 0)").Scan(&allocationTotal).Error)
	require.Equal(t, revised.CNYAmountMicros, allocationTotal)
}

func mustSupplierMonthTimestamp(month string) int64 {
	parsed, _ := parseSupplierMonth(month)
	return parsed.AddDate(0, 0, 1).Unix()
}

// confirmSupplierBill confirms like the API and then runs the settlement task; a settlement that
// failed in the task returns its stored reason.
func confirmSupplierBill(supplierID, billID, version, operatorID int) error {
	if err := RequestSupplierBillSettlement(supplierID, billID, version, operatorID); err != nil {
		return err
	}
	if _, _, err := SettlePendingSupplierBills(context.Background()); err != nil {
		return err
	}
	var bill SupplierBill
	if err := DB.First(&bill, billID).Error; err != nil {
		return err
	}
	if bill.Status != SupplierBillSettled {
		return errors.New(bill.SettleError)
	}
	return nil
}

// By charged quota (the default) the cheaper channel pays less; by list price every channel of a
// supplier gets the same discount whatever its multiplier. Moved iSelf usage carries its list price.
func TestSupplierAllocationBasis(t *testing.T) {
	t.Cleanup(newSupplierSQLite(t, "supplier-allocation-basis-"+strconv.FormatInt(time.Now().UnixNano(), 10)))
	start, end, err := supplierMonthWindow("2026-11")
	require.NoError(t, err)
	hour := start + 86400
	gateway := User{Id: 70, Username: "gw-basis", Password: "password-gw", AffCode: "aff-gw-basis", Status: common.UserStatusEnabled}
	carol := User{Id: 71, Username: "carol-basis", Password: "password-ca", AffCode: "aff-ca-basis", Email: "carol-basis@example.com", Status: common.UserStatusEnabled}
	require.NoError(t, DB.Create(&gateway).Error)
	require.NoError(t, DB.Create(&carol).Error)
	// Channel a charges 0.05 of list (50 of 1000), channel b 0.1 (100 of 1000); 40 of b's 100 is iSelf for carol.
	var iself []IselfHourlyUsage
	for _, b := range []int{82, 84} {
		iself = append(iself, IselfHourlyUsage{ForwarderID: int64(gateway.Id), Forwarder: gateway.Username, Applicant: carol.Username, ChannelID: b, ModelName: "m", Count: 1, Quota: 40, ListQuotaDelta: 360})
	}
	require.NoError(t, ReplaceIselfHourlyUsage(PlatformLocal, hour, iself))
	fills := make([]IselfHourlyFill, 0, (end-start)/3600)
	for h := start; h < end; h += 3600 {
		if h != hour {
			fills = append(fills, IselfHourlyFill{Platform: PlatformLocal, Hour: h})
		}
	}
	require.NoError(t, DB.CreateInBatches(fills, 200).Error)

	settle := func(name, basis string, a, b int) map[string]int64 {
		supplier := &Supplier{Name: name, Type: SupplierTypeThirdParty, SettlementMethod: SupplierSettlementMonthly, Currency: "CNY", AllocationBasis: basis}
		require.NoError(t, CreateSupplier(supplier))
		for _, id := range []int{a, b} {
			require.NoError(t, DB.Create(&Channel{Id: id, Name: "basis-" + strconv.Itoa(id), Models: "m", Status: common.ChannelStatusEnabled}).Error)
		}
		require.NoError(t, AddSupplierChannels(supplier.Id, []SupplierChannelRef{{ChannelId: a}, {ChannelId: b}}, nil))
		require.NoError(t, DB.Create(&[]QuotaData{
			{UserID: carol.Id, Username: carol.Username, ChannelID: a, ModelName: "m", Quota: 50, ListQuotaDelta: 950, Count: 1, CreatedAt: hour},
			{UserID: gateway.Id, Username: gateway.Username, ChannelID: b, ModelName: "m", Quota: 100, ListQuotaDelta: 900, Count: 1, CreatedAt: hour},
		}).Error)
		bill, err := SaveSupplierBillDraft(SupplierBill{SupplierId: supplier.Id, BillMonth: "2026-11", Currency: "CNY", AmountMicros: 30_000_000, RateMicros: supplierMicros}, 0, false)
		require.NoError(t, err)
		require.NoError(t, confirmSupplierBill(supplier.Id, bill.Id, bill.Version, 1))
		allocations, err := GetSupplierBillAllocations(bill.Id)
		require.NoError(t, err)
		got := map[string]int64{}
		for _, row := range allocations {
			got[strconv.Itoa(row.ChannelId-a)+"/"+row.Username+"/"+row.Source] = row.ActualMicros
		}
		return got
	}
	// List 1000 + 600 + 400 shares ¥30 at one discount; charged 50 + 60 + 40 weights by the multipliers.
	assert.Equal(t, map[string]int64{"0/carol-basis/direct": 15_000_000, "1/gw-basis/direct": 9_000_000, "1/carol-basis/iself": 6_000_000}, settle("By list", SupplierAllocationList, 81, 82))
	assert.Equal(t, map[string]int64{"0/carol-basis/direct": 10_000_000, "1/gw-basis/direct": 12_000_000, "1/carol-basis/iself": 8_000_000}, settle("By charge", "", 83, 84))
	assert.ErrorContains(t, CreateSupplier(&Supplier{Name: "Bad basis", AllocationBasis: "mixed"}), "Invalid allocation basis")
}

// Confirming only marks the bill settling, which locks it; the task settles it, or puts it back to
// draft with the reason when the month's usage is no longer final, and a new confirmation then works.
func TestSupplierBillSettlesInBackground(t *testing.T) {
	// A shared in-memory database outlives the test, so each run gets its own.
	t.Cleanup(newSupplierSQLite(t, "supplier-settle-background-"+strconv.FormatInt(time.Now().UnixNano(), 10)))
	supplier := &Supplier{Name: "Background Supplier", Type: SupplierTypeThirdParty, SettlementMethod: SupplierSettlementMonthly, Currency: "CNY"}
	require.NoError(t, CreateSupplier(supplier))
	require.NoError(t, DB.Create(&Channel{Id: 40, Name: "background-channel", Models: "gpt", Status: common.ChannelStatusEnabled}).Error)
	require.NoError(t, DB.Create(&SupplierChannel{SupplierId: supplier.Id, ChannelId: 40}).Error)
	start := mustSupplierMonthTimestamp("2026-11")
	require.NoError(t, DB.Create(&QuotaData{UserID: 41, Username: "carol", ChannelID: 40, ModelName: "gpt", Quota: 2_000_000, Count: 2, CreatedAt: start}).Error)
	bill, err := SaveSupplierBillDraft(SupplierBill{SupplierId: supplier.Id, BillMonth: "2026-11", Currency: "CNY", AmountMicros: 30_000_000, RateMicros: supplierMicros}, 0, false)
	require.NoError(t, err)

	require.NoError(t, RequestSupplierBillSettlement(supplier.Id, bill.Id, bill.Version, 7))
	rows, err := GetSupplierSettlementRows("2026-11")
	require.NoError(t, err)
	assert.Equal(t, []any{SupplierBillSettling, bill.Id}, []any{rows[0].Status, rows[0].BillId})
	waiting, err := HasSettlingSupplierBills()
	require.NoError(t, err)
	assert.True(t, waiting)
	assert.ErrorIs(t, RequestSupplierBillSettlement(supplier.Id, bill.Id, bill.Version, 7), ErrSupplierBillSettling)
	_, err = SaveSupplierBillDraft(SupplierBill{SupplierId: supplier.Id, BillMonth: "2026-11", Currency: "CNY", AmountMicros: 1_000_000, RateMicros: supplierMicros}, bill.Version, false)
	assert.ErrorIs(t, err, ErrSupplierBillSettling)
	assert.ErrorIs(t, AddSupplierBillAdjustment(supplier.Id, bill.Id, SupplierBillAdjustment{FeeMonth: "2026-10", Type: SupplierAdjustmentCharge, Currency: "CNY", AmountMicros: 1_000_000, RateMicros: supplierMicros, Reason: "late"}), ErrSupplierBillSettling)

	// One recorded iSelf hour makes the month's iSelf usage incomplete before the task runs.
	require.NoError(t, DB.Create(&IselfHourlyFill{Platform: PlatformLocal, Hour: start}).Error)
	settled, failed, err := SettlePendingSupplierBills(context.Background())
	require.NoError(t, err)
	assert.Equal(t, [2]int{0, 1}, [2]int{settled, failed})
	var stored SupplierBill
	require.NoError(t, DB.First(&stored, bill.Id).Error)
	assert.Equal(t, []any{SupplierBillDraft, 0, ErrSupplierIselfBehind.Error()}, []any{stored.Status, stored.SettlingBy, stored.SettleError})
	rows, err = GetSupplierSettlementRows("2026-11")
	require.NoError(t, err)
	assert.Equal(t, []any{SupplierBillDraft, ErrSupplierIselfBehind.Error()}, []any{rows[0].Status, rows[0].SettleError})
	var failure SupplierOperationLog
	require.NoError(t, DB.Where("bill_id = ? AND action = ?", bill.Id, "bill.settle.failed").First(&failure).Error)
	assert.Equal(t, []any{7, "failed"}, []any{failure.OperatorId, failure.Result})

	require.NoError(t, DB.Where("platform = ?", PlatformLocal).Delete(&IselfHourlyFill{}).Error)
	require.NoError(t, confirmSupplierBill(supplier.Id, bill.Id, bill.Version, 7))
	require.NoError(t, DB.First(&stored, bill.Id).Error)
	assert.Equal(t, []any{SupplierBillSettled, 7, 0, ""}, []any{stored.Status, stored.SettledBy, stored.SettlingBy, stored.SettleError})
	var total int64
	require.NoError(t, DB.Model(&SupplierBillAllocation{}).Where("bill_id = ?", bill.Id).Select("COALESCE(SUM(actual_micros), 0)").Scan(&total).Error)
	assert.Equal(t, bill.CNYAmountMicros, total)
	waiting, err = HasSettlingSupplierBills()
	require.NoError(t, err)
	assert.False(t, waiting)
}

// A difference for an earlier month is entered on a later month's bill, but is queryable under the
// month it corrects, billed to the configured account with a "调整{month}月差值" remark. Charges and
// credits for the same supplier net out.
func TestSupplierCostDiffRowsByFeeMonth(t *testing.T) {
	restore := newSupplierSQLite(t, "supplier-cost-diff")
	defer restore()
	t.Setenv("SUPPLIER_COST_DIFF_ACCOUNT", "finance-adjustments")

	supplier := &Supplier{Name: "Diff Supplier", Type: SupplierTypeThirdParty, SettlementMethod: SupplierSettlementMonthly, Currency: "CNY"}
	require.NoError(t, CreateSupplier(supplier))
	require.NoError(t, DB.Create(&Channel{Id: 30, Name: "diff-channel", Models: "gpt", Status: common.ChannelStatusEnabled}).Error)
	require.NoError(t, DB.Create(&SupplierChannel{SupplierId: supplier.Id, ChannelId: 30}).Error)

	// November bill carries two corrections to October: +12 charge and -2 credit -> net +10.
	bill, err := SaveSupplierBillDraft(SupplierBill{SupplierId: supplier.Id, BillMonth: "2026-11", Currency: "CNY", AmountMicros: 50_000_000, RateMicros: supplierMicros}, 0, false)
	require.NoError(t, err)
	require.NoError(t, AddSupplierBillAdjustment(supplier.Id, bill.Id, SupplierBillAdjustment{FeeMonth: "2026-10", Type: SupplierAdjustmentCharge, Currency: "CNY", AmountMicros: 12_000_000, RateMicros: supplierMicros, Reason: "underbilled"}))
	require.NoError(t, AddSupplierBillAdjustment(supplier.Id, bill.Id, SupplierBillAdjustment{FeeMonth: "2026-10", Type: SupplierAdjustmentCredit, Currency: "CNY", AmountMicros: 2_000_000, RateMicros: supplierMicros, Reason: "refund"}))

	rows, err := GetSupplierCostDiffRows("2026-10")
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, supplier.Id, rows[0].SupplierId)
	require.Equal(t, "Diff Supplier", rows[0].SupplierName)
	require.Equal(t, "finance-adjustments", rows[0].Account)
	require.Equal(t, "2026-10", rows[0].FeeMonth)
	require.Equal(t, int64(10_000_000), rows[0].AmountMicros)
	require.Equal(t, "调整2026-10月差值", rows[0].Remark)

	// A month with no corrections has no rows.
	empty, err := GetSupplierCostDiffRows("2026-09")
	require.NoError(t, err)
	require.Empty(t, empty)

	// With no account configured, differences are not broken out at all.
	t.Setenv("SUPPLIER_COST_DIFF_ACCOUNT", "")
	none, err := GetSupplierCostDiffRows("2026-10")
	require.NoError(t, err)
	require.Empty(t, none)
}

// Settlement allocates the entered total down to user + channel + model: two users on the same
// channel and model each get their own row, split by quota share, and the rows still sum to the bill.
func TestSupplierAllocationSplitsByUser(t *testing.T) {
	restore := newSupplierSQLite(t, "supplier-allocation-by-user")
	defer restore()

	supplier := &Supplier{Name: "User Split Supplier", Type: SupplierTypeThirdParty, SettlementMethod: SupplierSettlementMonthly, Currency: "CNY"}
	require.NoError(t, CreateSupplier(supplier))
	require.NoError(t, DB.Create(&Channel{Id: 20, Name: "shared-channel", Models: "gpt", Status: common.ChannelStatusEnabled}).Error)
	require.NoError(t, DB.Create(&SupplierChannel{SupplierId: supplier.Id, ChannelId: 20}).Error)
	// Same channel + model, two users, quota 3:1.
	ts := mustSupplierMonthTimestamp("2026-11")
	require.NoError(t, DB.Create(&QuotaData{UserID: 101, Username: "alice", ChannelID: 20, ModelName: "gpt", Quota: 3_000_000, Count: 1, CreatedAt: ts}).Error)
	require.NoError(t, DB.Create(&QuotaData{UserID: 102, Username: "bob", ChannelID: 20, ModelName: "gpt", Quota: 1_000_000, Count: 1, CreatedAt: ts}).Error)

	bill, err := SaveSupplierBillDraft(SupplierBill{SupplierId: supplier.Id, BillMonth: "2026-11", Currency: "CNY", AmountMicros: 100_000_000, RateMicros: supplierMicros}, 0, false)
	require.NoError(t, err)
	require.NoError(t, confirmSupplierBill(supplier.Id, bill.Id, bill.Version, 1))

	allocations, err := GetSupplierBillAllocations(bill.Id)
	require.NoError(t, err)
	require.Len(t, allocations, 2)

	byUser := map[int]SupplierBillAllocation{}
	var total int64
	for _, a := range allocations {
		require.Equal(t, 20, a.ChannelId)
		require.Equal(t, "gpt", a.ModelName)
		byUser[a.UserId] = a
		total += a.ActualMicros
	}
	require.Equal(t, bill.CNYAmountMicros, total)
	require.Equal(t, "alice", byUser[101].Username)
	require.Equal(t, "bob", byUser[102].Username)
	// 3:1 quota share of 100 CNY -> 75 / 25.
	require.Equal(t, int64(75_000_000), byUser[101].ActualMicros)
	require.Equal(t, int64(25_000_000), byUser[102].ActualMicros)

	// The bill detail view collapses the user dimension back to one channel + model row.
	detail, err := GetSupplierBillDetail(supplier.Id, "2026-11")
	require.NoError(t, err)
	require.Len(t, detail.Allocations, 1)
	require.Equal(t, 20, detail.Allocations[0].ChannelId)
	require.Equal(t, "gpt", detail.Allocations[0].ModelName)
	require.Equal(t, 0, detail.Allocations[0].UserId)
	require.Equal(t, int64(100_000_000), detail.Allocations[0].ActualMicros)
	require.Equal(t, int64(4_000_000), detail.Allocations[0].QuotaMicros)
}

func TestSupplierSettlesExternalChannels(t *testing.T) {
	restore := newSupplierSQLite(t, "supplier-external-channels")
	defer restore()
	checkExternalSupplierSettlement(t, "aitoken_jp", 5)
}

func TestSupplierFinanceRatios(t *testing.T) {
	restore := newSupplierSQLite(t, "supplier-finance-ratios")
	defer restore()
	checkSupplierFinanceRatios(t, "x1")
	for name, want := range map[string]string{
		"claude-sonnet-4.5": "claude-sonnet-4-5", "Claude-Haiku-4.5": "Claude-Haiku-4-5", "claude-opus-4.8x": "claude-opus-4-8",
		"claude-3.5-sonnet": "claude-3.5-sonnet", "gpt-5.5": "gpt-5.5", " ": "unknown",
	} {
		assert.Equal(t, want, SupplierBillModelName(name), name)
	}
}

// checkSupplierFinanceRatios reads settled bills back in Cloud's finance ratios shape: per user
// email (else the account name) with the current organization, model names as Cloud bills them,
// iSelf apart, one cost_diff row per corrected month and the rounding remainder as finance-diff,
// both on the configured account, whose organization is filled in.
func checkSupplierFinanceRatios(t *testing.T, suffix string) {
	account := "fin" + suffix + "@example.com"
	t.Setenv("SUPPLIER_COST_DIFF_ACCOUNT", account)
	alice := User{Username: "fal" + suffix, Email: "fal" + suffix + "@example.com", Password: "password-fal", AffCode: "fin-al-" + suffix, Status: common.UserStatusEnabled, SecondaryOrganization: "Org Two", TertiaryOrganization: "Org Three", Team: "Team A"}
	bob := User{Username: "fbob" + suffix, Password: "password-fbob", AffCode: "fin-bob-" + suffix, Status: common.UserStatusEnabled}
	owner := User{Username: "fin" + suffix, Email: strings.ToUpper(account), Password: "password-fin", AffCode: "fin-owner-" + suffix, Status: common.UserStatusEnabled, SecondaryOrganization: "Finance", TertiaryOrganization: "Ledger", Team: "Close"}
	require.NoError(t, DB.Create(&[]*User{&alice, &bob, &owner}).Error)
	code := func(value string) *string { return &value }

	cnySupplier := &Supplier{Name: "Finance CNY " + suffix, Type: SupplierTypeThirdParty, SettlementMethod: SupplierSettlementMonthly, Currency: "CNY", FinanceCode: code(" Fin-CNY" + suffix + " ")}
	require.NoError(t, CreateSupplier(cnySupplier))
	require.Equal(t, "fin-cny"+suffix, *cnySupplier.FinanceCode)
	require.ErrorIs(t, CreateSupplier(&Supplier{Name: "Finance copy " + suffix, Currency: "CNY", FinanceCode: code("fin-cny" + suffix)}), ErrSupplierFinanceCodeUsed)
	require.ErrorIs(t, CreateSupplier(&Supplier{Name: "Finance bad " + suffix, Currency: "CNY", FinanceCode: code("fin cny")}), ErrSupplierFinanceCode)
	usdSupplier := &Supplier{Name: "Finance USD " + suffix, Type: SupplierTypeThirdParty, SettlementMethod: SupplierSettlementMonthly, Currency: "USD", FinanceCode: code("fin-usd" + suffix)}
	require.NoError(t, CreateSupplier(usdSupplier))
	// Suppliers without a code do not collide, and clearing a code stores NULL again.
	plain := &Supplier{Name: "Finance plain " + suffix, Currency: "CNY"}
	require.NoError(t, CreateSupplier(plain))
	require.NoError(t, CreateSupplier(&Supplier{Name: "Finance plain two " + suffix, Currency: "CNY", FinanceCode: code(" ")}))
	plain.FinanceCode = code("fin-usd" + suffix)
	require.ErrorIs(t, UpdateSupplier(plain), ErrSupplierFinanceCodeUsed)
	plain.FinanceCode = code("fin-tmp" + suffix)
	require.NoError(t, UpdateSupplier(plain))
	plain.FinanceCode = code("")
	require.NoError(t, UpdateSupplier(plain))
	var stored Supplier
	require.NoError(t, DB.First(&stored, plain.Id).Error)
	assert.Nil(t, stored.FinanceCode)

	// November, CNY: an older settled version is ignored; amounts are CNY micros summing to the bill.
	old := SupplierBill{SupplierId: cnySupplier.Id, BillMonth: "2026-11", Version: 1, Status: SupplierBillSuperseded, Currency: "CNY", AmountMicros: 1_000_000, RateMicros: supplierMicros, CNYAmountMicros: 1_000_000}
	november := SupplierBill{SupplierId: cnySupplier.Id, BillMonth: "2026-11", Version: 2, Status: SupplierBillSettled, Currency: "CNY", AmountMicros: 100_000_000, RateMicros: supplierMicros, CNYAmountMicros: 100_000_000}
	// August, USD: 100 USD entered at 7.1, allocated as 710 CNY.
	august := SupplierBill{SupplierId: usdSupplier.Id, BillMonth: "2026-08", Version: 1, Status: SupplierBillSettled, Currency: "USD", AmountMicros: 100_000_000, RateMicros: 7_100_000, CNYAmountMicros: 710_000_000}
	require.NoError(t, DB.Create(&[]*SupplierBill{&old, &november, &august}).Error)
	require.NoError(t, DB.Create(&[]SupplierBillAllocation{
		{BillId: old.Id, UserId: alice.Id, Username: alice.Username, ModelName: "gpt-5", Source: SupplierSourceDirect, ActualMicros: 1_000_000},
		{BillId: november.Id, UserId: alice.Id, Username: alice.Username, ModelName: "claude-opus-4.8x", Source: SupplierSourceDirect, ActualMicros: 33_333_333},
		{BillId: november.Id, UserId: alice.Id, Username: alice.Username, ModelName: "claude-opus-4-8", Source: SupplierSourceDirect, ActualMicros: 10_000_000},
		{BillId: november.Id, Platform: "aitoken_jp", UserId: alice.Id, Username: alice.Username, ModelName: "claude-opus-4.8x", Source: SupplierSourceIself, ActualMicros: 20_000_000},
		{BillId: november.Id, UserId: bob.Id, Username: bob.Username, ModelName: "gpt-5", Source: SupplierSourceDirect, ActualMicros: 26_666_667},
		{BillId: november.Id, Platform: "aitoken_jp", Username: "remote-carol" + suffix, ModelName: "", Source: SupplierSourceDirect, ActualMicros: 10_000_000},
		{BillId: august.Id, UserId: alice.Id, Username: alice.Username, ModelName: "gpt-5", Source: SupplierSourceDirect, ActualMicros: 236_666_667},
		{BillId: august.Id, UserId: bob.Id, Username: bob.Username, ModelName: "gpt-5", Source: SupplierSourceDirect, ActualMicros: 236_666_667},
		{BillId: august.Id, Username: "remote-dan" + suffix, ModelName: "gpt-5", Source: SupplierSourceDirect, ActualMicros: 236_665_666},
		{BillId: august.Id, UserId: alice.Id, Username: alice.Username, ModelName: "gpt-4o", Source: SupplierSourceDirect, ActualMicros: 1_000},
	}).Error)
	require.NoError(t, DB.Create(&[]SupplierBillAdjustment{
		{BillId: november.Id, FeeMonth: "2026-10", Type: SupplierAdjustmentCharge, Currency: "CNY", AmountMicros: 12_000_000, RateMicros: supplierMicros, CNYAmountMicros: 12_000_000, Reason: "underbilled"},
		{BillId: november.Id, FeeMonth: "2026-10", Type: SupplierAdjustmentCredit, Currency: "CNY", AmountMicros: 2_000_000, RateMicros: supplierMicros, CNYAmountMicros: 2_000_000, Reason: "refund"},
		{BillId: november.Id, FeeMonth: "2026-09", Type: SupplierAdjustmentCredit, Currency: "CNY", AmountMicros: 5_000_000, RateMicros: supplierMicros, CNYAmountMicros: 5_000_000, Reason: "refund"},
		{BillId: november.Id, FeeMonth: "2026-08", Type: SupplierAdjustmentCharge, Currency: "USD", AmountMicros: 1_000_000, RateMicros: 7_100_000, CNYAmountMicros: 7_100_000, Reason: "usd invoice"},
		{BillId: august.Id, FeeMonth: "2026-07", Type: SupplierAdjustmentCharge, Currency: "CNY", AmountMicros: 7_100_000, RateMicros: supplierMicros, CNYAmountMicros: 7_100_000, Reason: "cny invoice"},
	}).Error)

	got, err := GetSupplierFinanceRatios("2026-11", "FIN-CNY"+suffix)
	require.NoError(t, err)
	assert.Equal(t, &SupplierFinanceRatios{Month: "2026-11", Channel: "fin-cny" + suffix, Currency: "CNY", Data: []SupplierFinanceUserCost{
		{User: alice.Email, SecondaryOrganization: "Org Two", TertiaryOrganization: "Org Three", Team: "Team A", Models: []SupplierFinanceModelCost{
			{Model: "claude-opus-4-8", Cost: 43.333333, Source: "direct"}, {Model: "claude-opus-4-8", Cost: 20, Source: "iself"},
		}},
		{User: bob.Username, Models: []SupplierFinanceModelCost{{Model: "gpt-5", Cost: 26.666667, Source: "direct"}}},
		{User: account, SecondaryOrganization: "Finance", TertiaryOrganization: "Ledger", Team: "Close", Models: []SupplierFinanceModelCost{
			{Model: "cost-diff", Cost: 7.1, Source: "cost_diff", Remark: "调整2026-08月差值"},
			{Model: "cost-diff", Cost: -5, Source: "cost_diff", Remark: "调整2026-09月差值"},
			{Model: "cost-diff", Cost: 10, Source: "cost_diff", Remark: "调整2026-10月差值"},
		}},
		{User: "remote-carol" + suffix, Models: []SupplierFinanceModelCost{{Model: "unknown", Cost: 10, Source: "direct"}}},
	}}, got)

	// Before 2026-09 amounts have 2 decimals: a row rounding to 0 is dropped and the cent left over
	// against the 100 USD bill is the account's finance-diff.
	got, err = GetSupplierFinanceRatios("2026-08", "fin-usd"+suffix)
	require.NoError(t, err)
	assert.Equal(t, &SupplierFinanceRatios{Month: "2026-08", Channel: "fin-usd" + suffix, Currency: "USD", Data: []SupplierFinanceUserCost{
		{User: alice.Email, SecondaryOrganization: "Org Two", TertiaryOrganization: "Org Three", Team: "Team A", Models: []SupplierFinanceModelCost{{Model: "gpt-5", Cost: 33.33, Source: "direct"}}},
		{User: bob.Username, Models: []SupplierFinanceModelCost{{Model: "gpt-5", Cost: 33.33, Source: "direct"}}},
		{User: account, SecondaryOrganization: "Finance", TertiaryOrganization: "Ledger", Team: "Close", Models: []SupplierFinanceModelCost{
			{Model: "cost-diff", Cost: 1, Source: "cost_diff", Remark: "调整2026-07月差值"},
			{Model: "finance-diff", Cost: 0.01, Source: "diff"},
		}},
		{User: "remote-dan" + suffix, Models: []SupplierFinanceModelCost{{Model: "gpt-5", Cost: 33.33, Source: "direct"}}},
	}}, got)

	// No settled bill, or no supplier with the code: no rows.
	for _, query := range []struct{ month, channel, currency string }{
		{"2026-10", "fin-cny" + suffix, "CNY"}, {"2026-11", "fin-usd" + suffix, "USD"}, {"2026-11", "fin-none" + suffix, "CNY"},
	} {
		got, err = GetSupplierFinanceRatios(query.month, query.channel)
		require.NoError(t, err)
		assert.Equal(t, &SupplierFinanceRatios{Month: query.month, Channel: query.channel, Currency: query.currency, Data: []SupplierFinanceUserCost{}}, got)
	}
	_, err = GetSupplierFinanceRatios("2026-13", "fin-cny"+suffix)
	assert.ErrorIs(t, err, ErrSupplierFinanceMonth)
	_, err = GetSupplierFinanceRatios("2026-11", " ")
	assert.ErrorIs(t, err, ErrSupplierFinanceChannel)
	// Differences are never dropped silently.
	t.Setenv("SUPPLIER_COST_DIFF_ACCOUNT", "")
	_, err = GetSupplierFinanceRatios("2026-11", "fin-cny"+suffix)
	assert.ErrorIs(t, err, ErrSupplierCostDiffUnset)
}

func TestSupplierFinanceReport(t *testing.T) {
	// Registered first, so the DB is restored after the check's own cleanup has run on it.
	t.Cleanup(newSupplierSQLite(t, "supplier-finance-report"))
	checkSupplierFinanceReport(t, "x1", 80)
}

// checkSupplierFinanceReport reads October's settled bills back in Cloud's internal monthly report
// shape: a channel per finance code, the bill in CNY cents per user, model and source, the original
// cost from the list price with Cloud's tax (gpt: fee), and the month's requests and disjoint tokens,
// iSelf ones moved to the person they were made for and external ones as a total only. Usage on
// channels bound to no supplier is free: no cost, the original cost from its own list price.
func checkSupplierFinanceReport(t *testing.T, suffix string, channelID int) {
	account := "rep" + suffix + "@example.com"
	t.Setenv("SUPPLIER_COST_DIFF_ACCOUNT", account)
	previousRate := operation_setting.USDExchangeRate
	operation_setting.USDExchangeRate = 7
	t.Cleanup(func() { operation_setting.USDExchangeRate = previousRate })
	_, end, err := supplierMonthWindow("2026-10")
	require.NoError(t, err)
	ts := mustSupplierMonthTimestamp("2026-10")
	gptChannel, externalChannel, freeChannel, unbilledChannel, freeExternalChannel := channelID+1, channelID+2, channelID+3, channelID+4, channelID+5

	alice := User{Username: "ral" + suffix, Email: "ral" + suffix + "@example.com", DisplayName: "Alice Fixture", Password: "password-ral", AffCode: "rep-al-" + suffix, Status: common.UserStatusEnabled, SecondaryOrganization: "Org Two", TertiaryOrganization: "Org Three", Team: "Team A"}
	bob := User{Username: "rbob" + suffix, Password: "password-rbob", AffCode: "rep-bob-" + suffix, Status: common.UserStatusEnabled}
	gateway := User{Username: "rgw" + suffix, Password: "password-rgw", AffCode: "rep-gw-" + suffix, Status: common.UserStatusEnabled}
	carol := User{Username: "rca" + suffix, Email: "rca" + suffix + "@example.com", Password: "password-rca", AffCode: "rep-ca-" + suffix, Status: common.UserStatusEnabled, Team: "Team C"}
	owner := User{Username: "rep" + suffix, Email: account, DisplayName: "Ledger Owner", Password: "password-rep", AffCode: "rep-owner-" + suffix, Status: common.UserStatusEnabled, SecondaryOrganization: "Finance", TertiaryOrganization: "Ledger", Team: "Close"}
	require.NoError(t, DB.Create(&[]*User{&alice, &bob, &gateway, &carol, &owner}).Error)
	// A database shared with earlier runs may hold the gpt code already.
	require.NoError(t, DB.Model(&Supplier{}).Where("finance_code = ?", "gpt").Update("finance_code", nil).Error)
	code := func(value string) *string { return &value }
	cnySupplier := &Supplier{Name: "Report CNY " + suffix, Type: SupplierTypeThirdParty, SettlementMethod: SupplierSettlementMonthly, Currency: "CNY", FinanceCode: code("rep-a" + suffix)}
	gptSupplier := &Supplier{Name: "Report GPT " + suffix, Type: SupplierTypeThirdParty, SettlementMethod: SupplierSettlementMonthly, Currency: "USD", FinanceCode: code("gpt")}
	// A supplier without a finance code is not reported, nor free.
	unbilledSupplier := &Supplier{Name: "Report plain " + suffix, Type: SupplierTypeThirdParty, SettlementMethod: SupplierSettlementMonthly, Currency: "CNY"}
	require.NoError(t, CreateSupplier(cnySupplier))
	require.NoError(t, CreateSupplier(gptSupplier))
	require.NoError(t, CreateSupplier(unbilledSupplier))
	require.NoError(t, DB.Create(&[]SupplierChannel{
		{SupplierId: cnySupplier.Id, Platform: PlatformLocal, ChannelId: channelID},
		{SupplierId: cnySupplier.Id, Platform: "aitoken_jp", ChannelId: externalChannel},
		{SupplierId: gptSupplier.Id, Platform: PlatformLocal, ChannelId: gptChannel},
		{SupplierId: unbilledSupplier.Id, Platform: PlatformLocal, ChannelId: unbilledChannel},
	}).Error)

	require.NoError(t, DB.Create(&[]QuotaData{
		// Input includes the cache reads and writes.
		{UserID: alice.Id, Username: alice.Username, ChannelID: channelID, ModelName: "claude-opus-4.8x", Count: 3, Quota: 3_000_000, ListQuotaDelta: 1_000_000, InputTokens: 1000, CompletionTokens: 200, CacheReadTokens: 300, CacheWriteTokens: 100, TokenUsed: 1200, CreatedAt: ts},
		// Next month's usage is not this bill's.
		{UserID: alice.Id, Username: alice.Username, ChannelID: channelID, ModelName: "claude-opus-4.8x", Count: 9, Quota: 9_000_000, InputTokens: 9000, TokenUsed: 9000, CreatedAt: end},
		// An older row only has the cache creation count.
		{UserID: bob.Id, Username: bob.Username, ChannelID: channelID, ModelName: "gpt-5", Count: 2, Quota: 1_000_000, InputTokens: 500, CompletionTokens: 50, CacheCreationTokens: 40, TokenUsed: 550, CreatedAt: ts},
		{UserID: gateway.Id, Username: gateway.Username, ChannelID: channelID, ModelName: "claude-opus-4.8x", Count: 4, Quota: 1_000_000, InputTokens: 400, CompletionTokens: 40, TokenUsed: 440, CreatedAt: ts},
		// Usage without a share of the bill is still listed.
		{UserID: carol.Id, Username: carol.Username, ChannelID: channelID, ModelName: "glm", Count: 1, InputTokens: 10, CompletionTokens: 5, TokenUsed: 15, CreatedAt: ts},
		{UserID: 1, Username: "Admin", ChannelID: channelID, ModelName: "gpt-5", Count: 7, Quota: 7_000_000, InputTokens: 70, TokenUsed: 70, CreatedAt: ts},
		{UserID: bob.Id, Username: bob.Username, ChannelID: gptChannel, ModelName: "gpt-5", Count: 1, Quota: 1_000_000, InputTokens: 100, CompletionTokens: 10, TokenUsed: 110, CreatedAt: ts},
		{UserID: carol.Id, Username: carol.Username, ChannelID: freeChannel, ModelName: "qwen", Count: 2, Quota: 500_000, ListQuotaDelta: 500_000, InputTokens: 20, CompletionTokens: 10, TokenUsed: 30, CreatedAt: ts},
		{UserID: bob.Id, Username: bob.Username, ChannelID: unbilledChannel, ModelName: "qwen", Count: 9, Quota: 9_000_000, InputTokens: 90, TokenUsed: 90, CreatedAt: ts},
	}).Error)
	iself := IselfHourlyUsage{Platform: PlatformLocal, Hour: ts, ForwarderID: int64(gateway.Id), Forwarder: gateway.Username, Applicant: alice.Email, ChannelID: channelID, ModelName: "claude-opus-4.8x", Count: 3, Quota: 750_000, InputTokens: 300, CompletionTokens: 30}
	require.NoError(t, DB.Create(&iself).Error)
	t.Cleanup(func() { require.NoError(t, DB.Delete(&IselfHourlyUsage{}, iself.ID).Error) })
	require.NoError(t, DB.Create(&[]ExternalFlowData{
		{Platform: "aitoken_jp", RemoteUserID: 7, LocalUserID: alice.Id, RemoteUsername: "alice-remote", RemoteChannelID: externalChannel, ModelName: "gpt-5", WindowStart: ts, WindowEnd: ts + 3599, Count: 5, Quota: 2_000_000, TokenUsed: 900},
		{Platform: "aitoken_jp", RemoteUserID: 8, LocalUserID: bob.Id, RemoteUsername: "bob-remote", RemoteChannelID: freeExternalChannel, ModelName: "qwen", WindowStart: ts, WindowEnd: ts + 3599, Count: 1, Quota: 250_000, ListQuotaDelta: 250_000, TokenUsed: 40},
	}).Error)

	// October: 100 CNY whose cent rounding leaves 0.01, two adjustments; 10 USD at 7.1 on gpt.
	october := SupplierBill{SupplierId: cnySupplier.Id, BillMonth: "2026-10", Version: 1, Status: SupplierBillSettled, Currency: "CNY", AmountMicros: 100_000_000, RateMicros: supplierMicros, CNYAmountMicros: 100_000_000}
	gptBill := SupplierBill{SupplierId: gptSupplier.Id, BillMonth: "2026-10", Version: 1, Status: SupplierBillSettled, Currency: "USD", AmountMicros: 10_000_000, RateMicros: 7_100_000, CNYAmountMicros: 71_000_000}
	require.NoError(t, DB.Create(&[]*SupplierBill{&october, &gptBill}).Error)
	require.NoError(t, DB.Create(&[]SupplierBillAllocation{
		{BillId: october.Id, ChannelId: channelID, UserId: alice.Id, Username: alice.Username, ModelName: "claude-opus-4.8x", Source: SupplierSourceDirect, ActualMicros: 43_333_334, ListQuotaMicros: 4_000_000},
		{BillId: october.Id, ChannelId: channelID, UserId: alice.Id, Username: alice.Username, ModelName: "claude-opus-4.8x", Source: SupplierSourceIself, ActualMicros: 3_333_333, ListQuotaMicros: 1_000_000},
		{BillId: october.Id, ChannelId: channelID, UserId: gateway.Id, Username: gateway.Username, ModelName: "claude-opus-4.8x", Source: SupplierSourceDirect, ActualMicros: 3_333_333, ListQuotaMicros: 333_333},
		// Settled before list prices were kept: the original cost is the cost.
		{BillId: october.Id, ChannelId: channelID, UserId: bob.Id, Username: bob.Username, ModelName: "gpt-5", Source: SupplierSourceDirect, ActualMicros: 20_000_000},
		{BillId: october.Id, Platform: "aitoken_jp", ChannelId: externalChannel, UserId: alice.Id, Username: "alice-remote", ModelName: "gpt-5", Source: SupplierSourceDirect, ActualMicros: 30_000_000, ListQuotaMicros: 3_000_000},
		{BillId: gptBill.Id, ChannelId: gptChannel, UserId: bob.Id, Username: bob.Username, ModelName: "gpt-5", Source: SupplierSourceDirect, ActualMicros: 71_000_000, ListQuotaMicros: 5_000_000},
	}).Error)
	require.NoError(t, DB.Create(&[]SupplierBillAdjustment{
		{BillId: october.Id, FeeMonth: "2026-09", Type: SupplierAdjustmentCharge, Currency: "CNY", AmountMicros: 5_000_000, RateMicros: supplierMicros, CNYAmountMicros: 5_000_000, Reason: "underbilled"},
		{BillId: october.Id, FeeMonth: "2026-08", Type: SupplierAdjustmentCredit, Currency: "CNY", AmountMicros: 2_000_000, RateMicros: supplierMicros, CNYAmountMicros: 2_000_000, Reason: "refund"},
	}).Error)

	got, err := GetSupplierFinanceReport("2026-10")
	require.NoError(t, err)
	// Earlier runs on a shared database add their own channels and free usage.
	got = slices.DeleteFunc(got, func(channel SupplierFinanceReportChannel) bool {
		return channel.Channel != "free" && channel.Channel != "gpt" && channel.Channel != "rep-a"+suffix
	})
	if len(got) > 0 && got[0].Channel == "free" {
		got[0].Users = slices.DeleteFunc(got[0].Users, func(user SupplierFinanceReportUser) bool { return !strings.Contains(user.Email, suffix) })
	}
	detail := func(model, requests, tokens string, cost float64, source string, originalCost float64, remark, prompt, completion, cacheWrite, cacheRead string) SupplierFinanceReportDetail {
		return SupplierFinanceReportDetail{ModelName: model, RequestTotal: requests, TokenTotal: tokens, Cost: cost, Source: source, OriginalCost: originalCost,
			Remark: remark, PromptTokens: prompt, CompletionTokens: completion, CacheWriteTokens: cacheWrite, CacheReadTokens: cacheRead}
	}
	assert.Equal(t, []SupplierFinanceReportChannel{
		{Channel: "free", Users: []SupplierFinanceReportUser{
			{Username: bob.Username, Email: bob.Username, RequestTotal: "1", TokenTotal: "40", OriginalCost: 7.42,
				PromptTokens: "0", CompletionTokens: "0", CacheWriteTokens: "0", CacheReadTokens: "0", Detail: []SupplierFinanceReportDetail{
					detail("qwen", "1", "40", 0, "direct", 7.42, "", "0", "0", "0", "0"),
				}},
			{Username: carol.Username, Email: carol.Email, Department: "Team C", Business: "Team C", RequestTotal: "2", TokenTotal: "30", OriginalCost: 14.84,
				PromptTokens: "20", CompletionTokens: "10", CacheWriteTokens: "0", CacheReadTokens: "0", Detail: []SupplierFinanceReportDetail{
					detail("qwen", "2", "30", 0, "direct", 14.84, "", "20", "10", "0", "0"),
				}},
		}},
		{Channel: "gpt", Users: []SupplierFinanceReportUser{
			{Username: bob.Username, Email: bob.Username, RequestTotal: "1", TokenTotal: "110", Cost: 71, OriginalCost: 73.5,
				PromptTokens: "100", CompletionTokens: "10", CacheWriteTokens: "0", CacheReadTokens: "0", Detail: []SupplierFinanceReportDetail{
					detail("gpt-5", "1", "110", 71, "direct", 73.5, "", "100", "10", "0", "0"),
				}},
		}},
		{Channel: "rep-a" + suffix, Users: []SupplierFinanceReportUser{
			{Username: "Alice Fixture", Email: alice.Email, Department: "Org Two/Org Three/Team A", Business: "Org Two", RequestTotal: "11", TokenTotal: "2430",
				Cost: 76.66, OriginalCost: 118.72, PromptTokens: "900", CompletionTokens: "230", CacheWriteTokens: "100", CacheReadTokens: "300", Detail: []SupplierFinanceReportDetail{
					detail("claude-opus-4-8", "3", "1200", 43.33, "direct", 59.36, "", "600", "200", "100", "300"),
					detail("claude-opus-4-8", "3", "330", 3.33, "iself", 14.84, "", "300", "30", "0", "0"),
					detail("gpt-5", "5", "900", 30, "direct", 44.52, "", "0", "0", "0", "0"),
				}},
			{Username: bob.Username, Email: bob.Username, RequestTotal: "2", TokenTotal: "550", Cost: 20, OriginalCost: 20,
				PromptTokens: "460", CompletionTokens: "50", CacheWriteTokens: "40", CacheReadTokens: "0", Detail: []SupplierFinanceReportDetail{
					detail("gpt-5", "2", "550", 20, "direct", 20, "", "460", "50", "40", "0"),
				}},
			{Username: carol.Username, Email: carol.Email, Department: "Team C", Business: "Team C", RequestTotal: "1", TokenTotal: "15",
				PromptTokens: "10", CompletionTokens: "5", CacheWriteTokens: "0", CacheReadTokens: "0", Detail: []SupplierFinanceReportDetail{
					detail("glm", "1", "15", 0, "direct", 0, "", "10", "5", "0", "0"),
				}},
			{Username: "Ledger Owner", Email: account, Department: "Finance/Ledger/Close", Business: "Finance", RequestTotal: "0", TokenTotal: "0", Cost: 3.01, OriginalCost: 3.01,
				PromptTokens: "0", CompletionTokens: "0", CacheWriteTokens: "0", CacheReadTokens: "0", Detail: []SupplierFinanceReportDetail{
					detail("cost-diff", "0", "0", 3, "cost_diff", 3, "调整2026-08月差值；调整2026-09月差值", "0", "0", "0", "0"),
					detail("finance-diff", "0", "0", 0.01, "diff", 0.01, "", "0", "0", "0", "0"),
				}},
			{Username: gateway.Username, Email: gateway.Username, RequestTotal: "1", TokenTotal: "110", Cost: 3.33, OriginalCost: 4.95,
				PromptTokens: "100", CompletionTokens: "10", CacheWriteTokens: "0", CacheReadTokens: "0", Detail: []SupplierFinanceReportDetail{
					detail("claude-opus-4-8", "1", "110", 3.33, "direct", 4.95, "", "100", "10", "0", "0"),
				}},
		}},
	}, got)

	// No settled bill that month: an empty array; a bad month is refused.
	got, err = GetSupplierFinanceReport("2026-07")
	require.NoError(t, err)
	assert.Equal(t, []SupplierFinanceReportChannel{}, got)
	_, err = GetSupplierFinanceReport("2026-13")
	assert.ErrorIs(t, err, ErrSupplierFinanceMonth)
}

func TestSupplierChargesIselfUsageToApplicants(t *testing.T) {
	// Registered first, so the DB is restored after the check's own cleanup has run on it.
	t.Cleanup(newSupplierSQLite(t, "supplier-iself-applicants"))
	checkIselfSupplierSettlement(t, "x1", 60, 300)
}

// checkIselfSupplierSettlement bills a channel on which the account gw<suffix> forwarded iSelf
// requests: they are charged to al<suffix>, who they were made for, while a person without an
// account stays with gw<suffix>, and the bill waits until every hour of the month is recorded.
func checkIselfSupplierSettlement(t *testing.T, suffix string, channelID, userID int) {
	start, end, err := supplierMonthWindow("2026-11")
	require.NoError(t, err)
	clean := func() {
		require.NoError(t, DB.Where("platform = ? AND hour >= ? AND hour < ?", PlatformLocal, start, end).Delete(&IselfHourlyFill{}).Error)
		require.NoError(t, DB.Where("platform = ? AND hour >= ? AND hour < ?", PlatformLocal, start, end).Delete(&IselfHourlyUsage{}).Error)
	}
	clean()
	t.Cleanup(clean)
	gateway := User{Id: userID, Username: "gw" + suffix, Password: "password-gw", AffCode: "aff-gw-" + suffix, Status: common.UserStatusEnabled}
	alice := User{Id: userID + 1, Username: "al" + suffix, Password: "password-al", AffCode: "aff-al-" + suffix, Email: "al" + suffix + "@example.com", Status: common.UserStatusEnabled}
	require.NoError(t, DB.Create(&gateway).Error)
	require.NoError(t, DB.Create(&alice).Error)
	supplier := &Supplier{Name: "iSelf supplier " + suffix, Type: SupplierTypeThirdParty, SettlementMethod: SupplierSettlementMonthly, Currency: "CNY"}
	require.NoError(t, CreateSupplier(supplier))
	require.NoError(t, DB.Create(&Channel{Id: channelID, Name: "iself-channel-" + suffix, Models: "model-i", Status: common.ChannelStatusEnabled}).Error)
	require.NoError(t, AddSupplierChannels(supplier.Id, []SupplierChannelRef{{ChannelId: channelID}}, nil))
	hour := start + 86400
	require.NoError(t, DB.Create(&[]QuotaData{
		{UserID: gateway.Id, Username: gateway.Username, ChannelID: channelID, ModelName: "model-i", Quota: 1_000_000, Count: 3, CreatedAt: hour},
		{UserID: alice.Id, Username: alice.Username, ChannelID: channelID, ModelName: "model-i", Quota: 500_000, Count: 1, CreatedAt: hour},
	}).Error)
	require.NoError(t, ReplaceIselfHourlyUsage(PlatformLocal, hour, []IselfHourlyUsage{
		{ForwarderID: int64(gateway.Id), Forwarder: gateway.Username, Applicant: alice.Username, ChannelID: channelID, ModelName: "model-i", Count: 2, Quota: 600_000},
		{ForwarderID: int64(gateway.Id), Forwarder: gateway.Username, Applicant: "nobody" + suffix, ChannelID: channelID, ModelName: "model-i", Count: 1, Quota: 100_000},
		{ForwarderID: int64(gateway.Id), Forwarder: gateway.Username, Applicant: alice.Username, ChannelID: channelID + 1, ModelName: "model-i", Count: 1, Quota: 5},
	}))

	bill, err := SaveSupplierBillDraft(SupplierBill{SupplierId: supplier.Id, BillMonth: "2026-11", Currency: "CNY", AmountMicros: 100_000_000, RateMicros: supplierMicros}, 0, false)
	require.NoError(t, err)
	require.ErrorIs(t, confirmSupplierBill(supplier.Id, bill.Id, bill.Version, 1), ErrSupplierIselfBehind)
	fills := make([]IselfHourlyFill, 0, (end-start)/3600)
	for h := start; h < end; h += 3600 {
		if h != hour {
			fills = append(fills, IselfHourlyFill{Platform: PlatformLocal, Hour: h})
		}
	}
	require.NoError(t, DB.CreateInBatches(fills, 200).Error)
	require.NoError(t, confirmSupplierBill(supplier.Id, bill.Id, bill.Version, 1))

	allocations, err := GetSupplierBillAllocations(bill.Id)
	require.NoError(t, err)
	byUser := map[string][2]int64{}
	for _, allocation := range allocations {
		byUser[allocation.Username+"/"+allocation.Source] = [2]int64{allocation.QuotaMicros, allocation.ActualMicros}
	}
	// alice's own 0.5M and the 0.6M made for her stay apart; the remainder micro goes to the larger fraction.
	assert.Equal(t, map[string][2]int64{
		alice.Username + "/direct": {500_000, 33_333_333}, alice.Username + "/iself": {600_000, 40_000_000}, gateway.Username + "/direct": {400_000, 26_666_667},
	}, byUser)

	// The usage details split the same way, with the bill shares and the channel's supplier; a scope
	// without the forwarding account still moves its iSelf usage to the applicant.
	monthStart, monthEnd, err := UsageBillMonthWindow("2026-11")
	require.NoError(t, err)
	detail := func(userIDs []int) map[string][3]int64 {
		rows, err := GetUsageDetail(UsageDetailParams{Start: monthStart, End: monthEnd, UserIDs: userIDs, Platforms: []string{PlatformLocal}, Month: "2026-11"})
		require.NoError(t, err)
		got := map[string][3]int64{}
		for _, row := range rows {
			assert.Equal(t, supplier.Name, row.SupplierName)
			assert.Equal(t, channelID, row.ChannelID)
			got[row.Username+"/"+row.Source] = [3]int64{row.Quota, row.RequestCount, row.ActualMicros}
		}
		return got
	}
	assert.Equal(t, map[string][3]int64{
		alice.Username + "/direct": {500_000, 1, 33_333_333}, alice.Username + "/iself": {600_000, 2, 40_000_000}, gateway.Username + "/direct": {400_000, 1, 26_666_667},
	}, detail([]int{gateway.Id, alice.Id}))
	assert.Equal(t, map[string][3]int64{
		alice.Username + "/direct": {500_000, 1, 33_333_333}, alice.Username + "/iself": {600_000, 2, 40_000_000},
	}, detail([]int{alice.Id}))
}

// checkExternalSupplierSettlement binds this platform's channel `shared` and the external channel
// `shared`+1 to one supplier and the external channel `shared` to another: a local and an external
// channel with one id stay apart, external usage comes from the synced flow, and the admin
// account's tests stay out of the bill.
func checkExternalSupplierSettlement(t *testing.T, platform string, shared int) {
	disabled := shared + 1
	start, end, err := supplierMonthWindow("2026-11")
	require.NoError(t, err)
	hour := start + 86400
	mixed := &Supplier{Name: "Mixed " + platform, Type: SupplierTypeThirdParty, SettlementMethod: SupplierSettlementMonthly, Currency: "CNY"}
	remote := &Supplier{Name: "Remote " + platform, Type: SupplierTypeThirdParty, SettlementMethod: SupplierSettlementMonthly, Currency: "CNY"}
	require.NoError(t, CreateSupplier(mixed))
	require.NoError(t, CreateSupplier(remote))
	require.NoError(t, DB.Create(&Channel{Id: shared, Name: "local-" + platform, Models: "model-a", Status: common.ChannelStatusEnabled}).Error)
	// The platform lists `shared` as enabled; `disabled` only shows up in the flow.
	require.NoError(t, DB.Create(&ExternalChannelCapability{Platform: platform, RemoteChannelID: shared, RemoteChannelName: "remote-enabled", ModelName: "model-a"}).Error)
	require.NoError(t, DB.Create(&[]ExternalFlowData{
		{Platform: platform, RemoteUserID: 1, LocalUserID: 12, RemoteUsername: "bob", RemoteChannelID: shared, ModelName: "model-a", WindowStart: hour, WindowEnd: hour + 3599, Count: 1, Quota: 1_000_000},
		{Platform: platform, RemoteUserID: 1, LocalUserID: 12, RemoteUsername: "bob", RemoteChannelID: disabled, RemoteChannelName: "remote-disabled", ModelName: "model-b", WindowStart: hour, WindowEnd: hour + 3599, Count: 1, Quota: 1_000_000},
		{Platform: platform, RemoteUserID: 1, LocalUserID: 12, RemoteUsername: "bob", RemoteChannelID: disabled, ModelName: "model-b", WindowStart: end, WindowEnd: end + 3599, Count: 1, Quota: 9_000_000},
		{Platform: platform, RemoteUserID: 2, RemoteUsername: "Admin", RemoteChannelID: disabled, ModelName: "model-b", WindowStart: hour, WindowEnd: hour + 3599, Count: 1, Quota: 9_000_000},
		// iSelf usage the sync moved from a forwarding account to bob.
		{Platform: platform, RemoteUserID: 3, LocalUserID: 12, RemoteUsername: "bob", IselfApplicant: "bob", RemoteChannelID: disabled, ModelName: "model-b", WindowStart: hour, WindowEnd: hour + 3599, Count: 1, Quota: 1_000_000},
	}).Error)
	require.NoError(t, DB.Create(&[]QuotaData{
		{UserID: 11, Username: "alice", ChannelID: shared, ModelName: "model-a", Quota: 3_000_000, Count: 1, CreatedAt: hour},
		{UserID: 1, Username: "admin", ChannelID: shared, ModelName: "model-a", Quota: 5_000_000, Count: 1, CreatedAt: hour},
	}).Error)

	available, err := GetAvailableSupplierChannelRows(platform)
	require.NoError(t, err)
	require.Len(t, available, 2)
	assert.Equal(t, []any{disabled, "remote-disabled", "unavailable"}, []any{available[0]["id"], available[0]["name"], available[0]["service_status"]})
	assert.Equal(t, []any{shared, "remote-enabled", "no_data"}, []any{available[1]["id"], available[1]["name"], available[1]["service_status"]})
	require.ErrorIs(t, AddSupplierChannels(mixed.Id, []SupplierChannelRef{{Platform: platform, ChannelId: shared + 100}}, nil), gorm.ErrRecordNotFound)
	require.NoError(t, AddSupplierChannels(mixed.Id, []SupplierChannelRef{{ChannelId: shared}, {Platform: strings.ToUpper(platform), ChannelId: disabled}}, map[string]string{platform: "Remote"}))
	require.NoError(t, AddSupplierChannels(remote.Id, []SupplierChannelRef{{Platform: platform, ChannelId: shared}}, nil))
	require.ErrorIs(t, AddSupplierChannels(remote.Id, []SupplierChannelRef{{Platform: platform, ChannelId: disabled}}, nil), ErrSupplierChannelConflict)
	var added SupplierOperationLog
	require.NoError(t, DB.Where("supplier_id = ? AND action = ?", mixed.Id, "channels.add").First(&added).Error)
	assert.Contains(t, added.Params, "Remote / remote-disabled")

	rows, err := GetSupplierChannelRows(mixed.Id)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	assert.Equal(t, []any{PlatformLocal, shared}, []any{rows[0]["platform"], rows[0]["id"]})
	assert.Equal(t, []any{platform, disabled, "remote-disabled", "model-b", "unavailable"}, []any{rows[1]["platform"], rows[1]["id"], rows[1]["name"], rows[1]["models"], rows[1]["service_status"]})
	listed, _, err := ListSuppliers(platform, "", nil, 1, 10)
	require.NoError(t, err)
	statuses := map[int][2]any{}
	for _, supplier := range listed {
		statuses[supplier.Id] = [2]any{supplier.ChannelCount, supplier.ServiceStatus}
	}
	assert.Equal(t, [2]any{int64(2), "unavailable"}, statuses[mixed.Id])
	assert.Equal(t, [2]any{int64(1), "no_data"}, statuses[remote.Id])

	// mixed: alice 3M locally + bob 1M and 1M of iSelf on the disabled channel; remote: bob 1M on the shared id.
	settlement, err := GetSupplierSettlementRows("2026-11")
	require.NoError(t, err)
	estimates := map[int]int64{}
	for _, row := range settlement {
		estimates[row.SupplierId] = row.EstimatedMicros
	}
	assert.Equal(t, int64(73_000_000), estimates[mixed.Id])
	assert.Equal(t, int64(14_600_000), estimates[remote.Id])

	bill, err := SaveSupplierBillDraft(SupplierBill{SupplierId: mixed.Id, BillMonth: "2026-11", Currency: "CNY", AmountMicros: 40_000_000, RateMicros: supplierMicros}, 0, false)
	require.NoError(t, err)
	require.ErrorIs(t, confirmSupplierBill(mixed.Id, bill.Id, bill.Version, 1), ErrSupplierExternalBehind)
	require.NoError(t, DB.Create(&ExternalUsageSyncState{Platform: platform, LastSuccessEnd: end + 3600}).Error)
	require.NoError(t, confirmSupplierBill(mixed.Id, bill.Id, bill.Version, 1))
	allocations, err := GetSupplierBillAllocations(bill.Id)
	require.NoError(t, err)
	require.Len(t, allocations, 3)
	byPlatform := map[string][]any{}
	for _, allocation := range allocations {
		byPlatform[allocation.Platform+"/"+allocation.Source] = []any{allocation.ChannelId, allocation.ChannelName, allocation.UserId, allocation.Username, allocation.ActualMicros}
	}
	assert.Equal(t, []any{shared, "local-" + platform, 11, "alice", int64(24_000_000)}, byPlatform[PlatformLocal+"/direct"])
	assert.Equal(t, []any{disabled, "remote-disabled", 12, "bob", int64(8_000_000)}, byPlatform[platform+"/direct"])
	assert.Equal(t, []any{disabled, "remote-disabled", 12, "bob", int64(8_000_000)}, byPlatform[platform+"/iself"])
	detail, err := GetSupplierBillDetail(mixed.Id, "2026-11")
	require.NoError(t, err)
	require.Len(t, detail.Allocations, 2)
	assert.Equal(t, []string{PlatformLocal, platform}, []string{detail.Allocations[0].Platform, detail.Allocations[1].Platform})

	// The usage details read the flow like settlement: bob's rows carry the external channel and its supplier.
	monthStart, monthEnd, err := UsageBillMonthWindow("2026-11")
	require.NoError(t, err)
	usage, err := GetUsageDetail(UsageDetailParams{Start: monthStart, End: monthEnd, UserIDs: []int{12}, Platforms: []string{platform}, Month: "2026-11"})
	require.NoError(t, err)
	got := map[string][]any{}
	for _, row := range usage {
		got[row.Source+"/"+strconv.Itoa(row.ChannelID)] = []any{row.SupplierName, row.ChannelName, row.Quota, row.ActualMicros}
	}
	assert.Equal(t, map[string][]any{
		"direct/" + strconv.Itoa(shared):   {remote.Name, "", int64(1_000_000), int64(0)},
		"direct/" + strconv.Itoa(disabled): {mixed.Name, "remote-disabled", int64(1_000_000), int64(8_000_000)},
		"iself/" + strconv.Itoa(disabled):  {mixed.Name, "", int64(1_000_000), int64(8_000_000)},
	}, got)

	require.NoError(t, RemoveSupplierChannel(mixed.Id, SupplierChannelRef{Platform: platform, ChannelId: disabled}, nil))
	rows, err = GetSupplierChannelRows(mixed.Id)
	require.NoError(t, err)
	assert.Len(t, rows, 1)
	require.ErrorContains(t, DeleteSupplier(remote.Id), "bound channels")
}

// Bindings made before external channels could be bound become this platform's, and a channel id
// alone stops being unique, so an external channel may share the id of a local one.
func TestSupplierChannelPlatformMigration(t *testing.T) {
	type legacySupplierChannel struct {
		Id         int
		SupplierId int   `gorm:"not null;index:uk_supplier_channel,priority:1"`
		ChannelId  int   `gorm:"not null;uniqueIndex:uk_supplier_channel_id"`
		CreatedAt  int64 `gorm:"bigint"`
	}
	tests := []struct {
		name string
		dsn  string
		open func(string) gorm.Dialector
	}{
		{name: "sqlite", dsn: "file:supplier-channel-migration?mode=memory&cache=shared", open: sqlite.Open},
		{name: "mysql", dsn: os.Getenv("TEST_MYSQL_DSN"), open: mysql.Open},
		{name: "postgresql", dsn: os.Getenv("TEST_POSTGRES_DSN"), open: func(dsn string) gorm.Dialector { return postgres.Open(dsn) }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.dsn == "" {
				t.Skipf("%s DSN not configured", tc.name)
			}
			db, err := gorm.Open(tc.open(tc.dsn), &gorm.Config{})
			require.NoError(t, err)
			previousDB := DB
			DB = db
			t.Cleanup(func() { DB = previousDB })
			require.NoError(t, DB.Migrator().DropTable("supplier_channels"))
			require.NoError(t, DB.AutoMigrate(&Supplier{}))
			require.NoError(t, DB.Table("supplier_channels").AutoMigrate(&legacySupplierChannel{}))
			require.NoError(t, DB.Table("supplier_channels").Create(&legacySupplierChannel{SupplierId: 1, ChannelId: 5, CreatedAt: 1}).Error)
			for range 2 {
				require.NoError(t, DB.AutoMigrate(&SupplierChannel{}))
				require.NoError(t, dropReplacedUniqueIndexes())
			}
			assert.False(t, DB.Migrator().HasIndex(&SupplierChannel{}, "uk_supplier_channel_id"))
			assert.True(t, DB.Migrator().HasIndex(&SupplierChannel{}, "uk_supplier_platform_channel"))
			var rows []SupplierChannel
			require.NoError(t, DB.Find(&rows).Error)
			require.Len(t, rows, 1)
			assert.Equal(t, [3]any{1, PlatformLocal, 5}, [3]any{rows[0].SupplierId, rows[0].Platform, rows[0].ChannelId})
			assert.Error(t, DB.Create(&SupplierChannel{SupplierId: 2, Platform: PlatformLocal, ChannelId: 5}).Error)
			assert.NoError(t, DB.Create(&SupplierChannel{SupplierId: 2, Platform: "aitoken_jp", ChannelId: 5}).Error)
		})
	}
}

func TestSupplierDatabaseMatrix(t *testing.T) {
	tests := []struct {
		name string
		dsn  string
		open func(string) gorm.Dialector
	}{
		{name: "mysql", dsn: os.Getenv("TEST_MYSQL_DSN"), open: mysql.Open},
		{name: "postgresql", dsn: os.Getenv("TEST_POSTGRES_DSN"), open: func(dsn string) gorm.Dialector { return postgres.Open(dsn) }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.dsn == "" {
				t.Skipf("%s DSN not configured", tc.name)
			}
			db, err := gorm.Open(tc.open(tc.dsn), &gorm.Config{})
			require.NoError(t, err)
			previousDB, previousLog, previousMainType, previousLogType := DB, LOG_DB, common.MainDatabaseType(), common.LogDatabaseType()
			DB, LOG_DB = db, db
			dbType := common.DatabaseTypePostgreSQL
			if tc.name == "mysql" {
				dbType = common.DatabaseTypeMySQL
			}
			common.SetDatabaseTypes(dbType, dbType)
			initCol()
			t.Cleanup(func() {
				DB, LOG_DB = previousDB, previousLog
				common.SetDatabaseTypes(previousMainType, previousLogType)
				initCol()
			})
			models := []any{&Supplier{}, &SupplierChannel{}, &SupplierBill{}, &SupplierBillAdjustment{}, &SupplierBillAllocation{}, &SupplierOperationLog{}, &QuotaData{}, &Channel{}, &ExternalFlowData{}, &ExternalChannelCapability{}, &ExternalUsageSyncState{}, &User{}, &IselfHourlyUsage{}, &IselfHourlyFill{}, &Log{}}
			require.NoError(t, DB.AutoMigrate(models...))
			require.NoError(t, DB.AutoMigrate(models...))
			runSuffix := strconv.FormatInt(time.Now().UnixNano(), 10)
			supplierName := "Matrix Supplier " + runSuffix
			supplier := Supplier{Name: supplierName, NameKey: strings.ToLower(supplierName), Type: SupplierTypeThirdParty, SettlementMethod: SupplierSettlementMonthly, Currency: "CNY", DefaultRateMicros: supplierMicros, Enabled: true, ParticipatesInSettlement: true}
			require.NoError(t, DB.Create(&supplier).Error)
			textRows, _, err := ListSuppliers("Matrix Supplier "+runSuffix, "", nil, 1, 20)
			require.NoError(t, err)
			textIDs := make([]int, len(textRows))
			for index := range textRows {
				textIDs[index] = textRows[index].Id
			}
			require.Contains(t, textIDs, supplier.Id)
			numericRows, _, err := ListSuppliers(strconv.Itoa(supplier.Id), "", nil, 1, 20)
			require.NoError(t, err)
			numericIDs := make([]int, len(numericRows))
			for index := range numericRows {
				numericIDs[index] = numericRows[index].Id
			}
			require.Contains(t, numericIDs, supplier.Id)
			channelID := int(700000000 + time.Now().UnixNano()%100000000)
			conflictChannelID := channelID + 1
			require.NoError(t, DB.Create(&SupplierChannel{SupplierId: supplier.Id, ChannelId: channelID}).Error)
			require.NoError(t, DB.Create(&Channel{Id: channelID, Name: "matrix-channel-" + runSuffix, Models: "matrix-model", Status: common.ChannelStatusEnabled}).Error)
			otherName := "Matrix Other " + runSuffix
			other := Supplier{Name: otherName, NameKey: strings.ToLower(otherName), Type: SupplierTypeThirdParty, SettlementMethod: SupplierSettlementMonthly, Currency: "CNY", DefaultRateMicros: supplierMicros, Enabled: true, ParticipatesInSettlement: true}
			require.NoError(t, DB.Create(&other).Error)
			require.NoError(t, DB.Create(&Channel{Id: conflictChannelID, Name: "matrix-conflict-" + runSuffix, Models: "matrix-model", Status: common.ChannelStatusEnabled}).Error)
			require.NoError(t, DB.Create(&SupplierChannel{SupplierId: other.Id, ChannelId: conflictChannelID}).Error)
			require.ErrorIs(t, AddSupplierChannels(supplier.Id, []SupplierChannelRef{{ChannelId: conflictChannelID}}, nil), ErrSupplierChannelConflict)
			require.NoError(t, AddSupplierChannels(supplier.Id, []SupplierChannelRef{{ChannelId: channelID}}, nil))
			var operationCount int64
			require.NoError(t, DB.Model(&SupplierOperationLog{}).Where("supplier_id = ? AND action = ?", supplier.Id, "channels.add").Count(&operationCount).Error)
			require.GreaterOrEqual(t, operationCount, int64(1))
			require.NoError(t, DB.Create(&QuotaData{UserID: 201, Username: "matrix-alice", ChannelID: channelID, ModelName: "matrix-model", Quota: 500000, Count: 1, CreatedAt: mustSupplierMonthTimestamp("2026-11")}).Error)
			require.NoError(t, DB.Create(&QuotaData{UserID: 202, Username: "matrix-bob", ChannelID: channelID, ModelName: "matrix-model", Quota: 1500000, Count: 1, CreatedAt: mustSupplierMonthTimestamp("2026-11")}).Error)
			now := time.Now().Unix()
			require.NoError(t, DB.Create(&Log{CreatedAt: now, Type: LogTypeError, ChannelId: channelID, Other: `{"status_code":429}`}).Error)
			require.NoError(t, DB.Create(&Log{CreatedAt: now, Type: LogTypeError, ChannelId: channelID, Other: `{"error_code":"E_UPSTREAM"}`}).Error)
			monitoring, err := QuerySupplierMonitoring([]int{channelID}, "1h", time.Unix(now-3600, 0), time.Unix(now+1, 0))
			require.NoError(t, err)
			codes := map[string]int64{}
			for _, item := range monitoring.ErrorCodes {
				codes[item.Code] = item.Count
			}
			require.Equal(t, int64(1), codes["429"])
			require.Equal(t, int64(1), codes["E_UPSTREAM"])
			bill, err := SaveSupplierBillDraft(SupplierBill{SupplierId: supplier.Id, BillMonth: "2026-11", Currency: "CNY", AmountMicros: 5_000_000, RateMicros: supplierMicros}, 0, false)
			require.NoError(t, err)
			require.NoError(t, confirmSupplierBill(supplier.Id, bill.Id, bill.Version, 1))
			// Two users on one channel + model: both rows stored, summing to the bill, collapsed to one in detail.
			var allocationCount int64
			require.NoError(t, DB.Model(&SupplierBillAllocation{}).Where("bill_id = ?", bill.Id).Count(&allocationCount).Error)
			require.Equal(t, int64(2), allocationCount)
			var allocationTotal int64
			require.NoError(t, DB.Model(&SupplierBillAllocation{}).Where("bill_id = ?", bill.Id).Select("COALESCE(SUM(actual_micros), 0)").Scan(&allocationTotal).Error)
			require.Equal(t, bill.CNYAmountMicros, allocationTotal)
			detail, err := GetSupplierBillDetail(supplier.Id, "2026-11")
			require.NoError(t, err)
			require.Len(t, detail.Allocations, 1)
			require.Equal(t, bill.CNYAmountMicros, detail.Allocations[0].ActualMicros)
			checkExternalSupplierSettlement(t, "jp"+runSuffix, channelID+10)
			checkIselfSupplierSettlement(t, runSuffix, channelID+20, channelID+30)
			checkSupplierFinanceRatios(t, runSuffix)
			checkSupplierFinanceReport(t, runSuffix, channelID+40)
		})
	}
}

func TestSupplierReviewRegressionScenarios(t *testing.T) {
	restore := newSupplierSQLite(t, "supplier-review-regressions")
	defer restore()

	first := &Supplier{Name: "Rebuild Me", Type: SupplierTypeThirdParty, SettlementMethod: SupplierSettlementMonthly, Currency: "CNY"}
	require.NoError(t, CreateSupplier(first))
	require.NoError(t, DeleteSupplier(first.Id))
	rebuilt := &Supplier{Name: "rebuild me", Type: SupplierTypeThirdParty, SettlementMethod: SupplierSettlementMonthly, Currency: "CNY"}
	require.NoError(t, CreateSupplier(rebuilt))

	channel := &Channel{Id: 501, Name: "review-channel", Models: "same,same,other", Status: common.ChannelStatusEnabled}
	require.NoError(t, DB.Create(channel).Error)
	require.NoError(t, AddSupplierChannels(rebuilt.Id, []SupplierChannelRef{{ChannelId: channel.Id}}, nil))
	rows, _, err := ListSuppliers("rebuild", "", nil, 1, 10)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, int64(1), rows[0].ChannelCount)
	require.Equal(t, int64(2), rows[0].ModelCount)
	require.Equal(t, "no_data", rows[0].ServiceStatus)
	numericName := &Supplier{Name: "360 Cloud", Type: SupplierTypeThirdParty, SettlementMethod: SupplierSettlementMonthly, Currency: "CNY"}
	require.NoError(t, CreateSupplier(numericName))
	numericNameRows, _, err := ListSuppliers("360", "", nil, 1, 10)
	require.NoError(t, err)
	numericNameIDs := make([]int, len(numericNameRows))
	for index := range numericNameRows {
		numericNameIDs[index] = numericNameRows[index].Id
	}
	require.Contains(t, numericNameIDs, numericName.Id)

	draft, err := SaveSupplierBillDraft(SupplierBill{SupplierId: rebuilt.Id, BillMonth: "2026-11", Currency: "USD", AmountMicros: 1_000_000}, 0, false)
	require.Error(t, err)
	require.Nil(t, draft)
	_, err = SaveSupplierBillDraft(SupplierBill{SupplierId: rebuilt.Id, BillMonth: "2026-11", Currency: "CNY", AmountMicros: 1_000_000, RateMicros: supplierMicros}, 0, false)
	require.NoError(t, err)

	orphan := &Supplier{Name: "Orphan Supplier", Type: SupplierTypeThirdParty, SettlementMethod: SupplierSettlementMonthly, Currency: "CNY"}
	require.NoError(t, CreateSupplier(orphan))
	require.NoError(t, DB.Create(&SupplierChannel{SupplierId: orphan.Id, ChannelId: 9999}).Error)
	require.NoError(t, DeleteSupplier(orphan.Id))

	other := &Supplier{Name: "Other Supplier", Type: SupplierTypeThirdParty, SettlementMethod: SupplierSettlementMonthly, Currency: "CNY"}
	require.NoError(t, CreateSupplier(other))
	require.ErrorIs(t, AddSupplierChannels(other.Id, []SupplierChannelRef{{ChannelId: channel.Id}}, nil), ErrSupplierChannelConflict)

	deleted := &Channel{Id: 502, Name: "deleted-before-settle", Models: "gone", Status: common.ChannelStatusEnabled}
	require.NoError(t, DB.Create(deleted).Error)
	require.NoError(t, AddSupplierChannels(rebuilt.Id, []SupplierChannelRef{{ChannelId: deleted.Id}}, nil))
	require.NoError(t, DB.Unscoped().Delete(deleted).Error)
	require.NoError(t, DB.Create(&QuotaData{ChannelID: deleted.Id, ModelName: "gone", Quota: 500000, CreatedAt: mustSupplierMonthTimestamp("2026-11")}).Error)
	bill, err := SaveSupplierBillDraft(SupplierBill{SupplierId: rebuilt.Id, BillMonth: "2026-11", Currency: "CNY", AmountMicros: 10_000_000, RateMicros: supplierMicros}, 1, false)
	require.NoError(t, err)
	require.NoError(t, confirmSupplierBill(rebuilt.Id, bill.Id, bill.Version, 1))
	var allocation SupplierBillAllocation
	require.NoError(t, DB.Where("bill_id = ?", bill.Id).First(&allocation).Error)
	require.Equal(t, "#502", allocation.ChannelName)
	require.Equal(t, "partial", SupplierServiceStatusFromChannels([]string{"normal", "partial"}))
	require.Equal(t, "unavailable", SupplierServiceStatusFromChannels([]string{"normal", "unavailable"}))
	require.Equal(t, "no_data", SupplierServiceStatusFromChannels([]string{"no_data"}))
	now := time.Now().In(time.Local)
	require.Equal(t, time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.Local).AddDate(0, -1, 0).Format("2006-01"), DefaultSupplierBillMonth())
}

func TestSupplierMonitoringClickHouseErrorCodes(t *testing.T) {
	dsn := os.Getenv("TEST_CLICKHOUSE_LOG_DSN")
	if dsn == "" {
		t.Skip("TEST_CLICKHOUSE_LOG_DSN not configured")
	}
	previousDB, previousLog, previousType := DB, LOG_DB, common.LogDatabaseType()
	defer func() { DB, LOG_DB = previousDB, previousLog; common.SetLogDatabaseType(previousType) }()
	db, err := gorm.Open(sqlite.Open("file:supplier-ch-monitor?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	DB = db
	require.NoError(t, DB.AutoMigrate(&Supplier{}, &SupplierChannel{}, &SupplierBill{}, &SupplierBillAdjustment{}, &SupplierBillAllocation{}, &SupplierOperationLog{}, &QuotaData{}, &Channel{}))
	logDB, err := gorm.Open(clickhouse.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	LOG_DB = logDB
	common.SetLogDatabaseType(common.DatabaseTypeClickHouse)
	now := time.Now().Unix()
	channelID := int(now%1000000000 + 700000000)
	defer func() { _ = LOG_DB.Exec("ALTER TABLE logs DELETE WHERE channel_id = ?", channelID).Error }()
	require.NoError(t, LOG_DB.Exec("INSERT INTO logs (created_at,type,channel_id,other) VALUES (?,?,?,?)", now, LogTypeError, channelID, `{"status_code":429}`).Error)
	require.NoError(t, LOG_DB.Exec("INSERT INTO logs (created_at,type,channel_id,other) VALUES (?,?,?,?)", now, LogTypeError, channelID, `{"error_code":"E_UPSTREAM"}`).Error)
	require.NoError(t, DB.Create(&Channel{Id: channelID, Name: "clickhouse-monitor", Status: common.ChannelStatusEnabled}).Error)
	require.NoError(t, DB.Create(&QuotaData{ChannelID: channelID, Count: 2, CreatedAt: now}).Error)
	result, err := QuerySupplierMonitoring([]int{channelID}, "1h", time.Unix(now-3600, 0), time.Unix(now+1, 0))
	require.NoError(t, err)
	require.Equal(t, int64(2), result.RequestTotal)
	require.Len(t, result.ErrorCodes, 2)
	codes := map[string]int64{}
	for _, item := range result.ErrorCodes {
		codes[item.Code] = item.Count
	}
	require.Equal(t, int64(1), codes["429"])
	require.Equal(t, int64(1), codes["E_UPSTREAM"])
}

func TestSupplierMonitoringSQLiteErrorCodes(t *testing.T) {
	previousDB, previousLog, previousType := DB, LOG_DB, common.LogDatabaseType()
	defer func() { DB, LOG_DB = previousDB, previousLog; common.SetLogDatabaseType(previousType) }()
	db, err := gorm.Open(sqlite.Open("file:supplier-sqlite-monitor?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	DB = db
	require.NoError(t, DB.AutoMigrate(&Supplier{}, &SupplierChannel{}, &SupplierBill{}, &SupplierBillAdjustment{}, &SupplierBillAllocation{}, &SupplierOperationLog{}, &QuotaData{}, &Channel{}))
	logDB, err := gorm.Open(sqlite.Open("file:supplier-sqlite-monitor-log?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	LOG_DB = logDB
	common.SetLogDatabaseType(common.DatabaseTypeSQLite)
	require.NoError(t, LOG_DB.AutoMigrate(&Log{}))
	now := time.Now().Unix()
	require.NoError(t, LOG_DB.Create(&Log{CreatedAt: now, Type: LogTypeError, ChannelId: 800, Other: `{"status_code":429}`}).Error)
	require.NoError(t, LOG_DB.Create(&Log{CreatedAt: now, Type: LogTypeError, ChannelId: 800, Other: `{"error_code":"E_UPSTREAM"}`}).Error)
	require.NoError(t, DB.Create(&Channel{Id: 800, Name: "sqlite-monitor", Status: common.ChannelStatusEnabled}).Error)
	result, err := QuerySupplierMonitoring([]int{800}, "1h", time.Unix(now-3600, 0), time.Unix(now+1, 0))
	require.NoError(t, err)
	codes := map[string]int64{}
	for _, item := range result.ErrorCodes {
		codes[item.Code] = item.Count
	}
	require.Equal(t, int64(1), codes["429"])
	require.Equal(t, int64(1), codes["E_UPSTREAM"])
}
