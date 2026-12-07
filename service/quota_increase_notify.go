package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/bytedance/gopkg/util/gopool"
)

// The URL is set by operators (often an internal host), not users, hence GetHttpClient.
var quotaIncreaseNotifyHTTPClient = GetHttpClient

// quotaIncreaseNotice is the cloud platform's request: Message goes to the user of Email,
// LeaderMessage to that user's TL, each sent verbatim; an empty one is not sent.
type quotaIncreaseNotice struct {
	Email         string `json:"email"`
	Message       string `json:"message,omitempty"`
	LeaderMessage string `json:"leader_message,omitempty"`
}

const SubscriptionUsageAlertPercent = 80

// NotifyQuotaIncrease tells the user's TL through QUOTA_INCREASE_NOTIFY_URL (empty sends
// nothing). previousTotal 0 = no tier before, newTotal 0 = unlimited.
func NotifyQuotaIncrease(user *model.User, previousTotal int64, newTotal int64) error {
	if common.QuotaIncreaseNotifyUrl == "" {
		return nil
	}
	params := map[string]any{"Name": quotaNoticeName(user), "Email": user.Email, "From": quotaTierText(previousTotal), "To": quotaTierText(newTotal)}
	key := i18n.MsgNotifyQuotaIncreasedFirst
	if previousTotal > 0 {
		key = i18n.MsgNotifyQuotaIncreased
	}
	return postQuotaNotice(context.Background(), quotaIncreaseNotice{Email: user.Email, LeaderMessage: i18n.Translate("", key, params)})
}

// quotaTierRaiseGo runs the raise after a charge; tests replace it to run inline.
var quotaTierRaiseGo = gopool.Go

// RaiseQuotaTierAfterCharge raises the user's tier in the background when a subscription
// charge used it up, so the raise and its notice follow the request that went over.
func RaiseQuotaTierAfterCharge(userId int) {
	if !operation_setting.IsQuotaTierEnabled() || userId <= 0 {
		return
	}
	quotaTierRaiseGo(func() {
		if _, err := raiseUsedUpQuotaTier(context.Background(), userId); err != nil {
			common.SysError(common.LogText("failed to raise the quota tier of user %d: %s", userId, err.Error()))
		}
	})
}

// RaiseUsedUpQuotaTiers catches used-up tiers that no charge raised (a raise that failed,
// a tier bound already past its quota). A raise stands when its notice fails.
func RaiseUsedUpQuotaTiers(ctx context.Context) (map[string]any, error) {
	userIds, err := model.UsedUpQuotaTierUsers()
	if err != nil {
		return nil, err
	}
	raised, failed := 0, 0
	var firstErr error
	for _, userId := range userIds {
		if err := ctx.Err(); err != nil {
			return map[string]any{"raised": raised, "failed": failed}, err
		}
		ok, err := raiseUsedUpQuotaTier(ctx, userId)
		if err != nil {
			failed++
			if firstErr == nil {
				firstErr = fmt.Errorf("user %d: %w", userId, err)
			}
			continue
		}
		if ok {
			raised++
		}
	}
	result := map[string]any{"used_up": len(userIds), "raised": raised, "failed": failed}
	if firstErr != nil {
		return result, fmt.Errorf("%d automatic quota increases failed, first: %w", failed, firstErr)
	}
	return result, nil
}

// raiseUsedUpQuotaTier raises one used-up user and sends the notice; false when nothing
// changed. A failed notice is only logged.
func raiseUsedUpQuotaTier(ctx context.Context, userId int) (bool, error) {
	raise, err := model.AutoIncreaseUserSubscriptionQuota(userId)
	if err != nil || raise == nil {
		return false, err
	}
	common.SysLog(common.LogText("quota of user %d raised automatically from %d to %d (used %d)", userId, raise.PreviousTotal, raise.Plan.TotalAmount, raise.AmountUsed))
	user, err := model.GetUserById(userId, false)
	if err == nil {
		recordQuotaConsoleNotice(user, model.AuditActionQuotaAutoIncrease, "Subscription quota raised automatically, plan: "+raise.Plan.Title, model.AuditFields{
			"plan": raise.Plan.Title, "amount": raise.Plan.TotalAmount, "previous_amount": raise.PreviousTotal, "used": raise.AmountUsed,
		})
		if common.QuotaIncreaseNotifyUrl != "" {
			params := map[string]any{
				"Name": quotaNoticeName(user), "Email": user.Email, "Used": quotaAmountText(raise.AmountUsed),
				"From": quotaTierText(raise.PreviousTotal), "To": quotaTierText(raise.Plan.TotalAmount),
			}
			err = postQuotaNotice(ctx, quotaIncreaseNotice{
				Email:         user.Email,
				Message:       i18n.Translate("", i18n.MsgNotifyQuotaAutoIncreased, params),
				LeaderMessage: i18n.Translate("", i18n.MsgNotifyQuotaAutoLeader, params),
			})
		}
	}
	if err != nil {
		common.SysError(common.LogText("failed to send quota increase notice of user %d: %s", userId, err.Error()))
	}
	return true, nil
}

