package controller

import (
	"cmp"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type usageAnalyticsResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
	Data    struct {
		Summary *model.UsageAnalyticsSummary `json:"summary"`
		Rows    []map[string]any             `json:"rows"`
	} `json:"data"`
}

func setupUsageAnalyticsControllerTestDB(t *testing.T) {
	t.Helper()
	db := setupModelListControllerTestDB(t)
	// Tokens: self usage includes the business keys the user takes part in as a member.
	require.NoError(t, db.AutoMigrate(&model.QuotaData{}, &model.Log{}, &model.UserDataScope{}, &model.UserDataScopeOrg{}, &model.UserQuotaManagerUser{}, &model.UserQuotaManagerOrg{}, &model.UserFinanceExporter{}, &model.Token{}))
	rows := []model.QuotaData{
		{UserID: 1, Username: "alice", ModelName: "gpt-a", CreatedAt: 3600, Count: 2, Quota: 100, TokenUsed: 40, LastCalledAt: 3601},
		{UserID: 2, Username: "bob", ModelName: "gpt-b", CreatedAt: 3600, Count: 5, Quota: 300, TokenUsed: 90, LastCalledAt: 3602},
	}
	for i := range rows {
		require.NoError(t, model.DB.Create(&rows[i]).Error)
	}
}

type apiStatusResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
}

func serveUsageAnalytics[T any](t *testing.T, handler gin.HandlerFunc, userID int, target string) T {
	t.Helper()
	return serveUsageAnalyticsAs[T](t, handler, userID, common.RoleAdminUser, target)
}

func serveUsageAnalyticsAs[T any](t *testing.T, handler gin.HandlerFunc, userID, role int, target string) T {
	t.Helper()
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	if userID > 0 {
		ctx.Set("id", userID)
		ctx.Set("role", role)
	}
	ctx.Request = httptest.NewRequest(http.MethodGet, target, nil)
	handler(ctx)
	require.Equal(t, http.StatusOK, recorder.Code)
	var payload T
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &payload))
	return payload
}

func TestUsageAnalyticsEndpointsValidateParams(t *testing.T) {
	setupUsageAnalyticsControllerTestDB(t)
	const day = 86400

	tests := []struct {
		name    string
		handler gin.HandlerFunc
		target  string
		success bool
		message string
		// Zero means an administrator.
		role int
	}{
		{name: "admin accepts 92 days", handler: GetUsageAnalytics,
			target: fmt.Sprintf("/api/data/analytics?start_timestamp=1&end_timestamp=%d&group_by=summary", 1+92*day), success: true},
		{name: "admin rejects more than 92 days", handler: GetUsageAnalytics,
			target: fmt.Sprintf("/api/data/analytics?start_timestamp=1&end_timestamp=%d&group_by=summary", 2+92*day), message: "time range cannot exceed 92 days"},
		{name: "manager accepts 31 days minus one second", handler: GetUsageAnalytics, role: common.RoleCommonUser,
			target: fmt.Sprintf("/api/data/analytics?start_timestamp=1&end_timestamp=%d&group_by=summary", 31*day), success: true},
		{name: "manager rejects more than 31 days", handler: GetUsageAnalytics, role: common.RoleCommonUser,
			target: fmt.Sprintf("/api/data/analytics?start_timestamp=1&end_timestamp=%d&group_by=summary", 2+31*day), message: "time range cannot exceed 31 days"},
		{name: "manager peak tpm rejects more than 31 days", handler: GetPeakTPM, role: common.RoleCommonUser,
			target: fmt.Sprintf("/api/data/peak-tpm?start_timestamp=1&end_timestamp=%d", 2+31*day), message: "time range cannot exceed 31 days"},
		{name: "admin rejects unknown group_by", handler: GetUsageAnalytics,
			target: "/api/data/analytics?start_timestamp=1&end_timestamp=7200&group_by=channel", message: "invalid group_by"},
		{name: "admin accepts organization group_by with a filter", handler: GetUsageAnalytics,
			target: "/api/data/analytics?start_timestamp=1&end_timestamp=7200&group_by=team&business_unit=BU-A", success: true},
		{name: "self rejects organization group_by", handler: GetSelfUsageAnalytics,
			target: "/api/data/analytics/self?start_timestamp=1&end_timestamp=7200&group_by=department", message: "invalid group_by"},
		{name: "user trend accepts organization dimensions", handler: GetQuotaDatesByUser,
			target: "/api/data/users?start_timestamp=1&end_timestamp=7200&dimension=department&team=Web", success: true},
		{name: "user trend rejects unknown dimensions", handler: GetQuotaDatesByUser,
			target: "/api/data/users?start_timestamp=1&end_timestamp=7200&dimension=model", message: "invalid dimension"},
		{name: "org options", handler: GetUsageOrgOptions, target: "/api/data/org-options", success: true},
		{name: "admin requires group_by", handler: GetUsageAnalytics,
			target: "/api/data/analytics?start_timestamp=1&end_timestamp=7200", message: "invalid group_by"},
		{name: "admin rejects end equal to start", handler: GetUsageAnalytics,
			target: "/api/data/analytics?start_timestamp=3600&end_timestamp=3600&group_by=summary", message: "invalid end_timestamp"},
		{name: "admin rejects missing start", handler: GetUsageAnalytics,
			target: "/api/data/analytics?end_timestamp=3600&group_by=summary", message: "invalid start_timestamp"},
		{name: "self accepts 31 days minus one second", handler: GetSelfUsageAnalytics,
			target: fmt.Sprintf("/api/data/analytics/self?start_timestamp=1&end_timestamp=%d&group_by=summary", 31*day), success: true},
		{name: "self rejects more than 31 days", handler: GetSelfUsageAnalytics,
			target: fmt.Sprintf("/api/data/analytics/self?start_timestamp=1&end_timestamp=%d&group_by=summary", 2+31*day), message: "time range cannot exceed 31 days"},
		{name: "self accepts the export groupings", handler: GetSelfUsageAnalytics,
			target: "/api/data/analytics/self?start_timestamp=1&end_timestamp=7200&group_by=model_channel", success: true},
		{name: "peak tpm accepts 92 days", handler: GetPeakTPM,
			target: fmt.Sprintf("/api/data/peak-tpm?start_timestamp=1&end_timestamp=%d", 1+92*day), success: true},
		{name: "peak tpm rejects more than 92 days", handler: GetPeakTPM,
			target: fmt.Sprintf("/api/data/peak-tpm?start_timestamp=1&end_timestamp=%d", 2+92*day), message: "time range cannot exceed 92 days"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			role := tt.role
			if role == 0 {
				role = common.RoleAdminUser
			}
			payload := serveUsageAnalyticsAs[apiStatusResponse](t, tt.handler, 1, role, tt.target)
			assert.Equal(t, tt.success, payload.Success)
			assert.Equal(t, tt.message, payload.Message)
		})
	}
}

