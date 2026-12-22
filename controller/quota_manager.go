package controller

import (
	"cmp"
	"context"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/bytedance/gopkg/util/gopool"
	"github.com/gin-gonic/gin"
)

// selfQuotaManagerState is what the overview card shows: who to ask, whether the tier is
// paused, and whether "increase" becomes a request to the managers.
func selfQuotaManagerState(userId int) (gin.H, error) {
	resolution, err := model.ResolveQuotaManagers(userId)
	if err != nil {
		return nil, err
	}
	locked, err := model.IsUserQuotaLocked(userId)
	if err != nil {
		return nil, err
	}
	lock, err := model.GetQuotaTierLock(userId)
	if err != nil {
		return nil, err
	}
	needsManager, err := model.QuotaIncreaseNeedsManager(userId)
	if err != nil {
		return nil, err
	}
	return gin.H{
		"managers":               resolution.Managers,
		"manager_source":         resolution.Source,
		"locked":                 locked,
		"paused":                 lock != nil,
		"increase_needs_manager": needsManager,
	}, nil
}

// requestQuotaIncreaseFromManagers answers a self-service increase the policy turned into a request.
func requestQuotaIncreaseFromManagers(c *gin.Context, userId int, needsManager *model.QuotaIncreaseNeedsManagerError) {
	user, err := model.GetUserById(userId, false)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	managers, err := service.RequestQuotaIncreaseFromManagers(c.Request.Context(), user, needsManager.AmountUsed, needsManager.AmountTotal)
	if err != nil {
		// The console notices are written; only the cloud platform failed.
		common.SysError(common.LogText("failed to send the quota increase request of user %d: %s", userId, err.Error()))
	}
	common.ApiSuccess(c, gin.H{"requested": true, "managers": managers})
}

func quotaManagersDisabled(c *gin.Context) bool {
	if operation_setting.IsQuotaManagerEnabled() {
		return false
	}
	common.ApiErrorT(c, "Quota managers are not enabled")
	return true
}

func isAdminCaller(c *gin.Context) bool {
	return c.GetInt("role") >= common.RoleAdminUser
}

// GetQuotaManagerSummary tells the console whether to show the team quota page.
func GetQuotaManagerSummary(c *gin.Context) {
	if !operation_setting.IsQuotaManagerEnabled() {
		common.ApiSuccess(c, gin.H{"enabled": false, "managed_count": 0, "is_admin": false})
		return
	}
	ids, err := model.ListQuotaManagedMemberIds(c.GetInt("id"))
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, gin.H{"enabled": true, "managed_count": len(ids), "is_admin": isAdminCaller(c)})
}

// ListQuotaMembers pages the caller's members; administrators may ask for everyone (all=true).
func ListQuotaMembers(c *gin.Context) {
	if quotaManagersDisabled(c) {
		return
	}
	all := isAdminCaller(c) && c.Query("all") == "true"
	pageInfo := common.GetPageQuery(c)
	members, total, err := model.ListQuotaMembers(c.GetInt("id"), all, c.Query("keyword"), pageInfo.GetStartIdx(), pageInfo.GetPageSize())
	if err != nil {
		common.ApiError(c, err)
		return
	}
	pageInfo.SetTotal(total)
	pageInfo.SetItems(members)
	common.ApiSuccess(c, pageInfo)
}

type quotaPlanOption struct {
	Id          int    `json:"id"`
	Title       string `json:"title"`
	TotalAmount int64  `json:"total_amount"`
}

// ListQuotaPlans is the tiers the caller may set, smallest first; a non-admin stops at the
// manager limit.
func ListQuotaPlans(c *gin.Context) {
	if quotaManagersDisabled(c) {
		return
	}
	var plans []model.SubscriptionPlan
	if err := model.DB.Where("enabled = ?", true).Find(&plans).Error; err != nil {
		common.ApiError(c, err)
		return
	}
	limit := int64(0)
	if !isAdminCaller(c) {
		limit = operation_setting.GetQuotaManagerMaxAmount()
	}
	options := make([]quotaPlanOption, 0, len(plans))
	for _, plan := range plans {
		if model.QuotaAmountWithin(plan.TotalAmount, limit) {
			options = append(options, quotaPlanOption{Id: plan.Id, Title: plan.Title, TotalAmount: plan.TotalAmount})
		}
	}
	// 0 is unlimited, the highest tier.
	rank := func(total int64) int64 {
		if total == 0 {
			return math.MaxInt64
		}
		return total
	}
	slices.SortFunc(options, func(a, b quotaPlanOption) int {
		return cmp.Or(cmp.Compare(rank(a.TotalAmount), rank(b.TotalAmount)), cmp.Compare(a.Id, b.Id))
	})
	common.ApiSuccess(c, gin.H{"plans": options, "manager_max_amount": limit,
		"locked_reset_max_amount": operation_setting.GetQuotaLockedResetMaxAmount()})
}

