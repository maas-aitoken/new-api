package service

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/bytedance/gopkg/util/gopool"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setQuotaIncreaseNotifyEnv(t *testing.T, url string, platId string) {
	t.Helper()
	previousUrl, previousPlatId := common.QuotaIncreaseNotifyUrl, common.QuotaIncreaseNotifyPlatId
	previousLanguage, previousQuotaPerUnit := common.DefaultLanguage, common.QuotaPerUnit
	previousDisplayType := operation_setting.GetGeneralSetting().QuotaDisplayType
	previousExchangeRate := operation_setting.USDExchangeRate
	previousClient := quotaIncreaseNotifyHTTPClient
	common.QuotaIncreaseNotifyUrl, common.QuotaIncreaseNotifyPlatId = url, platId
	common.DefaultLanguage, common.QuotaPerUnit = "zh-CN", 500_000
	operation_setting.GetGeneralSetting().QuotaDisplayType = operation_setting.QuotaDisplayTypeUSD
	operation_setting.USDExchangeRate = 7.3
	t.Cleanup(func() {
		common.QuotaIncreaseNotifyUrl, common.QuotaIncreaseNotifyPlatId = previousUrl, previousPlatId
		common.DefaultLanguage, common.QuotaPerUnit = previousLanguage, previousQuotaPerUnit
		operation_setting.GetGeneralSetting().QuotaDisplayType = previousDisplayType
		operation_setting.USDExchangeRate = previousExchangeRate
		quotaIncreaseNotifyHTTPClient = previousClient
	})
}

