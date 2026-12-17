package model

import (
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An iSelf request is listed under the email prefix and keeps the forwarding
// account in iself_email; quota_data stays with the forwarding account.
func TestRecordRelayLogsListIselfRequestsUnderTheEmailPrefix(t *testing.T) {
	if common.UsingLogDatabase(common.DatabaseTypeSQLite) {
		var version string
		require.NoError(t, LOG_DB.Raw("SELECT sqlite_version()").Scan(&version).Error)
		t.Logf("SQLite %s", version)
	}
	clearDialectTestLogs(t)
	t.Cleanup(func() { clearDialectTestLogs(t) })
	previousExport, previousConsume := common.DataExportEnabled, common.LogConsumeEnabled
	common.DataExportEnabled, common.LogConsumeEnabled = true, true
	resetQuotaDataCache := func() {
		CacheQuotaDataLock.Lock()
		CacheQuotaData = make(map[string]*QuotaData)
		CacheQuotaDataLock.Unlock()
	}
	resetQuotaDataCache()
	t.Cleanup(func() {
		common.DataExportEnabled, common.LogConsumeEnabled = previousExport, previousConsume
		resetQuotaDataCache()
	})

	for _, tt := range []struct {
		name       string
		logType    int
		email      string
		username   string
		iselfEmail string
	}{
		{"consume with email and no affinity", LogTypeConsume, "Alice.Smith@example.com", "alice.smith", "iself"},
		{"error with email and no affinity", LogTypeError, "alice@example.com", "alice", "iself"},
		{"consume without email", LogTypeConsume, "", "iself", ""},
		{"error without email", LogTypeError, "", "iself", ""},
		{"consume with a value that is not an email", LogTypeConsume, "session-1234", "iself", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Set("username", "iself")
			c.Set(common.RequestIdKey, tt.name)
			common.SetContextKey(c, constant.ContextKeyIselfEmail, tt.email)
			if tt.logType == LogTypeConsume {
				RecordConsumeLog(c, 7, RecordConsumeLogParams{ModelName: tt.name, Quota: 5, PromptTokens: 2, CompletionTokens: 1})
			} else {
				RecordErrorLog(c, 7, 0, "test-model", "test-token", "upstream failed", 0, 0, false, "default", nil)
			}

			var logs []Log
			require.NoError(t, LOG_DB.Where("request_id = ?", tt.name).Find(&logs).Error)
			require.Len(t, logs, 1)
			assert.Equal(t, tt.username, logs[0].Username)
			assert.Equal(t, tt.iselfEmail, logs[0].IselfEmail)
			assert.Equal(t, 7, logs[0].UserId)
			assert.Equal(t, tt.logType, logs[0].Type)
			if tt.logType != LogTypeConsume {
				return
			}
			CacheQuotaDataLock.Lock()
			defer CacheQuotaDataLock.Unlock()
			var cached []*QuotaData
			for _, row := range CacheQuotaData {
				if row.ModelName == tt.name {
					cached = append(cached, row)
				}
			}
			require.Len(t, cached, 1)
			assert.Equal(t, "iself", cached[0].Username)
			assert.Equal(t, 7, cached[0].UserID)
		})
	}
}

// A request that asked for "auto" is marked on both the success and the error log,
// since a failed auto request is the one an administrator most wants to find.
func TestRecordRelayLogsMarksAutoRoutedRequests(t *testing.T) {
	clearDialectTestLogs(t)
	t.Cleanup(func() { clearDialectTestLogs(t) })
	previousExport, previousConsume := common.DataExportEnabled, common.LogConsumeEnabled
	common.DataExportEnabled, common.LogConsumeEnabled = false, true
	t.Cleanup(func() { common.DataExportEnabled, common.LogConsumeEnabled = previousExport, previousConsume })

	for _, tt := range []struct {
		name       string
		logType    int
		autoRouted bool
	}{
		{"consume asked for auto", LogTypeConsume, true},
		{"consume asked for the model", LogTypeConsume, false},
		{"error asked for auto", LogTypeError, true},
		{"error asked for the model", LogTypeError, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Set("username", "auto-user")
			c.Set(common.RequestIdKey, tt.name)
			if tt.autoRouted {
				common.SetContextKey(c, constant.ContextKeyAutoRouted, true)
			}
			if tt.logType == LogTypeConsume {
				RecordConsumeLog(c, 0, RecordConsumeLogParams{ModelName: "resolved-model", Quota: 5, PromptTokens: 2, CompletionTokens: 1})
			} else {
				RecordErrorLog(c, 0, 0, "resolved-model", "test-token", "upstream failed", 0, 0, false, "default", nil)
			}

			var logs []Log
			require.NoError(t, LOG_DB.Where("request_id = ?", tt.name).Find(&logs).Error)
			require.Len(t, logs, 1)
			assert.Equal(t, tt.autoRouted, logs[0].AutoRouted)
			assert.Equal(t, "resolved-model", logs[0].ModelName, "the log keeps the model the request resolved to")
		})
	}
}