type quotaMemberUpdateRequest struct {
	// 0 keeps the tier.
	PlanId int `json:"plan_id"`
	// Locked keeps the member at this quota: paused once used up, no automatic raise.
	Locked bool `json:"locked"`
}

// UpdateQuotaMember lets the member's quota manager (or an administrator) set the tier and lock it.
func UpdateQuotaMember(c *gin.Context) {
	if quotaManagersDisabled(c) {
		return
	}
	memberId, err := strconv.Atoi(c.Param("id"))
	if err != nil || memberId <= 0 {
		common.ApiErrorT(c, "Invalid user ID")
		return
	}
	var req quotaMemberUpdateRequest
	if err := common.DecodeJson(c.Request.Body, &req); err != nil || req.PlanId < 0 {
		common.ApiErrorT(c, "Invalid parameters")
		return
	}
	actorId := c.GetInt("id")
	admin := isAdminCaller(c)
	if !admin {
		if memberId == actorId {
			common.ApiErrorT(c, "You cannot change your own quota")
			return
		}
		resolution, err := model.ResolveQuotaManagers(memberId)
		if err != nil {
			common.ApiError(c, err)
			return
		}
		if !resolution.Has(actorId) {
			common.ApiErrorT(c, "You do not manage this user's quota")
			return
		}
		limit := operation_setting.GetQuotaManagerMaxAmount()
		if req.PlanId > 0 {
			plan, err := model.GetSubscriptionPlanById(req.PlanId)
			if err != nil || !plan.Enabled {
				common.ApiErrorT(c, "The selected quota tier does not exist or is disabled")
				return
			}
			if !model.QuotaAmountWithin(plan.TotalAmount, limit) {
				common.ApiErrorT(c, "This quota tier is above what you can set")
				return
			}
		}
	}
	change, err := model.SetUserQuotaByManager(memberId, req.PlanId, req.Locked, actorId)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	member, err := model.GetUserById(memberId, false)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	model.RecordAuditLog(c, model.AuditLog{
		UserId: actorId, ActorRole: c.GetInt("role"), Category: model.AuditCategoryOperation,
		Action: model.AuditActionQuotaPolicySet, Content: "Quota of user " + member.Username + " set, plan: " + change.Plan.Title, Success: true,
		Other: model.AuditOther{Op: &model.AuditOperation{Action: model.AuditActionQuotaPolicySet, Params: model.AuditFields{
			"member_id": memberId, "member_name": member.Username, "plan": change.Plan.Title, "amount": change.Plan.TotalAmount,
			"previous_amount": change.PreviousTotal, "locked": req.Locked,
		}}},
	})
	actor, err := model.GetUserById(actorId, false)
	if err == nil {
		gopool.Go(func() {
			if err := service.NotifyQuotaPolicyChanged(context.Background(), actor, member, change); err != nil {
				common.SysError(common.LogText("failed to send the quota change notice of user %d: %s", memberId, err.Error()))
			}
		})
	}
	// An unlocked used-up tier rises now, a locked one is paused now, without waiting for a charge.
	service.RaiseQuotaTierAfterCharge(memberId)
	common.ApiSuccess(c, gin.H{
		"plan_id": change.Plan.Id, "plan_title": change.Plan.Title, "amount_total": change.Plan.TotalAmount,
		"amount_used": change.AmountUsed, "locked": change.Policy.Locked,
	})
}

// Quota manager grants in the permission settings, administrators only.

func ListQuotaManagerGrants(c *gin.Context) {
	listDataGrants(c, model.QuotaManagerGrant)
}

func GetQuotaManagerGrant(c *gin.Context) {
	getDataGrant(c, model.QuotaManagerGrant)
}

func UpdateQuotaManagerGrant(c *gin.Context) {
	updateDataGrant(c, model.QuotaManagerGrant)
}

func DeleteQuotaManagerGrant(c *gin.Context) {
	deleteDataGrant(c, model.QuotaManagerGrant)
}

// PreviewQuotaManagerGrant lists whose quota managers a save would change.
func PreviewQuotaManagerGrant(c *gin.Context) {
	managerId, err := strconv.Atoi(c.Param("manager_id"))
	if err != nil || managerId <= 0 {
		common.ApiErrorT(c, "Invalid user ID")
		return
	}
	var req userDataScopeRequest
	if err := common.DecodeJson(c.Request.Body, &req); err != nil {
		common.ApiErrorT(c, "Invalid parameters")
		return
	}
	for _, path := range req.OrgPaths {
		if !strings.Contains(strings.Trim(strings.TrimSpace(path), "/"), "/") {
			common.ApiErrorT(c, "A business unit can only be granted for viewing data")
			return
		}
	}
	changes, err := model.PreviewQuotaManagerGrant(managerId, req.MemberIds, req.OrgPaths)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, gin.H{"changes": changes})
}
