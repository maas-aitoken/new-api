package model

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Alice owns keys 5 and 6; gateway key 100 forwards requests for alice, and one request
// sent with alice's key 5 is moved to bob by its iSelf email.
func seedTokenFilterFixture(t *testing.T, hour int64) {
	t.Helper()
	users := []User{
		{Id: 10, Username: "gateway", Password: "password-g", AffCode: "aff-g", Status: common.UserStatusEnabled},
		{Id: 11, Username: "alice", Password: "password-a", AffCode: "aff-a", Email: "alice@example.com", Status: common.UserStatusEnabled},
		{Id: 12, Username: "bob", Password: "password-b", AffCode: "aff-b", Email: "bob@example.com", Status: common.UserStatusEnabled},
	}
	for i := range users {
		require.NoError(t, DB.Create(&users[i]).Error)
	}
	quotaRows := []QuotaData{
		{UserID: 10, Username: "gateway", ModelName: "gpt-a", TokenID: 100, CreatedAt: hour, Count: 2, Quota: 300, TokenUsed: 300},
		{UserID: 11, Username: "alice", ModelName: "gpt-a", TokenID: 5, CreatedAt: hour, Count: 2, Quota: 200, TokenUsed: 230},
		{UserID: 11, Username: "alice", ModelName: "gpt-b", TokenID: 6, CreatedAt: hour, Count: 1, Quota: 50, TokenUsed: 50},
	}
	for i := range quotaRows {
		require.NoError(t, DB.Create(&quotaRows[i]).Error)
	}
	logs := []Log{
		{UserId: 11, Username: "alice", TokenId: 5, ModelName: "gpt-a", Type: LogTypeConsume, CreatedAt: hour, Quota: 100, PromptTokens: 120, CompletionTokens: 30},
		{UserId: 11, Username: "alice", TokenId: 5, IselfEmail: "bob@example.com", ModelName: "gpt-a", Type: LogTypeConsume, CreatedAt: hour + 60, Quota: 100, PromptTokens: 60, CompletionTokens: 20},
		{UserId: 10, Username: "gateway", TokenId: 100, IselfEmail: "alice@example.com", ModelName: "gpt-a", Type: LogTypeConsume, CreatedAt: hour + 60, Quota: 100, PromptTokens: 80, CompletionTokens: 20},
		{UserId: 10, Username: "gateway", TokenId: 100, IselfEmail: "alice@example.com", ModelName: "gpt-a", Type: LogTypeConsume, CreatedAt: hour + 120, Quota: 200, PromptTokens: 160, CompletionTokens: 40},
		{UserId: 11, Username: "alice", TokenId: 6, ModelName: "gpt-b", Type: LogTypeConsume, CreatedAt: hour + 180, Quota: 50, PromptTokens: 40, CompletionTokens: 10},
	}
	for i := range logs {
		require.NoError(t, LOG_DB.Create(&logs[i]).Error)
	}
}