func TestUsageAnalyticsHonoursManagedPeople(t *testing.T) {
	setupUsageAnalyticsControllerTestDB(t)
	require.NoError(t, model.DB.Create(&[]model.User{
		{Id: 1, Username: "alice", Password: "password-a", AffCode: "aff-a", Status: common.UserStatusEnabled, SecondaryOrganization: "BU-A"},
		{Id: 2, Username: "bob", Password: "password-b", AffCode: "aff-b", Status: common.UserStatusEnabled},
		{Id: 3, Username: "carol", Password: "password-c", AffCode: "aff-c", Status: common.UserStatusEnabled, SecondaryOrganization: "BU-C"},
	}).Error)
	require.NoError(t, model.DB.Create(&model.QuotaData{UserID: 3, Username: "carol", ModelName: "gpt-c", CreatedAt: 3600,
		Count: 7, Quota: 700, TokenUsed: 70, LastCalledAt: 3603}).Error)
	_, _, err := model.ReplaceUserDataScope(1, []int{2}, nil, 99)
	require.NoError(t, err)
	const byUser = "/api/data/analytics?start_timestamp=1&end_timestamp=7200&group_by=user"
	usernames := func(payload usageAnalyticsResponse) []string {
		require.True(t, payload.Success, payload.Message)
		names := make([]string, 0, len(payload.Data.Rows))
		for _, row := range payload.Data.Rows {
			names = append(names, row["username"].(string))
		}
		return names
	}

	assert.Equal(t, []string{"bob", "alice"},
		usernames(serveUsageAnalyticsAs[usageAnalyticsResponse](t, GetUsageAnalytics, 1, common.RoleCommonUser, byUser)))
	assert.Equal(t, []string{"carol"},
		usernames(serveUsageAnalyticsAs[usageAnalyticsResponse](t, GetUsageAnalytics, 3, common.RoleCommonUser, byUser)))
	assert.Equal(t, []string{"carol", "bob", "alice"},
		usernames(serveUsageAnalyticsAs[usageAnalyticsResponse](t, GetUsageAnalytics, 3, common.RoleAdminUser, byUser)))
	// The user filter cannot reach outside the scope.
	require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", 2).Updates(map[string]any{"display_name": "鲍勃", "email": "bob@example.com"}).Error)
	require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", 3).Update("email", "carol@example.com").Error)
	assert.Empty(t, usernames(serveUsageAnalyticsAs[usageAnalyticsResponse](t, GetUsageAnalytics, 1, common.RoleCommonUser, byUser+"&username=carol")))
	assert.Equal(t, []string{"bob"},
		usernames(serveUsageAnalyticsAs[usageAnalyticsResponse](t, GetUsageAnalytics, 1, common.RoleCommonUser, byUser+"&username=EXAMPLE.com")))
	assert.Equal(t, []string{"bob"},
		usernames(serveUsageAnalyticsAs[usageAnalyticsResponse](t, GetUsageAnalytics, 1, common.RoleCommonUser, byUser+"&username=%E9%B2%8D")))
	assert.Equal(t, []string{"carol", "bob"},
		usernames(serveUsageAnalyticsAs[usageAnalyticsResponse](t, GetUsageAnalytics, 3, common.RoleAdminUser, byUser+"&username=example")))

	type scopeResponse struct {
		Success bool `json:"success"`
		Data    struct {
			AllUsers  bool `json:"all_users"`
			UserCount int  `json:"user_count"`
		} `json:"data"`
	}
	for _, tt := range []struct {
		userID, role, count int
		all                 bool
	}{
		{userID: 1, role: common.RoleCommonUser, count: 2},
		{userID: 3, role: common.RoleCommonUser, count: 1},
		{userID: 3, role: common.RoleAdminUser, all: true},
	} {
		scope := serveUsageAnalyticsAs[scopeResponse](t, GetUsageDataScope, tt.userID, tt.role, "/api/data/scope")
		require.True(t, scope.Success)
		assert.Equal(t, tt.all, scope.Data.AllUsers)
		assert.Equal(t, tt.count, scope.Data.UserCount)
	}

	type orgOptionsResponse struct {
		Success bool                   `json:"success"`
		Data    []model.UsageOrgOption `json:"data"`
	}
	// Managed people's departments and alice's own; not carol's.
	options := serveUsageAnalyticsAs[orgOptionsResponse](t, GetUsageOrgOptions, 1, common.RoleCommonUser, "/api/data/org-options")
	require.True(t, options.Success)
	assert.Equal(t, []model.UsageOrgOption{{}, {BusinessUnit: "BU-A"}}, options.Data)
}

