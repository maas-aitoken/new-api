package controller

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestRequestSubscriptionQuotaIncreaseWritesAnAuditLogOnly(t *testing.T) {
	previousDB, previousLogDB := model.DB, model.LOG_DB
	previousMain, previousLog := common.MainDatabaseType(), common.LogDatabaseType()
	db, err := gorm.Open(sqlite.Open("file:quota_increase_audit?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.Log{}, &model.AuditLog{}, &model.QuotaData{}, &model.SubscriptionPlan{},
		&model.UserSubscription{}, &model.SubscriptionPreConsumeRecord{}, &model.SubscriptionUsageAlert{}))
	model.DB, model.LOG_DB = db, db
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	previousRedis := common.RedisEnabled
	common.RedisEnabled = false
	operation_setting.SetQuotaTierEnabled(true)
	t.Cleanup(func() {
		operation_setting.SetQuotaTierEnabled(false)
		common.RedisEnabled = previousRedis
		model.DB, model.LOG_DB = previousDB, previousLogDB
		common.SetDatabaseTypes(previousMain, previousLog)
	})

	user := model.User{Username: "quota_user", Password: "unused-password-hash", Role: common.RoleCommonUser,
		Status: common.UserStatusEnabled, Group: "default", AffCode: "aff-quota"}
	require.NoError(t, db.Create(&user).Error)
	plan := model.SubscriptionPlan{Title: "plan-a", TotalAmount: 1000, Enabled: true,
		DurationUnit: model.SubscriptionDurationMonth, DurationValue: 1}
	require.NoError(t, model.CreateSubscriptionPlan(&plan))
	model.InvalidateSubscriptionPlanCache(plan.Id)

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Set("id", user.Id)
	ctx.Set("role", common.RoleCommonUser)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/api/subscription/self/quota-increase", nil)
	RequestSubscriptionQuotaIncrease(ctx)
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Contains(t, recorder.Body.String(), `"success":true`)

	var usageLogs int64
	require.NoError(t, db.Model(&model.Log{}).Where("user_id = ?", user.Id).Count(&usageLogs).Error)
	assert.Zero(t, usageLogs, "a quota increase is not a usage log")

	logs, total, err := model.GetAuditLogs(model.AuditLogFilter{SelfView: true, UserId: user.Id}, 0, 10, common.RoleCommonUser)
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	entry := logs[0]
	assert.Equal(t, model.AuditCategoryOperation, entry.Category)
	assert.Equal(t, model.AuditActionQuotaIncrease, entry.Action)
	assert.True(t, entry.Success)
	encoded, err := common.Marshal(entry.Other.Op)
	require.NoError(t, err)
	assert.JSONEq(t, `{"action":"subscription.quota_increase","params":{"plan":"plan-a","amount":1000,"previous_amount":0}}`, string(encoded))
}