func TestNotifyQuotaIncreaseSendsEmailAndChange(t *testing.T) {
	setQuotaIncreaseNotifyEnv(t, "https://cloud.example.com/api/v1/quota/notify", "plat-&-demo")
	named := &model.User{Username: "zhangsan", DisplayName: "张三", Email: "zhangsan@example.com"}
	unnamed := &model.User{Username: "lisi", Email: "lisi@example.com"}
	for _, tc := range []struct {
		name            string
		user            *model.User
		display         string
		previous, total int64
		message         string
	}{
		{"next tier", named, operation_setting.QuotaDisplayTypeUSD, 1_000_000, 1_250_000, "【Maas平台用户提额通知】您的团队成员 张三（zhangsan@example.com）申请提额，额度已由 ＄2 提升至 ＄2.5（已生效，无需处理）"},
		{"first tier without display name", unnamed, operation_setting.QuotaDisplayTypeUSD, 0, 1_000_000, "【Maas平台用户提额通知】您的团队成员 lisi（lisi@example.com）申请提额，额度已提升至 ＄2（已生效，无需处理）"},
		{"unlimited", named, operation_setting.QuotaDisplayTypeUSD, 10_000_000, 0, "【Maas平台用户提额通知】您的团队成员 张三（zhangsan@example.com）申请提额，额度已由 ＄20 提升至 不限（已生效，无需处理）"},
		// ¥3000 / ¥6000 / ¥1000 tiers as stored at 7.3 CNY per USD.
		{"tiers typed in CNY", named, operation_setting.QuotaDisplayTypeCNY, 205_479_452, 410_958_904, "【Maas平台用户提额通知】您的团队成员 张三（zhangsan@example.com）申请提额，额度已由 ¥3000 提升至 ¥6000（已生效，无需处理）"},
		{"first tier in CNY", unnamed, operation_setting.QuotaDisplayTypeCNY, 0, 68_493_151, "【Maas平台用户提额通知】您的团队成员 lisi（lisi@example.com）申请提额，额度已提升至 ¥1000（已生效，无需处理）"},
		{"token display keeps zeros", named, operation_setting.QuotaDisplayTypeTokens, 1_000_000, 2_500_000, "【Maas平台用户提额通知】您的团队成员 张三（zhangsan@example.com）申请提额，额度已由 1000000 提升至 2500000（已生效，无需处理）"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			operation_setting.GetGeneralSetting().QuotaDisplayType = tc.display
			var sent *http.Request
			var body []byte
			quotaIncreaseNotifyHTTPClient = func() *http.Client {
				return &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					sent = req
					var err error
					body, err = io.ReadAll(req.Body)
					require.NoError(t, err)
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{}`)), Header: make(http.Header)}, nil
				})}
			}

			require.NoError(t, NotifyQuotaIncrease(tc.user, tc.previous, tc.total))
			require.NotNil(t, sent)
			assert.Equal(t, http.MethodPost, sent.Method)
			assert.Equal(t, "https://cloud.example.com/api/v1/quota/notify", sent.URL.String())
			assert.Equal(t, []string{"plat-&-demo"}, sent.Header["platId"])
			assert.Equal(t, "application/json", sent.Header.Get("Content-Type"))
			// A requested increase is told to the TL only: no message for the user.
			want, err := common.Marshal(map[string]string{"email": tc.user.Email, "leader_message": tc.message})
			require.NoError(t, err)
			assert.JSONEq(t, string(want), string(body))
		})
	}
}

func TestNotifySubscriptionUsageSendsOncePastTheThreshold(t *testing.T) {
	db := useQuotaTierTestDB(t, "subscription_usage_notice")
	setQuotaIncreaseNotifyEnv(t, "https://cloud.example.com/notify", "")
	operation_setting.GetGeneralSetting().QuotaDisplayType = operation_setting.QuotaDisplayTypeCNY
	operation_setting.SetQuotaTierEnabled(true)
	t.Cleanup(func() { operation_setting.SetQuotaTierEnabled(false) })

	now := time.Now().Unix()
	// ¥2760 of a ¥3000 tier at 7.3 CNY per USD; the other user is at half.
	for _, seed := range []struct {
		id          int
		total, used int64
	}{{41, 205_479_452, 189_041_096}, {42, 205_479_452, 102_739_726}} {
		name := fmt.Sprintf("usage-user-%d", seed.id)
		require.NoError(t, db.Create(&model.User{Id: seed.id, Username: name, Email: name + "@example.com", AffCode: name, Status: common.UserStatusEnabled}).Error)
		require.NoError(t, db.Create(&model.UserSubscription{UserId: seed.id, PlanId: 1, AmountTotal: seed.total, AmountUsed: seed.used,
			Status: "active", StartTime: now - 3600, EndTime: now + 86400, Source: model.SubscriptionSourceQuotaTier}).Error)
	}
	var notices []quotaIncreaseNotice
	status := http.StatusInternalServerError
	quotaIncreaseNotifyHTTPClient = func() *http.Client {
		return &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			var notice quotaIncreaseNotice
			require.NoError(t, common.Unmarshal(body, &notice))
			notices = append(notices, notice)
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(`{}`)), Header: make(http.Header)}, nil
		})}
	}

	// A refused notice is sent again on the next run, and then no more; the console notice waits for it.
	_, err := NotifySubscriptionUsage(context.Background())
	require.ErrorContains(t, err, "HTTP 500")
	assert.Empty(t, consoleQuotaNotices(t, 41))
	status = http.StatusOK
	for range 2 {
		_, err = NotifySubscriptionUsage(context.Background())
		require.NoError(t, err)
	}
	want := quotaIncreaseNotice{Email: "usage-user-41@example.com",
		Message: "【Maas平台额度使用提醒】您本月额度已使用超过80%：已使用 ¥2760，本月额度 ¥3000，剩余 ¥240（超出后额度将自动提升并通知TL，使用不受影响）"}
	assert.Equal(t, []quotaIncreaseNotice{want, want}, notices)
	assert.Equal(t, []string{`subscription.quota_usage_alert {"amount":205479452,"percent":80,"used":189041096}`}, consoleQuotaNotices(t, 41))
	assert.Empty(t, consoleQuotaNotices(t, 42))

	// Without the cloud platform the console still tells user 42, once, past 80% (¥2700).
	common.QuotaIncreaseNotifyUrl = ""
	require.NoError(t, db.Model(&model.UserSubscription{}).Where("user_id = ?", 42).Update("amount_used", 184_931_507).Error)
	for range 2 {
		_, err = NotifySubscriptionUsage(context.Background())
		require.NoError(t, err)
	}
	assert.Len(t, notices, 2, "nothing more goes to the cloud platform")
	assert.Equal(t, []string{`subscription.quota_usage_alert {"amount":205479452,"percent":80,"used":184931507}`}, consoleQuotaNotices(t, 42))
}

// A tier the monthly reset lowered is told to the member only, once; a refused cloud notice is
// retried and the console notice waits for it.
func TestNotifyQuotaTierDropsTellsTheMemberOnce(t *testing.T) {
	db := useQuotaTierTestDB(t, "quota_tier_drop_notice")
	setQuotaIncreaseNotifyEnv(t, "https://cloud.example.com/notify", "")
	operation_setting.GetGeneralSetting().QuotaDisplayType = operation_setting.QuotaDisplayTypeCNY
	operation_setting.SetQuotaTierEnabled(true)
	operation_setting.SetQuotaManagerSettings(true, 0, "")
	t.Cleanup(func() {
		operation_setting.SetQuotaTierEnabled(false)
		operation_setting.SetQuotaManagerSettings(false, 0, "")
	})
	require.NoError(t, db.Create(&model.User{Id: 91, Username: "lisi", DisplayName: "李四", Email: "lisi@example.com", AffCode: "lisi",
		Status: common.UserStatusEnabled, StraightLineManagerEmail: "tl@example.com"}).Error)
	require.NoError(t, db.Create(&model.User{Id: 92, Username: "tl", DisplayName: "王经理", Email: "tl@example.com", AffCode: "tl",
		Status: common.UserStatusEnabled}).Error)
	// ¥3000 down to ¥500 after ¥450 last month, at 7.3 CNY per USD; user 93 is gone.
	require.NoError(t, db.Create(&model.SubscriptionTierDropNotice{UserId: 91, UserSubscriptionId: 5, PlanId: 2,
		FromAmount: 205_479_452, ToAmount: 34_246_575, LastUsed: 30_821_918, CreatedAt: 1}).Error)
	require.NoError(t, db.Create(&model.SubscriptionTierDropNotice{UserId: 93, UserSubscriptionId: 6, PlanId: 2,
		FromAmount: 205_479_452, ToAmount: 34_246_575, LastUsed: 0, CreatedAt: 1}).Error)

	var notices []quotaIncreaseNotice
	status := http.StatusInternalServerError
	quotaIncreaseNotifyHTTPClient = func() *http.Client {
		return &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			var notice quotaIncreaseNotice
			require.NoError(t, common.Unmarshal(body, &notice))
			notices = append(notices, notice)
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(`{}`)), Header: make(http.Header)}, nil
		})}
	}

	_, err := NotifyQuotaTierDrops(context.Background())
	require.ErrorContains(t, err, "HTTP 500")
	assert.Empty(t, consoleQuotaNotices(t, 91))
	status = http.StatusOK
	for range 2 {
		_, err = NotifyQuotaTierDrops(context.Background())
		require.NoError(t, err)
	}
	want := quotaIncreaseNotice{Email: "lisi@example.com",
		Message: "【Maas平台额度调整通知】您上月使用 ¥450，本月额度已按上月用量调整为 ¥500（原额度 ¥3000），用完后将暂停使用，如需调整请联系 王经理（tl@example.com）"}
	assert.Equal(t, []quotaIncreaseNotice{want, want}, notices, "refused once, then sent once; no leader message")
	assert.Equal(t, []string{`subscription.quota_tier_dropped {"amount":34246575,"contact":"王经理（tl@example.com）","previous_amount":205479452,"used":30821918}`},
		consoleQuotaNotices(t, 91))
	assert.Empty(t, consoleQuotaNotices(t, 92), "the manager is not told")
	var left int64
	require.NoError(t, db.Model(&model.SubscriptionTierDropNotice{}).Count(&left).Error)
	assert.Zero(t, left, "the told notice and the deleted user's are dropped")
}

// useQuotaTierTestDB swaps in a database with more than one connection: subscription billing
// takes row locks and reads the DB time inside its transactions. It is the log database too, for
// the console notices in the audit log.
func useQuotaTierTestDB(t *testing.T, name string) *gorm.DB {
	t.Helper()
	previousDB, previousLogDB := model.DB, model.LOG_DB
	db, err := gorm.Open(sqlite.Open("file:"+name+"?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(4)
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.SubscriptionPlan{}, &model.UserSubscription{},
		&model.SubscriptionPreConsumeRecord{}, &model.SubscriptionUsageAlert{}, &model.AuditLog{},
		&model.UserQuotaManagerUser{}, &model.UserQuotaManagerOrg{}, &model.UserQuotaPolicy{}, &model.SubscriptionTierLockAlert{},
		&model.SubscriptionTierDropNotice{}))
	model.DB, model.LOG_DB = db, db
	model.InvalidateQuotaManagerCache()
	t.Cleanup(func() {
		model.DB, model.LOG_DB = previousDB, previousLogDB
		model.InvalidateQuotaManagerCache()
		_ = sqlDB.Close()
	})
	return db
}

// consoleQuotaNotices lists the system quota notices of userId as the user's own audit view
// returns them to the console bell, newest first: "action params".
func consoleQuotaNotices(t *testing.T, userId int) []string {
	t.Helper()
	logs, _, err := model.GetAuditLogs(model.AuditLogFilter{SelfView: true, UserId: userId, Category: model.AuditCategoryOperation},
		0, 100, common.RoleCommonUser)
	require.NoError(t, err)
	notices := make([]string, 0, len(logs))
	for _, log := range logs {
		require.NotNil(t, log.Other.Op)
		params, err := common.Marshal(log.Other.Op.Params)
		require.NoError(t, err)
		notices = append(notices, log.Action+" "+string(params))
	}
	return notices
}

// The relay info keeps the applied preference because the consume log records it.
func TestQuotaTierBillsSubscriptionWhateverThePreference(t *testing.T) {
	db := useQuotaTierTestDB(t, "quota_tier_billing_preference")
	t.Cleanup(func() { operation_setting.SetQuotaTierEnabled(false) })
	require.NoError(t, db.Create(&model.User{Id: 61, Username: "wallet-fan", AffCode: "wallet-fan", Status: common.UserStatusEnabled, Quota: 1000}).Error)
	require.NoError(t, db.Create(&model.SubscriptionPlan{Id: 1, Title: "v1", Enabled: true, TotalAmount: 500,
		DurationUnit: model.SubscriptionDurationMonth, DurationValue: 1}).Error)
	now := time.Now().Unix()
	sub := &model.UserSubscription{UserId: 61, PlanId: 1, AmountTotal: 500, Status: "active", StartTime: now - 3600, EndTime: now + 86400, Source: "admin"}
	require.NoError(t, db.Create(sub).Error)

	for _, tc := range []struct {
		tiers                bool
		source, appliedPref  string
		walletLeft, usedLeft int64
	}{
		{false, BillingSourceWallet, "wallet_only", 990, 0},
		{true, BillingSourceSubscription, "subscription_first", 990, 10},
	} {
		operation_setting.SetQuotaTierEnabled(tc.tiers)
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{UserId: 61, RequestId: fmt.Sprintf("preference-tiers-%v", tc.tiers), IsPlayground: true,
			OriginModelName: "m", UserSetting: dto.UserSetting{BillingPreference: "wallet_only"}}
		_, apiErr := NewBillingSession(ctx, info, 10)
		require.Nil(t, apiErr)
		assert.Equal(t, tc.source, info.BillingSource, "tiers on: %v", tc.tiers)
		assert.Equal(t, tc.appliedPref, info.UserSetting.BillingPreference)
		var user model.User
		require.NoError(t, db.First(&user, 61).Error)
		assert.EqualValues(t, tc.walletLeft, user.Quota)
		require.NoError(t, db.First(sub, sub.Id).Error)
		assert.Equal(t, tc.usedLeft, sub.AmountUsed)
	}
}

// Under quota tiers a trusted key holds 1 unit of the subscription instead of the estimate;
// limited keys and tiers off still reserve the full estimate.
func TestQuotaTierSkipsSubscriptionPreConsumeForTrustedKeys(t *testing.T) {
	db := useQuotaTierTestDB(t, "quota_tier_trusted_subscription")
	t.Cleanup(func() { operation_setting.SetQuotaTierEnabled(false) })
	require.NoError(t, db.Create(&model.User{Id: 71, Username: "agent-user", AffCode: "agent-user", Status: common.UserStatusEnabled}).Error)
	require.NoError(t, db.Create(&model.SubscriptionPlan{Id: 1, Title: "V1", Enabled: true, TotalAmount: 100000,
		DurationUnit: model.SubscriptionDurationYear, DurationValue: 100}).Error)
	now := time.Now().Unix()
	sub := &model.UserSubscription{UserId: 71, PlanId: 1, AmountTotal: 100000, Status: "active", StartTime: now - 3600, EndTime: now + 86400, Source: "admin"}
	require.NoError(t, db.Create(sub).Error)
	used := func() int64 {
		var row model.UserSubscription
		require.NoError(t, db.First(&row, sub.Id).Error)
		return row.AmountUsed
	}
	open := func(requestId string, unlimited bool, estimate int) (*BillingSession, *relaycommon.RelayInfo) {
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{UserId: 71, RequestId: requestId, IsPlayground: true, TokenUnlimited: unlimited, OriginModelName: "m"}
		session, apiErr := NewBillingSession(ctx, info, estimate)
		require.Nil(t, apiErr)
		info.Billing = session
		return session, info
	}

	operation_setting.SetQuotaTierEnabled(true)
	session, info := open("trusted", true, 9000)
	assert.True(t, session.trusted)
	assert.EqualValues(t, 1, used(), "only a 1-unit hold while the request runs")
	assert.Equal(t, 1, info.FinalPreConsumedQuota)
	require.NoError(t, session.Reserve(20000), "a later reserve, like a tiered group refresh, adds nothing")
	assert.EqualValues(t, 1, used())
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	require.NoError(t, SettleBilling(ctx, info, 300))
	assert.EqualValues(t, 300, used(), "settled to the actual charge")

	failed, _ := open("trusted-failed", true, 9000)
	failed.Refund(ctx)
	require.Eventually(t, func() bool { return used() == 300 }, 5*time.Second, 20*time.Millisecond, "a failed request gives its hold back")

	open("limited-key", false, 9000)
	assert.EqualValues(t, 9300, used(), "a key below the trust amount still reserves the estimate")

	operation_setting.SetQuotaTierEnabled(false)
	open("tiers-off", true, 9000)
	assert.EqualValues(t, 18300, used(), "with tiers off a subscription is refused when used up, so it reserves the estimate")
}

func TestUsedUpQuotaTierIsRaisedAndNotified(t *testing.T) {
	db := useQuotaTierTestDB(t, "raise_used_up_quota_tiers")
	var err error
	setQuotaIncreaseNotifyEnv(t, "https://cloud.example.com/notify", "")
	operation_setting.GetGeneralSetting().QuotaDisplayType = operation_setting.QuotaDisplayTypeCNY
	operation_setting.SetQuotaTierEnabled(true)
	t.Cleanup(func() { operation_setting.SetQuotaTierEnabled(false) })

	quotaTierRaiseGo = func(f func()) { f() }
	t.Cleanup(func() { quotaTierRaiseGo = gopool.Go })

	// ¥3000 and ¥6000 tiers at 7.3 CNY per USD: zhangsan at ¥2900, lisi at ¥2500, wangwu
	// already past ¥3000 with no charge.
	tiers := []int64{205_479_452, 410_958_904}
	for i, total := range tiers {
		require.NoError(t, db.Create(&model.SubscriptionPlan{Id: i + 1, Title: fmt.Sprintf("v%d", i+1), Enabled: true, TotalAmount: total,
			DurationUnit: model.SubscriptionDurationMonth, DurationValue: 1}).Error)
	}
	now := time.Now().Unix()
	subs := map[int]*model.UserSubscription{}
	for _, seed := range []struct {
		id          int
		name, title string
		used        int64
	}{{51, "zhangsan", "张三", 198_630_137}, {52, "lisi", "", 171_232_877}, {53, "wangwu", "王五", 212_328_767}} {
		require.NoError(t, db.Create(&model.User{Id: seed.id, Username: seed.name, DisplayName: seed.title, Email: seed.name + "@example.com",
			AffCode: seed.name, Status: common.UserStatusEnabled}).Error)
		sub := &model.UserSubscription{UserId: seed.id, PlanId: 1, AmountTotal: tiers[0], AmountUsed: seed.used,
			Status: "active", StartTime: now - 3600, EndTime: now + 86400, Source: model.SubscriptionSourceQuotaTier}
		require.NoError(t, db.Create(sub).Error)
		subs[seed.id] = sub
	}
	var notices []quotaIncreaseNotice
	quotaIncreaseNotifyHTTPClient = func() *http.Client {
		return &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			var notice quotaIncreaseNotice
			require.NoError(t, common.Unmarshal(body, &notice))
			notices = append(notices, notice)
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{}`)), Header: make(http.Header)}, nil
		})}
	}

	// A ¥200 charge takes zhangsan past ¥3000: raised and notified by the charge itself;
	// a charge that leaves quota changes nothing.
	settle := func(userId int, quota int) {
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		info := &relaycommon.RelayInfo{UserId: userId, IsPlayground: true, BillingSource: BillingSourceSubscription,
			SubscriptionId: subs[userId].Id, SubscriptionAmountTotal: tiers[0]}
		info.Billing = &BillingSession{relayInfo: info, funding: &SubscriptionFunding{subscriptionId: subs[userId].Id}}
		require.NoError(t, SettleBilling(ctx, info, quota))
	}
	settle(52, 1)
	settle(51, 13_698_630)
	raised := map[int]model.UserSubscription{}
	for _, userId := range []int{51, 52, 53} {
		var sub model.UserSubscription
		require.NoError(t, db.Where("user_id = ?", userId).First(&sub).Error)
		raised[userId] = sub
	}
	assert.Equal(t, 2, raised[51].PlanId)
	assert.Equal(t, tiers[1], raised[51].AmountTotal)
	assert.EqualValues(t, 212_328_767, raised[51].AmountUsed)
	assert.Equal(t, 1, raised[52].PlanId)
	assert.Equal(t, 1, raised[53].PlanId)
	// An automatic raise is told to the user and to the TL.
	autoRaised := func(email, name string) quotaIncreaseNotice {
		return quotaIncreaseNotice{Email: email,
			Message:       "【Maas平台额度自动提升通知】您本月已使用 ¥3100，原额度 ¥3000 已用完，额度已自动提升至 ¥6000（使用不受影响）",
			LeaderMessage: "【Maas平台额度自动提升通知】您的团队成员 " + name + "（" + email + "）本月已使用 ¥3100，原额度 ¥3000 已用完，额度已自动提升至 ¥6000（使用不受影响）"}
	}
	require.Equal(t, []quotaIncreaseNotice{autoRaised("zhangsan@example.com", "张三")}, notices)

	// The sweep raises wangwu, whom no charge raised, then reads raised users at the new
	// quota, so only lisi at ¥2500 gets a usage notice.
	for range 2 {
		_, err = RaiseUsedUpQuotaTiers(context.Background())
		require.NoError(t, err)
		_, err = NotifySubscriptionUsage(context.Background())
		require.NoError(t, err)
	}
	assert.Equal(t, []quotaIncreaseNotice{
		autoRaised("zhangsan@example.com", "张三"),
		autoRaised("wangwu@example.com", "王五"),
		{Email: "lisi@example.com", Message: "【Maas平台额度使用提醒】您本月额度已使用超过80%：已使用 ¥2500，本月额度 ¥3000，剩余 ¥500（超出后额度将自动提升并通知TL，使用不受影响）"},
	}, notices)
	// Each user's console lists their own notice once.
	raisedNotice := func(used int) []string {
		return []string{fmt.Sprintf(`subscription.quota_auto_increase {"amount":410958904,"plan":"v2","previous_amount":205479452,"used":%d}`, used)}
	}
	assert.Equal(t, raisedNotice(212_328_767), consoleQuotaNotices(t, 51))
	assert.Equal(t, raisedNotice(212_328_767), consoleQuotaNotices(t, 53))
	assert.Equal(t, []string{`subscription.quota_usage_alert {"amount":205479452,"percent":80,"used":171232878}`}, consoleQuotaNotices(t, 52))
}