// A department head sees their department until the sync drops is_charge.
func TestUsageAnalyticsIncludesDepartmentOfHead(t *testing.T) {
	setupUsageAnalyticsControllerTestDB(t)
	require.NoError(t, model.DB.Create(&[]model.User{
		{Id: 1, Username: "alice", Email: "alice@example.com", Password: "password-a", AffCode: "aff-a", Status: common.UserStatusEnabled, HoidcId: "1",
			OrgStr: "BU/Ops", SecondaryOrganization: "BU", TertiaryOrganization: "Ops", IsCharge: 1},
		{Id: 2, Username: "bob", Password: "password-b", AffCode: "aff-b", Status: common.UserStatusEnabled,
			OrgStr: "BU/Ops/Infra", SecondaryOrganization: "BU", TertiaryOrganization: "Ops"},
		{Id: 3, Username: "carol", Password: "password-c", AffCode: "aff-c", Status: common.UserStatusEnabled,
			OrgStr: "BU/Sales", SecondaryOrganization: "BU", TertiaryOrganization: "Sales"},
		{Id: 4, Username: "dave", Password: "password-d", AffCode: "aff-d", Status: common.UserStatusEnabled,
			OrgStr: "BU/Sales", SecondaryOrganization: "BU", TertiaryOrganization: "Sales"},
	}).Error)
	require.NoError(t, model.DB.Create(&[]model.QuotaData{
		{UserID: 3, Username: "carol", ModelName: "gpt-c", CreatedAt: 3600, Count: 7, Quota: 700, TokenUsed: 70, LastCalledAt: 3603},
		{UserID: 4, Username: "dave", ModelName: "gpt-d", CreatedAt: 3600, Count: 1, Quota: 50, TokenUsed: 10, LastCalledAt: 3604},
	}).Error)
	_, _, err := model.ReplaceUserDataScope(1, []int{4}, nil, 99)
	require.NoError(t, err)

	payload := serveUsageAnalyticsAs[usageAnalyticsResponse](t, GetUsageAnalytics, 1, common.RoleCommonUser,
		"/api/data/analytics?start_timestamp=1&end_timestamp=7200&group_by=user")
	require.True(t, payload.Success, payload.Message)
	usernames := make([]string, 0, len(payload.Data.Rows))
	for _, row := range payload.Data.Rows {
		usernames = append(usernames, row["username"].(string))
	}
	assert.Equal(t, []string{"bob", "alice", "dave"}, usernames)

	type scopeResponse struct {
		Success bool `json:"success"`
		Data    struct {
			UserCount           int     `json:"user_count"`
			DefaultBusinessUnit *string `json:"default_business_unit"`
			DefaultDepartment   *string `json:"default_department"`
		} `json:"data"`
	}
	scope := serveUsageAnalyticsAs[scopeResponse](t, GetUsageDataScope, 1, common.RoleCommonUser, "/api/data/scope")
	require.True(t, scope.Success)
	assert.Equal(t, 3, scope.Data.UserCount)
	require.NotNil(t, scope.Data.DefaultBusinessUnit)
	assert.Equal(t, "BU", *scope.Data.DefaultBusinessUnit)
	assert.Nil(t, scope.Data.DefaultDepartment)

	// Login keeps is_charge; the sync writing 0 revokes it.
	_, err = service.ProvisionSsoUser("1", "alice@example.com", "Alice", "", "BU/Ops", "", "", 0, 0, 0, 0, 0, nil, false)
	require.NoError(t, err)
	scope = serveUsageAnalyticsAs[scopeResponse](t, GetUsageDataScope, 1, common.RoleCommonUser, "/api/data/scope")
	assert.Equal(t, 3, scope.Data.UserCount)
	notInCharge := 0
	_, err = service.ProvisionSsoUser("1", "alice@example.com", "Alice", "", "BU/Ops", "", "", 0, 0, 0, 0, 0, &notInCharge, false)
	require.NoError(t, err)
	scope = serveUsageAnalyticsAs[scopeResponse](t, GetUsageDataScope, 1, common.RoleCommonUser, "/api/data/scope")
	assert.Equal(t, 2, scope.Data.UserCount, "alice and the configured dave remain")
	require.NotNil(t, scope.Data.DefaultDepartment, "only dave's department is left")
	assert.Equal(t, "Sales", *scope.Data.DefaultDepartment)
}

func TestGetUsagePlatformsListsOnlyPlatformsWithVisibleUsage(t *testing.T) {
	setupUsageAnalyticsControllerTestDB(t)
	require.NoError(t, model.DB.AutoMigrate(&model.ExternalQuotaData{}))
	t.Setenv("EXTERNAL_PLATFORMS_CONFIG", `[{"name":"jp","label":"JP","base_url":"https://jp.example.internal","admin_token":"test-only"},`+
		`{"name":"us","label":"US","base_url":"https://us.example.internal","admin_token":"test-only"}]`)
	require.NoError(t, model.DB.Create(&model.ExternalQuotaData{Platform: "jp", LocalUserID: 2, RemoteUsername: "bob",
		ModelName: "gpt-a", CreatedAt: 3600, Count: 1, Quota: 10}).Error)
	type platformsResponse struct {
		Success bool `json:"success"`
		Data    []struct {
			Value string `json:"value"`
		} `json:"data"`
	}
	values := func(userID, role int) []string {
		payload := serveUsageAnalyticsAs[platformsResponse](t, GetUsagePlatforms, userID, role, "/api/data/platforms")
		require.True(t, payload.Success)
		names := make([]string, 0, len(payload.Data))
		for _, item := range payload.Data {
			names = append(names, item.Value)
		}
		return names
	}

	assert.Equal(t, []string{"local", "jp", "us"}, values(1, common.RoleAdminUser))
	assert.Equal(t, []string{"local", "jp"}, values(2, common.RoleCommonUser))
	assert.Equal(t, []string{"local"}, values(1, common.RoleCommonUser))
}

func TestGetSelfUsageAnalyticsForcesCaller(t *testing.T) {
	setupUsageAnalyticsControllerTestDB(t)

	summary := serveUsageAnalytics[usageAnalyticsResponse](t, GetSelfUsageAnalytics, 1,
		"/api/data/analytics/self?start_timestamp=1&end_timestamp=7200&group_by=summary&username=bob")
	require.True(t, summary.Success, summary.Message)
	require.NotNil(t, summary.Data.Summary)
	assert.Equal(t, int64(2), summary.Data.Summary.RequestCount)
	assert.Equal(t, int64(100), summary.Data.Summary.Quota)
	assert.Equal(t, int64(1), summary.Data.Summary.ActiveUsers)

	byModel := serveUsageAnalytics[usageAnalyticsResponse](t, GetSelfUsageAnalytics, 1,
		"/api/data/analytics/self?start_timestamp=1&end_timestamp=7200&group_by=model")
	require.True(t, byModel.Success, byModel.Message)
	assert.Nil(t, byModel.Data.Summary)
	require.Len(t, byModel.Data.Rows, 1)
	assert.Equal(t, "gpt-a", byModel.Data.Rows[0]["model_name"])

	unauthenticated := serveUsageAnalytics[apiStatusResponse](t, GetSelfUsageAnalytics, 0,
		"/api/data/analytics/self?start_timestamp=1&end_timestamp=7200&group_by=summary")
	assert.False(t, unauthenticated.Success)
}

func TestGetUsageDataScopeRespectsAdminAccessTokenGrant(t *testing.T) {
	setupUsageAnalyticsControllerTestDB(t)
	for _, test := range []struct {
		scopes []string
		all    bool
	}{
		{scopes: []string{"usage:read"}},
		{scopes: []string{"usage_all:read"}, all: true},
	} {
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Set("id", 1)
		ctx.Set("role", common.RoleAdminUser)
		ctx.Set("use_access_token", true)
		ctx.Set("access_token_scopes", test.scopes)
		ctx.Request = httptest.NewRequest(http.MethodGet, "/api/data/scope", nil)
		GetUsageDataScope(ctx)
		assert.Equal(t, http.StatusOK, recorder.Code)
		assert.Contains(t, recorder.Body.String(), fmt.Sprintf("\"all_users\":%t", test.all))
	}
}

