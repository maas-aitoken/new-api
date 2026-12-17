package service

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// quotaTeamLink is the team quota page of the console, empty without a console URL.
func quotaTeamLink() string {
	if base := operation_setting.GetQuotaConsoleURL(); base != "" {
		return base + "/team-quota"
	}
	return ""
}

// quotaManagerContactText names the user's quota managers ("Name（email）"), or the
// administrators when nobody manages the user.
func quotaManagerContactText(userId int, lang string) (string, error) {
	resolution, err := model.ResolveQuotaManagers(userId)
	if err != nil {
		return "", err
	}
	return quotaContactText(resolution.Managers, lang), nil
}

func quotaContactText(managers []model.QuotaManagerContact, lang string) string {
	if len(managers) == 0 {
		return i18n.Translate(lang, i18n.MsgNotifyQuotaContactAdmin)
	}
	parts := make([]string, 0, len(managers))
	for _, manager := range managers {
		parts = append(parts, i18n.Translate(lang, i18n.MsgNotifyQuotaContact, map[string]any{"Name": manager.Name, "Email": manager.Email}))
	}
	return strings.Join(parts, i18n.Translate(lang, i18n.MsgNotifyQuotaContactSeparator))
}

// quotaTierLockMessage is the error a locked user's API client gets.
func quotaTierLockMessage(c *gin.Context, lock model.QuotaTierLock) string {
	lang := i18n.StatedLang(c)
	contact, err := quotaManagerContactText(lock.UserId, lang)
	if err != nil {
		common.SysError(common.LogText("failed to resolve the quota managers of user %d: %s", lock.UserId, err.Error()))
		contact = i18n.Translate(lang, i18n.MsgNotifyQuotaContactAdmin)
	}
	return i18n.T(c, i18n.MsgQuotaTierLocked, map[string]any{
		"Used": quotaAmountText(lock.AmountUsed), "Total": quotaTierText(lock.AmountTotal), "Contact": contact,
	})
}

// recordManagerConsoleNotices copies a notice about the member to each manager's console bell.
func recordManagerConsoleNotices(managers []model.QuotaManagerContact, actorId int, member *model.User, action string, content string, params model.AuditFields) {
	for _, manager := range managers {
		if manager.Id == actorId {
			continue
		}
		managerUser, err := model.GetUserById(manager.Id, false)
		if err != nil {
			continue
		}
		copied := model.AuditFields{"member_id": member.Id, "member_name": quotaNoticeName(member), "member_email": member.Email}
		for key, value := range params {
			copied[key] = value
		}
		recordQuotaConsoleNotice(managerUser, action, content, copied)
	}
}

// notifyQuotaTierLock tells the user and the quota managers once per lock of a subscription at
// its quota. A notice the cloud platform refused is retried by the next run.
func notifyQuotaTierLock(ctx context.Context, lock model.QuotaTierLock) error {
	claimed, err := model.ClaimQuotaTierLockAlert(lock.SubscriptionId, lock.AmountTotal)
	if err != nil || !claimed {
		return err
	}
	common.SysLog(common.LogText("quota tier of user %d locked at %d (used %d)", lock.UserId, lock.AmountTotal, lock.AmountUsed))
	user, err := model.GetUserById(lock.UserId, false)
	if err != nil {
		return err
	}
	resolution, err := model.ResolveQuotaManagers(lock.UserId)
	if err != nil {
		return errors.Join(err, model.ReleaseQuotaTierLockAlert(lock.SubscriptionId))
	}
	params := map[string]any{
		"Name": quotaNoticeName(user), "Email": user.Email, "Used": quotaAmountText(lock.AmountUsed),
		"Total": quotaTierText(lock.AmountTotal), "Contact": quotaContactText(resolution.Managers, ""), "Link": quotaTeamLink(),
	}
	if quotaNoticeConfigured() && user.Email != "" {
		notice := quotaIncreaseNotice{Email: user.Email, Message: i18n.Translate("", i18n.MsgNotifyQuotaTierLocked, params)}
		if emails := quotaManagerEmails(resolution.Managers, 0); len(emails) > 0 {
			notice.LeaderMessage = i18n.Translate("", i18n.MsgNotifyQuotaTierLockedLeader, params)
			notice.LeaderEmails = emails
		}
		if err := postQuotaNotice(ctx, common.QuotaIncreaseNotifyUrl, notice); err != nil {
			return errors.Join(err, model.ReleaseQuotaTierLockAlert(lock.SubscriptionId))
		}
	}
	fields := model.AuditFields{"used": lock.AmountUsed, "amount": lock.AmountTotal, "plan": lock.PlanTitle, "contact": params["Contact"]}
	recordQuotaConsoleNotice(user, model.AuditActionQuotaTierLocked, "Subscription quota tier locked, plan: "+lock.PlanTitle, fields)
	recordManagerConsoleNotices(resolution.Managers, 0, user, model.AuditActionQuotaTierLocked, "Team member's quota tier locked, plan: "+lock.PlanTitle, fields)
	return nil
}

