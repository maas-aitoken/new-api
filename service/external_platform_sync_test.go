package service

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadExternalPlatformConfigsDisabledByDefault(t *testing.T) {
	t.Setenv(externalPlatformsConfigEnv, "")
	configs, err := LoadExternalPlatformConfigs()
	require.NoError(t, err)
	require.Empty(t, configs)
}

func TestLoadExternalPlatformConfigsSupportsPlatformWrapper(t *testing.T) {
	t.Setenv(externalPlatformsConfigEnv, `{"platforms":[{"name":" JP ","label":"Japan","base_url":"https://example.invalid/","admin_token":"test-token","enabled":true}]}`)
	configs, err := LoadExternalPlatformConfigs()
	require.NoError(t, err)
	require.Len(t, configs, 1)
	require.Equal(t, "jp", configs[0].Name)
	require.Equal(t, "https://example.invalid", configs[0].BaseURL)
	require.Equal(t, 1, configs[0].AdminUserID)
	require.Equal(t, 180, configs[0].TimeoutSeconds)
}

func TestFetchExternalQuotaDataAsksForEachAllowedUser(t *testing.T) {
	tests := []struct {
		name            string
		honorsUsername  bool
		wantRemoteUsers []string
	}{
		{name: "remote filters by username", honorsUsername: true, wantRemoteUsers: []string{"alice", "bob"}},
		{name: "remote ignores username", honorsUsername: false, wantRemoteUsers: []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			asked := []string{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				username := r.URL.Query().Get("username")
				asked = append(asked, username)
				if !tt.honorsUsername {
					username = ""
				}
				fmt.Fprintf(w, `{"success":true,"data":[{"username":%q,"model_name":"model-a","created_at":3600,"count":2,"quota":100}]}`, username)
			}))
			defer server.Close()

			config := ExternalPlatformConfig{
				Name: "test", BaseURL: server.URL, AdminToken: "test-token", AdminUserID: 1, TimeoutSeconds: 5,
				AllowedUsers: []string{"alice@example.com", "Alice", "bob", " "},
				UserMap:      map[string]int{"alice": 11, "bob": 12},
			}
			rows, err := fetchExternalQuotaData(context.Background(), config, 0, 7200)
			require.NoError(t, err)

			assert.Equal(t, []string{"alice", "bob"}, asked)
			got := []string{}
			for _, row := range rows {
				got = append(got, row.RemoteUsername)
				assert.Equal(t, config.UserMap[row.RemoteUsername], row.LocalUserID)
				assert.Equal(t, int64(2), row.Count)
			}
			assert.Equal(t, tt.wantRemoteUsers, got)
		})
	}
}

func useExternalSyncTables(t *testing.T) {
	t.Helper()
	require.NoError(t, model.DB.AutoMigrate(&model.ExternalQuotaData{}, &model.ExternalUsageSyncState{},
		&model.ExternalPeakTPM{}, &model.ExternalChannelCapability{}, &model.ExternalFlowData{}, &model.IselfHourlyUsage{}, &model.IselfHourlyFill{}))
	clear := func() {
		for _, table := range []string{"external_quota_data", "external_usage_sync_states", "external_peak_tpm",
			"external_channel_capabilities", "external_flow_data", "iself_hourly_usage", "iself_hourly_fills"} {
			model.DB.Exec("DELETE FROM " + table)
		}
	}
	clear()
	t.Cleanup(clear)
}

func TestSyncExternalPlatformCountsOverlappingFlowOnce(t *testing.T) {
	useExternalSyncTables(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/models/capability-targets":
			fmt.Fprint(w, `{"success":true,"data":{"items":[]}}`)
		case "/api/data/flow":
			// One request per hour in the window.
			start, _ := strconv.ParseInt(r.URL.Query().Get("start_timestamp"), 10, 64)
			end, _ := strconv.ParseInt(r.URL.Query().Get("end_timestamp"), 10, 64)
			fmt.Fprintf(w, `{"success":true,"data":[{"username":"alice","model_name":"model-a","use_group":"default","count":%d}]}`, (end-start)/3600+1)
		default:
			fmt.Fprint(w, `{"success":true,"data":[]}`)
		}
	}))
	defer server.Close()

	now := time.Now().Unix()
	end := now - now%3600
	config := ExternalPlatformConfig{
		Name: "test", BaseURL: server.URL, AdminToken: "test-token", AdminUserID: 1, TimeoutSeconds: 5,
		InitialStartTimestamp: end - 7200, UserMap: map[string]int{"alice": 11},
	}
	for range 2 {
		_, _, _, err := syncExternalPlatform(context.Background(), config)
		require.NoError(t, err)
	}

	flow, err := model.GetExternalFlowData(end-7200, end+3599, 0, "test")
	require.NoError(t, err)
	require.Len(t, flow, 1)
	assert.Equal(t, 3, flow[0].Count)
	assert.Equal(t, 11, flow[0].UserID)
}

