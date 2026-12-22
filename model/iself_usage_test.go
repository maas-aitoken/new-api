package model

import (
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Only the master node migrates a separate log DB, so logs may lack iself_email.
func TestDashboardReadsWorkOnLogsWithoutIselfEmail(t *testing.T) {
	resetUsageAnalyticsState(t)
	legacyLogs, err := gorm.Open(sqlite.Open("file:legacy_logs?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, legacyLogs.Exec(`CREATE TABLE logs (id INTEGER PRIMARY KEY, user_id INTEGER, created_at INTEGER, type INTEGER,
		username TEXT DEFAULT '', model_name TEXT DEFAULT '', quota INTEGER DEFAULT 0, prompt_tokens INTEGER DEFAULT 0,
		completion_tokens INTEGER DEFAULT 0, other TEXT DEFAULT '')`).Error)
	previous := LOG_DB
	LOG_DB = legacyLogs
	t.Cleanup(func() {
		LOG_DB = previous
		if sqlDB, err := legacyLogs.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})

	const hour = int64(108000)
	require.NoError(t, DB.Create(&User{Id: 21, Username: "alice", Password: "password-a", AffCode: "aff-legacy-a",
		Email: "alice@example.com", Status: common.UserStatusEnabled, SecondaryOrganization: "BU-A"}).Error)
	require.NoError(t, DB.Create(&QuotaData{UserID: 21, Username: "alice", ModelName: "gpt-a", CreatedAt: hour,
		Count: 2, Quota: 200, TokenUsed: 150, TrackedCount: 2, LastCalledAt: hour + 30}).Error)
	require.NoError(t, legacyLogs.Exec(`INSERT INTO logs (user_id, created_at, type, username, model_name, quota, prompt_tokens, completion_tokens)
		VALUES (21, ?, ?, 'alice', 'gpt-a', 200, 100, 50)`, hour+30, LogTypeConsume).Error)
	start, end := hour, hour+3599

	self, err := GetUsageAnalytics(UsageAnalyticsParams{Start: start, End: end, GroupBy: UsageAnalyticsGroupModel, UserID: 21})
	require.NoError(t, err)
	require.Len(t, self.Rows, 1)
	assert.Equal(t, int64(2), self.Rows[0].RequestCount)

	units, err := GetUsageAnalytics(UsageAnalyticsParams{Start: start, End: end, GroupBy: UsageAnalyticsGroupBusinessUnit})
	require.NoError(t, err)
	require.Len(t, units.Rows, 1)
	assert.Equal(t, int64(200), units.Rows[0].Quota)

	chart, err := GetQuotaDataByUserId(21, start, end)
	require.NoError(t, err)
	require.Len(t, chart, 1)
	assert.Equal(t, 200, chart[0].Quota)

	for _, params := range []PeakTPMParams{{UserID: 21}, {Org: UsageOrgFilter{BusinessUnit: "BU-A"}}} {
		params.Start, params.End = start, end
		points, err := GetPeakTPM(params)
		require.NoError(t, err)
		assert.Equal(t, []PeakTPMPoint{{Hour: hour, PeakTPM: 150}}, points)
	}

	iself, err := GetIselfUsageAnalytics(IselfUsageParams{Start: start, End: end, UserID: 21})
	require.NoError(t, err)
	assert.Empty(t, iself)
}

func TestGetIselfUsageAnalytics(t *testing.T) {
	if common.UsingLogDatabase(common.DatabaseTypeSQLite) {
		var version string
		require.NoError(t, LOG_DB.Raw("SELECT sqlite_version()").Scan(&version).Error)
		t.Logf("SQLite %s", version)
	}
	clearDialectTestLogs(t)
	t.Cleanup(func() { clearDialectTestLogs(t) })
	require.NoError(t, LOG_DB.Create(&[]Log{
		{UserId: 99, Username: "gateway", IselfEmail: " Alice@Example.com ", ModelName: "model-a", Type: LogTypeConsume, CreatedAt: 1000, Quota: 100, PromptTokens: 10, CompletionTokens: 5},
		{UserId: 98, Username: "other-gateway", IselfEmail: "alice@example.com", ModelName: "model-a", Type: LogTypeConsume, CreatedAt: 2000, Quota: 50, PromptTokens: 20, CompletionTokens: 10},
		{UserId: 99, Username: "gateway", IselfEmail: "alice@example.com", ModelName: "model-b", Type: LogTypeConsume, CreatedAt: 1500, Quota: 20, PromptTokens: 3, CompletionTokens: 2},
		{UserId: 99, Username: "gateway", IselfEmail: "bob@example.com", ModelName: "model-a", Type: LogTypeConsume, CreatedAt: 1500, Quota: 40, PromptTokens: 4, CompletionTokens: 2},
		{UserId: 99, Username: "gateway", IselfEmail: "", ModelName: "direct", Type: LogTypeConsume, CreatedAt: 1500, Quota: 999},
		{UserId: 99, Username: "gateway", IselfEmail: "   ", ModelName: "missing-email", Type: LogTypeConsume, CreatedAt: 1500, Quota: 999},
		{UserId: 99, Username: "gateway", IselfEmail: "alice@example.com", ModelName: "error", Type: LogTypeError, CreatedAt: 1500, Quota: 999},
		{UserId: 99, Username: "gateway", IselfEmail: "alice@example.com", ModelName: "refund", Type: LogTypeRefund, CreatedAt: 1500, Quota: 999},
		{UserId: 99, Username: "gateway", IselfEmail: "alice@example.com", ModelName: "before", Type: LogTypeConsume, CreatedAt: 999, Quota: 999},
		{UserId: 99, Username: "gateway", IselfEmail: "alice@example.com", ModelName: "after", Type: LogTypeConsume, CreatedAt: 2001, Quota: 999},
	}).Error)

	rows, err := GetIselfUsageAnalytics(IselfUsageParams{Start: 1000, End: 2000})
	require.NoError(t, err)
	require.Len(t, rows, 3)
	assert.Equal(t, []IselfUsageRow{
		{Email: "alice@example.com", Source: "iself", ModelName: "model-a", RequestCount: 2, Quota: 150, InputTokens: 30, CompletionTokens: 15, TokenUsed: 45, LastCalledAt: 2000},
		{Email: "bob@example.com", Source: "iself", ModelName: "model-a", RequestCount: 1, Quota: 40, InputTokens: 4, CompletionTokens: 2, TokenUsed: 6, LastCalledAt: 1500},
		{Email: "alice@example.com", Source: "iself", ModelName: "model-b", RequestCount: 1, Quota: 20, InputTokens: 3, CompletionTokens: 2, TokenUsed: 5, LastCalledAt: 1500},
	}, rows)

	filtered, err := GetIselfUsageAnalytics(IselfUsageParams{Start: 1000, End: 2000, Username: " other-gateway ", ModelName: " model-a "})
	require.NoError(t, err)
	assert.Equal(t, []IselfUsageRow{
		{Email: "alice@example.com", Source: "iself", ModelName: "model-a", RequestCount: 1, Quota: 50, InputTokens: 20, CompletionTokens: 10, TokenUsed: 30, LastCalledAt: 2000},
	}, filtered)

	empty, err := GetIselfUsageAnalytics(IselfUsageParams{Start: 3000, End: 4000})
	require.NoError(t, err)
	assert.Equal(t, []IselfUsageRow{}, empty)

	// Match the bound email across forwarding accounts.
	require.NoError(t, DB.Create(&User{Id: 71001, Username: "iself-alice", Password: "test-password", Email: " ALICE@example.com ", AffCode: "iself-alice"}).Error)
	t.Cleanup(func() { require.NoError(t, DB.Unscoped().Delete(&User{}, 71001).Error) })
	self, err := GetIselfUsageAnalytics(IselfUsageParams{Start: 1000, End: 2000, UserID: 71001, Username: "other-gateway"})
	require.NoError(t, err)
	assert.Equal(t, []IselfUsageRow{rows[0], rows[2]}, self)
	missingUser, err := GetIselfUsageAnalytics(IselfUsageParams{Start: 1000, End: 2000, UserID: 71002})
	require.NoError(t, err)
	assert.Equal(t, []IselfUsageRow{}, missingUser)
}

func TestGetIselfUsageAnalyticsCacheTokens(t *testing.T) {
	clearDialectTestLogs(t)
	t.Cleanup(func() { clearDialectTestLogs(t) })
	other := func(values map[string]any) string { return common.MapToJsonStr(values) }
	require.NoError(t, LOG_DB.Create(&[]Log{
		// OpenAI semantics: prompt tokens already include cache reads.
		{IselfEmail: "alice@example.com", ModelName: "gpt-cached", Type: LogTypeConsume, CreatedAt: 1000, Quota: 100, PromptTokens: 100, CompletionTokens: 10,
			Other: other(map[string]any{"cache_tokens": 40})},
		// Anthropic semantics: prompt tokens exclude cache reads and writes.
		{IselfEmail: "alice@example.com", ModelName: "claude-cached", Type: LogTypeConsume, CreatedAt: 1100, Quota: 300, PromptTokens: 10, CompletionTokens: 5,
			Other: other(map[string]any{"claude": true, "usage_semantic": "anthropic", "cache_tokens": 60, "cache_creation_tokens": 20, "cache_write_tokens": 30})},
		// Logs written before cache_write_tokens fall back to cache_creation_tokens.
		{IselfEmail: "alice@example.com", ModelName: "claude-cached", Type: LogTypeConsume, CreatedAt: 1200, Quota: 200, PromptTokens: 2, CompletionTokens: 1,
			Other: other(map[string]any{"usage_semantic": "anthropic", "cache_tokens": 40, "cache_creation_tokens": 40})},
		{IselfEmail: "alice@example.com", ModelName: "claude-cached", Type: LogTypeConsume, CreatedAt: 1300, Quota: 100, PromptTokens: 50, CompletionTokens: 5,
			Other: "not json"},
	}).Error)

	rows, err := GetIselfUsageAnalytics(IselfUsageParams{Start: 1000, End: 2000})
	require.NoError(t, err)
	assert.Equal(t, []IselfUsageRow{
		{Email: "alice@example.com", Source: "iself", ModelName: "claude-cached", RequestCount: 3, Quota: 600,
			InputTokens: 232, CompletionTokens: 11, CacheReadTokens: 100, CacheWriteTokens: 70, TokenUsed: 243, LastCalledAt: 1300},
		{Email: "alice@example.com", Source: "iself", ModelName: "gpt-cached", RequestCount: 1, Quota: 100,
			InputTokens: 100, CompletionTokens: 10, CacheReadTokens: 40, TokenUsed: 110, LastCalledAt: 1000},
	}, rows)
}

// A swapped log names its applicant by username, or by an email prefix that SSO
// cut to 16 characters for the username; both formats merge per account.
func TestIselfUsageMergesBothLogFormatsPerApplicant(t *testing.T) {
	resetUsageAnalyticsState(t)
	require.NoError(t, DB.Create(&[]User{
		{Id: 31, Username: "alice", Password: "password-a", AffCode: "aff-merge-a", Email: "alice@example.com", Status: common.UserStatusEnabled},
		{Id: 32, Username: "averyveryverylon", Password: "password-l", AffCode: "aff-merge-l", Email: "averyveryverylongname@example.com", Status: common.UserStatusEnabled},
	}).Error)
	consume := func(username, iselfEmail string, createdAt int64, quota int) Log {
		return Log{UserId: 30, Username: username, IselfEmail: iselfEmail, ModelName: "model-a", Type: LogTypeConsume,
			CreatedAt: createdAt, Quota: quota, PromptTokens: quota, CompletionTokens: 1}
	}
	require.NoError(t, LOG_DB.Create(&[]Log{
		consume("gateway", "alice@example.com", 1000, 100),
		consume("alice", "gateway", 1100, 50),
		consume("gateway", "averyveryverylongname@example.com", 1200, 10),
		consume("averyveryverylongname", "gateway", 1300, 20),
		// No account matches this applicant, so it keeps the recorded prefix.
		consume("nobody", "gateway", 1400, 5),
	}).Error)
	alice := IselfUsageRow{Email: "alice@example.com", Source: "iself", ModelName: "model-a", RequestCount: 2, Quota: 150,
		InputTokens: 150, CompletionTokens: 2, TokenUsed: 152, LastCalledAt: 1100}
	long := IselfUsageRow{Email: "averyveryverylongname@example.com", Source: "iself", ModelName: "model-a", RequestCount: 2, Quota: 30,
		InputTokens: 30, CompletionTokens: 2, TokenUsed: 32, LastCalledAt: 1300}
	nobody := IselfUsageRow{Email: "nobody", Source: "iself", ModelName: "model-a", RequestCount: 1, Quota: 5,
		InputTokens: 5, CompletionTokens: 1, TokenUsed: 6, LastCalledAt: 1400}

	for _, tt := range []struct {
		name   string
		params IselfUsageParams
		rows   []IselfUsageRow
	}{
		{"all", IselfUsageParams{}, []IselfUsageRow{alice, long, nobody}},
		{"forwarding account", IselfUsageParams{Username: "gateway"}, []IselfUsageRow{alice, long, nobody}},
		{"applicant is no forwarding account", IselfUsageParams{Username: "alice"}, []IselfUsageRow{}},
		{"self", IselfUsageParams{UserID: 31}, []IselfUsageRow{alice}},
		{"self with a cut username", IselfUsageParams{UserID: 32}, []IselfUsageRow{long}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			params := tt.params
			params.Start, params.End = 1000, 2000
			rows, err := GetIselfUsageAnalytics(params)
			require.NoError(t, err)
			assert.Equal(t, tt.rows, rows)
		})
	}
}

// Every result is the same whether the iSelf logs are legacy, swapped or both.
func TestIselfUsageIsAttributedToTheEmailAccount(t *testing.T) {
	for _, format := range []struct {
		name string
		swap func(i int) bool
	}{
		{"legacy logs", func(int) bool { return false }},
		{"swapped logs", func(int) bool { return true }},
		{"mixed logs", func(i int) bool { return i%2 == 1 }},
	} {
		t.Run(format.name, func(t *testing.T) { testIselfUsageAttribution(t, format.swap) })
	}
}

// swappedIselfLog writes a legacy iSelf log the way relay logs are written now.
func swappedIselfLog(log Log) Log {
	if email := strings.TrimSpace(log.IselfEmail); email != "" {
		log.Username, log.IselfEmail = iselfLogNames(log.Username, email)
	}
	return log
}

// iSelf requests are recorded under the forwarding account "gateway".
func testIselfUsageAttribution(t *testing.T, swap func(i int) bool) {
	resetUsageAnalyticsState(t)
	const hour = int64(108000)
	users := []User{
		{Id: 10, Username: "gateway", Password: "password-g", AffCode: "aff-g", Status: common.UserStatusEnabled,
			SecondaryOrganization: "BU-G", OrgStr: "BU-G"},
		{Id: 11, Username: "alice", Password: "password-a", AffCode: "aff-a", Email: " Alice@Example.com ", Status: common.UserStatusEnabled,
			SecondaryOrganization: "BU-A", OrgStr: "BU-A"},
		{Id: 12, Username: "bob", Password: "password-b", AffCode: "aff-b", Email: "bob@example.com", Status: common.UserStatusEnabled,
			SecondaryOrganization: "BU-B", OrgStr: "BU-B", Avatar: "https://avatar.example.com/bob.png"},
		// Two accounts share this email, so its usage is not moved.
		{Id: 13, Username: "twin1", Password: "password-t1", AffCode: "aff-t1", Email: "shared@example.com", Status: common.UserStatusEnabled},
		{Id: 14, Username: "twin2", Password: "password-t2", AffCode: "aff-t2", Email: "shared@example.com", Status: common.UserStatusEnabled},
	}
	for i := range users {
		require.NoError(t, DB.Create(&users[i]).Error)
	}
	quotaRows := []QuotaData{
		{UserID: 10, Username: "gateway", ModelName: "gpt-a", CreatedAt: hour, Count: 5, Quota: 600, ListQuotaDelta: 150, TokenUsed: 550,
			InputTokens: 440, CompletionTokens: 110, CacheWriteTokens: 30, CacheCreationTokens: 30, TrackedCount: 5, LastCalledAt: hour + 120},
		{UserID: 11, Username: "alice", ModelName: "gpt-a", CreatedAt: hour, Count: 2, Quota: 200, TokenUsed: 200,
			InputTokens: 160, CompletionTokens: 40, TrackedCount: 2, LastCalledAt: hour + 30},
	}
	for i := range quotaRows {
		require.NoError(t, DB.Create(&quotaRows[i]).Error)
	}
	consume := func(userID int, username, email string, createdAt int64, quota, prompt, completion int) Log {
		return Log{UserId: userID, Username: username, IselfEmail: email, ModelName: "gpt-a", Type: LogTypeConsume,
			CreatedAt: createdAt, Quota: quota, PromptTokens: prompt, CompletionTokens: completion}
	}
	logs := []Log{
		consume(10, "gateway", "alice@example.com", hour+60, 100, 80, 20),
		consume(10, "gateway", "ALICE@example.com", hour+120, 200, 160, 40),
		// Charged 150 at 0.5 of a 300 list price.
		{UserId: 10, Username: "gateway", IselfEmail: "bob@example.com", ModelName: "gpt-a", Type: LogTypeConsume,
			CreatedAt: hour + 60, Quota: 150, PromptTokens: 80, CompletionTokens: 20, Other: `{"cost_multiplier":0.5,"list_quota_delta":150}`},
		consume(10, "gateway", "bob@example.com", hour+90, 50, 40, 10),
		consume(10, "gateway", "shared@example.com", hour+60, 100, 80, 20),
		// alice's own request, plus one she sent with her own iSelf header.
		consume(11, "alice", "", hour, 150, 120, 30),
		consume(11, "alice", "alice@example.com", hour+30, 50, 40, 10),
		{UserId: 10, Username: "gateway", IselfEmail: "alice@example.com", ModelName: "gpt-a", Type: LogTypeError, CreatedAt: hour + 60, Quota: 999},
	}
	for i := range logs {
		if swap(i) {
			logs[i] = swappedIselfLog(logs[i])
		}
		require.NoError(t, LOG_DB.Create(&logs[i]).Error)
	}
	start, end := hour, hour+3599

	t.Run("users", func(t *testing.T) {
		result, err := GetUsageAnalytics(UsageAnalyticsParams{Start: start, End: end, GroupBy: UsageAnalyticsGroupUser})
		require.NoError(t, err)
		type userTotals struct {
			username                         string
			requests, quota, tokens, tracked int64
		}
		got := make([]userTotals, 0, len(result.Rows))
		for _, row := range result.Rows {
			got = append(got, userTotals{*row.Username, row.RequestCount, row.Quota, row.TokenUsed, row.TrackedCount})
		}
		// gateway keeps the shared-email request and its own outcome counters.
		assert.Equal(t, []userTotals{
			{"alice", 4, 500, 500, 2},
			{"bob", 2, 200, 150, 0},
			{"gateway", 1, 100, 100, 5},
		}, got)
		// bob's list price is 300 + 50; the discount moves with his request.
		listQuotas := map[string]int64{}
		for _, row := range result.Rows {
			listQuotas[*row.Username] = row.ListQuota
		}
		assert.Equal(t, map[string]int64{"alice": 500, "bob": 350, "gateway": 100}, listQuotas)
		// bob has no quota rows, so these come from the iSelf owner lookup.
		assert.Equal(t, "BU-B", *result.Rows[1].BusinessUnit)
		assert.Equal(t, "bob@example.com", *result.Rows[1].Email)
		assert.Equal(t, "https://avatar.example.com/bob.png", *result.Rows[1].Avatar)
	})

	t.Run("summary is unchanged by the move", func(t *testing.T) {
		result, err := GetUsageAnalytics(UsageAnalyticsParams{Start: start, End: end, GroupBy: UsageAnalyticsGroupSummary})
		require.NoError(t, err)
		assert.Equal(t, int64(7), result.Summary.RequestCount)
		assert.Equal(t, int64(800), result.Summary.Quota)
		assert.Equal(t, int64(950), result.Summary.ListQuota)
		assert.Equal(t, int64(3), result.Summary.ActiveUsers)
		assert.Equal(t, int64(1), result.Summary.ModelCount)
	})

	t.Run("self", func(t *testing.T) {
		alice, err := GetUsageAnalytics(UsageAnalyticsParams{Start: start, End: end, GroupBy: UsageAnalyticsGroupModel, UserID: 11})
		require.NoError(t, err)
		require.Len(t, alice.Rows, 1)
		assert.Equal(t, int64(4), alice.Rows[0].RequestCount)
		assert.Equal(t, int64(500), alice.Rows[0].Quota)
		assert.Equal(t, int64(hour+120), alice.Rows[0].LastCalledAt)

		gateway, err := GetUsageAnalytics(UsageAnalyticsParams{Start: start, End: end, GroupBy: UsageAnalyticsGroupSummary, UserID: 10})
		require.NoError(t, err)
		assert.Equal(t, int64(1), gateway.Summary.RequestCount)
		assert.Equal(t, int64(100), gateway.Summary.Quota)
	})

	t.Run("organization", func(t *testing.T) {
		result, err := GetUsageAnalytics(UsageAnalyticsParams{Start: start, End: end, GroupBy: UsageAnalyticsGroupBusinessUnit})
		require.NoError(t, err)
		quotaByUnit := make(map[string]int64)
		for _, row := range result.Rows {
			quotaByUnit[*row.BusinessUnit] = row.Quota
		}
		assert.Equal(t, map[string]int64{"BU-A": 500, "BU-B": 200, "BU-G": 100}, quotaByUnit)

		filtered, err := GetUsageAnalytics(UsageAnalyticsParams{Start: start, End: end, GroupBy: UsageAnalyticsGroupSummary,
			Org: UsageOrgFilter{BusinessUnit: "BU-B"}})
		require.NoError(t, err)
		assert.Equal(t, int64(2), filtered.Summary.RequestCount)
		assert.Equal(t, int64(1), filtered.Summary.ActiveUsers)
	})

	// A viewer of alice and bob sees their attributed usage, not the gateway's.
	t.Run("viewer user set", func(t *testing.T) {
		viewer := []int{11, 12}
		byUser, err := GetUsageAnalytics(UsageAnalyticsParams{Start: start, End: end, GroupBy: UsageAnalyticsGroupUser, UserIDs: viewer})
		require.NoError(t, err)
		quotaByUser := make(map[string]int64)
		for _, row := range byUser.Rows {
			quotaByUser[*row.Username] = row.Quota
		}
		assert.Equal(t, map[string]int64{"alice": 500, "bob": 200}, quotaByUser)

		summary, err := GetUsageAnalytics(UsageAnalyticsParams{Start: start, End: end, GroupBy: UsageAnalyticsGroupSummary, UserIDs: viewer})
		require.NoError(t, err)
		assert.Equal(t, int64(6), summary.Summary.RequestCount)
		assert.Equal(t, int64(700), summary.Summary.Quota)
		assert.Equal(t, int64(2), summary.Summary.ActiveUsers)

		// Channel rows stay with the recorded account.
		channels, err := GetUsageAnalytics(UsageAnalyticsParams{Start: start, End: end, GroupBy: UsageAnalyticsGroupModelChannel, UserIDs: viewer})
		require.NoError(t, err)
		require.Len(t, channels.Rows, 1)
		assert.Equal(t, int64(2), channels.Rows[0].RequestCount)

		// Minute 1 holds the gateway's requests for alice (100) and bob (150).
		points, err := GetPeakTPM(PeakTPMParams{Start: start, End: end, UserIDs: viewer})
		require.NoError(t, err)
		assert.Equal(t, []PeakTPMPoint{{Hour: hour, PeakTPM: 250}}, points)

		empty, err := GetUsageAnalytics(UsageAnalyticsParams{Start: start, End: end, GroupBy: UsageAnalyticsGroupSummary, UserIDs: []int{}})
		require.NoError(t, err)
		assert.Zero(t, empty.Summary.RequestCount)
		noPeaks, err := GetPeakTPM(PeakTPMParams{Start: start, End: end, UserIDs: []int{}})
		require.NoError(t, err)
		assert.Empty(t, noPeaks)
	})

	t.Run("charts", func(t *testing.T) {
		aliceRows, err := GetQuotaDataByUserId(11, start, end)
		require.NoError(t, err)
		require.Len(t, aliceRows, 1)
		assert.Equal(t, 4, aliceRows[0].Count)
		assert.Equal(t, 500, aliceRows[0].Quota)
		assert.Equal(t, hour, aliceRows[0].CreatedAt)

		gatewayRows, err := GetQuotaDataByUserId(10, start, end)
		require.NoError(t, err)
		require.Len(t, gatewayRows, 1)
		assert.Equal(t, 1, gatewayRows[0].Count)
		assert.Equal(t, int64(30), gatewayRows[0].CacheCreationTokens)

		bobRows, err := GetAllQuotaDates(start, end, "bob", UsageOrgFilter{})
		require.NoError(t, err)
		require.Len(t, bobRows, 1)
		assert.Equal(t, 12, bobRows[0].UserID)
		assert.Equal(t, 200, bobRows[0].Quota)
		// A MaaS syncing this platform reads the list price from it.
		assert.Equal(t, 150, bobRows[0].ListQuotaDelta)

		// As recorded, the forwarding account keeps every iSelf request and bob has none.
		recorded, err := GetRecordedQuotaDates(start, end, "gateway")
		require.NoError(t, err)
		require.Len(t, recorded, 1)
		assert.Equal(t, [3]int{5, 600, 150}, [3]int{recorded[0].Count, recorded[0].Quota, recorded[0].ListQuotaDelta})
		recorded, err = GetRecordedQuotaDates(start, end, "bob")
		require.NoError(t, err)
		assert.Empty(t, recorded)

		trend, err := GetUserQuotaTrend(start, end, UsageAnalyticsGroupUser, UsageOrgFilter{})
		require.NoError(t, err)
		countByUser := make(map[string]int64)
		for _, point := range trend {
			countByUser[point.Username] = point.Count
		}
		assert.Equal(t, map[string]int64{"alice": 4, "bob": 2, "gateway": 1}, countByUser)
	})

	t.Run("peak tpm", func(t *testing.T) {
		for _, tt := range []struct {
			name   string
			params PeakTPMParams
			peak   int64
		}{
			// Minute 1 (hour+60..119) holds alice 100, bob 100+50 and shared 100.
			{name: "all traffic", peak: 350},
			{name: "self", params: PeakTPMParams{UserID: 11}, peak: 200},
			{name: "forwarding account", params: PeakTPMParams{UserID: 10}, peak: 100},
			{name: "username without own logs", params: PeakTPMParams{Username: "bob"}, peak: 150},
			{name: "organization", params: PeakTPMParams{Org: UsageOrgFilter{BusinessUnit: "BU-A"}}, peak: 200},
		} {
			t.Run(tt.name, func(t *testing.T) {
				params := tt.params
				params.Start, params.End = start, end
				points, err := GetPeakTPM(params)
				require.NoError(t, err)
				assert.Equal(t, []PeakTPMPoint{{Hour: hour, PeakTPM: tt.peak}}, points)
			})
		}
	})
}

// Finished whole hours are cached; partial and unfinished hours are read live.
// One hour of iSelf requests the account "gateway" forwarded: recorded per person, token, channel,
// model and group from this platform's logs, read the same way from an external platform's logs,
// and moved off the forwarding account's synced rows to the people with an account here.
func TestIselfHourlyUsageSplitsByPerson(t *testing.T) {
	resetUsageAnalyticsState(t)
	require.NoError(t, DB.AutoMigrate(&IselfHourlyUsage{}, &IselfHourlyFill{}))
	clean := func() {
		require.NoError(t, DB.Exec("DELETE FROM iself_hourly_usage").Error)
		require.NoError(t, DB.Exec("DELETE FROM iself_hourly_fills").Error)
	}
	clean()
	t.Cleanup(clean)
	for _, user := range []User{
		{Id: 10, Username: "gateway", Password: "password-g", AffCode: "aff-g", Status: common.UserStatusEnabled},
		{Id: 11, Username: "alice", Password: "password-a", AffCode: "aff-a", Email: "alice@example.com", Status: common.UserStatusEnabled},
		{Id: 13, Username: "twin1", Password: "password-t1", AffCode: "aff-t1", Email: "shared@example.com", Status: common.UserStatusEnabled},
		{Id: 14, Username: "twin2", Password: "password-t2", AffCode: "aff-t2", Email: "shared@example.com", Status: common.UserStatusEnabled},
	} {
		require.NoError(t, DB.Create(&user).Error)
	}
	monthStart := time.Date(2026, 10, 1, 0, 0, 0, 0, time.Local).Unix()
	hour := monthStart + 3600
	forwarded := func(username, iselfEmail string, quota, prompt, completion int, other string) Log {
		return Log{UserId: 10, Username: username, IselfEmail: iselfEmail, TokenId: 3, ChannelId: 5, Group: "default", ModelName: "gpt-a",
			Type: LogTypeConsume, CreatedAt: hour + 60, Quota: quota, PromptTokens: prompt, CompletionTokens: completion, Other: other}
	}
	require.NoError(t, LOG_DB.Create(&[]Log{
		forwarded("alice", "gateway", 100, 80, 20, ""),
		forwarded("gateway", "alice@example.com", 200, 160, 40, `{"usage_semantic":"anthropic","cache_tokens":10,"cache_write_tokens":5,"list_quota_delta":50}`),
		forwarded("nobody", "gateway", 50, 40, 10, ""),
		forwarded("gateway", "shared@example.com", 70, 50, 20, ""),
		{UserId: 11, Username: "alice", ModelName: "gpt-a", Type: LogTypeConsume, CreatedAt: hour + 60, Quota: 30},
		{UserId: 10, Username: "alice", IselfEmail: "gateway", ModelName: "gpt-a", Type: LogTypeError, CreatedAt: hour + 60, Quota: 999},
		{UserId: 10, Username: "alice", IselfEmail: "gateway", ModelName: "gpt-a", Type: LogTypeConsume, CreatedAt: hour + 3600, Quota: 999},
	}).Error)

	// The first runs record the oldest hours of the previous month, 48 at a time.
	now := time.Date(2026, 11, 2, 10, 0, 0, 0, time.Local).Unix()
	for run := 1; run <= 2; run++ {
		filled, err := FillLocalIselfHours(now)
		require.NoError(t, err)
		assert.Equal(t, iselfLocalFillHours, filled)
		hours, err := IselfHoursFilled(PlatformLocal, monthStart, now)
		require.NoError(t, err)
		assert.Len(t, hours, run*iselfLocalFillHours)
	}
	recorded, err := IselfHourlyUsages(PlatformLocal, hour, hour+3600)
	require.NoError(t, err)
	type usage struct {
		applicant                     string
		count, quota, delta, input    int64
		completion, cacheRead, cacheW int64
	}
	summary := func(rows []IselfHourlyUsage) map[string]usage {
		result := make(map[string]usage)
		for _, row := range rows {
			assert.Equal(t, [6]any{int64(10), "gateway", 3, 5, "gpt-a", "default"}, [6]any{row.ForwarderID, row.Forwarder, row.TokenID, row.ChannelID, row.ModelName, row.UseGroup})
			result[row.Applicant] = usage{row.Applicant, row.Count, row.Quota, row.ListQuotaDelta, row.InputTokens, row.CompletionTokens, row.CacheReadTokens, row.CacheWriteTokens}
		}
		return result
	}
	want := map[string]usage{
		"alice":              {"alice", 1, 100, 0, 80, 20, 0, 0},
		"alice@example.com":  {"alice@example.com", 1, 200, 50, 175, 40, 10, 5},
		"nobody":             {"nobody", 1, 50, 0, 40, 10, 0, 0},
		"shared@example.com": {"shared@example.com", 1, 70, 0, 50, 20, 0, 0},
	}
	assert.Equal(t, want, summary(recorded))
	var logs []*Log
	require.NoError(t, LOG_DB.Where("created_at >= ? AND created_at < ?", hour, hour+3600).Find(&logs).Error)
	assert.Equal(t, want, summary(IselfHourlyUsageFromLogs(logs)), "logs read from an external platform group the same way")

	// As an external platform's rows: gateway's flow and quota rows give alice her two kinds of
	// requests; the person without an account and the shared email stay with gateway.
	flows := []ExternalFlowData{
		{Platform: "jp", RemoteUserID: 10, LocalUserID: 90, RemoteUsername: "gateway", RemoteTokenID: 3, RemoteChannelID: 5, ModelName: "gpt-a", UseGroup: "default",
			WindowStart: hour, WindowEnd: hour + 3599, Count: 5, Quota: 450, ListQuotaDelta: 50, TokenUsed: 400, CostMultiplier: 1},
		{Platform: "jp", RemoteUserID: 11, LocalUserID: 11, RemoteUsername: "alice", ModelName: "gpt-a", WindowStart: hour, WindowEnd: hour + 3599, Count: 1, Quota: 30, CostMultiplier: 1},
	}
	quota := []ExternalQuotaData{{Platform: "jp", RemoteUserID: 10, LocalUserID: 90, RemoteUsername: "gateway", ModelName: "gpt-a", CreatedAt: hour,
		Count: 5, Quota: 450, ListQuotaDelta: 50, TokenUsed: 400, InputTokens: 330, CompletionTokens: 70, CacheReadTokens: 10, CacheWriteTokens: 5, CacheCreationTokens: 5,
		UseTimeTotal: 9, CostMultiplierSnapshot: 1}}
	quota, flows, err = SplitExternalIselfUsage(quota, flows, recorded)
	require.NoError(t, err)
	flowOf := make(map[string][4]int64)
	for _, row := range flows {
		key := row.RemoteUsername + "/" + row.IselfApplicant
		flowOf[key] = [4]int64{int64(row.LocalUserID), row.Count, row.Quota, row.TokenUsed}
		assert.Equal(t, 1.0, row.CostMultiplier)
	}
	assert.Equal(t, map[string][4]int64{
		"gateway/":                            {90, 3, 150, 85},
		"alice/":                              {11, 1, 30, 0},
		"alice/alice":                         {11, 1, 100, 100},
		"alice@example.com/alice@example.com": {11, 1, 200, 215},
	}, flowOf)
	quotaOf := make(map[string][7]int64)
	for _, row := range quota {
		quotaOf[row.IselfApplicant] = [7]int64{int64(row.LocalUserID), row.Count, row.Quota, row.ListQuotaDelta, row.InputTokens, row.CacheCreationTokens, row.UseTimeTotal}
	}
	assert.Equal(t, map[string][7]int64{
		"":                  {90, 3, 150, 0, 75, 0, 9},
		"alice":             {11, 1, 100, 0, 80, 0, 0},
		"alice@example.com": {11, 1, 200, 50, 175, 5, 0},
	}, quotaOf)
}

func TestIselfAttributionAcrossCachedAndLiveHours(t *testing.T) {
	resetUsageAnalyticsState(t)
	for _, user := range []User{
		{Id: 10, Username: "gateway", Password: "password-g", AffCode: "aff-g", Status: common.UserStatusEnabled},
		{Id: 11, Username: "alice", Password: "password-a", AffCode: "aff-a", Email: "alice@example.com", Status: common.UserStatusEnabled},
	} {
		require.NoError(t, DB.Create(&user).Error)
	}
	forAlice := func(createdAt int64, quota int) {
		require.NoError(t, LOG_DB.Create(&Log{UserId: 10, Username: "gateway", IselfEmail: "alice@example.com", ModelName: "gpt-a",
			Type: LogTypeConsume, CreatedAt: createdAt, Quota: quota, PromptTokens: quota}).Error)
	}
	aliceQuota := func(start, end int64) int64 {
		result, err := GetUsageAnalytics(UsageAnalyticsParams{Start: start, End: end, GroupBy: UsageAnalyticsGroupUser})
		require.NoError(t, err)
		require.Len(t, result.Rows, 1)
		require.Equal(t, "alice", *result.Rows[0].Username)
		return result.Rows[0].Quota
	}
	now := common.GetTimestamp()
	h0 := now/3600*3600 - 5*3600
	h1, h2 := h0+3600, h0+7200
	forAlice(h0+1000, 1)
	forAlice(h0+2000, 2)
	forAlice(h1+10, 4)
	forAlice(h1+20, 8)
	forAlice(h2+100, 16)
	forAlice(h2+2000, 32)

	// The second half of h0, all of h1 (cached) and the first half of h2.
	start, end := h0+1800, h2+1799
	assert.Equal(t, int64(30), aliceQuota(start, end))
	assert.Equal(t, int64(30), aliceQuota(start, end))
	hourly, err := GetAllQuotaDates(start, end, "alice", UsageOrgFilter{})
	require.NoError(t, err)
	quotaByHour := make(map[int64]int)
	for _, row := range hourly {
		quotaByHour[row.CreatedAt] = row.Quota
	}
	assert.Equal(t, map[int64]int{h0: 2, h1: 12, h2: 16}, quotaByHour)

	// alice's own views read the same cached hours.
	selfQuota := func(start, end int64) (chart int, iself int64) {
		rows, err := GetQuotaDataByUserId(11, start, end)
		require.NoError(t, err)
		for _, row := range rows {
			chart += row.Quota
		}
		usage, err := GetIselfUsageAnalytics(IselfUsageParams{Start: start, End: end, UserID: 11})
		require.NoError(t, err)
		for _, row := range usage {
			assert.Equal(t, "alice@example.com", row.Email)
			iself += row.Quota
		}
		return chart, iself
	}
	chart, iself := selfQuota(start, end)
	assert.Equal(t, [2]int64{30, 30}, [2]int64{int64(chart), iself})
	gatewayRows, err := GetQuotaDataByUserId(10, start, end)
	require.NoError(t, err)
	assert.Empty(t, gatewayRows, "the forwarding account recorded no usage of its own")

	// The console may ask up to the end of the day; the current hour stays live.
	later := now/3600*3600 + 2*3600 - 1
	forAlice(now, 64)
	assert.Equal(t, int64(127), aliceQuota(h0, later))
	forAlice(now, 128)
	assert.Equal(t, int64(255), aliceQuota(h0, later))
	chart, iself = selfQuota(h0, later)
	assert.Equal(t, [2]int64{255, 255}, [2]int64{int64(chart), iself})
}