func TestUsageTokenFilter(t *testing.T) {
	resetUsageAnalyticsState(t)
	t.Cleanup(func() { clearDialectTestLogs(t) })
	const hour = int64(108000)
	seedTokenFilterFixture(t, hour)
	start, end := hour, hour+3599

	t.Run("chart rows", func(t *testing.T) {
		all, err := GetQuotaDataByUserIdFiltered(11, start, end, "", 0, false)
		require.NoError(t, err)
		totals := map[string]int{}
		for _, row := range all {
			totals[row.ModelName] += row.Quota
		}
		// Key 5's request moved to bob leaves; the gateway's two for alice arrive.
		assert.Equal(t, map[string]int{"gpt-a": 400, "gpt-b": 50}, totals)

		key5, err := GetQuotaDataByUserIdFiltered(11, start, end, "", 5, false)
		require.NoError(t, err)
		require.Len(t, key5, 1)
		assert.Equal(t, 1, key5[0].Count)
		assert.Equal(t, 100, key5[0].Quota)

		key6, err := GetQuotaDataByUserIdFiltered(11, start, end, "", 6, false)
		require.NoError(t, err)
		require.Len(t, key6, 1)
		assert.Equal(t, "gpt-b", key6[0].ModelName)

		// Key and model combine; no row has both.
		none, err := GetQuotaDataByUserIdFiltered(11, start, end, "gpt-b", 5, false)
		require.NoError(t, err)
		assert.Empty(t, none)

		byModel, err := GetQuotaDataByUserIdFiltered(11, start, end, "gpt-b", 0, false)
		require.NoError(t, err)
		require.Len(t, byModel, 1)
		assert.Equal(t, 50, byModel[0].Quota)
	})

	t.Run("analytics", func(t *testing.T) {
		result, err := GetUsageAnalytics(UsageAnalyticsParams{Start: start, End: end, GroupBy: UsageAnalyticsGroupModel, UserID: 11, TokenID: 5})
		require.NoError(t, err)
		require.Len(t, result.Rows, 1)
		assert.Equal(t, "gpt-a", *result.Rows[0].ModelName)
		assert.Equal(t, int64(1), result.Rows[0].RequestCount)
		assert.Equal(t, int64(100), result.Rows[0].Quota)

		summary, err := GetUsageAnalytics(UsageAnalyticsParams{Start: start, End: end, GroupBy: UsageAnalyticsGroupSummary, UserID: 11, TokenID: 6})
		require.NoError(t, err)
		assert.Equal(t, int64(1), summary.Summary.RequestCount)
		assert.Equal(t, int64(50), summary.Summary.Quota)

		// An unknown key has no usage.
		unknown, err := GetUsageAnalytics(UsageAnalyticsParams{Start: start, End: end, GroupBy: UsageAnalyticsGroupModel, UserID: 11, TokenID: 999})
		require.NoError(t, err)
		assert.Empty(t, unknown.Rows)

		channels, err := GetUsageAnalytics(UsageAnalyticsParams{Start: start, End: end, GroupBy: UsageAnalyticsGroupModelChannel, UserID: 11, TokenID: 6})
		require.NoError(t, err)
		require.Len(t, channels.Rows, 1)
		assert.Equal(t, int64(1), channels.Rows[0].RequestCount)
	})

	t.Run("peak tpm", func(t *testing.T) {
		key5, err := GetPeakTPM(PeakTPMParams{Start: start, End: end, UserID: 11, TokenID: 5})
		require.NoError(t, err)
		// The request moved to bob is not alice's.
		assert.Equal(t, []PeakTPMPoint{{Hour: hour, PeakTPM: 150}}, key5)

		all, err := GetPeakTPM(PeakTPMParams{Start: start, End: end, UserID: 11})
		require.NoError(t, err)
		assert.Equal(t, []PeakTPMPoint{{Hour: hour, PeakTPM: 200}}, all)
	})

	t.Run("minute usage", func(t *testing.T) {
		all, err := GetMinuteUsage(MinuteUsageParams{Start: start, End: end, UserID: 11})
		require.NoError(t, err)
		assert.Equal(t, []MinuteUsagePoint{
			{ModelName: "gpt-a", CreatedAt: hour, Count: 1, Quota: 100, TokenUsed: 150},
			{ModelName: "gpt-a", CreatedAt: hour + 60, Count: 1, Quota: 100, TokenUsed: 100},
			{ModelName: "gpt-a", CreatedAt: hour + 120, Count: 1, Quota: 200, TokenUsed: 200},
			{ModelName: "gpt-b", CreatedAt: hour + 180, Count: 1, Quota: 50, TokenUsed: 50},
		}, all)

		key5, err := GetMinuteUsage(MinuteUsageParams{Start: start, End: end, UserID: 11, TokenID: 5})
		require.NoError(t, err)
		assert.Equal(t, []MinuteUsagePoint{{ModelName: "gpt-a", CreatedAt: hour, Count: 1, Quota: 100, TokenUsed: 150}}, key5)

		byModel, err := GetMinuteUsage(MinuteUsageParams{Start: start, End: end, UserID: 11, ModelName: "gpt-b"})
		require.NoError(t, err)
		assert.Equal(t, []MinuteUsagePoint{{ModelName: "gpt-b", CreatedAt: hour + 180, Count: 1, Quota: 50, TokenUsed: 50}}, byModel)

		// Fifteen minutes later nothing is left in a narrow window.
		narrow, err := GetMinuteUsage(MinuteUsageParams{Start: hour + 121, End: hour + 179, UserID: 11})
		require.NoError(t, err)
		assert.NotNil(t, narrow)
		assert.Empty(t, narrow)
	})
}