// A remote that charges at list price is charged here at its multipliers; one that sends
// list_quota_delta has charged them itself and is kept as sent. Rows stored before pricing
// existed were list price either way and get priced once.
func TestSyncExternalPlatformChargesTheMultiplierOnce(t *testing.T) {
	now := time.Now().Unix()
	hour := now - now%3600 - 3600
	stored := hour - 3*3600
	for _, tt := range []struct {
		name        string
		remoteDelta string
		quota       int64
		wantQuota   int64
		wantDelta   int64
	}{
		{"remote at list price", "", 100, 50, 50},
		{"remote charges itself", `,"list_quota_delta":60`, 40, 40, 60},
	} {
		t.Run(tt.name, func(t *testing.T) {
			useExternalSyncTables(t)
			require.NoError(t, model.DB.Create(&model.ExternalQuotaData{Platform: "test", RemoteUsername: "alice", LocalUserID: 11,
				ModelName: "model-a", CreatedAt: stored, Count: 1, Quota: 100}).Error)
			require.NoError(t, model.DB.Create(&model.ExternalFlowData{Platform: "test", RemoteUsername: "alice", LocalUserID: 11,
				RemoteChannelID: 1, ModelName: "model-a", UseGroup: "default", WindowStart: stored, WindowEnd: stored + 3599, Count: 1, Quota: 100}).Error)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/api/models/capability-targets":
					fmt.Fprint(w, `{"success":true,"data":{"items":[{"model_name":"model-a","channels":[{"id":1,"name":"channel-1","cost_multiplier":0.5}]}]}}`)
				case r.URL.Path == "/api/data/":
					fmt.Fprintf(w, `{"success":true,"data":[{"username":"alice","model_name":"model-a","created_at":%d,"count":1,"quota":%d%s}]}`, hour, tt.quota, tt.remoteDelta)
				case r.URL.Path == "/api/data/flow" && r.URL.Query().Get("start_timestamp") == strconv.FormatInt(hour, 10):
					fmt.Fprintf(w, `{"success":true,"data":[{"username":"alice","channel_id":1,"channel_name":"channel-1","model_name":"model-a","use_group":"default","count":1,"quota":%d}]}`, tt.quota)
				default:
					fmt.Fprint(w, `{"success":true,"data":[]}`)
				}
			}))
			defer server.Close()
			config := ExternalPlatformConfig{
				Name: "test", BaseURL: server.URL, AdminToken: "test-token", AdminUserID: 1, TimeoutSeconds: 5,
				InitialStartTimestamp: hour, UserMap: map[string]int{"alice": 11},
			}
			for range 2 {
				_, _, _, err := syncExternalPlatform(context.Background(), config)
				require.NoError(t, err)
			}

			var rows []model.ExternalQuotaData
			require.NoError(t, model.DB.Where("platform = ?", "test").Order("created_at").Find(&rows).Error)
			require.Len(t, rows, 2)
			assert.Equal(t, [2]int64{50, 50}, [2]int64{rows[0].Quota, rows[0].ListQuotaDelta}, "stored before pricing")
			assert.Equal(t, [2]int64{tt.wantQuota, tt.wantDelta}, [2]int64{rows[1].Quota, rows[1].ListQuotaDelta})
			flow, err := model.GetExternalFlowData(hour, hour+3599, 0, "test")
			require.NoError(t, err)
			require.Len(t, flow, 1)
			assert.EqualValues(t, tt.wantQuota, flow[0].Quota)
			assert.Equal(t, "channel-1", flow[0].ChannelName)
		})
	}
}

// createExternalTestUsers adds local accounts the remote usernames resolve to.
func createExternalTestUsers(t *testing.T, users ...model.User) {
	t.Helper()
	for i := range users {
		require.NoError(t, model.DB.Create(&users[i]).Error)
		id := users[i].Id
		t.Cleanup(func() { model.DB.Unscoped().Delete(&model.User{}, id) })
	}
}

