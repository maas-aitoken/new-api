package service

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	hosttypes "github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func useMonthlyQuotaTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	previousDB, previousLogDB := model.DB, model.LOG_DB
	db, err := gorm.Open(sqlite.Open("file:monthly-quota-gate?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(&model.Token{}, &model.QuotaData{},
		&model.User{}, &model.Channel{}, &model.Log{}))
	model.DB, model.LOG_DB = db, db
	t.Cleanup(func() {
		model.DB, model.LOG_DB = previousDB, previousLogDB
		_ = sqlDB.Close()
	})
	return db
}

// cappedToken 建一个月度上限模式的 Key：这种模式下 unlimited_quota 是 true，
// 一次性余额闸门放行，只由月度上限把关。
func cappedToken(t *testing.T, db *gorm.DB, name string, limit int, used int, resetAt int64) model.Token {
	t.Helper()
	token := model.Token{
		UserId: 7, Name: name, Key: "monthly-cap-" + name,
		Status: common.TokenStatusEnabled, ExpiredTime: -1,
		UnlimitedQuota:    true,
		MonthlyQuotaLimit: limit,
		MonthlyQuotaUsed:  used,
		MonthlyResetAt:    resetAt,
	}
	require.NoError(t, db.Create(&token).Error)
	return token
}

func gateInfo(token model.Token) *relaycommon.RelayInfo {
	return &relaycommon.RelayInfo{
		TokenId:                token.Id,
		TokenKey:               token.Key,
		TokenUnlimited:         true,
		TokenMonthlyQuotaLimit: token.MonthlyQuotaLimit,
	}
}

// 月度上限是一个 Key 唯一的消费闸门（月度模式故意把一次性余额闸门放开），所以比较
// 写反、或者漏掉"上限是否启用"的判断，都会直接变成放行无限消费或全量误拒。
func TestPreConsumeTokenQuotaEnforcesTheMonthlyCap(t *testing.T) {
	periodStart := model.MonthlyQuotaPeriodStart()
	for _, tc := range []struct {
		name    string
		limit   int
		used    int
		refused bool
	}{
		{name: "no cap set spends freely", limit: 0, used: 9_000_000},
		{name: "under the cap", limit: 1000, used: 400},
		{name: "exactly at the cap", limit: 1000, used: 1000, refused: true},
		{name: "over the cap", limit: 1000, used: 1500, refused: true},
		{name: "nothing spent yet", limit: 1000, used: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := useMonthlyQuotaTestDB(t)
			token := cappedToken(t, db, tc.name, tc.limit, tc.used, periodStart)

			err := PreConsumeTokenQuota(gateInfo(token), 100)
			if tc.refused {
				require.ErrorIs(t, err, ErrTokenMonthlyQuotaExhausted)
				return
			}
			require.NoError(t, err)
		})
	}
}

// 计数器是实时的，不靠 quota_data 汇总表：那张表最长滞后 DataExportInterval 分钟，
// 数据导出关掉时压根不写，拿它做管控等于没有管控。
//
// 另一条在这里锁住的性质：月度模式的 Key 是 unlimited_quota，预扣会走
// DecreaseTokenQuota，所以**预扣当场就记账**（和 remain_quota 一个路子），结算只补
// 差额。这正是并发安全的来源 —— 在途请求已经占住额度，一批并发请求不会集体穿过闸门。
func TestMonthlyCapIgnoresTheRollupTableAndCountsSettlementsLive(t *testing.T) {
	db := useMonthlyQuotaTestDB(t)
	token := cappedToken(t, db, "live", 1000, 0, model.MonthlyQuotaPeriodStart())
	info := gateInfo(token)
	monthlyUsed := func() int64 {
		t.Helper()
		used, err := model.TokenMonthlyUsedQuota(token.Id)
		require.NoError(t, err)
		return used
	}

	// 汇总表里塞一笔巨额消费：闸门不该看它。
	require.NoError(t, db.Create(&model.QuotaData{
		UserID: 7, TokenID: token.Id, ModelName: "gpt-test",
		CreatedAt: time.Now().Unix(), Count: 1, Quota: 999_999,
	}).Error)
	require.NoError(t, PreConsumeTokenQuota(info, 100), "汇总表的数据不参与月度上限判断")
	assert.EqualValues(t, 100, monthlyUsed(), "预扣当场记账，在途请求也占额度")

	// 结算差额（和 used_quota 同一条 UPDATE）。
	require.NoError(t, model.DecreaseTokenQuota(token.Id, token.Key, 600))
	assert.EqualValues(t, 700, monthlyUsed())
	require.NoError(t, PreConsumeTokenQuota(info, 100), "700 < 1000 仍可用")
	assert.EqualValues(t, 800, monthlyUsed())

	// 再记 200 就刚好到上限，下一个请求必须被拒 —— 没有任何刷盘等待。
	require.NoError(t, model.DecreaseTokenQuota(token.Id, token.Key, 200))
	assert.EqualValues(t, 1000, monthlyUsed())
	assert.ErrorIs(t, PreConsumeTokenQuota(info, 100), ErrTokenMonthlyQuotaExhausted,
		"结算一落库就该立即拦住，不等汇总表")
	assert.EqualValues(t, 1000, monthlyUsed(), "被拒的请求不该记账")

	// 退款要把计数退回去，否则退掉的钱还占着本月额度。
	require.NoError(t, model.IncreaseTokenQuota(token.Id, token.Key, 300))
	assert.EqualValues(t, 700, monthlyUsed())
	assert.NoError(t, PreConsumeTokenQuota(info, 100), "退款后额度应该放开")
}