func TestGetUsageAnalyticsOmitsDimensionsOutsideGrouping(t *testing.T) {
	setupUsageAnalyticsControllerTestDB(t)
	// The user filter resolves accounts, so bob needs one.
	require.NoError(t, model.DB.Create(&model.User{Id: 2, Username: "bob", Password: "password-b", AffCode: "aff-b", Status: common.UserStatusEnabled}).Error)

	payload := serveUsageAnalytics[usageAnalyticsResponse](t, GetUsageAnalytics, 1,
		"/api/data/analytics?start_timestamp=1&end_timestamp=7200&group_by=user&username=bob")
	require.True(t, payload.Success, payload.Message)
	assert.Nil(t, payload.Data.Summary)
	require.Len(t, payload.Data.Rows, 1)
	row := payload.Data.Rows[0]
	assert.Equal(t, "bob", row["username"])
	assert.Equal(t, float64(2), row["user_id"])
	assert.Equal(t, "", row["display_name"])
	assert.Equal(t, float64(5), row["request_count"])
	// Unassigned users still carry the organization fields, as empty strings.
	assert.Equal(t, "", row["business_unit"])
	assert.Equal(t, "", row["department"])
	assert.Equal(t, "", row["team"])
	assert.NotContains(t, row, "model_name")
	assert.NotContains(t, row, "channel_id")
	assert.NotContains(t, row, "channel_name")
	assert.NotContains(t, row, "user_count")
}

func TestGetPeakTPMReturnsEmptyListWithoutTraffic(t *testing.T) {
	setupUsageAnalyticsControllerTestDB(t)

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Set("id", 1)
	ctx.Set("role", common.RoleAdminUser)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/api/data/peak-tpm?start_timestamp=1&end_timestamp=7200", nil)
	GetPeakTPM(ctx)

	require.Equal(t, http.StatusOK, recorder.Code)
	assert.JSONEq(t, `{"success":true,"message":"","data":[]}`, recorder.Body.String())
}

func TestSelfUsageAnalyticsFiltersByToken(t *testing.T) {
	setupUsageAnalyticsControllerTestDB(t)
	require.NoError(t, model.DB.Create(&[]model.QuotaData{
		{UserID: 1, Username: "alice", ModelName: "gpt-a", TokenID: 5, CreatedAt: 3600, Count: 3, Quota: 30, TokenUsed: 3},
		{UserID: 1, Username: "alice", ModelName: "gpt-a", TokenID: 6, CreatedAt: 3600, Count: 4, Quota: 40, TokenUsed: 4},
	}).Error)

	summary := func(query string) *model.UsageAnalyticsSummary {
		payload := serveUsageAnalytics[usageAnalyticsResponse](t, GetSelfUsageAnalytics, 1,
			"/api/data/analytics/self?start_timestamp=1&end_timestamp=7200&group_by=summary"+query)
		require.True(t, payload.Success, payload.Message)
		return payload.Data.Summary
	}
	assert.Equal(t, int64(9), summary("").RequestCount)
	assert.Equal(t, int64(3), summary("&token_id=5").RequestCount)
	// A malformed id means every key.
	assert.Equal(t, int64(9), summary("&token_id=abc").RequestCount)
	assert.Equal(t, int64(9), summary("&token_id=-1").RequestCount)
}

func TestExternalPeakTPMRejectsPersonalViews(t *testing.T) {
	setupUsageAnalyticsControllerTestDB(t)
	for _, test := range []struct {
		path    string
		handler gin.HandlerFunc
	}{
		{"/api/data/peak-tpm?start_timestamp=1&end_timestamp=7200&platform=jp", GetPeakTPM},
		{"/api/data/peak-tpm/self?start_timestamp=1&end_timestamp=7200&platform=jp", GetSelfPeakTPM},
	} {
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Set("id", 1)
		ctx.Set("role", common.RoleCommonUser)
		ctx.Request = httptest.NewRequest(http.MethodGet, test.path, nil)
		test.handler(ctx)
		assert.Equal(t, http.StatusNotFound, recorder.Code)
	}
}

func TestGetKeyUsageAPI(t *testing.T) {
	setupUsageAnalyticsControllerTestDB(t)
	require.NoError(t, i18n.Init())
	general := operation_setting.GetGeneralSetting()
	old := general.QuotaDisplayType
	general.QuotaDisplayType = operation_setting.QuotaDisplayTypeTokens
	t.Cleanup(func() { general.QuotaDisplayType = old })
	require.NoError(t, model.DB.Create(&[]model.Token{
		{Id: 7, UserId: 1, Name: "App A", Key: "private-test-key"},
		{Id: 8, UserId: 2, Name: "App A", Key: "other-test-key"},
		{Id: 9, UserId: 1, Name: "app a", Key: "lowercase"},
		{Id: 10, UserId: 1, Name: "shared", Key: "first"},
		{Id: 11, UserId: 1, Name: "shared", Key: "second"},
	}).Error)
	require.NoError(t, model.DB.Create(&model.Channel{Id: 3, Name: "alpha", Key: "private-channel"}).Error)
	for _, row := range []struct {
		ts             int64
		channel, quota int
		name, other    string
	}{
		{10, 3, 50, "a", `{"cost_multiplier":0.5,"list_quota_delta":50,"usage_semantic":"anthropic","cache_tokens":5,"cache_creation_tokens":2}`},
		{11, 3, 25, "a", `{"cost_multiplier":0.5}`},
		{12, 3, 80, "a", `{"cost_multiplier":0.8}`},
		{13, 3, 50, "a", `{"cost_multiplier":0.5}`},
		{14, 4, 100, "a", ""},
		{15, 4, 20, "b", `{"cost_multiplier":0.2}`},
		{16, 4, 99, "b", ""},
	} {
		require.NoError(t, model.DB.Create(&model.Log{UserId: 1, TokenId: 7, ChannelId: row.channel, ModelName: row.name, CreatedAt: row.ts, Type: model.LogTypeConsume, PromptTokens: 10, CompletionTokens: 3, Quota: row.quota, Other: row.other}).Error)
	}
	require.NoError(t, model.DB.Create(&[]model.Log{
		{UserId: 2, TokenId: 7, Type: model.LogTypeConsume, CreatedAt: 12, Quota: 200},
		{UserId: 1, TokenId: 8, Type: model.LogTypeConsume, CreatedAt: 12, Quota: 200},
		{UserId: 1, TokenId: 7, Type: model.LogTypeError, CreatedAt: 12, Quota: 200},
	}).Error)
	serve := func(id int, query string, status int) map[string]any {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Set("id", id)
		c.Request = httptest.NewRequest(http.MethodGet, "/api/usage/key?"+query, nil)
		GetKeyUsageAPI(c)
		require.Equal(t, status, recorder.Code, recorder.Body.String())
		assert.NotContains(t, recorder.Body.String(), "private-")
		var result map[string]any
		require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &result))
		return result
	}
	const q = "token_id=7&start_timestamp=10&end_timestamp=15"
	serve(0, q, 401)
	assert.Equal(t, serve(2, q+"&user_id=1", 404), serve(2, "token_id=99&start_timestamp=10&end_timestamp=15", 404))
	serve(1, "token_id=0", 400)
	serve(1, "token_id=7&start_timestamp=1&end_timestamp=6000000", 400)
	data := serve(1, q, 200)["data"].(map[string]any)
	const window = "&start_timestamp=10&end_timestamp=15"
	assert.Equal(t, data, serve(1, "token_name=App%20A"+window, 200)["data"])
	assert.Equal(t, float64(7), data["token_id"])
	assert.Equal(t, "App A", data["token_name"])
	serve(1, "token_name=shared"+window, 409)
	serve(1, "token_id=10"+window, 200)
	serve(2, "token_name=shared"+window, 404)
	serve(1, "token_name=App%25"+window, 404)
	serve(1, "token_name=+"+window, 400)
	serve(1, "token_name=App+A&"+q, 400)
	serve(1, "token_id=9&"+q, 400)
	summary := data["summary"].(map[string]any)
	assert.Equal(t, float64(6), summary["request_count"])
	assert.Equal(t, float64(85), summary["total_tokens"])
	assert.Equal(t, float64(325), summary["amount"])
	assert.Equal(t, float64(550), summary["list_amount"])
	assert.Equal(t, 0.59090909, summary["discount_rate"])
	channels := data["channels"].([]any)
	require.Len(t, channels, 2)
	first := channels[0].(map[string]any)
	assert.Equal(t, "alpha", first["channel_name"])
	assert.Equal(t, true, first["discount_changed"])
	assert.Equal(t, float64(205), first["amount"])
	assert.Equal(t, float64(350), first["list_amount"])
	periods := first["discount_periods"].([]any)
	require.Len(t, periods, 3)
	for i, rate := range []float64{0.5, 0.8, 0.5} {
		assert.Equal(t, rate, periods[i].(map[string]any)["cost_multiplier"])
	}
	assert.Equal(t, float64(11), periods[0].(map[string]any)["last_request_at"])
	assert.Equal(t, false, channels[1].(map[string]any)["discount_changed"])
	empty := serve(1, "token_id=7&start_timestamp=20&end_timestamp=30", 200)["data"].(map[string]any)
	assert.Equal(t, []any{}, empty["channels"])
	assert.Nil(t, empty["summary"].(map[string]any)["discount_rate"])
}

