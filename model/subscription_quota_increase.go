package model

import (
	"errors"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"gorm.io/gorm"
)

const SubscriptionSourceQuotaIncrease = "quota_increase"

// userQuotaUsedSince sums quota billed to the account, without iSelf attribution or
// business-scene keys. quota_data lags by the dashboard flush interval.
func userQuotaUsedSince(db *gorm.DB, userId int, since int64) (int64, error) {
	businessTokens := db.Unscoped().Model(&Token{}).Select("id").
		Where("user_id = ? AND scene = ?", userId, string(common.TokenSceneBusiness))
	var used int64
	err := db.Model(&QuotaData{}).
		Where("user_id = ? AND created_at >= ? AND token_id NOT IN (?)", userId, since, businessTokens).
		Select("COALESCE(SUM(quota), 0)").
		Scan(&used).Error
	return used, err
}

// GetUserMonthQuotaUsed is the quota billed since the 1st of this month.
func GetUserMonthQuotaUsed(userId int) (int64, error) {
	now := time.Unix(GetDBTimestamp(), 0)
	return userQuotaUsedSince(DB, userId, time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location()).Unix())
}

// quotaTierAbove treats 0 as unlimited, the highest tier.
func quotaTierAbove(amount int64, than int64) bool {
	if than == 0 {
		return false
	}
	return amount == 0 || amount > than
}

// nextQuotaTier is the smallest enabled plan above amount (-1 = below every plan), the
// lower id first on a tie; nil when there is none.
func nextQuotaTier(plans []SubscriptionPlan, amount int64) *SubscriptionPlan {
	var next *SubscriptionPlan
	for i := range plans {
		plan := &plans[i]
		if !plan.Enabled || !quotaTierAbove(plan.TotalAmount, amount) {
			continue
		}
		if next == nil || quotaTierAbove(next.TotalAmount, plan.TotalAmount) || (next.TotalAmount == plan.TotalAmount && plan.Id < next.Id) {
			next = plan
		}
	}
	return next
}

// QuotaTierRaise is a tier change; PreviousTotal is 0 when the user had no tier.
type QuotaTierRaise struct {
	Plan           SubscriptionPlan
	PreviousTotal  int64
	SubscriptionId int
	AmountUsed     int64
}

// currentSubscription is the one plan changes apply to: the largest active tier.
func currentSubscription(subs []UserSubscription) *UserSubscription {
	var current *UserSubscription
	for i := range subs {
		if current == nil || quotaTierAbove(subs[i].AmountTotal, current.AmountTotal) {
			current = &subs[i]
		}
	}
	return current
}

// switchSubscriptionPlanTx moves sub to next in place: in-flight settlements still
// find it and the used amount carries over. previous may be nil (plan deleted).
// Reports whether the user's group changed. next must be normalized.
func switchSubscriptionPlanTx(tx *gorm.DB, sub *UserSubscription, previous *SubscriptionPlan, next *SubscriptionPlan) (bool, error) {
	updates := map[string]any{
		"plan_id":               next.Id,
		"amount_total":          next.TotalAmount,
		"downgrade_group":       strings.TrimSpace(next.DowngradeGroup),
		"allow_wallet_overflow": *next.AllowWalletOverflow,
	}
	// A different reset period restarts now.
	if previous == nil || NormalizeResetPeriod(previous.QuotaResetPeriod) != NormalizeResetPeriod(next.QuotaResetPeriod) ||
		(NormalizeResetPeriod(next.QuotaResetPeriod) == SubscriptionResetCustom && previous.QuotaResetCustomSeconds != next.QuotaResetCustomSeconds) {
		now := GetDBTimestamp()
		nextReset := calcNextResetTime(time.Unix(now, 0), next, sub.EndTime)
		lastReset := int64(0)
		if nextReset > 0 {
			lastReset = now
		}
		updates["next_reset_time"] = nextReset
		updates["last_reset_time"] = lastReset
	}
	groupChanged := false
	// Keep the group from before the first plan change for restoring on expiry.
	if upgradeGroup := strings.TrimSpace(next.UpgradeGroup); upgradeGroup != "" {
		userGroup, err := getUserGroupByIdTx(tx, sub.UserId)
		if err != nil {
			return false, err
		}
		updates["upgrade_group"] = upgradeGroup
		if userGroup != upgradeGroup {
			if strings.TrimSpace(sub.PrevUserGroup) == "" {
				updates["prev_user_group"] = userGroup
			}
			if err := tx.Model(&User{}).Where("id = ?", sub.UserId).Update("group", upgradeGroup).Error; err != nil {
				return false, err
			}
			groupChanged = true
		}
	}
	return groupChanged, tx.Model(sub).Updates(updates).Error
}

