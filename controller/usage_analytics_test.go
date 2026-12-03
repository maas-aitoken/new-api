package controller

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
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
	require.NoError(t, db.AutoMigrate(&model.QuotaData{}, &model.Log{}, &model.UserDataScope{}, &model.UserDataScopeOrg{}))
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
		{name: "manager accepts 30 days", handler: GetUsageAnalytics, role: common.RoleCommonUser,
			target: fmt.Sprintf("/api/data/analytics?start_timestamp=1&end_timestamp=%d&group_by=summary", 1+30*day), success: true},
		{name: "manager rejects more than 30 days", handler: GetUsageAnalytics, role: common.RoleCommonUser,
			target: fmt.Sprintf("/api/data/analytics?start_timestamp=1&end_timestamp=%d&group_by=summary", 2+30*day), message: "time range cannot exceed 30 days"},
		{name: "manager peak tpm rejects more than 30 days", handler: GetPeakTPM, role: common.RoleCommonUser,
			target: fmt.Sprintf("/api/data/peak-tpm?start_timestamp=1&end_timestamp=%d", 2+30*day), message: "time range cannot exceed 30 days"},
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
		{name: "self accepts 30 days", handler: GetSelfUsageAnalytics,
			target: fmt.Sprintf("/api/data/analytics/self?start_timestamp=1&end_timestamp=%d&group_by=summary", 1+30*day), success: true},
		{name: "self rejects more than 30 days", handler: GetSelfUsageAnalytics,
			target: fmt.Sprintf("/api/data/analytics/self?start_timestamp=1&end_timestamp=%d&group_by=summary", 2+30*day), message: "time range cannot exceed 30 days"},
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

func TestGetSelfMinuteUsage(t *testing.T) {
	setupUsageAnalyticsControllerTestDB(t)
	require.NoError(t, model.LOG_DB.Create(&[]model.Log{
		{UserId: 1, Username: "alice", TokenId: 5, ModelName: "gpt-a", Type: model.LogTypeConsume, CreatedAt: 125, Quota: 7, PromptTokens: 10, CompletionTokens: 5},
		{UserId: 1, Username: "alice", TokenId: 6, ModelName: "gpt-a", Type: model.LogTypeConsume, CreatedAt: 130, Quota: 3, PromptTokens: 1, CompletionTokens: 1},
		{UserId: 2, Username: "bob", TokenId: 5, ModelName: "gpt-a", Type: model.LogTypeConsume, CreatedAt: 130, Quota: 999, PromptTokens: 99},
	}).Error)

	type minuteResponse struct {
		Success bool             `json:"success"`
		Message string           `json:"message"`
		Data    []map[string]any `json:"data"`
	}
	const base = "/api/data/self/minutely?start_timestamp=100&end_timestamp=1000"

	all := serveUsageAnalytics[minuteResponse](t, GetSelfMinuteUsage, 1, base)
	require.True(t, all.Success, all.Message)
	require.Len(t, all.Data, 1)
	assert.Equal(t, float64(120), all.Data[0]["created_at"])
	assert.Equal(t, float64(2), all.Data[0]["count"])
	assert.Equal(t, float64(10), all.Data[0]["quota"])
	assert.Equal(t, float64(17), all.Data[0]["token_used"])

	key := serveUsageAnalytics[minuteResponse](t, GetSelfMinuteUsage, 1, base+"&token_id=5")
	require.Len(t, key.Data, 1)
	assert.Equal(t, float64(7), key.Data[0]["quota"])

	empty := serveUsageAnalytics[minuteResponse](t, GetSelfMinuteUsage, 1, base+"&model=other")
	assert.True(t, empty.Success)
	assert.NotNil(t, empty.Data)
	assert.Empty(t, empty.Data)

	assert.False(t, serveUsageAnalytics[apiStatusResponse](t, GetSelfMinuteUsage, 0, base).Success)
	// Longer than two days, a malformed range and other platforms are refused.
	assert.False(t, serveUsageAnalytics[apiStatusResponse](t, GetSelfMinuteUsage, 1,
		"/api/data/self/minutely?start_timestamp=1&end_timestamp=300000").Success)
	assert.False(t, serveUsageAnalytics[apiStatusResponse](t, GetSelfMinuteUsage, 1, "/api/data/self/minutely?start_timestamp=1").Success)
	assert.False(t, serveUsageAnalytics[apiStatusResponse](t, GetSelfMinuteUsage, 1, base+"&platform=other").Success)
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

// iSelf requests belong to no API key, so asking for both is a client error on every self entry point.
func TestSelfUsageRejectsIselfWithToken(t *testing.T) {
	setupUsageAnalyticsControllerTestDB(t)
	for _, test := range []struct {
		name    string
		path    string
		handler gin.HandlerFunc
	}{
		{"analytics", "/api/data/analytics/self?start_timestamp=1&end_timestamp=7200&group_by=summary", GetSelfUsageAnalytics},
		{"minutely", "/api/data/self/minutely?start_timestamp=1&end_timestamp=7200", GetSelfMinuteUsage},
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