// The usage API returns the page's figures in the display currency, across platforms, within the
// caller's scope.
func TestGetUsageAPIAnalytics(t *testing.T) {
	setupUsageAnalyticsControllerTestDB(t)
	require.NoError(t, model.DB.AutoMigrate(&model.ExternalQuotaData{}))
	general := operation_setting.GetGeneralSetting()
	previousDisplay, previousRate := general.QuotaDisplayType, operation_setting.USDExchangeRate
	general.QuotaDisplayType, operation_setting.USDExchangeRate = operation_setting.QuotaDisplayTypeCNY, 7.3
	t.Cleanup(func() { general.QuotaDisplayType, operation_setting.USDExchangeRate = previousDisplay, previousRate })
	t.Setenv("EXTERNAL_PLATFORMS_CONFIG", `[{"name":"jp","label":"maas-jp","base_url":"https://jp.example.internal","admin_token":"test-only"}]`)
	// Scripts get the errors in DEFAULT_LANGUAGE when they state no language.
	require.NoError(t, i18n.Init())
	previousLanguage := common.DefaultLanguage
	common.DefaultLanguage = "zh-CN"
	t.Cleanup(func() { common.DefaultLanguage = previousLanguage })

	require.NoError(t, model.DB.Create(&[]model.User{
		{Id: 1, Username: "alice", Password: "password-a", AffCode: "aff-a", Status: common.UserStatusEnabled,
			SecondaryOrganization: "BU-A", TertiaryOrganization: "Ops"},
		{Id: 2, Username: "bob", Password: "password-b", AffCode: "aff-b", Status: common.UserStatusEnabled,
			SecondaryOrganization: "BU-A", TertiaryOrganization: "Ops"},
		{Id: 3, Username: "carol", Email: "carol@example.com", Password: "password-c", AffCode: "aff-c", Status: common.UserStatusEnabled,
			SecondaryOrganization: "BU-B", TertiaryOrganization: "Sales"},
		{Id: 4, Username: "dave", Password: "password-d", AffCode: "aff-d", Status: common.UserStatusEnabled},
	}).Error)
	// bob: 300 at half the list price here (5 requests, one interrupted, one failed), 50 on jp.
	require.NoError(t, model.DB.Model(&model.QuotaData{}).Where("user_id = ?", 2).Updates(map[string]any{
		"list_quota_delta": 300, "tracked_count": 4, "stream_error_count": 1, "failed_count": 1}).Error)
	require.NoError(t, model.DB.Create(&[]model.ExternalQuotaData{
		{Platform: "jp", LocalUserID: 2, RemoteUsername: "bob", ModelName: "gpt-a", CreatedAt: 3600, Count: 1, Quota: 50, TokenUsed: 10},
		{Platform: "jp", LocalUserID: 3, RemoteUsername: "carol", ModelName: "gpt-c", CreatedAt: 3600, Count: 4, Quota: 1000, TokenUsed: 20},
	}).Error)
	_, _, err := model.ReplaceUserDataScope(1, []int{2}, nil, 99)
	require.NoError(t, err)

	type call struct {
		userID, role int
		// Non-nil serves the request as an access token with these permissions.
		scopes []string
		query  string
	}
	serve := func(t *testing.T, request call) (int, map[string]any) {
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Set("id", request.userID)
		ctx.Set("role", request.role)
		if request.scopes != nil {
			ctx.Set("use_access_token", true)
			ctx.Set("access_token_scopes", request.scopes)
		}
		// 100 minutes unless the query comes first with its own range.
		ctx.Request = httptest.NewRequest(http.MethodGet, "/api/usage/analytics?"+request.query+"&start_timestamp=1&end_timestamp=6001", nil)
		GetUsageAPIAnalytics(ctx)
		var payload map[string]any
		require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &payload))
		return recorder.Code, payload
	}

	type usageAPIResponse struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
		Data    struct {
			Currency string           `json:"currency"`
			Summary  map[string]any   `json:"summary"`
			Models   []map[string]any `json:"models"`
			Users    []map[string]any `json:"users"`
		} `json:"data"`
	}
	decode := func(t *testing.T, payload map[string]any) usageAPIResponse {
		raw, err := common.Marshal(payload)
		require.NoError(t, err)
		var response usageAPIResponse
		require.NoError(t, common.Unmarshal(raw, &response))
		return response
	}
	emails := func(users []map[string]any) []any {
		list := []any{}
		for _, user := range users {
			list = append(list, user["email"])
		}
		return list
	}

	t.Run("self", func(t *testing.T) {
		code, payload := serve(t, call{userID: 1, role: common.RoleCommonUser})
		require.Equal(t, http.StatusOK, code, payload["message"])
		response := decode(t, payload)
		assert.Equal(t, "CNY", response.Data.Currency)
		assert.Nil(t, response.Data.Users)
		assert.NotContains(t, response.Data.Summary, "user_count")
		require.Len(t, response.Data.Models, 1)
		row := response.Data.Models[0]
		assert.Equal(t, "gpt-a", row["model_name"])
		assert.NotContains(t, row, "user_count")
		// 100 quota / 500000 × 7.3.
		assert.Equal(t, 0.00146, row["amount"])
		assert.Equal(t, 0.00146, row["list_amount"])
		assert.Equal(t, 0.02, row["avg_rpm"])
		assert.Equal(t, 0.4, row["avg_tpm"])
		assert.Equal(t, 0.00146, response.Data.Summary["amount"])
	})

	t.Run("team across platforms", func(t *testing.T) {
		code, payload := serve(t, call{userID: 1, role: common.RoleCommonUser, query: "scope=team"})
		require.Equal(t, http.StatusOK, code, payload["message"])
		response := decode(t, payload)
		assert.Equal(t, float64(8), response.Data.Summary["request_count"])
		assert.Equal(t, float64(2), response.Data.Summary["user_count"])
		// alice used gpt-a here, bob on jp.
		require.Len(t, response.Data.Models, 2)
		assert.Equal(t, []any{"gpt-b", float64(1)}, []any{response.Data.Models[0]["model_name"], response.Data.Models[0]["user_count"]})
		assert.Equal(t, []any{"gpt-a", float64(2), 0.00219},
			[]any{response.Data.Models[1]["model_name"], response.Data.Models[1]["user_count"], response.Data.Models[1]["amount"]})

		require.Equal(t, []any{"bob", "alice"}, emails(response.Data.Users), "accounts without email go by username")
		bob := response.Data.Users[0]
		assert.Equal(t, []any{"BU-A", "Ops", ""}, []any{bob["org"], bob["department"], bob["team"]})
		assert.Equal(t, float64(6), bob["request_count"])
		assert.Equal(t, 0.00511, bob["amount"])
		// List price 600 here + 50 on jp.
		assert.Equal(t, 0.00949, bob["list_amount"])
		for _, field := range []string{"user_id", "username", "display_name"} {
			assert.NotContains(t, bob, field)
		}
		models := bob["models"].([]any)
		require.Len(t, models, 2)
		assert.Equal(t, []any{"gpt-b", 0.00438}, []any{models[0].(map[string]any)["model_name"], models[0].(map[string]any)["amount"]})
		assert.Equal(t, []any{"gpt-a", 0.00073}, []any{models[1].(map[string]any)["model_name"], models[1].(map[string]any)["amount"]})
	})

	for _, tt := range []struct {
		name    string
		request call
		code    int
		users   []any
		// message, when set, is the expected error text.
		message string
	}{
		{name: "one platform by label", request: call{userID: 1, role: common.RoleCommonUser, query: "scope=team&platform=MAAS-JP"},
			code: http.StatusOK, users: []any{"bob"}},
		{name: "this deployment", request: call{userID: 1, role: common.RoleCommonUser, query: "scope=team&platform=maas"},
			code: http.StatusOK, users: []any{"bob", "alice"}},
		{name: "visible department", request: call{userID: 1, role: common.RoleCommonUser, query: "scope=team&org=BU-A&department=Ops"},
			code: http.StatusOK, users: []any{"bob", "alice"}},
		{name: "department outside the scope", request: call{userID: 1, role: common.RoleCommonUser, query: "scope=team&department=Sales"},
			code: http.StatusForbidden},
		{name: "business unit outside the scope", request: call{userID: 1, role: common.RoleCommonUser, query: "scope=team&org=BU-B"},
			code: http.StatusForbidden},
		{name: "visible business unit", request: call{userID: 1, role: common.RoleCommonUser, query: "scope=team&org=BU-A"},
			code: http.StatusOK, users: []any{"bob", "alice"}},
		{name: "no team", request: call{userID: 4, role: common.RoleCommonUser, query: "scope=team"}, code: http.StatusForbidden,
			message: "没有查看其他人用量的权限"},
		{name: "admin token without all users", request: call{userID: 4, role: common.RoleAdminUser, scopes: []string{"usage:read"}, query: "scope=team"},
			code: http.StatusForbidden},
		{name: "admin token with all users", request: call{userID: 4, role: common.RoleAdminUser, scopes: []string{"usage_all:read"}, query: "scope=team"},
			code: http.StatusOK, users: []any{"carol@example.com", "bob", "alice"}},
		{name: "self rejects organization filters", request: call{userID: 1, role: common.RoleCommonUser, query: "department=Ops"}, code: http.StatusBadRequest},
		{name: "unknown scope", request: call{userID: 1, role: common.RoleCommonUser, query: "scope=all"}, code: http.StatusBadRequest},
		{name: "unknown platform", request: call{userID: 1, role: common.RoleCommonUser, query: "platform=us"}, code: http.StatusBadRequest,
			message: "平台不存在，可选：all, maas, maas-jp"},
		{name: "more than 60 days", request: call{userID: 1, role: common.RoleCommonUser, query: "end_timestamp=5184002"}, code: http.StatusBadRequest,
			message: "时间跨度不能超过 60 天"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			code, payload := serve(t, tt.request)
			require.Equal(t, tt.code, code, payload["message"])
			if tt.code != http.StatusOK {
				assert.Equal(t, false, payload["success"])
				if tt.message != "" {
					assert.Equal(t, tt.message, payload["message"])
				}
				return
			}
			assert.Equal(t, tt.users, emails(decode(t, payload).Data.Users))
		})
	}

	// carol is known only from jp; her department comes from her local account.
	_, payload := serve(t, call{userID: 4, role: common.RoleAdminUser, query: "scope=team"})
	carol := decode(t, payload).Data.Users[0]
	assert.Equal(t, []any{"carol@example.com", "BU-B", "Sales"}, []any{carol["email"], carol["org"], carol["department"]})
}