// The forwarding account gw recorded the whole hour; its iSelf logs give alice her part, read
// once after the hour is final, while a person without an account here stays with gw.
func TestSyncExternalPlatformSplitsIselfUsage(t *testing.T) {
	useExternalSyncTables(t)
	createExternalTestUsers(t,
		model.User{Id: 501, Username: "alice", Password: "password-a", AffCode: "aff-ext-a", Email: "alice@example.com", Status: 1},
		model.User{Id: 502, Username: "gw", Password: "password-g", AffCode: "aff-ext-g", Status: 1},
	)
	now := time.Now().Unix()
	final := now - now%3600 - 2*3600
	logCalls := map[string]int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		switch r.URL.Path {
		case "/api/data/":
			assert.Equal(t, "true", query.Get("raw"))
			if query.Get("username") == "gw" {
				fmt.Fprintf(w, `{"success":true,"data":[{"user_id":7,"username":"gw","model_name":"m","created_at":%d,"count":3,"quota":300,"list_quota_delta":0,"input_tokens":150,"completion_tokens":50,"token_used":200}]}`, final)
				return
			}
			fmt.Fprint(w, `{"success":true,"data":[]}`)
		case "/api/data/flow":
			if query.Get("start_timestamp") == strconv.FormatInt(final, 10) {
				fmt.Fprint(w, `{"success":true,"data":[{"user_id":7,"username":"gw","token_id":1,"channel_id":9,"channel_name":"ch9","model_name":"m","use_group":"default","count":3,"quota":300,"list_quota_delta":0}]}`)
				return
			}
			fmt.Fprint(w, `{"success":true,"data":[]}`)
		case "/api/log/":
			assert.Equal(t, [2]string{"gw", "2"}, [2]string{query.Get("iself_email"), query.Get("type")})
			logCalls[query.Get("start_timestamp")]++
			if query.Get("start_timestamp") != strconv.FormatInt(final, 10) {
				fmt.Fprint(w, `{"success":true,"data":{"items":[],"total":0}}`)
				return
			}
			fmt.Fprintf(w, `{"success":true,"data":{"items":[`+
				`{"id":1,"user_id":7,"username":"alice","iself_email":"gw","type":2,"token_id":1,"channel":9,"group":"default","model_name":"m","quota":200,"prompt_tokens":150,"completion_tokens":50,"created_at":%d},`+
				`{"id":2,"user_id":7,"username":"nobody","iself_email":"gw","type":2,"token_id":1,"channel":9,"group":"default","model_name":"m","quota":50,"created_at":%d}`+
				`],"total":2}}`, final+10, final+20)
		case "/api/models/capability-targets":
			fmt.Fprint(w, `{"success":true,"data":{"items":[]}}`)
		default:
			fmt.Fprint(w, `{"success":true,"data":[]}`)
		}
	}))
	defer server.Close()
	config := ExternalPlatformConfig{
		Name: "test", BaseURL: server.URL, AdminToken: "test-token", AdminUserID: 1, TimeoutSeconds: 5,
		InitialStartTimestamp: final, AllowedUsers: []string{"gw", "alice"}, IselfForwarders: []string{"gw"},
	}
	for run := range 2 {
		if run == 1 {
			// Synced again from the same hour, which reuses its recorded iSelf usage.
			require.NoError(t, model.DB.Model(&model.ExternalUsageSyncState{}).Where("platform = ?", "test").Update("last_success_end", final+3600).Error)
		}
		_, _, _, err := syncExternalPlatform(context.Background(), config)
		require.NoError(t, err)

		var flows []model.ExternalFlowData
		require.NoError(t, model.DB.Where("platform = ? AND window_start = ?", "test", final).Order("local_user_id").Find(&flows).Error)
		got := make([][4]any, 0, len(flows))
		for _, row := range flows {
			got = append(got, [4]any{row.LocalUserID, row.IselfApplicant, row.Count, row.Quota})
		}
		assert.Equal(t, [][4]any{{501, "alice", int64(1), int64(200)}, {502, "", int64(2), int64(100)}}, got)
		var quota []model.ExternalQuotaData
		require.NoError(t, model.DB.Where("platform = ? AND created_at = ?", "test", final).Order("local_user_id").Find(&quota).Error)
		gotQuota := make([][3]any, 0, len(quota))
		for _, row := range quota {
			gotQuota = append(gotQuota, [3]any{row.LocalUserID, row.Quota, row.InputTokens})
		}
		assert.Equal(t, [][3]any{{501, int64(200), int64(150)}, {502, int64(100), int64(0)}}, gotQuota)
	}
	assert.Equal(t, 1, logCalls[strconv.FormatInt(final, 10)], "a final hour's iSelf logs are read once")
}