// IncreaseUserSubscriptionQuota moves the user to the next larger enabled plan.
// It also returns the quota of the tier moved off, 0 when the user had none.
func IncreaseUserSubscriptionQuota(userId int) (*SubscriptionPlan, int64, error) {
	raise, err := raiseUserSubscriptionQuota(userId, false)
	if err != nil {
		return nil, 0, err
	}
	return &raise.Plan, raise.PreviousTotal, nil
}

// QuotaIncreaseNeedsManagerError: the user's quota policy keeps the tier from rising, so a
// self-service increase becomes a request to the quota managers.
type QuotaIncreaseNeedsManagerError struct {
	AmountUsed  int64
	AmountTotal int64
}

func (e *QuotaIncreaseNeedsManagerError) Error() string {
	return "quota increase needs the quota manager"
}

// QuotaIncreaseNeedsManager reports whether a self-service increase would become a request: the
// user is locked and a larger tier exists.
func QuotaIncreaseNeedsManager(userId int) (bool, error) {
	locked, err := IsUserQuotaLocked(userId)
	if err != nil || !locked {
		return false, err
	}
	var plans []SubscriptionPlan
	if err := DB.Where("enabled = ?", true).Find(&plans).Error; err != nil {
		return false, err
	}
	var subs []UserSubscription
	if err := activeUserSubscriptions(DB, userId, GetDBTimestamp()).Find(&subs).Error; err != nil {
		return false, err
	}
	floor := int64(-1)
	if current := currentSubscription(subs); current != nil {
		floor = current.AmountTotal
	}
	return nextQuotaTier(plans, floor) != nil, nil
}

// AutoIncreaseUserSubscriptionQuota raises a user whose active subscriptions are all used
// up straight to the smallest enabled plan above the spend, or the largest plan when none
// covers it, within the user's quota policy. raise is nil when nothing changes; lock is set
// when the policy keeps the used-up tier (requests then stop).
func AutoIncreaseUserSubscriptionQuota(userId int) (*QuotaTierRaise, *QuotaTierLock, error) {
	if !operation_setting.IsQuotaTierEnabled() || userId <= 0 {
		return nil, nil, nil
	}
	// It runs after every subscription charge, so users with quota left skip the locks.
	now := common.GetTimestamp()
	var subs []UserSubscription
	if err := activeUserSubscriptions(DB, userId, now).Find(&subs).Error; err != nil {
		return nil, nil, err
	}
	if !quotaTierUsedUp(subs, now) {
		return nil, nil, nil
	}
	raise, err := raiseUserSubscriptionQuota(userId, true)
	if err != nil {
		return nil, nil, err
	}
	lock, err := GetQuotaTierLock(userId)
	return raise, lock, err
}

// quotaTierUsedUp reports whether all of the user's active subscriptions are used up in
// their current period. Quota due for a reset is available: the reset happens when the
// next request is billed.
func quotaTierUsedUp(subs []UserSubscription, now int64) bool {
	for _, sub := range subs {
		if sub.AmountTotal <= 0 || sub.AmountUsed < sub.AmountTotal || (sub.NextResetTime > 0 && sub.NextResetTime <= now) {
			return false
		}
	}
	return len(subs) > 0
}