// iSelf usage made for alice: two requests through the gateway's key 100, plus one she sent with
// her own key 5 and iSelf header. Her other key-5 and key-6 requests are not iSelf.
func seedIselfViewFixture(t *testing.T, hour int64, swap bool) {
	t.Helper()
	resetIselfMoveCache()
	users := []User{
		{Id: 10, Username: "gateway", Password: "password-g", AffCode: "aff-g", Status: common.UserStatusEnabled},
		{Id: 11, Username: "alice", Password: "password-a", AffCode: "aff-a", Email: "alice@example.com", Status: common.UserStatusEnabled},
		{Id: 12, Username: "bob", Password: "password-b", AffCode: "aff-b", Email: "bob@example.com", Status: common.UserStatusEnabled},
	}
	for i := range users {
		require.NoError(t, DB.Create(&users[i]).Error)
	}
	quotaRows := []QuotaData{
		{UserID: 10, Username: "gateway", ModelName: "gpt-a", TokenID: 100, CreatedAt: hour, Count: 3, Quota: 450, TokenUsed: 450},
		{UserID: 11, Username: "alice", ModelName: "gpt-a", TokenID: 5, CreatedAt: hour, Count: 2, Quota: 150, TokenUsed: 180},
		{UserID: 11, Username: "alice", ModelName: "gpt-b", TokenID: 6, CreatedAt: hour, Count: 1, Quota: 50, TokenUsed: 50},
	}
	for i := range quotaRows {
		require.NoError(t, DB.Create(&quotaRows[i]).Error)
	}
	logs := []Log{
		{UserId: 10, Username: "gateway", TokenId: 100, IselfEmail: "alice@example.com", ModelName: "gpt-a", Type: LogTypeConsume, CreatedAt: hour + 60, Quota: 100, PromptTokens: 80, CompletionTokens: 20},
		{UserId: 10, Username: "gateway", TokenId: 100, IselfEmail: "alice@example.com", ModelName: "gpt-a", Type: LogTypeConsume, CreatedAt: hour + 120, Quota: 200, PromptTokens: 160, CompletionTokens: 40},
		// Bob's request through the same gateway is not alice's.
		{UserId: 10, Username: "gateway", TokenId: 100, IselfEmail: "bob@example.com", ModelName: "gpt-a", Type: LogTypeConsume, CreatedAt: hour + 90, Quota: 150, PromptTokens: 120, CompletionTokens: 30},
		{UserId: 11, Username: "alice", TokenId: 5, IselfEmail: "alice@example.com", ModelName: "gpt-a", Type: LogTypeConsume, CreatedAt: hour + 30, Quota: 50, PromptTokens: 40, CompletionTokens: 10},
		{UserId: 11, Username: "alice", TokenId: 5, ModelName: "gpt-a", Type: LogTypeConsume, CreatedAt: hour, Quota: 100, PromptTokens: 120, CompletionTokens: 30},
		{UserId: 11, Username: "alice", TokenId: 6, ModelName: "gpt-b", Type: LogTypeConsume, CreatedAt: hour + 180, Quota: 50, PromptTokens: 40, CompletionTokens: 10},
	}
	for i := range logs {
		if swap {
			logs[i] = swappedIselfLog(logs[i])
		}
		require.NoError(t, LOG_DB.Create(&logs[i]).Error)
	}
}