// quotaPolicyText is the lock part of a policy change notice.
func quotaPolicyText(policy model.UserQuotaPolicy) string {
	if policy.Locked {
		return i18n.Translate("", i18n.MsgNotifyQuotaPolicyLocked)
	}
	return i18n.Translate("", i18n.MsgNotifyQuotaPolicyUnlocked)
}

// rootAccountDisplayName is the display name new-api gives the root account at setup.
const rootAccountDisplayName = "Root User"

// NotifyQuotaPolicyChanged tells the member, and the other quota managers, what a manager set. An
// administrator who does not manage the member is named as one ("管理员 admin").
func NotifyQuotaPolicyChanged(ctx context.Context, actor *model.User, member *model.User, change *model.QuotaPolicyChange) error {
	resolution, err := model.ResolveQuotaManagers(member.Id)
	if err != nil {
		return err
	}
	actorName := quotaNoticeName(actor)
	actorAdmin := actor.Role >= common.RoleAdminUser && !resolution.Has(actor.Id)
	if actorAdmin && (strings.TrimSpace(actor.DisplayName) == "" || actor.DisplayName == rootAccountDisplayName) {
		actorName = actor.Username
	}
	actorText := actorName
	if actorAdmin {
		actorText = i18n.Translate("", i18n.MsgNotifyQuotaActorAdmin, map[string]any{"Name": actorName})
	}
	fields := model.AuditFields{
		"actor_name": actorName, "plan": change.Plan.Title, "amount": change.Plan.TotalAmount,
		"previous_amount": change.PreviousTotal, "locked": change.Policy.Locked,
	}
	if actorAdmin {
		fields["actor_admin"] = true
	}
	recordQuotaConsoleNotice(member, model.AuditActionQuotaPolicyChanged, "Subscription quota changed by a quota manager, plan: "+change.Plan.Title, fields)
	recordManagerConsoleNotices(resolution.Managers, actor.Id, member, model.AuditActionQuotaPolicyChanged, "Team member's quota changed, plan: "+change.Plan.Title, fields)
	if !quotaNoticeConfigured() || member.Email == "" {
		return nil
	}
	params := map[string]any{
		"Actor": actorText, "Name": quotaNoticeName(member), "Email": member.Email,
		"Total": quotaTierText(change.Plan.TotalAmount), "Policy": quotaPolicyText(change.Policy),
	}
	notice := quotaIncreaseNotice{Email: member.Email, Message: i18n.Translate("", i18n.MsgNotifyQuotaPolicyChanged, params)}
	// Other managers hear of it; the actor knows. An empty list must not let the cloud pick the TL.
	if emails := quotaManagerEmails(resolution.Managers, actor.Id); len(emails) > 0 {
		notice.LeaderMessage = i18n.Translate("", i18n.MsgNotifyQuotaPolicyChangedLeader, params)
		notice.LeaderEmails = emails
	}
	return postQuotaNotice(ctx, common.QuotaIncreaseNotifyUrl, notice)
}