func TestNotifyQuotaIncreaseFailures(t *testing.T) {
	for _, tc := range []struct {
		name  string
		url   string
		email string
		sends int
		err   string
	}{
		{"not configured", "", "alice@example.com", 0, ""},
		{"applicant without email", "https://cloud.example.com/notify", "", 0, "the user has no email"},
		{"refused by the platform", "https://cloud.example.com/notify", "alice@example.com", 1, "HTTP 403: plat id mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setQuotaIncreaseNotifyEnv(t, tc.url, "")
			sends := 0
			quotaIncreaseNotifyHTTPClient = func() *http.Client {
				return &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					sends++
					assert.NotContains(t, req.Header, "platId")
					return &http.Response{StatusCode: http.StatusForbidden, Body: io.NopCloser(strings.NewReader("plat id mismatch")), Header: make(http.Header)}, nil
				})}
			}

			err := NotifyQuotaIncrease(&model.User{Username: "alice", Email: tc.email}, 1_000_000, 2_500_000)
			if tc.err == "" {
				assert.NoError(t, err)
			} else {
				assert.ErrorContains(t, err, tc.err)
			}
			assert.Equal(t, tc.sends, sends)
		})
	}
}

// A tier its policy keeps from rising stops requests without falling back to the wallet; the
// quota managers chosen by MaaS hear of the lock once, of a change, and of a request.
func TestQuotaTierLockStopsRequestsAndTellsManagers(t *testing.T) {
	db := useQuotaTierTestDB(t, "quota_tier_lock_managers")
	setQuotaIncreaseNotifyEnv(t, "https://cloud.example.com/notify", "")
	operation_setting.GetGeneralSetting().QuotaDisplayType = operation_setting.QuotaDisplayTypeCNY
	operation_setting.SetQuotaTierEnabled(true)
	operation_setting.SetQuotaManagerSettings(true, 0, "boss@example.com")
	t.Cleanup(func() {
		operation_setting.SetQuotaTierEnabled(false)
		operation_setting.SetQuotaManagerSettings(false, 0, "")
		common.QuotaIncreaseNotifyDryRun = false
	})
	quotaTierRaiseGo = func(f func()) { f() }
	t.Cleanup(func() { quotaTierRaiseGo = gopool.Go })

	// ¥3000, ¥6000 and ¥10000 at 7.3 CNY per USD.
	tiers := []int64{205_479_452, 410_958_904, 684_931_507}
	for i, total := range tiers {
		require.NoError(t, db.Create(&model.SubscriptionPlan{Id: i + 1, Title: fmt.Sprintf("v%d", i+1), Enabled: true, TotalAmount: total,
			DurationUnit: model.SubscriptionDurationMonth, DurationValue: 1}).Error)
	}
	member := &model.User{Id: 81, Username: "zhangsan", DisplayName: "张三", Email: "zhangsan@example.com", AffCode: "zhangsan",
		Role: common.RoleCommonUser, Status: common.UserStatusEnabled, Quota: 1_000_000_000, StraightLineManagerEmail: "TL@example.com"}
	leader := &model.User{Id: 82, Username: "tl", DisplayName: "李经理", Email: "tl@example.com", AffCode: "tl",
		Role: common.RoleCommonUser, Status: common.UserStatusEnabled}
	require.NoError(t, db.Create(member).Error)
	require.NoError(t, db.Create(leader).Error)
	now := time.Now().Unix()
	require.NoError(t, db.Create(&model.UserSubscription{UserId: 81, PlanId: 1, AmountTotal: tiers[0], AmountUsed: tiers[0], Status: "active",
		StartTime: now - 3600, EndTime: now + 86400, Source: model.SubscriptionSourceQuotaTier}).Error)
	_, err := model.SetUserQuotaByManager(81, 0, true, 82)
	require.NoError(t, err)

	var notices []quotaIncreaseNotice
	quotaIncreaseNotifyHTTPClient = func() *http.Client {
		return &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			var notice quotaIncreaseNotice
			require.NoError(t, common.Unmarshal(body, &notice))
			notices = append(notices, notice)
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{}`)), Header: make(http.Header)}, nil
		})}
	}
	open := func(requestId string) *types.NewAPIError {
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{UserId: 81, RequestId: requestId, IsPlayground: true, TokenUnlimited: true, OriginModelName: "m"}
		_, apiErr := NewBillingSession(ctx, info, 10)
		return apiErr
	}

	// Locked: the client is told whom to ask, and the wallet (allowed as overflow) pays nothing.
	apiErr := open("locked")
	require.NotNil(t, apiErr)
	assert.Equal(t, types.ErrorCodeQuotaTierLocked, apiErr.GetErrorCode())
	assert.Equal(t, http.StatusForbidden, apiErr.StatusCode)
	assert.Equal(t, "本月额度已用完（已使用 ¥3000 / 额度 ¥3000），已暂停使用，请联系 李经理（tl@example.com）调整额度", apiErr.Error())
	var wallet model.User
	require.NoError(t, db.First(&wallet, 81).Error)
	assert.EqualValues(t, 1_000_000_000, wallet.Quota)

	// The sweep tells the lock once, to the member and to the manager MaaS chose; the usage
	// reminder is not repeated on top of it.
	for range 2 {
		_, err = RaiseUsedUpQuotaTiers(context.Background())
		require.NoError(t, err)
		_, err = NotifySubscriptionUsage(context.Background())
		require.NoError(t, err)
	}
	locked := quotaIncreaseNotice{Email: "zhangsan@example.com",
		Message:       "【Maas平台额度暂停通知】您本月已使用 ¥3000，额度 ¥3000 已用完，已暂停使用，请联系 李经理（tl@example.com）调整额度",
		LeaderMessage: "【Maas平台额度暂停通知】您的团队成员 张三（zhangsan@example.com）本月已使用 ¥3000，额度 ¥3000 已用完，已暂停使用，请到 Maas 平台的「团队额度」页面调整",
		LeaderEmails:  []string{"tl@example.com"}}
	require.Equal(t, []quotaIncreaseNotice{locked}, notices)
	lockedFields := `"amount":205479452,"contact":"李经理（tl@example.com）","plan":"v1","used":205479452`
	assert.Equal(t, []string{`subscription.quota_tier_locked {` + lockedFields + `}`}, consoleQuotaNotices(t, 81))
	assert.Equal(t, []string{`subscription.quota_tier_locked {"amount":205479452,"contact":"李经理（tl@example.com）",` +
		`"member_email":"zhangsan@example.com","member_id":81,"member_name":"张三","plan":"v1","used":205479452}`}, consoleQuotaNotices(t, 82))

	// The manager moves the member to ¥6000: the member hears of it, the actor does not.
	change, err := model.SetUserQuotaByManager(81, 2, true, 82)
	require.NoError(t, err)
	require.NoError(t, NotifyQuotaPolicyChanged(context.Background(), leader, member, change))
	require.Equal(t, quotaIncreaseNotice{Email: "zhangsan@example.com", Message: "【Maas平台额度调整通知】李经理 已将您的本月额度调整为 ¥6000，用完后将暂停使用"}, notices[1])
	require.Nil(t, open("after-change"))

	// An administrator who does not manage the member is named as one, by username for the root
	// account's default display name; the manager hears of it too.
	admin := &model.User{Id: 83, Username: "admin", DisplayName: "Root User", AffCode: "admin", Role: common.RoleRootUser, Status: common.UserStatusEnabled}
	require.NoError(t, db.Create(admin).Error)
	model.InvalidateQuotaManagerCache()
	change, err = model.SetUserQuotaByManager(81, 0, true, 83)
	require.NoError(t, err)
	require.NoError(t, NotifyQuotaPolicyChanged(context.Background(), admin, member, change))
	require.Len(t, notices, 3)
	assert.Equal(t, quotaIncreaseNotice{Email: "zhangsan@example.com",
		Message:       "【Maas平台额度调整通知】管理员 admin 已将您的本月额度调整为 ¥6000，用完后将暂停使用",
		LeaderMessage: "【Maas平台额度调整通知】管理员 admin 已将您的团队成员 张三（zhangsan@example.com）的本月额度调整为 ¥6000，用完后将暂停使用",
		LeaderEmails:  []string{"tl@example.com"}}, notices[2])
	assert.Contains(t, consoleQuotaNotices(t, 81), `subscription.quota_policy_changed {"actor_admin":true,"actor_name":"admin","amount":410958904,"locked":true,`+
		`"plan":"v2","previous_amount":410958904}`)

	// Locked, "increase" asks the manager instead, every time it is asked.
	_, _, err = model.IncreaseUserSubscriptionQuota(81)
	var needsManager *model.QuotaIncreaseNeedsManagerError
	require.ErrorAs(t, err, &needsManager)
	request := quotaIncreaseNotice{Email: "zhangsan@example.com",
		LeaderMessage: "【Maas平台额度申请】您的团队成员 张三（zhangsan@example.com）申请调整额度（本月已使用 ¥3000，本月额度 ¥6000），请到 Maas 平台的「团队额度」页面处理",
		LeaderEmails:  []string{"tl@example.com"}}
	for range 2 {
		managers, err := RequestQuotaIncreaseFromManagers(context.Background(), member, needsManager.AmountUsed, needsManager.AmountTotal)
		require.NoError(t, err)
		require.Len(t, managers, 1)
		assert.Equal(t, 82, managers[0].Id)
	}
	require.Len(t, notices, 5)
	assert.Equal(t, []quotaIncreaseNotice{request, request}, notices[3:5])

	// Past 80% while locked: the reminder and its console notice both say whom to ask.
	require.NoError(t, db.Model(&model.UserSubscription{}).Where("user_id = ?", 81).Update("amount_used", 342_465_753).Error)
	_, err = NotifySubscriptionUsage(context.Background())
	require.NoError(t, err)
	require.Len(t, notices, 6)
	assert.Equal(t, quotaIncreaseNotice{Email: "zhangsan@example.com",
		Message: "【Maas平台额度使用提醒】您本月额度已使用超过80%：已使用 ¥5000，本月额度 ¥6000，剩余 ¥1000（用完后将暂停使用，如需调整请联系 李经理（tl@example.com））"}, notices[5])
	assert.Contains(t, consoleQuotaNotices(t, 81),
		`subscription.quota_usage_alert {"amount":410958904,"contact":"李经理（tl@example.com）","locked":true,"percent":80,"used":342465753}`)

	// A self-service increase tells the manager where to change it.
	require.NoError(t, NotifyQuotaIncrease(member, 205_479_452, 410_958_904))
	require.Len(t, notices, 7)
	assert.Equal(t, quotaIncreaseNotice{Email: "zhangsan@example.com",
		LeaderMessage: "【Maas平台用户提额通知】您的团队成员 张三（zhangsan@example.com）申请提额，额度已由 ¥3000 提升至 ¥6000（已生效，无需处理）。如需调整额度，请到 Maas 平台的「团队额度」页面设置",
		LeaderEmails:  []string{"tl@example.com"}}, notices[6])

	// An excluded manager is neither asked nor named; with nobody to tell, nothing is sent.
	operation_setting.SetQuotaManagerSettings(true, 0, "tl@example.com")
	model.InvalidateQuotaManagerCache()
	contact, err := quotaManagerContactText(81, "")
	require.NoError(t, err)
	assert.Equal(t, "管理员", contact)
	require.NoError(t, NotifyQuotaIncrease(member, 205_479_452, 410_958_904))
	assert.Len(t, notices, 7)

	// The dry run only logs.
	common.QuotaIncreaseNotifyDryRun = true
	quotaIncreaseNotifyHTTPClient = func() *http.Client {
		return &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			t.Fatal("a dry run must not send")
			return nil, nil
		})}
	}
	require.NoError(t, postQuotaNotice(context.Background(), common.QuotaIncreaseNotifyUrl, locked))
}
