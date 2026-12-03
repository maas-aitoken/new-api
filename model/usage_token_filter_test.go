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
		all, err := GetQuotaDataByUserIdFiltered(11, start, end, "", 0)
		require.NoError(t, err)
		totals := map[string]int{}
		for _, row := range all {
			totals[row.ModelName] += row.Quota
		}
		// Key 5's request moved to bob leaves; the gateway's two for alice arrive.
		assert.Equal(t, map[string]int{"gpt-a": 400, "gpt-b": 50}, totals)

		key5, err := GetQuotaDataByUserIdFiltered(11, start, end, "", 5)
		require.NoError(t, err)
		require.Len(t, key5, 1)
		assert.Equal(t, 1, key5[0].Count)
		assert.Equal(t, 100, key5[0].Quota)

		key6, err := GetQuotaDataByUserIdFiltered(11, start, end, "", 6)
		require.NoError(t, err)
		require.Len(t, key6, 1)
		assert.Equal(t, "gpt-b", key6[0].ModelName)

		// Key and model combine; no row has both.
		none, err := GetQuotaDataByUserIdFiltered(11, start, end, "gpt-b", 5)
		require.NoError(t, err)
		assert.Empty(t, none)

		byModel, err := GetQuotaDataByUserIdFiltered(11, start, end, "gpt-b", 0)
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