// Every entry point shows the same iSelf usage as /data/iself/self, whichever log format is stored.
func TestIselfOnlyView(t *testing.T) {
	for _, format := range []struct {
		name string
		swap bool
	}{{"legacy logs", false}, {"swapped logs", true}} {
		t.Run(format.name, func(t *testing.T) {
			resetUsageAnalyticsState(t)
			t.Cleanup(func() { clearDialectTestLogs(t); resetIselfMoveCache() })
			const hour = int64(108000)
			seedIselfViewFixture(t, hour, format.swap)
			start, end := hour, hour+3599

			// The reference: what the iSelf endpoint totals for alice.
			reference, err := GetIselfUsageAnalytics(IselfUsageParams{Start: start, End: end, UserID: 11})
			require.NoError(t, err)
			require.Len(t, reference, 1)
			assert.Equal(t, int64(3), reference[0].RequestCount)
			assert.Equal(t, int64(350), reference[0].Quota)

			t.Run("analytics", func(t *testing.T) {
				summary, err := GetUsageAnalytics(UsageAnalyticsParams{Start: start, End: end, GroupBy: UsageAnalyticsGroupSummary, UserID: 11, Iself: true})
				require.NoError(t, err)
				assert.Equal(t, reference[0].RequestCount, summary.Summary.RequestCount)
				assert.Equal(t, reference[0].Quota, summary.Summary.Quota)
				assert.Equal(t, reference[0].TokenUsed, summary.Summary.TokenUsed)

				byModel, err := GetUsageAnalytics(UsageAnalyticsParams{Start: start, End: end, GroupBy: UsageAnalyticsGroupModel, UserID: 11, Iself: true})
				require.NoError(t, err)
				require.Len(t, byModel.Rows, 1)
				assert.Equal(t, "gpt-a", *byModel.Rows[0].ModelName)

				// A model that has none is empty.
				none, err := GetUsageAnalytics(UsageAnalyticsParams{Start: start, End: end, GroupBy: UsageAnalyticsGroupModel, UserID: 11, Iself: true, ModelName: "gpt-b"})
				require.NoError(t, err)
				assert.Empty(t, none.Rows)
			})

			t.Run("hourly chart", func(t *testing.T) {
				rows, err := GetQuotaDataByUserIdFiltered(11, start, end, "", 0, true)
				require.NoError(t, err)
				require.Len(t, rows, 1)
				assert.Equal(t, hour, rows[0].CreatedAt)
				assert.Equal(t, 3, rows[0].Count)
				assert.Equal(t, 350, rows[0].Quota)
			})

			t.Run("peak tpm", func(t *testing.T) {
				points, err := GetPeakTPM(PeakTPMParams{Start: start, End: end, UserID: 11, Iself: true})
				require.NoError(t, err)
				// Minute 1 holds 100 + 200 tokens, the minute before 50.
				assert.Equal(t, []PeakTPMPoint{{Hour: hour, PeakTPM: 200}}, points)
			})

			t.Run("minute usage", func(t *testing.T) {
				points, err := GetMinuteUsage(MinuteUsageParams{Start: start, End: end, UserID: 11, Iself: true})
				require.NoError(t, err)
				assert.Equal(t, []MinuteUsagePoint{
					{ModelName: "gpt-a", CreatedAt: hour, Count: 1, Quota: 50, TokenUsed: 50},
					{ModelName: "gpt-a", CreatedAt: hour + 60, Count: 1, Quota: 100, TokenUsed: 100},
					{ModelName: "gpt-a", CreatedAt: hour + 120, Count: 1, Quota: 200, TokenUsed: 200},
				}, points)
			})

			// A user the applicant keys do not match, and a request-less range, see nothing.
			t.Run("nobody else", func(t *testing.T) {
				rows, err := GetQuotaDataByUserIdFiltered(12, start, end, "", 0, true)
				require.NoError(t, err)
				require.Len(t, rows, 1)
				assert.Equal(t, 150, rows[0].Quota)
				empty, err := GetQuotaDataByUserIdFiltered(11, start+7200, end+7200, "", 0, true)
				require.NoError(t, err)
				assert.Empty(t, empty)
				points, err := GetMinuteUsage(MinuteUsageParams{Start: start, End: end, UserID: 0, Iself: true})
				require.NoError(t, err)
				assert.Empty(t, points)
			})
		})
	}
}