// raiseUserSubscriptionQuota switches the largest active subscription to a larger plan
// in place, so in-flight settlements still find it and the used amount carries over;
// without one (manual only), the smallest plan is created.
func raiseUserSubscriptionQuota(userId int, auto bool) (*QuotaTierRaise, error) {
	if userId <= 0 {
		return nil, errors.New("invalid userId")
	}
	var raise *QuotaTierRaise
	groupChanged := false
	err := DB.Transaction(func(tx *gorm.DB) error {
		var userRow User
		if err := lockForUpdate(tx).Select("id").Where("id = ?", userId).First(&userRow).Error; err != nil {
			return err
		}
		var plans []SubscriptionPlan
		if err := tx.Find(&plans).Error; err != nil {
			return err
		}
		now := GetDBTimestamp()
		var subs []UserSubscription
		if err := activeUserSubscriptions(lockForUpdate(tx), userId, now).
			Order("id asc").
			Find(&subs).Error; err != nil {
			return err
		}
		current := currentSubscription(subs)

		// Checked again under the locks: a concurrent charge may have raised the user already.
		if auto && !quotaTierUsedUp(subs, now) {
			return nil
		}
		floor := int64(-1)
		if current != nil {
			floor = current.AmountTotal
		}
		// A locked user (managers only) rises only by a quota manager.
		locked, err := userQuotaLocked(tx, userId)
		if err != nil {
			return err
		}
		reachable := plans
		if locked {
			reachable = nil
		}
		found := nextQuotaTier(reachable, floor)
		// Climb until the spend fits, so one change and one notice cover it.
		for auto && found != nil && found.TotalAmount > 0 && found.TotalAmount <= current.AmountUsed {
			higher := nextQuotaTier(reachable, found.TotalAmount)
			if higher == nil {
				break
			}
			found = higher
		}
		if found == nil {
			if auto {
				return nil
			}
			if nextQuotaTier(plans, floor) != nil {
				needsManager := &QuotaIncreaseNeedsManagerError{}
				if current != nil {
					needsManager.AmountUsed, needsManager.AmountTotal = current.AmountUsed, current.AmountTotal
				}
				return needsManager
			}
			if current != nil {
				return common.NewMessage("Already at the highest quota tier")
			}
			return common.NewMessage("No subscription plan is available for a quota increase")
		}
		next := *found
		next.NormalizeDefaults()

		if current == nil {
			sub, err := CreateUserSubscriptionFromPlanTx(tx, userId, &next, SubscriptionSourceQuotaIncrease)
			if err != nil {
				return err
			}
			groupChanged = sub.PrevUserGroup != ""
			// The first increase only raises the limit; this period's spend carries over.
			if err := carryOverPeriodUsageTx(tx, sub, &next); err != nil {
				return err
			}
			raise = &QuotaTierRaise{Plan: next, SubscriptionId: sub.Id, AmountUsed: sub.AmountUsed}
			return nil
		}

		// Read before the switch updates current in memory.
		raise = &QuotaTierRaise{Plan: next, PreviousTotal: current.AmountTotal, SubscriptionId: current.Id, AmountUsed: current.AmountUsed}
		var previous *SubscriptionPlan
		for i := range plans {
			if plans[i].Id == current.PlanId {
				previous = &plans[i]
			}
		}
		changed, err := switchSubscriptionPlanTx(tx, current, previous, &next)
		groupChanged = changed
		return err
	})
	if err != nil || raise == nil {
		return nil, err
	}
	// Only a switched subscription can have its old plan cached.
	if raise.PreviousTotal > 0 {
		_, _ = getSubscriptionPlanInfoCache().DeleteMany([]string{subscriptionPlanInfoCacheKey(raise.SubscriptionId)})
	}
	if groupChanged {
		refreshSubscriptionUserGroupCache(userId, common.LogText("subscription quota increase"))
	}
	return raise, nil
}
