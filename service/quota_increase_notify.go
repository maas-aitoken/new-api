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
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/bytedance/gopkg/util/gopool"
	"golang.org/x/sync/errgroup"
)

// The URL is set by operators (often an internal host), not users, hence GetHttpClient.
var quotaIncreaseNotifyHTTPClient = GetHttpClient

// quotaIncreaseNotice is the cloud platform's request: Message goes to the user of Email,
// LeaderMessage to LeaderEmails (empty: the cloud platform finds the user's TL), each sent
// verbatim; an empty message is not sent.
type quotaIncreaseNotice struct {
	Email         string   `json:"email"`
	Message       string   `json:"message,omitempty"`
	LeaderMessage string   `json:"leader_message,omitempty"`
	LeaderEmails  []string `json:"leader_emails,omitempty"`
}

const SubscriptionUsageAlertPercent = 80
const tokenDailySpendConcurrency = 10

// quotaNoticeConfigured: a cloud URL to post to, or the dry run that only logs.
func quotaNoticeConfigured() bool {
	return common.QuotaIncreaseNotifyUrl != "" || common.QuotaIncreaseNotifyDryRun
}

// addressQuotaManagers sends the leader message to the user's quota managers when MaaS chooses
// them, and drops it when there are none; otherwise the cloud platform finds the TL.
func addressQuotaManagers(notice *quotaIncreaseNotice, userId int) error {
	if notice.LeaderMessage == "" || !operation_setting.IsQuotaManagerEnabled() {
		return nil
	}
	resolution, err := model.ResolveQuotaManagers(userId)
	if err != nil {
		return err
	}
	notice.LeaderEmails = quotaManagerEmails(resolution.Managers, 0)
	if len(notice.LeaderEmails) == 0 {
		notice.LeaderMessage = ""
	}
	return nil
}

// quotaManagerEmails leaves out the actor (0 = nobody) and managers without an email.
func quotaManagerEmails(managers []model.QuotaManagerContact, actorId int) []string {
	emails := make([]string, 0, len(managers))
	for _, manager := range managers {
		if manager.Id != actorId && manager.Email != "" {
			emails = append(emails, manager.Email)
		}
	}
	return emails
}

// NotifyQuotaIncrease tells the user's TL through QUOTA_INCREASE_NOTIFY_URL (empty sends
// nothing). previousTotal 0 = no tier before, newTotal 0 = unlimited.
func NotifyQuotaIncrease(user *model.User, previousTotal int64, newTotal int64) error {
	if !quotaNoticeConfigured() {
		return nil
	}
	params := map[string]any{"Name": quotaNoticeName(user), "Email": user.Email, "From": quotaTierText(previousTotal), "To": quotaTierText(newTotal),
		"Link": quotaTeamLink()}
	key := i18n.MsgNotifyQuotaIncreasedFirst
	if previousTotal > 0 {
		key = i18n.MsgNotifyQuotaIncreased
	}
	// With quota managers the TL can change the quota on the team quota page.
	if operation_setting.IsQuotaManagerEnabled() {
		key = i18n.MsgNotifyQuotaIncreasedFirstManage
		if previousTotal > 0 {
			key = i18n.MsgNotifyQuotaIncreasedManage
		}
	}
	notice := quotaIncreaseNotice{Email: user.Email, LeaderMessage: i18n.Translate("", key, params)}
	if err := addressQuotaManagers(&notice, user.Id); err != nil {
		return err
	}
	return postQuotaNotice(context.Background(), common.QuotaIncreaseNotifyUrl, notice)
}

