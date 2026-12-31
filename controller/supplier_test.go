package controller

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The finance ratios answer in Cloud's Kratos format to administrators only: an access token
// needs finance:read, which only administrators can grant, and its owner must still be an
// enabled administrator when it is used.
func TestSupplierFinanceRatiosAPIServesAdministratorsOnly(t *testing.T) {
	admin, _ := setupAccessTokenAudit(t)
	require.NoError(t, model.DB.AutoMigrate(&model.Supplier{}, &model.SupplierChannel{}, &model.SupplierBill{}, &model.SupplierBillAdjustment{}, &model.SupplierBillAllocation{}, &model.SupplierOperationLog{},
		&model.QuotaData{}, &model.ExternalFlowData{}, &model.IselfHourlyUsage{}))
	require.NoError(t, model.DB.Model(admin).Updates(map[string]any{"email": "owner@example.com", "display_name": "Fixture Owner", "secondary_organization": "Org Two", "tertiary_organization": "Org Three", "team": "Team A"}).Error)
	router := newAccessTokenTestRouter()
	router.POST("/api/finance/monthly-ratios", middleware.AdminAuth(), GetSupplierFinanceRatios)
	router.GET("/api/finance/monthly-report", middleware.AdminAuth(), GetSupplierFinanceReport)

	code := "fixture-gpt"
	supplier := &model.Supplier{Name: "Fixture GPT", Currency: "USD", FinanceCode: &code}
	require.NoError(t, model.CreateSupplier(supplier))
	bill := model.SupplierBill{SupplierId: supplier.Id, BillMonth: "2026-11", Version: 1, Status: model.SupplierBillSettled, Currency: "USD", AmountMicros: 10_000_000, RateMicros: 7_100_000, CNYAmountMicros: 71_000_000}
	require.NoError(t, model.DB.Create(&bill).Error)
	require.NoError(t, model.DB.Create(&model.SupplierBillAllocation{BillId: bill.Id, UserId: admin.Id, Username: admin.Username, ModelName: "gpt-5", Source: model.SupplierSourceDirect, ActualMicros: 71_000_000}).Error)

	adminIdentity, adminBrowser := createAccessTokenTestSession(t, admin.Id, "finance-admin-session")
	proof := issueAccessTokenGenerateProof(t, adminIdentity, 0, "finance:read")
	response := accessTokenRequest(router, "POST", "/api/user/access_tokens", adminBrowser, proof, `{"name":"finance","scopes":["finance:read"],"expires_at":0}`)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var created struct {
		Data struct {
			Token string `json:"token"`
			Item  struct {
				Id int `json:"id"`
			} `json:"item"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(response.Body.Bytes(), &created))
	financeToken := created.Data.Token
	financeRow, err := model.GetUserAccessToken(admin.Id, created.Data.Item.Id)
	require.NoError(t, err)
	require.Equal(t, []string{"finance:read"}, financeRow.GetScopes())
	otherToken, _ := createScopedAccessToken(t, admin.Id, 0, "profile:read")
	expiredToken, _ := createScopedAccessToken(t, admin.Id, time.Now().Unix()-1, "finance:read")
	member := &model.User{Username: "finance-member", Password: "placeholder", Role: common.RoleCommonUser, Status: common.UserStatusEnabled, Group: "default", AuthVersion: 1, AffCode: "finance-member"}
	require.NoError(t, model.DB.Create(member).Error)
	_, memberBrowser := createAccessTokenTestSession(t, member.Id, "finance-member-session")
	_, memberToken := createScopedAccessToken(t, member.Id, 0, "profile:read")

	request := func(credential, body string) (int, string) {
		response := accessTokenRequest(router, "POST", "/api/finance/monthly-ratios", credential, "", body)
		return response.Code, response.Body.String()
	}
	reply := `{"month":"2026-11","data":[{"user":"owner@example.com","secondaryOrganization":"Org Two","tertiaryOrganization":"Org Three","team":"Team A",` +
		`"models":[{"model":"gpt-5","ratio":0,"cost":10,"source":"direct","remark":""}]}],"channel":"fixture-gpt","currency":"USD"}`
	status, body := request(financeToken, `{"month":"2026-11","channel":" Fixture-GPT ","platform":"ignored"}`)
	require.Equal(t, http.StatusOK, status, body)
	assert.JSONEq(t, reply, body)
	status, body = request(adminBrowser, `{"month":"2026-11","channel":"fixture-gpt"}`)
	assert.Equal(t, http.StatusOK, status, body)

	for _, test := range []struct{ body, want string }{
		{`{"month":"2026-13","channel":"fixture-gpt"}`, `{"code":400,"reason":"INVALID_ARGUMENT","message":"month must use YYYY-MM format","metadata":{}}`},
		{`{"month":"2026-11"}`, `{"code":400,"reason":"INVALID_ARGUMENT","message":"channel is required","metadata":{}}`},
		{``, `{"code":400,"reason":"INVALID_ARGUMENT","message":"channel is required","metadata":{}}`},
	} {
		status, body = request(financeToken, test.body)
		assert.Equal(t, http.StatusBadRequest, status, test.body)
		assert.JSONEq(t, test.want, body, test.body)
	}
	status, body = request(financeToken, `{"month":2026}`)
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Contains(t, body, `"reason":"CODEC"`)

	// The internal monthly report is a bare array in Cloud's field order: CNY cents, counts as strings.
	report := func(credential, query string) (int, string) {
		response := accessTokenRequest(router, "GET", "/api/finance/monthly-report"+query, credential, "", "")
		return response.Code, response.Body.String()
	}
	status, body = report(financeToken, "?month=2026-11")
	require.Equal(t, http.StatusOK, status, body)
	assert.Equal(t, `[{"channel":"fixture-gpt","users":[{"username":"Fixture Owner","email":"owner@example.com","department":"Org Two/Org Three/Team A",`+
		`"requestTotal":"0","tokenTotal":"0","business":"Org Two","cost":71,"detail":[{"modelName":"gpt-5","requestTotal":"0","tokenTotal":"0","cost":71,`+
		`"source":"direct","originalCost":71,"remark":"","promptTokens":"0","completionTokens":"0","cacheWriteTokens":"0","cacheReadTokens":"0"}],`+
		`"originalCost":71,"promptTokens":"0","completionTokens":"0","cacheWriteTokens":"0","cacheReadTokens":"0"}]}]`, body)
	status, body = report(financeToken, "?month=2026-10")
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, `[]`, body)
	status, body = report(financeToken, "?month=2026-13")
	assert.Equal(t, http.StatusBadRequest, status)
	assert.JSONEq(t, `{"code":400,"reason":"INVALID_ARGUMENT","message":"month must use YYYY-MM format","metadata":{}}`, body)

	for _, test := range []struct {
		name, credential, code string
		status                 int
	}{
		{"token without finance:read", otherToken, "ACCESS_TOKEN_SCOPE_DENIED", http.StatusForbidden},
		{"expired token", expiredToken, "ACCESS_TOKEN_EXPIRED", http.StatusUnauthorized},
		{"common user session", memberBrowser, "AUTH_INSUFFICIENT_PRIVILEGE", http.StatusForbidden},
	} {
		status, body = request(test.credential, `{"month":"2026-11","channel":"fixture-gpt"}`)
		assert.Equal(t, test.status, status, test.name)
		assert.Contains(t, body, `"code":"`+test.code+`"`, test.name)
		assert.NotContains(t, body, "owner@example.com", test.name)
		status, body = report(test.credential, "?month=2026-11")
		assert.Equal(t, test.status, status, test.name)
		assert.Contains(t, body, `"code":"`+test.code+`"`, test.name)
		assert.NotContains(t, body, "owner@example.com", test.name)
	}

	// The owner's current role and status are checked on every request.
	require.NoError(t, model.DB.Model(admin).Update("role", common.RoleCommonUser).Error)
	status, body = request(financeToken, `{"month":"2026-11","channel":"fixture-gpt"}`)
	assert.Equal(t, http.StatusForbidden, status)
	assert.Contains(t, body, `"code":"AUTH_INSUFFICIENT_PRIVILEGE"`)
	require.NoError(t, model.DB.Model(admin).Updates(map[string]any{"role": common.RoleAdminUser, "status": common.UserStatusDisabled}).Error)
	status, body = request(financeToken, `{"month":"2026-11","channel":"fixture-gpt"}`)
	assert.Equal(t, http.StatusUnauthorized, status)
	assert.Contains(t, body, `"code":"AUTH_USER_DISABLED"`)
	require.NoError(t, model.DB.Model(admin).Update("status", common.UserStatusEnabled).Error)
	status, _ = request(financeToken, `{"month":"2026-11","channel":"fixture-gpt"}`)
	assert.Equal(t, http.StatusOK, status)
	_, err = model.DeleteUserAccessToken(admin.Id, financeRow.Id)
	require.NoError(t, err)
	status, body = request(financeToken, `{"month":"2026-11","channel":"fixture-gpt"}`)
	assert.Equal(t, http.StatusUnauthorized, status)
	assert.Contains(t, body, `"code":"AUTH_UNAUTHORIZED"`)

	// A common user is not offered finance:read, and the server refuses it on create and update.
	response = accessTokenRequest(router, "GET", "/api/user/access_tokens/catalog", memberBrowser, "", "")
	require.Equal(t, http.StatusOK, response.Code)
	assert.NotContains(t, response.Body.String(), `"resource":"finance"`)
	response = accessTokenRequest(router, "GET", "/api/user/access_tokens/catalog", adminBrowser, "", "")
	assert.Contains(t, response.Body.String(), `"resource":"finance"`)
	response = accessTokenRequest(router, "POST", "/api/user/access_tokens", memberBrowser, "", `{"name":"ci","scopes":["finance:read"],"expires_at":0}`)
	assert.Equal(t, http.StatusBadRequest, response.Code)
	assert.Contains(t, response.Body.String(), `"code":"ACCESS_TOKEN_SCOPE_FORBIDDEN"`)
	response = accessTokenRequest(router, "PUT", fmt.Sprintf("/api/user/access_tokens/%d", memberToken.Id), memberBrowser, "", `{"name":"ci","scopes":["finance:read"]}`)
	assert.Equal(t, http.StatusBadRequest, response.Code)
	assert.Contains(t, response.Body.String(), `"code":"ACCESS_TOKEN_SCOPE_FORBIDDEN"`)
	tokens, err := model.ListUserAccessTokens(member.Id)
	require.NoError(t, err)
	require.Len(t, tokens, 1)
	assert.Equal(t, []string{"profile:read"}, tokens[0].GetScopes())
}

// The bill detail drives the correction dialog and the adjustment tab, so its bills and
// adjustments must carry amount, rate and CNY amount even though the model hides the micro fields.
func TestSupplierBillDetailJSONCarriesAmounts(t *testing.T) {
	bill := model.SupplierBill{Id: 7, SupplierId: 3, BillMonth: "2026-10", Version: 2, Status: model.SupplierBillSettled, Currency: "USD", AmountMicros: 110_000_000, RateMicros: 7_100_000, CNYAmountMicros: 781_000_000, Remark: "fixture"}
	adjustment := model.SupplierBillAdjustment{Id: 9, BillId: 7, FeeMonth: "2026-09", Type: model.SupplierAdjustmentCharge, Currency: "CNY", AmountMicros: 5_000_000, RateMicros: 1_000_000, CNYAmountMicros: 5_000_000, Reason: "late invoice"}
	detail := &model.SupplierBillDetail{Current: &bill, Versions: []model.SupplierBill{bill}, Adjustments: []model.SupplierBillAdjustment{adjustment}}

	raw, err := common.Marshal(supplierBillDetailToJSON(detail))
	require.NoError(t, err)
	var decoded struct {
		Current     map[string]any   `json:"current"`
		Versions    []map[string]any `json:"versions"`
		Adjustments []map[string]any `json:"adjustments"`
	}
	require.NoError(t, common.Unmarshal(raw, &decoded))
	require.Len(t, decoded.Versions, 1)
	require.Len(t, decoded.Adjustments, 1)
	for _, item := range []map[string]any{decoded.Current, decoded.Versions[0]} {
		assert.Equal(t, 110.0, item["amount"])
		assert.Equal(t, 7.1, item["rate"])
		assert.Equal(t, 781.0, item["cny_amount"])
		assert.Equal(t, "fixture", item["remark"])
	}
	assert.Equal(t, 5.0, decoded.Adjustments[0]["amount"])
	assert.Equal(t, 1.0, decoded.Adjustments[0]["rate"])
	assert.Equal(t, 5.0, decoded.Adjustments[0]["cny_amount"])

	pending, err := common.Marshal(supplierBillDetailToJSON(&model.SupplierBillDetail{}))
	require.NoError(t, err)
	assert.JSONEq(t, `{"current":null,"versions":[],"adjustments":[],"allocations":null,"operations":null}`, string(pending))
}