// iSelf requests belong to no API key, so asking for both is a client error on every self entry point.
func TestSelfUsageRejectsIselfWithToken(t *testing.T) {
	setupUsageAnalyticsControllerTestDB(t)
	for _, test := range []struct {
		name    string
		path    string
		handler gin.HandlerFunc
	}{
		{"analytics", "/api/data/analytics/self?start_timestamp=1&end_timestamp=7200&group_by=summary", GetSelfUsageAnalytics},
		{"hourly chart", "/api/data/self?start_timestamp=1&end_timestamp=7200", GetUserQuotaDates},
		{"peak", "/api/data/peak-tpm/self?start_timestamp=1&end_timestamp=7200", GetSelfPeakTPM},
	} {
		t.Run(test.name, func(t *testing.T) {
			both := serveUsageAnalytics[apiStatusResponse](t, test.handler, 1, test.path+"&iself=1&token_id=5")
			assert.False(t, both.Success)
			assert.Contains(t, both.Message, "iself cannot be combined with token_id")
			// Either one alone is fine, and a value other than 1/true is no filter.
			assert.True(t, serveUsageAnalytics[apiStatusResponse](t, test.handler, 1, test.path+"&iself=1").Success)
			assert.True(t, serveUsageAnalytics[apiStatusResponse](t, test.handler, 1, test.path+"&token_id=5").Success)
			assert.True(t, serveUsageAnalytics[apiStatusResponse](t, test.handler, 1, test.path+"&iself=0&token_id=5").Success)
		})
	}
}

