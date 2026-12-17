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
		all, err := GetQuotaDataByUserIdFiltered(11, start, end, "", 0, false, UsageKeyScopeAll)
		require.NoError(t, err)
		totals := map[string]int{}
		for _, row := range all {
			totals[row.ModelName] += row.Quota
		}
		// Key 5's request moved to bob leaves; the gateway's two for alice arrive.
		assert.Equal(t, map[string]int{"gpt-a": 400, "gpt-b": 50}, totals)

		key5, err := GetQuotaDataByUserIdFiltered(11, start, end, "", 5, false, UsageKeyScopeAll)
		require.NoError(t, err)
		require.Len(t, key5, 1)
		assert.Equal(t, 1, key5[0].Count)
		assert.Equal(t, 100, key5[0].Quota)

		key6, err := GetQuotaDataByUserIdFiltered(11, start, end, "", 6, false, UsageKeyScopeAll)
		require.NoError(t, err)
		require.Len(t, key6, 1)
		assert.Equal(t, "gpt-b", key6[0].ModelName)

		// Key and model combine; no row has both.
		none, err := GetQuotaDataByUserIdFiltered(11, start, end, "gpt-b", 5, false, UsageKeyScopeAll)
		require.NoError(t, err)
		assert.Empty(t, none)

		byModel, err := GetQuotaDataByUserIdFiltered(11, start, end, "gpt-b", 0, false, UsageKeyScopeAll)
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
}

// Business key 7 belongs to alice (11) with bob (12) as its only member. Carol (13) is
// in nobody's key. Bob also owns ordinary key 8, so his own usage must survive the
// member branch. Key 9 is a business key bob is a member of but that was deleted.
func seedProjectMemberFixture(t *testing.T, hour int64) {
	t.Helper()
	users := []User{
		{Id: 11, Username: "alice", Password: "password-a", AffCode: "aff-a", Email: "alice@example.com", Status: common.UserStatusEnabled},
		{Id: 12, Username: "bob", Password: "password-b", AffCode: "aff-b", Email: "bob@example.com", Status: common.UserStatusEnabled},
		{Id: 13, Username: "carol", Password: "password-c", AffCode: "aff-c", Email: "carol@example.com", Status: common.UserStatusEnabled},
	}
	for i := range users {
		require.NoError(t, DB.Create(&users[i]).Error)
	}
	tokens := []Token{
		{Id: 7, UserId: 11, Key: "key-7", Name: "team", Scene: common.TokenSceneBusiness, ProjectMembers: ",12,"},
		{Id: 8, UserId: 12, Key: "key-8", Name: "bob-own"},
		{Id: 9, UserId: 11, Key: "key-9", Name: "gone", Scene: common.TokenSceneBusiness, ProjectMembers: ",12,"},
	}
	for i := range tokens {
		require.NoError(t, DB.Create(&tokens[i]).Error)
	}
	require.NoError(t, DB.Delete(&Token{}, 9).Error)
	quotaRows := []QuotaData{
		{UserID: 11, Username: "alice", ModelName: "gpt-a", TokenID: 7, UseGroup: "default", CreatedAt: hour, Count: 2, Quota: 300, TokenUsed: 300},
		{UserID: 12, Username: "bob", ModelName: "gpt-b", TokenID: 8, UseGroup: "default", CreatedAt: hour, Count: 1, Quota: 70, TokenUsed: 70},
		{UserID: 11, Username: "alice", ModelName: "gpt-a", TokenID: 9, UseGroup: "default", CreatedAt: hour, Count: 1, Quota: 40, TokenUsed: 40},
	}
	for i := range quotaRows {
		require.NoError(t, DB.Create(&quotaRows[i]).Error)
	}
	logs := []Log{
		{UserId: 11, Username: "alice", TokenId: 7, TokenName: "team", ModelName: "gpt-a", Type: LogTypeConsume, CreatedAt: hour, Quota: 200, PromptTokens: 160, CompletionTokens: 40, Ip: "10.0.0.1"},
		{UserId: 11, Username: "alice", TokenId: 7, TokenName: "team", ModelName: "gpt-a", Type: LogTypeConsume, CreatedAt: hour + 60, Quota: 100, PromptTokens: 80, CompletionTokens: 20, Ip: "10.0.0.2"},
		{UserId: 12, Username: "bob", TokenId: 8, TokenName: "bob-own", ModelName: "gpt-b", Type: LogTypeConsume, CreatedAt: hour + 120, Quota: 70, PromptTokens: 50, CompletionTokens: 20, Ip: "10.0.0.3"},
	}
	for i := range logs {
		require.NoError(t, LOG_DB.Create(&logs[i]).Error)
	}
}