// fakeLLM 是一个假的 OpenAI 兼容上游：永远返回同一份 usage，让计费完全由它的
// 返回值驱动，这样"扣了多少"就有一个确定的期望值可以断言。
func fakeLLM(t *testing.T, promptTokens, completionTokens int) (*httptest.Server, *int32) {
	t.Helper()
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(fmt.Sprintf(`{
  "id": "chatcmpl-fake",
  "object": "chat.completion",
  "model": "fake-llm",
  "choices": [{"index":0,"message":{"role":"assistant","content":"pong"},"finish_reason":"stop"}],
  "usage": {"prompt_tokens": %d, "completion_tokens": %d, "total_tokens": %d}
}`, promptTokens, completionTokens, promptTokens+completionTokens)))
	}))
	t.Cleanup(server.Close)
	return server, &calls
}

// 端到端：假 LLM 的 usage -> 计费 -> 钱包/令牌/月度计数器，直到月度上限把它拦死。
//
// 覆盖的是计费与管控这一段：预扣 -> 调用上游 -> 按真实 usage 结算 -> 三处账面同步
// 推进 -> 超额即拒。不覆盖渠道适配器和 HTTP 中继的管道（那部分由各渠道自己的测试负责），
// 所以这里直接把假 LLM 返回的 usage 当作上游结果喂给结算。
func TestMonthlyCapStopsAFakeLLMOnceTheBudgetIsSpent(t *testing.T) {
	db := useMonthlyQuotaTestDB(t)

	// 每次请求的计费口径：输入 1 倍、输出 3 倍，便于算出确定的期望值。
	const promptTokens, completionTokens = 100, 20
	const quotaPerCall = promptTokens + completionTokens*3 // 160
	const callsAllowed = 3
	const monthlyCap = quotaPerCall * callsAllowed // 480，刚好 3 次

	llm, llmCalls := fakeLLM(t, promptTokens, completionTokens)

	user := model.User{Username: "fake-llm-user", Quota: 1_000_000, Status: common.UserStatusEnabled}
	require.NoError(t, db.Create(&user).Error)
	channel := model.Channel{Name: "fake-llm", Key: "unused", Status: common.ChannelStatusEnabled}
	require.NoError(t, db.Create(&channel).Error)
	token := model.Token{
		UserId: user.Id, Name: "fake-llm-key", Key: "fake-llm-token",
		Status: common.TokenStatusEnabled, ExpiredTime: -1,
		UnlimitedQuota:    true, // 月度模式：一次性余额闸门放行，只由月度上限把关
		MonthlyQuotaLimit: monthlyCap,
		MonthlyResetAt:    model.MonthlyQuotaPeriodStart(),
	}
	require.NoError(t, db.Create(&token).Error)

	newInfo := func() *relaycommon.RelayInfo {
		return &relaycommon.RelayInfo{
			UserId: user.Id, TokenId: token.Id, TokenKey: token.Key,
			TokenUnlimited:         true,
			TokenMonthlyQuotaLimit: monthlyCap,
			ChannelMeta:            &relaycommon.ChannelMeta{ChannelId: channel.Id},
			OriginModelName:        "fake-llm",
			UsingGroup:             "default", UserGroup: "default",
			UserSetting:     dto.UserSetting{BillingPreference: "wallet_only"},
			ForcePreConsume: true,
			StartTime:       time.Now(),
			RelayFormat:     types.RelayFormatOpenAI,
			PriceData:       hosttypes.PriceData{GroupRatioInfo: hosttypes.GroupRatioInfo{GroupRatio: 1}},
		}
	}

	// 向假 LLM 发一次请求，返回它报告的 usage 换算出的额度。
	callFakeLLM := func(t *testing.T) int {
		t.Helper()
		resp, err := http.Post(llm.URL+"/v1/chat/completions", "application/json",
			strings.NewReader(`{"model":"fake-llm","messages":[{"role":"user","content":"ping"}]}`))
		require.NoError(t, err)
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		var payload struct {
			Usage struct {
				PromptTokens     int `json:"prompt_tokens"`
				CompletionTokens int `json:"completion_tokens"`
			} `json:"usage"`
		}
		require.NoError(t, common.Unmarshal(body, &payload))
		return payload.Usage.PromptTokens + payload.Usage.CompletionTokens*3
	}

	walletOf := func(t *testing.T) int {
		t.Helper()
		quota, err := model.GetUserQuota(user.Id, true)
		require.NoError(t, err)
		return quota
	}
	monthlyUsed := func(t *testing.T) int64 {
		t.Helper()
		used, err := model.TokenMonthlyUsedQuota(token.Id)
		require.NoError(t, err)
		return used
	}

	walletBefore := walletOf(t)

	for i := 1; i <= callsAllowed; i++ {
		info := newInfo()
		info.SetEstimatePromptTokens(promptTokens)
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)

		require.Nil(t, PreConsumeBilling(ctx, quotaPerCall, info), "第 %d 次请求应放行", i)
		actual := callFakeLLM(t)
		require.Equal(t, quotaPerCall, actual, "假 LLM 的 usage 应换算出确定额度")
		require.NoError(t, SettleBilling(ctx, info, actual))

		assert.EqualValues(t, quotaPerCall*i, monthlyUsed(t), "第 %d 次结算后月度计数", i)
		assert.Equal(t, walletBefore-quotaPerCall*i, walletOf(t), "第 %d 次结算后钱包", i)
	}

	// 预算正好用完：第 4 次必须在预扣阶段就被拒，而且不会打到上游。
	callsBefore := atomic.LoadInt32(llmCalls)
	info := newInfo()
	info.SetEstimatePromptTokens(promptTokens)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)

	apiErr := PreConsumeBilling(ctx, quotaPerCall, info)
	require.NotNil(t, apiErr, "超出月度上限后必须被拒")
	assert.Contains(t, apiErr.Error(), "Key monthly quota limit reached")
	assert.Equal(t, callsBefore, atomic.LoadInt32(llmCalls), "被拒的请求不该打到上游，也就不该产生费用")
	assert.EqualValues(t, monthlyCap, monthlyUsed(t), "被拒的请求不该再记账")
	assert.Equal(t, walletBefore-monthlyCap, walletOf(t), "被拒的请求不该扣钱")
	assert.EqualValues(t, callsAllowed, atomic.LoadInt32(llmCalls), "恰好成功放行了预算允许的次数")
}