// Only the member's quota manager, within the manager limit, or an administrator may set a quota.
func TestUpdateQuotaMemberChecksTheManager(t *testing.T) {
	previousDB, previousLogDB := model.DB, model.LOG_DB
	previousMain, previousLog := common.MainDatabaseType(), common.LogDatabaseType()
	db, err := gorm.Open(sqlite.Open("file:quota_member_update?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.Log{}, &model.AuditLog{}, &model.QuotaData{}, &model.SubscriptionPlan{},
		&model.UserSubscription{}, &model.SubscriptionPreConsumeRecord{}, &model.SubscriptionUsageAlert{},
		&model.UserQuotaManagerUser{}, &model.UserQuotaManagerOrg{}, &model.UserQuotaPolicy{}, &model.SubscriptionTierLockAlert{}))
	model.DB, model.LOG_DB = db, db
	model.InvalidateQuotaManagerCache()
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	previousRedis := common.RedisEnabled
	common.RedisEnabled = false
	operation_setting.SetQuotaTierEnabled(true)
	operation_setting.SetQuotaManagerSettings(true, 300, "")
	t.Cleanup(func() {
		operation_setting.SetQuotaTierEnabled(false)
		operation_setting.SetQuotaManagerSettings(false, 0, "")
		common.RedisEnabled = previousRedis
		model.DB, model.LOG_DB = previousDB, previousLogDB
		model.InvalidateQuotaManagerCache()
		common.SetDatabaseTypes(previousMain, previousLog)
	})

	seed := func(name, leaderEmail string) model.User {
		user := model.User{Username: name, Password: "unused-password-hash", Role: common.RoleCommonUser, Status: common.UserStatusEnabled,
			Group: "default", AffCode: "aff-" + name, Email: name + "@example.com", StraightLineManagerEmail: leaderEmail}
		require.NoError(t, db.Create(&user).Error)
		return user
	}
	leader := seed("qm_leader", "")
	member := seed("qm_member", "qm_leader@example.com")
	stranger := seed("qm_stranger", "")
	plans := map[string]model.SubscriptionPlan{}
	for _, tier := range []struct {
		title string
		total int64
	}{{"v1", 100}, {"v2", 300}, {"v3", 1000}} {
		plan := model.SubscriptionPlan{Title: tier.title, TotalAmount: tier.total, Enabled: true, DurationUnit: model.SubscriptionDurationMonth, DurationValue: 1}
		require.NoError(t, model.CreateSubscriptionPlan(&plan))
		model.InvalidateSubscriptionPlanCache(plan.Id)
		plans[tier.title] = plan
	}
	now := common.GetTimestamp()
	sub := model.UserSubscription{UserId: member.Id, PlanId: plans["v1"].Id, AmountTotal: 100, AmountUsed: 40, Status: "active",
		StartTime: now - 3600, EndTime: now + 86400*30, Source: model.SubscriptionSourceQuotaTier}
	require.NoError(t, db.Create(&sub).Error)

	put := func(actorId, role, memberId int, body string) string {
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Set("id", actorId)
		ctx.Set("role", role)
		ctx.Params = gin.Params{{Key: "id", Value: strconv.Itoa(memberId)}}
		ctx.Request = httptest.NewRequest(http.MethodPut, "/api/quota/members/"+strconv.Itoa(memberId), strings.NewReader(body))
		UpdateQuotaMember(ctx)
		require.Equal(t, http.StatusOK, recorder.Code)
		return recorder.Body.String()
	}
	plan := func(title string, locked bool) string {
		return fmt.Sprintf(`{"plan_id":%d,"locked":%t}`, plans[title].Id, locked)
	}

	for _, tc := range []struct {
		name          string
		actorId, role int
		memberId      int
		body, message string
	}{
		{"not the manager", stranger.Id, common.RoleCommonUser, member.Id, plan("v2", true), "You do not manage this user's quota"},
		{"own quota", leader.Id, common.RoleCommonUser, leader.Id, plan("v2", true), "You cannot change your own quota"},
		{"above the manager limit", leader.Id, common.RoleCommonUser, member.Id, plan("v3", true), "This quota tier is above what you can set"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := put(tc.actorId, tc.role, tc.memberId, tc.body)
			assert.Contains(t, body, `"success":false`)
			assert.Contains(t, body, tc.message)
		})
	}
	stored := func() model.UserSubscription {
		var row model.UserSubscription
		require.NoError(t, db.First(&row, sub.Id).Error)
		return row
	}
	assert.Equal(t, plans["v1"].Id, stored().PlanId, "a refused change leaves the tier")

	// The straight-line manager sets v2 in place; the member hears of it on the console.
	assert.Contains(t, put(leader.Id, common.RoleCommonUser, member.Id, plan("v2", true)), `"success":true`)
	assert.Equal(t, plans["v2"].Id, stored().PlanId)
	assert.EqualValues(t, 40, stored().AmountUsed)
	require.Eventually(t, func() bool {
		logs, _, err := model.GetAuditLogs(model.AuditLogFilter{SelfView: true, UserId: member.Id}, 0, 10, common.RoleCommonUser)
		return err == nil && len(logs) == 1 && logs[0].Action == model.AuditActionQuotaPolicyChanged
	}, 5*time.Second, 20*time.Millisecond)

	// An administrator is not held to the manager limit.
	assert.Contains(t, put(stranger.Id, common.RoleAdminUser, member.Id, plan("v3", false)), `"success":true`)
	assert.Equal(t, plans["v3"].Id, stored().PlanId)
}