// NotifySubscriptionUsage tells each due user once on the console and, with QUOTA_INCREASE_NOTIFY_URL
// set, through the cloud platform. A refused cloud notice is retried next run; the console one waits
// for it so neither repeats.
func NotifySubscriptionUsage(ctx context.Context) (map[string]any, error) {
	subs, err := model.DueSubscriptionUsageAlerts(SubscriptionUsageAlertPercent)
	if err != nil {
		return nil, err
	}
	sent, failed := 0, 0
	var firstErr error
	for i := range subs {
		sub := &subs[i]
		user, err := model.GetUserById(sub.UserId, false)
		if err != nil {
			continue
		}
		if common.QuotaIncreaseNotifyUrl != "" && user.Email != "" {
			message := i18n.Translate("", i18n.MsgNotifyQuotaUsageAlert, map[string]any{
				"Percent": SubscriptionUsageAlertPercent, "Used": quotaAmountText(sub.AmountUsed),
				"Total": quotaAmountText(sub.AmountTotal), "Remaining": quotaAmountText(max(sub.AmountTotal-sub.AmountUsed, 0)),
			})
			if err := postQuotaNotice(ctx, quotaIncreaseNotice{Email: user.Email, Message: message}); err != nil {
				failed++
				if firstErr == nil {
					firstErr = fmt.Errorf("user %d: %w", sub.UserId, err)
				}
				continue
			}
		}
		if err := model.RecordSubscriptionUsageAlert(sub); err != nil {
			return map[string]any{"sent": sent, "failed": failed}, err
		}
		recordQuotaConsoleNotice(user, model.AuditActionQuotaUsageAlert, fmt.Sprintf("Subscription quota usage passed %d%%", SubscriptionUsageAlertPercent), model.AuditFields{
			"percent": SubscriptionUsageAlertPercent, "used": sub.AmountUsed, "amount": sub.AmountTotal,
		})
		sent++
	}
	result := map[string]any{"due": len(subs), "sent": sent, "failed": failed}
	if firstErr != nil {
		return result, fmt.Errorf("%d usage notices failed, first: %w", failed, firstErr)
	}
	return result, nil
}

// recordQuotaConsoleNotice adds a quota notice to the user's audit log for the console bell (the TL
// hears only through the cloud platform); ActorRole is the user's role so their self view lists it.
func recordQuotaConsoleNotice(user *model.User, action string, content string, params model.AuditFields) {
	model.RecordAuditLog(nil, model.AuditLog{
		UserId: user.Id, Username: user.Username, ActorRole: user.Role, Category: model.AuditCategoryOperation,
		AuthMethod: "system", Action: action, Content: content, Status: http.StatusOK, Success: true,
		Other: model.AuditOther{Op: &model.AuditOperation{Action: action, Params: params}},
	})
}

func postQuotaNotice(ctx context.Context, notice quotaIncreaseNotice) error {
	if notice.Email == "" {
		return errors.New("the user has no email")
	}
	body, err := common.Marshal(notice)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, common.QuotaIncreaseNotifyUrl, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("create quota notice request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if common.QuotaIncreaseNotifyPlatId != "" {
		// Assigned directly so HTTP/1.1 sends platId, not Platid.
		req.Header["platId"] = []string{common.QuotaIncreaseNotifyPlatId}
	}
	client := quotaIncreaseNotifyHTTPClient()
	if client == nil {
		return errors.New("HTTP client is not initialized")
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("send quota notice: %w", err)
	}
	defer CloseResponseBodyGracefully(resp)
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("quota notice returned HTTP %d: %s", resp.StatusCode, snippet)
	}
	return nil
}

// quotaNoticeName names the user in a notice: the display name, else the username.
func quotaNoticeName(user *model.User) string {
	if user.DisplayName != "" {
		return user.DisplayName
	}
	return user.Username
}

// quotaTierText is a tier amount; 0 is unlimited.
func quotaTierText(total int64) string {
	if total == 0 {
		return i18n.Translate("", i18n.MsgNotifyQuotaUnlimited)
	}
	return quotaAmountText(total)
}

// quotaAmountText is in the display currency, rounded to cents (¥3000, not ¥2999.999999).
func quotaAmountText(total int64) string {
	displayType := operation_setting.GetQuotaDisplayType()
	if displayType == operation_setting.QuotaDisplayTypeTokens {
		return strconv.FormatInt(total, 10)
	}
	amount := float64(total) / common.QuotaPerUnit * operation_setting.GetUsdToCurrencyRate(operation_setting.USDExchangeRate)
	symbol := "＄" // USD as logger.FormatQuota writes it
	if displayType == operation_setting.QuotaDisplayTypeCNY || displayType == operation_setting.QuotaDisplayTypeCustom {
		symbol = operation_setting.GetCurrencySymbol()
	}
	return symbol + strconv.FormatFloat(math.Round(amount*100)/100, 'f', -1, 64)
}