// 跨月归零靠 monthly_reset_at：读取侧把过期的计数当 0，下一次消费的 UPDATE 再把
// 它清掉。上个月用爆的 Key 不能在 1 号继续被拦。
func TestMonthlyCapResetsWhenThePeriodRollsOver(t *testing.T) {
	db := useMonthlyQuotaTestDB(t)
	lastMonth := model.MonthlyQuotaPeriodStart() - 24*3600
	token := cappedToken(t, db, "rollover", 1000, 5000, lastMonth)

	used, err := model.TokenMonthlyUsedQuota(token.Id)
	require.NoError(t, err)
	assert.Zero(t, used, "上个月的计数不算在本月头上")

	// 跨月后重新可用；这次预扣的 100 要**替换**掉陈旧的 5000，而不是累加上去。
	require.NoError(t, PreConsumeTokenQuota(gateInfo(token), 100), "跨月后应该重新可用")
	used, err = model.TokenMonthlyUsedQuota(token.Id)
	require.NoError(t, err)
	assert.EqualValues(t, 100, used, "陈旧计数要被本月第一笔消费替换，不是累加")

	var row model.Token
	require.NoError(t, db.First(&row, token.Id).Error)
	assert.Equal(t, model.MonthlyQuotaPeriodStart(), row.MonthlyResetAt, "计费月起点要跟着前移")
}

// 月度上限可以中途才加上：加入之前本月已经发生的消费也要计入，否则设完上限
// 还能按旧消费额度再花一整份预算。
func TestMonthlyCapIncludesSpendBeforeTheLimitWasSet(t *testing.T) {
	db := useMonthlyQuotaTestDB(t)
	token := cappedToken(t, db, "late-cap", 0, 0, model.MonthlyQuotaPeriodStart())
	info := gateInfo(token)
	info.TokenMonthlyQuotaLimit = 0

	require.NoError(t, PreConsumeTokenQuota(info, 600))
	used, err := model.TokenMonthlyUsedQuota(token.Id)
	require.NoError(t, err)
	require.EqualValues(t, 600, used)

	require.NoError(t, db.Model(&model.Token{}).Where("id = ?", token.Id).
		Update("monthly_quota_limit", 500).Error)
	info.TokenMonthlyQuotaLimit = 500

	assert.ErrorIs(t, PreConsumeTokenQuota(info, 100), ErrTokenMonthlyQuotaExhausted,
		"the new cap must include spend from before it was enabled")
}