// quotaTierDropBatch bounds one run; the rest waits for the next.
const quotaTierDropBatch = 200

// NotifyQuotaTierDrops tells each locked member (not the managers) whose tier the monthly reset
// lowered; a refused cloud notice is retried next run.
func NotifyQuotaTierDrops(ctx context.Context) (map[string]any, error) {
	drops, err := model.ListSubscriptionTierDropNotices(quotaTierDropBatch)
	if err != nil {
		return nil, err
	}
	sent, failed := 0, 0
	var firstErr error
	for _, drop := range drops {
		user, err := model.GetUserById(drop.UserId, false)
		if err != nil {
			// A deleted user hears nothing.
			if errors.Is(err, gorm.ErrRecordNotFound) {
				if err := model.DeleteSubscriptionTierDropNotice(drop.Id); err != nil {
					return map[string]any{"sent": sent, "failed": failed}, err
				}
				continue
			}
			return map[string]any{"sent": sent, "failed": failed}, err
		}
		contact, err := quotaManagerContactText(drop.UserId, "")
		if err != nil {
			return map[string]any{"sent": sent, "failed": failed}, err
		}
		if quotaNoticeConfigured() && user.Email != "" {
			message := i18n.Translate("", i18n.MsgNotifyQuotaTierDropped, map[string]any{
				"Used": quotaAmountText(drop.LastUsed), "Total": quotaTierText(drop.ToAmount), "From": quotaTierText(drop.FromAmount), "Contact": contact,
			})
			if err := postQuotaNotice(ctx, common.QuotaIncreaseNotifyUrl, quotaIncreaseNotice{Email: user.Email, Message: message}); err != nil {
				failed++
				if firstErr == nil {
					firstErr = fmt.Errorf("user %d: %w", drop.UserId, err)
				}
				continue
			}
		}
		recordQuotaConsoleNotice(user, model.AuditActionQuotaTierDropped, "Subscription quota tier lowered at the monthly reset", model.AuditFields{
			"used": drop.LastUsed, "amount": drop.ToAmount, "previous_amount": drop.FromAmount, "contact": contact,
		})
		if err := model.DeleteSubscriptionTierDropNotice(drop.Id); err != nil {
			return map[string]any{"sent": sent, "failed": failed}, err
		}
		sent++
	}
	result := map[string]any{"due": len(drops), "sent": sent, "failed": failed}
	if firstErr != nil {
		return result, fmt.Errorf("%d tier drop notices failed, first: %w", failed, firstErr)
	}
	return result, nil
}

// RequestQuotaIncreaseFromManagers asks the user's quota managers to change the quota, when the
// policy keeps the user from raising it; every request is sent. It returns who was asked.
func RequestQuotaIncreaseFromManagers(ctx context.Context, user *model.User, used int64, total int64) ([]model.QuotaManagerContact, error) {
	resolution, err := model.ResolveQuotaManagers(user.Id)
	if err != nil {
		return nil, err
	}
	params := map[string]any{
		"Name": quotaNoticeName(user), "Email": user.Email, "Used": quotaAmountText(used), "Total": quotaTierText(total), "Link": quotaTeamLink(),
	}
	fields := model.AuditFields{"used": used, "amount": total, "contact": quotaContactText(resolution.Managers, "")}
	recordQuotaConsoleNotice(user, model.AuditActionQuotaIncreaseRequested, "Quota increase requested from the quota managers", fields)
	recordManagerConsoleNotices(resolution.Managers, 0, user, model.AuditActionQuotaIncreaseRequested, "Team member requested a quota increase", fields)
	emails := quotaManagerEmails(resolution.Managers, 0)
	if !quotaNoticeConfigured() || user.Email == "" || len(emails) == 0 {
		return resolution.Managers, nil
	}
	notice := quotaIncreaseNotice{Email: user.Email, LeaderMessage: i18n.Translate("", i18n.MsgNotifyQuotaIncreaseRequestedLeader, params), LeaderEmails: emails}
	return resolution.Managers, postQuotaNotice(ctx, common.QuotaIncreaseNotifyUrl, notice)
}