// A long gap, such as a backfill from the start of the month, is synced a few days per run, each
// saving its progress.
func TestSyncExternalPlatformCatchesUpInSteps(t *testing.T) {
	useExternalSyncTables(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/models/capability-targets" {
			fmt.Fprint(w, `{"success":true,"data":{"items":[]}}`)
			return
		}
		fmt.Fprint(w, `{"success":true,"data":[]}`)
	}))
	defer server.Close()
	now := time.Now().Unix()
	start := now - now%3600 - 100*3600
	config := ExternalPlatformConfig{Name: "test", BaseURL: server.URL, AdminToken: "test-token", AdminUserID: 1, TimeoutSeconds: 5, InitialStartTimestamp: start}
	_, _, end, err := syncExternalPlatform(context.Background(), config)
	require.NoError(t, err)
	assert.Equal(t, start+externalSyncMaxHours*3600, end)
	_, nextStart, end, err := syncExternalPlatform(context.Background(), config)
	require.NoError(t, err)
	assert.Equal(t, [2]int64{start + (externalSyncMaxHours-1)*3600, now - now%3600}, [2]int64{nextStart, end})
}

// alice's own account is synced, bob's is not: each sees the iSelf requests gw made for them,
// alice also her own, and neither the requests another forwarding account made.
func TestExternalUserLogsListOwnAndIselfRequests(t *testing.T) {
	createExternalTestUsers(t,
		model.User{Id: 511, Username: "alice", Password: "password-a", AffCode: "aff-log-a", Email: "alice@example.com", Status: 1},
		model.User{Id: 512, Username: "bob", Password: "password-b", AffCode: "aff-log-b", Email: "bob@example.com", Status: 1},
	)
	now := time.Now().Unix()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		require.Equal(t, "/api/log/", r.URL.Path)
		username := query.Get("username")
		if username == "bob" {
			assert.Equal(t, "gw", query.Get("iself_email"), "an unsynced account sees only the forwarders' requests")
		} else {
			assert.Empty(t, query.Get("iself_email"))
		}
		fmt.Fprintf(w, `{"success":true,"data":{"items":[`+
			`{"id":11,"user_id":21,"username":%[1]q,"type":2,"channel":4,"ip":"192.0.2.1","model_name":"m","quota":100,"other":"{\"list_quota_delta\":100,\"admin_info\":{\"use_channel\":[4]}}","created_at":%[2]d},`+
			`{"id":12,"user_id":7,"username":%[1]q,"iself_email":"gw","type":2,"channel":9,"ip":"192.0.2.7","model_name":"m","quota":40,"fast_mode":true,"created_at":%[2]d},`+
			`{"id":13,"user_id":8,"username":%[1]q,"iself_email":"relay","type":2,"channel":9,"model_name":"m","quota":999,"created_at":%[2]d}`+
			`],"total":3}}`, username, now-10)
	}))
	defer server.Close()
	t.Setenv(externalPlatformsConfigEnv, fmt.Sprintf(`[{"name":"jp","base_url":%q,"admin_token":"test-token","allowed_users":["alice","gw"],"iself_forwarders":["gw"]}]`, server.URL))

	logs, _, err := ListExternalUserLogs(context.Background(), ExternalUserLogQuery{Platform: "jp", UserID: 511, Page: 1, PageSize: 20})
	require.NoError(t, err)
	require.Len(t, logs, 2)
	assert.Equal(t, [5]any{511, 0, "192.0.2.1", 1, false}, [5]any{logs[0].UserId, logs[0].ChannelId, logs[0].Ip, logs[0].Id, strings.Contains(logs[0].Other, "admin_info")})
	assert.Equal(t, [4]any{0, 0, "", "gw"}, [4]any{logs[1].UserId, logs[1].ChannelId, logs[1].Ip, logs[1].IselfEmail})
	stat, err := GetExternalUserLogStat(context.Background(), ExternalUserLogQuery{Platform: "jp", UserID: 511})
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"quota": int64(140), "list_quota": int64(240), "rpm": int64(2), "tpm": int64(0), "total_count": int64(2), "fast_count": int64(1), "fast_ratio": 0.5}, stat)

	logs, _, err = ListExternalUserLogs(context.Background(), ExternalUserLogQuery{Platform: "jp", UserID: 512, Page: 1, PageSize: 20})
	require.NoError(t, err)
	require.Len(t, logs, 1)
	assert.Equal(t, "gw", logs[0].IselfEmail)
	_, _, err = ListExternalUserLogs(context.Background(), ExternalUserLogQuery{Platform: "us", UserID: 512, Page: 1, PageSize: 20})
	assert.EqualError(t, err, "Unknown platform")
}

func TestLoadExternalPlatformConfigsSkipsDisabledEntries(t *testing.T) {
	t.Setenv(externalPlatformsConfigEnv, `[{"name":"disabled","base_url":"https://example.invalid","admin_token":"test-token","enabled":false}]`)
	configs, err := LoadExternalPlatformConfigs()
	require.NoError(t, err)
	require.Empty(t, configs)
}