// A project member sees the business key's usage in every self view, because the
// gateway records it under the key's owner.
func TestProjectMemberUsageVisibility(t *testing.T) {
	resetUsageAnalyticsState(t)
	t.Cleanup(func() { clearDialectTestLogs(t) })
	const hour = int64(108000)
	seedProjectMemberFixture(t, hour)
	start, end := hour, hour+3599

	t.Run("member keys", func(t *testing.T) {
		ids, err := MemberProjectTokenIDs(12)
		require.NoError(t, err)
		// Key 8 is bob's own, key 9 is deleted.
		assert.Equal(t, []int{7}, ids)

		// The owner reaches key 7 through user_id, so it is not a member key of hers.
		ids, err = MemberProjectTokenIDs(11)
		require.NoError(t, err)
		assert.Empty(t, ids)

		ids, err = MemberProjectTokenIDs(13)
		require.NoError(t, err)
		assert.Empty(t, ids)
	})

	t.Run("chart rows", func(t *testing.T) {
		// office: only bob's own office key spends his quota; the shared business
		// key spends nobody's and he created no business key of his own.
		office, err := GetQuotaDataByUserIdFiltered(12, start, end, "", 0, false, UsageKeyScopeOffice)
		require.NoError(t, err)
		officeTotals := map[string]int{}
		for _, row := range office {
			officeTotals[row.ModelName] += row.Quota
		}
		assert.Equal(t, map[string]int{"gpt-b": 70}, officeTotals)

		// business: the shared key only (he created none of his own).
		business, err := GetQuotaDataByUserIdFiltered(12, start, end, "", 0, false, UsageKeyScopeBusiness)
		require.NoError(t, err)
		businessTotals := map[string]int{}
		for _, row := range business {
			businessTotals[row.ModelName] += row.Quota
		}
		assert.Equal(t, map[string]int{"gpt-a": 300}, businessTotals)

		// my_business: he created none, so nothing.
		mine, err := GetQuotaDataByUserIdFiltered(12, start, end, "", 0, false, UsageKeyScopeMyBusiness)
		require.NoError(t, err)
		assert.Empty(t, mine)

		// all: office + shared business; the deleted key stays out.
		rows, err := GetQuotaDataByUserIdFiltered(12, start, end, "", 0, false, UsageKeyScopeAll)
		require.NoError(t, err)
		totals := map[string]int{}
		for _, row := range rows {
			totals[row.ModelName] += row.Quota
		}
		assert.Equal(t, map[string]int{"gpt-a": 300, "gpt-b": 70}, totals)

		outsider, err := GetQuotaDataByUserIdFiltered(13, start, end, "", 0, false, UsageKeyScopeAll)
		require.NoError(t, err)
		assert.Empty(t, outsider)
	})

	t.Run("analytics", func(t *testing.T) {
		office, err := GetUsageAnalytics(UsageAnalyticsParams{Start: start, End: end, GroupBy: UsageAnalyticsGroupModel, UserID: 12, KeyScope: UsageKeyScopeOffice})
		require.NoError(t, err)
		require.Len(t, office.Rows, 1)
		assert.Equal(t, "gpt-b", *office.Rows[0].ModelName)

		byModel, err := GetUsageAnalytics(UsageAnalyticsParams{Start: start, End: end, GroupBy: UsageAnalyticsGroupModel, UserID: 12, KeyScope: UsageKeyScopeAll})
		require.NoError(t, err)
		quotas := map[string]int64{}
		for _, row := range byModel.Rows {
			quotas[*row.ModelName] = row.Quota
		}
		assert.Equal(t, map[string]int64{"gpt-a": 300, "gpt-b": 70}, quotas)

		// The shared key's data is reachable under the all scope.
		mine, err := GetUsageAnalytics(UsageAnalyticsParams{Start: start, End: end, GroupBy: UsageAnalyticsGroupSummary, UserID: 12, TokenID: 7, KeyScope: UsageKeyScopeAll})
		require.NoError(t, err)
		assert.Equal(t, int64(300), mine.Summary.Quota)

		// The key filter still refuses a key the caller has nothing to do with.
		foreign, err := GetUsageAnalytics(UsageAnalyticsParams{Start: start, End: end, GroupBy: UsageAnalyticsGroupSummary, UserID: 13, TokenID: 7, KeyScope: UsageKeyScopeAll})
		require.NoError(t, err)
		assert.Equal(t, int64(0), foreign.Summary.Quota)

		// group_by=model_channel builds its own query; it must filter the same way.
		channels, err := GetUsageAnalytics(UsageAnalyticsParams{Start: start, End: end, GroupBy: UsageAnalyticsGroupModelChannel, UserID: 12, KeyScope: UsageKeyScopeAll})
		require.NoError(t, err)
		channelQuota := int64(0)
		for _, row := range channels.Rows {
			channelQuota += row.Quota
		}
		assert.Equal(t, int64(370), channelQuota)
	})

	t.Run("flow rows", func(t *testing.T) {
		office, err := GetFlowQuotaData(start, end, "", 12, common.RoleCommonUser, UsageKeyScopeOffice)
		require.NoError(t, err)
		require.Len(t, office, 1)
		assert.Equal(t, 8, office[0].TokenID)

		rows, err := GetFlowQuotaData(start, end, "", 12, common.RoleCommonUser, UsageKeyScopeAll)
		require.NoError(t, err)
		byToken := map[int]int{}
		for _, row := range rows {
			byToken[row.TokenID] += row.Quota
		}
		assert.Equal(t, map[int]int{7: 300, 8: 70}, byToken)

		outsider, err := GetFlowQuotaData(start, end, "", 13, common.RoleCommonUser, UsageKeyScopeAll)
		require.NoError(t, err)
		assert.Empty(t, outsider)
	})

	t.Run("peak tpm", func(t *testing.T) {
		office, err := GetPeakTPM(PeakTPMParams{Start: start, End: end, UserID: 12, KeyScope: UsageKeyScopeOffice})
		require.NoError(t, err)
		// Bob's own office key's busiest minute holds 70 tokens.
		assert.Equal(t, []PeakTPMPoint{{Hour: hour, PeakTPM: 70}}, office)

		points, err := GetPeakTPM(PeakTPMParams{Start: start, End: end, UserID: 12, KeyScope: UsageKeyScopeAll})
		require.NoError(t, err)
		// The shared key's busiest minute holds 200.
		assert.Equal(t, []PeakTPMPoint{{Hour: hour, PeakTPM: 200}}, points)

		outsider, err := GetPeakTPM(PeakTPMParams{Start: start, End: end, UserID: 13, KeyScope: UsageKeyScopeAll})
		require.NoError(t, err)
		assert.Empty(t, outsider)
	})

	t.Run("call details", func(t *testing.T) {
		// Logs always cover the member keys; the shared key's rows belong to the
		// owner, so GetUserLogs blanks their IP.
		logs, total, err := GetUserLogs(12, LogFilter{StartTimestamp: start, EndTimestamp: end}, 0, 10)
		require.NoError(t, err)
		assert.Equal(t, int64(3), total)
		ips := map[string]string{}
		for _, log := range logs {
			ips[log.TokenName] = log.Ip
		}
		assert.Equal(t, map[string]string{"team": "", "bob-own": "10.0.0.3"}, ips)

		outsider, total, err := GetUserLogs(13, LogFilter{StartTimestamp: start, EndTimestamp: end}, 0, 10)
		require.NoError(t, err)
		assert.Zero(t, total)
		assert.Empty(t, outsider)
	})

	t.Run("call stats", func(t *testing.T) {
		stat, err := SumUsedQuota(LogTypeConsume, start, end, "", "", 12, false, "", 0, "", false, false, nil, "")
		require.NoError(t, err)
		assert.Equal(t, 370, stat.Quota)
		assert.Equal(t, int64(3), stat.Total)

		// An iSelf-only view is about the email's usage, so member keys stay out.
		iself, err := SumUsedQuota(LogTypeConsume, start, end, "", "", 12, true, "", 0, "", false, false, nil, "")
		require.NoError(t, err)
		assert.Zero(t, iself.Quota)

		outsider, err := SumUsedQuota(LogTypeConsume, start, end, "", "", 13, false, "", 0, "", false, false, nil, "")
		require.NoError(t, err)
		assert.Zero(t, outsider.Quota)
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
				rows, err := GetQuotaDataByUserIdFiltered(11, start, end, "", 0, true, UsageKeyScopeAll)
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

			// A user the applicant keys do not match, and a request-less range, see nothing.
			t.Run("nobody else", func(t *testing.T) {
				rows, err := GetQuotaDataByUserIdFiltered(12, start, end, "", 0, true, UsageKeyScopeAll)
				require.NoError(t, err)
				require.Len(t, rows, 1)
				assert.Equal(t, 150, rows[0].Quota)
				empty, err := GetQuotaDataByUserIdFiltered(11, start+7200, end+7200, "", 0, true, UsageKeyScopeAll)
				require.NoError(t, err)
				assert.Empty(t, empty)
				points, err := GetPeakTPM(PeakTPMParams{Start: start, End: end, UserID: 0, Iself: true})
				require.NoError(t, err)
				assert.Empty(t, points)
			})
		})
	}
}