func TestSelfUsageAnalyticsIselfOnlyKeepsIselfUsage(t *testing.T) {
	setupUsageAnalyticsControllerTestDB(t)
	// The fixture's own usage (alice, 2 requests) is not iSelf: nothing is logged for it.
	payload := serveUsageAnalytics[usageAnalyticsResponse](t, GetSelfUsageAnalytics, 1,
		"/api/data/analytics/self?start_timestamp=1&end_timestamp=7200&group_by=summary&iself=1")
	require.True(t, payload.Success, payload.Message)
	require.NotNil(t, payload.Data.Summary)
	assert.Zero(t, payload.Data.Summary.RequestCount)
	assert.Zero(t, payload.Data.Summary.Quota)
}

// The console offers the key and iSelf filters only when the scope says this new-api applies them.
func TestUsageDataScopeFlagsTheSelfFilters(t *testing.T) {
	setupUsageAnalyticsControllerTestDB(t)
	type scopeResponse struct {
		Success bool `json:"success"`
		Data    struct {
			SelfFilters *bool `json:"self_filters"`
		} `json:"data"`
	}
	for _, role := range []int{common.RoleCommonUser, common.RoleAdminUser} {
		scope := serveUsageAnalyticsAs[scopeResponse](t, GetUsageDataScope, 1, role, "/api/data/scope")
		require.True(t, scope.Success)
		require.NotNil(t, scope.Data.SelfFilters)
		assert.True(t, *scope.Data.SelfFilters)
	}
}

// The usage details sheet is for administrators and accounts granted finance export; the scope tells the console.
func TestUsageDetailNeedsFinanceExport(t *testing.T) {
	setupUsageAnalyticsControllerTestDB(t)
	require.NoError(t, model.DB.AutoMigrate(&model.Supplier{}, &model.SupplierChannel{}, &model.IselfHourlyUsage{}))
	type scopeResponse struct {
		Success bool `json:"success"`
		Data    struct {
			FinanceExport bool `json:"finance_export"`
		} `json:"data"`
	}
	type detailResponse struct {
		Success bool `json:"success"`
		Data    struct {
			Rows []model.UsageDetailRow `json:"rows"`
		} `json:"data"`
	}
	const target = "/api/data/usage-detail?start_timestamp=1&end_timestamp=7200"
	detailStatus := func(role int) int {
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Set("id", 1)
		ctx.Set("role", role)
		ctx.Request = httptest.NewRequest(http.MethodGet, target, nil)
		GetUsageDetail(ctx)
		return recorder.Code
	}
	assert.False(t, serveUsageAnalyticsAs[scopeResponse](t, GetUsageDataScope, 1, common.RoleCommonUser, "/api/data/scope").Data.FinanceExport)
	assert.Equal(t, http.StatusForbidden, detailStatus(common.RoleCommonUser))

	require.NoError(t, model.DB.Create(&model.User{Id: 1, Username: "alice", Password: "unused-password-hash", AffCode: "fe-alice", Status: common.UserStatusEnabled}).Error)
	require.NoError(t, model.AddFinanceExporters([]int{1}, 3))
	assert.True(t, serveUsageAnalyticsAs[scopeResponse](t, GetUsageDataScope, 1, common.RoleCommonUser, "/api/data/scope").Data.FinanceExport)
	// A granted account still sees only its own scope.
	detail := serveUsageAnalyticsAs[detailResponse](t, GetUsageDetail, 1, common.RoleCommonUser, target)
	require.True(t, detail.Success)
	require.Len(t, detail.Data.Rows, 1)
	assert.Equal(t, "alice", detail.Data.Rows[0].Username)
	assert.Equal(t, model.SupplierSourceDirect, detail.Data.Rows[0].Source)

	require.NoError(t, model.RemoveFinanceExporter(1))
	admin := serveUsageAnalyticsAs[detailResponse](t, GetUsageDetail, 1, common.RoleAdminUser, target)
	require.True(t, admin.Success)
	assert.Len(t, admin.Data.Rows, 2)
}