// Logs of both formats are listed for the person an iSelf request was made for,
// in the user's log list, export and stat, and in the administrator's searches.
func TestIselfLogsAreListedForTheirApplicant(t *testing.T) {
	resetUsageAnalyticsState(t)
	require.NoError(t, DB.Create(&[]User{
		{Id: 40, Username: "gateway", DisplayName: "Gateway", Password: "password-g", AffCode: "aff-log-g", Status: common.UserStatusEnabled},
		{Id: 41, Username: "alice", DisplayName: "Alice", Password: "password-a", AffCode: "aff-log-a", Email: "alice@example.com", Status: common.UserStatusEnabled},
		{Id: 42, Username: "bob", DisplayName: "Bob", Password: "password-b", AffCode: "aff-log-b", Email: "bob@example.com", Status: common.UserStatusEnabled},
	}).Error)
	const now = int64(1_800_000_000)
	consume := func(requestID string, userID int, username, iselfEmail string, quota int) Log {
		return Log{RequestId: requestID, UserId: userID, Username: username, IselfEmail: iselfEmail, Type: LogTypeConsume,
			ModelName: "gpt-a", CreatedAt: now, Quota: quota, Ip: "192.0.2.1"}
	}
	require.NoError(t, LOG_DB.Create(&[]Log{
		consume("legacy-alice", 40, "gateway", "alice@example.com", 1),
		consume("swapped-alice", 40, "alice", "gateway", 2),
		consume("alice-own", 41, "alice", "", 4),
		consume("gateway-own", 40, "gateway", "", 8),
		consume("swapped-bob", 40, "bob", "gateway", 16),
	}).Error)
	requestIDs := func(logs []*Log) []string {
		ids := make([]string, 0, len(logs))
		for _, log := range logs {
			ids = append(ids, log.RequestId)
		}
		slices.Sort(ids)
		return ids
	}
	window := LogFilter{Type: LogTypeConsume, StartTimestamp: now - 1, EndTimestamp: now + 1}

	t.Run("user logs", func(t *testing.T) {
		for _, tt := range []struct {
			userID    int
			iselfOnly bool
			ids       []string
			quota     int
		}{
			{41, false, []string{"alice-own", "legacy-alice", "swapped-alice"}, 7},
			{41, true, []string{"legacy-alice", "swapped-alice"}, 3},
			// The forwarding account still sees every log recorded under it.
			{40, false, []string{"gateway-own", "legacy-alice", "swapped-alice", "swapped-bob"}, 27},
			{40, true, []string{}, 0},
			{42, false, []string{"swapped-bob"}, 16},
		} {
			filter := window
			filter.Iself = tt.iselfOnly
			logs, total, err := GetUserLogs(tt.userID, filter, 0, 20)
			require.NoError(t, err)
			assert.EqualValues(t, len(tt.ids), total)
			assert.Equal(t, tt.ids, requestIDs(logs))
			for _, log := range logs {
				assert.Equal(t, log.UserId == tt.userID, log.Ip != "", "only the recording account sees the IP of %s", log.RequestId)
			}

			var exported []*Log
			require.NoError(t, StreamUserLogs(t.Context(), tt.userID, filter, func(log *Log) error {
				exported = append(exported, log)
				return nil
			}))
			assert.Equal(t, tt.ids, requestIDs(exported))

			stat, err := SumUsedQuota(LogTypeConsume, now-1, now+1, "", "", tt.userID, tt.iselfOnly, false, "", 0, "", false, false, nil, "")
			require.NoError(t, err)
			assert.Equal(t, tt.quota, stat.Quota)
		}
	})

	t.Run("administrator searches", func(t *testing.T) {
		for _, tt := range []struct {
			name   string
			filter LogFilter
			ids    []string
		}{
			{"username lists the person", LogFilter{Username: "alice"}, []string{"alice-own", "legacy-alice", "swapped-alice"}},
			{"username pattern", LogFilter{Username: "ali%"}, []string{"alice-own", "legacy-alice", "swapped-alice"}},
			{"forwarding account by username", LogFilter{Username: "gateway"}, []string{"gateway-own"}},
			{"iSelf email", LogFilter{ISelfEmail: "Alice@example.com"}, []string{"legacy-alice", "swapped-alice"}},
			{"iSelf forwarding account", LogFilter{ISelfEmail: "gateway"}, []string{"legacy-alice", "swapped-alice", "swapped-bob"}},
		} {
			t.Run(tt.name, func(t *testing.T) {
				filter := tt.filter
				filter.Type, filter.StartTimestamp, filter.EndTimestamp = window.Type, window.StartTimestamp, window.EndTimestamp
				logs, total, err := GetAllLogs(filter, 0, 20)
				require.NoError(t, err)
				assert.EqualValues(t, len(tt.ids), total)
				assert.Equal(t, tt.ids, requestIDs(logs))
				if filter.Username == "" {
					return
				}
				stat, err := SumUsedQuota(LogTypeConsume, now-1, now+1, "", filter.Username, 0, false, false, "", 0, "", false, false, nil, "")
				require.NoError(t, err)
				sum := 0
				for _, log := range logs {
					sum += log.Quota
				}
				assert.Equal(t, sum, stat.Quota)
			})
		}
	})

	t.Run("iSelf logs show their applicant", func(t *testing.T) {
		logs, _, err := GetAllLogs(window, 0, 20)
		require.NoError(t, err)
		FillLogUsers(logs)
		names := make(map[string]string, len(logs))
		for _, log := range logs {
			names[log.RequestId] = log.UserDisplayName
		}
		assert.Equal(t, map[string]string{"legacy-alice": "Alice", "swapped-alice": "Alice", "alice-own": "Alice", "gateway-own": "Gateway", "swapped-bob": "Bob"}, names)
	})
}