func NotifyTokenDailySpend(ctx context.Context) (map[string]any, error) {
	if common.TokenSpendNotifyUrl == "" {
		return nil, nil
	}
	dayStart := model.DailySpendPeriodStart()
	usage, err := model.TokensQuotaSince(dayStart)
	if err != nil {
		return nil, err
	}
	ids := make([]int, 0, len(usage))
	for id := range usage {
		ids = append(ids, id)
	}
	tokens, err := model.TokensDailySpendAlertCandidates(ids)
	if err != nil {
		return nil, err
	}

	var mu sync.Mutex
	sent, failed := 0, 0
	var firstErr error
	// 发/记失败只累加计数，不让这把 Key 的错误拖垮别人：errgroup 用来限流和等待，
	// 不用它的首错取消语义，所以每个 g.Go 一律返回 nil。
	record := func(err error) {
		mu.Lock()
		defer mu.Unlock()
		if err == nil {
			sent++
			return
		}
		failed++
		if firstErr == nil {
			firstErr = err
		}
	}

	g, gCtx := errgroup.WithContext(ctx)
	g.SetLimit(tokenDailySpendConcurrency)
	for i := range tokens {
		token := &tokens[i]
		threshold := int64(token.DailySpendAlert)
		if threshold == 0 {
			threshold = model.DefaultDailySpendAlert()
		}
		if threshold <= 0 {
			continue
		}
		// 跨天后昨天的档数按 0 算，于是今天第一次越过阈值就会提醒。
		alerted := 0
		if token.DailyAlertAt >= dayStart {
			alerted = token.DailyAlertStep
		}
		step := int(usage[token.Id] / threshold)
		if step <= alerted {
			continue
		}
		if gCtx.Err() != nil {
			break
		}
		// 循环变量已在上面取了 &tokens[i] / step，闭包直接捕获，Go 1.22+ 无需复制。
		g.Go(func() error {
			user, err := model.GetUserById(token.UserId, false) // 邮箱在主库的 users 表
			if err != nil || user.Email == "" {
				return nil // 没邮箱不是失败，直接跳过
			}
			// Over 是超出单日额度的部分（今日消费 - 阈值）
			message := i18n.Translate("", i18n.MsgNotifyTokenDailySpend, map[string]any{
				"Key":   token.Name,
				"Used":  quotaAmountText(usage[token.Id]),
				"Limit": quotaAmountText(threshold),
				"Over":  quotaAmountText(usage[token.Id] - threshold),
			})
			if err := postQuotaNotice(gCtx, common.TokenSpendNotifyUrl,
				quotaIncreaseNotice{Email: user.Email, Message: message}); err != nil {
				record(fmt.Errorf("token %d: %w", token.Id, err))
				return nil
			}
			if err := model.MarkTokenDailySpendAlerted(token.Id, dayStart, step); err != nil {
				record(fmt.Errorf("token %d mark: %w", token.Id, err))
				return nil
			}
			record(nil)
			return nil
		})
	}
	_ = g.Wait()

	result := map[string]any{"spending": len(tokens), "sent": sent, "failed": failed}
	if firstErr != nil {
		return result, fmt.Errorf("%d daily spend notices failed, first: %w", failed, firstErr)
	}
	return result, nil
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
// changed. A tier that stays used up under its policy is locked and told once instead.
// A failed raise notice is only logged.
func raiseUsedUpQuotaTier(ctx context.Context, userId int) (bool, error) {
	raise, lock, err := model.AutoIncreaseUserSubscriptionQuota(userId)
	if err != nil {
		return false, err
	}
	if raise != nil {
		common.SysLog(common.LogText("quota of user %d raised automatically from %d to %d (used %d)", userId, raise.PreviousTotal, raise.Plan.TotalAmount, raise.AmountUsed))
	}
	if lock != nil {
		// The lock notice names the tier the user stopped at, raised or not.
		return raise != nil, notifyQuotaTierLock(ctx, *lock)
	}
	if raise == nil {
		return false, nil
	}
	user, err := model.GetUserById(userId, false)
	if err == nil {
		recordQuotaConsoleNotice(user, model.AuditActionQuotaAutoIncrease, "Subscription quota raised automatically, plan: "+raise.Plan.Title, model.AuditFields{
			"plan": raise.Plan.Title, "amount": raise.Plan.TotalAmount, "previous_amount": raise.PreviousTotal, "used": raise.AmountUsed,
		})
		if quotaNoticeConfigured() {
			params := map[string]any{
				"Name": quotaNoticeName(user), "Email": user.Email, "Used": quotaAmountText(raise.AmountUsed),
				"From": quotaTierText(raise.PreviousTotal), "To": quotaTierText(raise.Plan.TotalAmount),
				"Link": quotaTeamLink(),
			}
			leaderKey := i18n.MsgNotifyQuotaAutoLeader
			if operation_setting.IsQuotaManagerEnabled() {
				leaderKey = i18n.MsgNotifyQuotaAutoLeaderManage
			}
			notice := quotaIncreaseNotice{
				Email:         user.Email,
				Message:       i18n.Translate("", i18n.MsgNotifyQuotaAutoIncreased, params),
				LeaderMessage: i18n.Translate("", leaderKey, params),
			}
			if err = addressQuotaManagers(&notice, userId); err == nil {
				err = postQuotaNotice(ctx, common.QuotaIncreaseNotifyUrl, notice)
			}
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
		// A locked quota stops when used up, so the reminder says whom to ask.
		blocked, err := model.IsUserQuotaLocked(sub.UserId)
		if err != nil {
			return map[string]any{"sent": sent, "failed": failed}, err
		}
		if blocked && sub.AmountUsed >= sub.AmountTotal {
			// Already locked: the lock notice said it, a reminder would only repeat it.
			if err := model.RecordSubscriptionUsageAlert(sub); err != nil {
				return map[string]any{"sent": sent, "failed": failed}, err
			}
			continue
		}
		// A locked quota pauses instead of rising: both notices say whom to ask.
		contact := ""
		if blocked {
			if contact, err = quotaManagerContactText(sub.UserId, ""); err != nil {
				return map[string]any{"sent": sent, "failed": failed}, err
			}
		}
		if quotaNoticeConfigured() && user.Email != "" {
			params := map[string]any{
				"Percent": SubscriptionUsageAlertPercent, "Used": quotaAmountText(sub.AmountUsed),
				"Total": quotaAmountText(sub.AmountTotal), "Remaining": quotaAmountText(max(sub.AmountTotal-sub.AmountUsed, 0)),
			}
			key := i18n.MsgNotifyQuotaUsageAlert
			if blocked {
				key = i18n.MsgNotifyQuotaUsageAlertLocked
				params["Contact"] = contact
			}
			if err := postQuotaNotice(ctx, common.QuotaIncreaseNotifyUrl, quotaIncreaseNotice{Email: user.Email, Message: i18n.Translate("", key, params)}); err != nil {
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
		fields := model.AuditFields{"percent": SubscriptionUsageAlertPercent, "used": sub.AmountUsed, "amount": sub.AmountTotal}
		if blocked {
			fields["locked"] = true
			fields["contact"] = contact
		}
		recordQuotaConsoleNotice(user, model.AuditActionQuotaUsageAlert, fmt.Sprintf("Subscription quota usage passed %d%%", SubscriptionUsageAlertPercent), fields)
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

func postQuotaNotice(ctx context.Context, url string, notice quotaIncreaseNotice) error {
	// A leader message with nobody to manage the user is dropped, so there may be nothing left.
	if notice.Message == "" && notice.LeaderMessage == "" {
		return nil
	}
	if notice.Email == "" {
		return errors.New("the user has no email")
	}
	body, err := common.Marshal(notice)
	if err != nil {
		return err
	}
	if common.QuotaIncreaseNotifyDryRun {
		common.SysLog("quota notice (dry run, not sent): " + string(body))
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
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