// The bills API answers "未出账" until every supplier with usage in the month is settled, then the
// settled shares per person and model in CNY, with bill adjustments on the cost-diff account.
func TestGetUsageAPIBills(t *testing.T) {
	setupUsageAnalyticsControllerTestDB(t)
	require.NoError(t, model.DB.AutoMigrate(&model.ExternalQuotaData{}, &model.ExternalFlowData{}, &model.Supplier{}, &model.SupplierChannel{},
		&model.SupplierBill{}, &model.SupplierBillAdjustment{}, &model.SupplierBillAllocation{}, &model.SupplierOperationLog{}))
	require.NoError(t, i18n.Init())
	previousLanguage, previousRate := common.DefaultLanguage, operation_setting.USDExchangeRate
	common.DefaultLanguage, operation_setting.USDExchangeRate = "zh-CN", 7.3
	t.Cleanup(func() { common.DefaultLanguage, operation_setting.USDExchangeRate = previousLanguage, previousRate })
	t.Setenv("EXTERNAL_PLATFORMS_CONFIG", "")
	t.Setenv("SUPPLIER_COST_DIFF_ACCOUNT", "alice")

	require.NoError(t, model.DB.Create(&[]model.User{
		{Id: 1, Username: "alice", Email: "alice@example.com", Password: "password-a", AffCode: "aff-a", Status: common.UserStatusEnabled,
			SecondaryOrganization: "BU-A", TertiaryOrganization: "Ops"},
		{Id: 2, Username: "bob", Email: "bob@example.com", Password: "password-b", AffCode: "aff-b", Status: common.UserStatusEnabled,
			SecondaryOrganization: "BU-A", TertiaryOrganization: "Ops"},
		{Id: 4, Username: "dave", Password: "password-d", AffCode: "aff-d", Status: common.UserStatusEnabled},
	}).Error)
	_, _, err := model.ReplaceUserDataScope(1, []int{2}, nil, 99)
	require.NoError(t, err)
	monthStart, _, err := model.UsageBillMonthWindow("2026-11")
	require.NoError(t, err)
	hour := monthStart + 10*86400
	require.NoError(t, model.DB.Create(&[]model.QuotaData{
		{UserID: 1, Username: "alice", ModelName: "gpt-a", ChannelID: 10, CreatedAt: hour, Count: 2, Quota: 1000000, TokenUsed: 100},
		{UserID: 2, Username: "bob", ModelName: "gpt-b", ChannelID: 10, CreatedAt: hour, Count: 3, Quota: 2000000, TokenUsed: 300},
		{UserID: 2, Username: "bob", ModelName: "gpt-c", ChannelID: 11, CreatedAt: hour, Count: 1, Quota: 500000, TokenUsed: 50},
	}).Error)
	bills := make([]model.SupplierBill, 0, 2)
	for i, channelID := range []int{10, 11} {
		supplier := &model.Supplier{Name: fmt.Sprintf("Fixture supplier %d", i), Type: model.SupplierTypeThirdParty,
			SettlementMethod: model.SupplierSettlementMonthly, Currency: "CNY"}
		require.NoError(t, model.CreateSupplier(supplier))
		require.NoError(t, model.DB.Create(&model.SupplierChannel{SupplierId: supplier.Id, ChannelId: channelID}).Error)
		bill := model.SupplierBill{SupplierId: supplier.Id, BillMonth: "2026-11", Version: 1, Status: model.SupplierBillSettled, Currency: "CNY"}
		require.NoError(t, model.DB.Create(&bill).Error)
		bills = append(bills, bill)
	}
	require.NoError(t, model.DB.Create(&[]model.SupplierBillAllocation{
		{BillId: bills[0].Id, ChannelId: 10, UserId: 1, Username: "alice", ModelName: "gpt-a", Source: model.SupplierSourceDirect, ActualMicros: 10_000_000},
		{BillId: bills[0].Id, ChannelId: 10, UserId: 2, Username: "bob", ModelName: "gpt-b", Source: model.SupplierSourceDirect, ActualMicros: 20_000_000},
		{BillId: bills[1].Id, ChannelId: 11, UserId: 2, Username: "bob", ModelName: "gpt-c", Source: model.SupplierSourceDirect, ActualMicros: 5_000_000},
	}).Error)
	require.NoError(t, model.DB.Create(&model.SupplierBillAdjustment{BillId: bills[0].Id, FeeMonth: "2026-10", Type: model.SupplierAdjustmentCharge,
		Currency: "CNY", AmountMicros: 1_000_000, CNYAmountMicros: 1_000_000, Reason: "late invoice"}).Error)

	serve := func(t *testing.T, userID int, query string) (int, map[string]any) {
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Set("id", userID)
		ctx.Set("role", common.RoleCommonUser)
		ctx.Request = httptest.NewRequest(http.MethodGet, "/api/usage/bills?"+query, nil)
		GetUsageAPIBills(ctx)
		var payload map[string]any
		require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &payload))
		return recorder.Code, payload
	}
	amounts := func(rows []any) map[string]any {
		values := map[string]any{}
		for _, row := range rows {
			item := row.(map[string]any)
			values[fmt.Sprint(cmp.Or(item["email"], item["model_name"]))] = item["amount"]
		}
		return values
	}

	// The second supplier is still a draft.
	require.NoError(t, model.DB.Model(&model.SupplierBill{}).Where("id = ?", bills[1].Id).Update("status", model.SupplierBillDraft).Error)
	code, payload := serve(t, 1, "month=2026-11&scope=team")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, map[string]any{"success": false, "message": "2026-11 未出账"}, payload)
	require.NoError(t, model.DB.Model(&model.SupplierBill{}).Where("id = ?", bills[1].Id).Update("status", model.SupplierBillSettled).Error)

	code, payload = serve(t, 1, "month=2026-11&scope=team")
	require.Equal(t, http.StatusOK, code, payload["message"])
	data := payload["data"].(map[string]any)
	assert.Equal(t, []any{"2026-11", "CNY"}, []any{data["month"], data["currency"]})
	summary := data["summary"].(map[string]any)
	assert.Equal(t, []any{float64(36), float64(6), float64(2)}, []any{summary["amount"], summary["request_count"], summary["user_count"]})
	users := data["users"].([]any)
	require.Len(t, users, 2)
	bob := users[0].(map[string]any)
	assert.Equal(t, []any{"bob@example.com", float64(25), 36.5}, []any{bob["email"], bob["amount"], bob["list_amount"]})
	assert.Equal(t, map[string]any{"gpt-b": float64(20), "gpt-c": float64(5)}, amounts(bob["models"].([]any)))
	alice := users[1].(map[string]any)
	assert.Equal(t, map[string]any{"gpt-a": float64(10), "cost-diff": float64(1)}, amounts(alice["models"].([]any)))
	assert.Equal(t, map[string]any{"gpt-b": float64(20), "gpt-a": float64(10), "gpt-c": float64(5), "cost-diff": float64(1)},
		amounts(data["models"].([]any)))

	for _, tt := range []struct {
		name    string
		userID  int
		query   string
		code    int
		amount  any
		message string
	}{
		{name: "self", userID: 1, query: "month=2026-11", code: http.StatusOK, amount: float64(11)},
		{name: "one platform leaves adjustments out", userID: 1, query: "month=2026-11&scope=team&platform=maas", code: http.StatusOK, amount: float64(35)},
		{name: "department", userID: 1, query: "month=2026-11&scope=team&org=BU-A&department=Ops", code: http.StatusOK, amount: float64(36)},
		{name: "no team", userID: 4, query: "month=2026-11&scope=team", code: http.StatusForbidden, message: "没有查看其他人用量的权限"},
		{name: "month without bills", userID: 1, query: "month=2026-12", code: http.StatusOK, message: "2026-12 未出账"},
		{name: "invalid month", userID: 1, query: "month=2026-13", code: http.StatusBadRequest, message: "month 参数无效，格式为 YYYY-MM，例如 2026-11"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			code, payload := serve(t, tt.userID, tt.query)
			require.Equal(t, tt.code, code, payload["message"])
			if tt.message != "" {
				assert.Equal(t, false, payload["success"])
				assert.Equal(t, tt.message, payload["message"])
				return
			}
			assert.Equal(t, tt.amount, payload["data"].(map[string]any)["summary"].(map[string]any)["amount"])
		})
	}
}
