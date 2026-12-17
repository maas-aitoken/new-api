package service

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func useDailySpendTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	previousDB, previousLogDB := model.DB, model.LOG_DB
	db, err := gorm.Open(sqlite.Open("file:daily-spend-alert?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(&model.Token{}, &model.User{}, &model.Log{}, &model.QuotaData{}))
	model.DB, model.LOG_DB = db, db
	t.Cleanup(func() {
		model.DB, model.LOG_DB = previousDB, previousLogDB
		_ = sqlDB.Close()
	})
	return db
}

// notifyCapture 收下发出去的提醒，并把通知地址和 HTTP 客户端指向它。
type notifyCapture struct {
	mu       sync.Mutex
	messages []string
	status   int
}

func captureDailySpendNotices(t *testing.T) *notifyCapture {
	t.Helper()
	capture := &notifyCapture{status: http.StatusOK}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var notice struct {
			Email   string `json:"email"`
			Message string `json:"message"`
		}
		require.NoError(t, common.DecodeJson(r.Body, &notice))
		capture.mu.Lock()
		capture.messages = append(capture.messages, notice.Email+"|"+notice.Message)
		status := capture.status
		capture.mu.Unlock()
		w.WriteHeader(status)
	}))
	previousURL, previousClient := common.TokenSpendNotifyUrl, quotaIncreaseNotifyHTTPClient
	common.TokenSpendNotifyUrl = server.URL
	quotaIncreaseNotifyHTTPClient = server.Client
	t.Cleanup(func() {
		common.TokenSpendNotifyUrl, quotaIncreaseNotifyHTTPClient = previousURL, previousClient
		server.Close()
	})
	return capture
}

func (c *notifyCapture) sent() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.messages...)
}

func (c *notifyCapture) failNext(status int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.status = status
}

// alertToken 建一把设了提醒阈值的 Key，连同它拥有者的邮箱（提醒要发给邮箱）。
func alertToken(t *testing.T, db *gorm.DB, threshold int) model.Token {
	t.Helper()
	return alertTokenNamed(t, db, threshold, "spender")
}

func alertTokenNamed(t *testing.T, db *gorm.DB, threshold int, name string) model.Token {
	t.Helper()
	// aff_code 是唯一索引，多建几个用户时空值会互撞，所以每人给一个。
	user := model.User{Username: name, Email: name + "@example.com", AffCode: "aff-" + name}
	require.NoError(t, db.Create(&user).Error)
	token := model.Token{
		UserId: user.Id, Name: name + "-key", Key: "daily-spend-" + name,
		Status: common.TokenStatusEnabled, ExpiredTime: -1,
		UnlimitedQuota:  true,
		DailySpendAlert: threshold,
	}
	require.NoError(t, db.Create(&token).Error)
	return token
}

// spendTo 把这把 Key 今天的消费补到 total：提醒读的是 logs 的累计，所以补差额即可。
func spendTo(t *testing.T, db *gorm.DB, token model.Token, total int64) {
	t.Helper()
	var already int64
	require.NoError(t, db.Model(&model.Log{}).
		Where("token_id = ? AND type = ?", token.Id, model.LogTypeConsume).
		Select("coalesce(sum(quota), 0)").Scan(&already).Error)
	require.NoError(t, db.Create(&model.Log{
		UserId: token.UserId, TokenId: token.Id, Type: model.LogTypeConsume,
		Quota: int(total - already), CreatedAt: time.Now().Unix(),
	}).Error)
}

func tokenAlertState(t *testing.T, db *gorm.DB, id int) (step int, at int64) {
	t.Helper()
	var row model.Token
	require.NoError(t, db.First(&row, id).Error)
	return row.DailyAlertStep, row.DailyAlertAt
}

func TestNotifyTokenDailySpendAlertsOncePerThresholdStep(t *testing.T) {
	db := useDailySpendTestDB(t)
	capture := captureDailySpendNotices(t)
	unit := int64(common.QuotaPerUnit)
	threshold := 10 * unit
	token := alertToken(t, db, int(threshold))

	for _, step := range []struct {
		name     string
		spend    int64
		wantSent int
		wantStep int
		// wantUsed/wantOver 为 0 表示这一轮不该发，不检查文案。
		wantUsed int64
		wantOver int64
	}{
		{name: "档下不提醒", spend: 9 * unit, wantSent: 0, wantStep: 0},
		{name: "刚越第一档", spend: 11 * unit, wantSent: 1, wantStep: 1, wantUsed: 11 * unit, wantOver: 1 * unit},
		{name: "同档内保持安静", spend: 19 * unit, wantSent: 1, wantStep: 1},
		{name: "越第二档", spend: 20 * unit, wantSent: 2, wantStep: 2, wantUsed: 20 * unit, wantOver: 10 * unit},
		{name: "一轮跨两档只发一条", spend: 36 * unit, wantSent: 3, wantStep: 3, wantUsed: 36 * unit, wantOver: 26 * unit},
	} {
		t.Run(step.name, func(t *testing.T) {
			spendTo(t, db, token, step.spend)
			result, err := NotifyTokenDailySpend(context.Background())
			require.NoError(t, err)
			require.NotNil(t, result)
			sent := capture.sent()
			require.Len(t, sent, step.wantSent, "累计发出的提醒条数")
			gotStep, gotAt := tokenAlertState(t, db, token.Id)
			assert.Equal(t, step.wantStep, gotStep, "已提醒到第几档")
			if step.wantUsed > 0 {
				last := sent[len(sent)-1]
				assert.Contains(t, last, quotaAmountText(step.wantUsed), "文案要写今日实际消费")
				assert.Contains(t, last, quotaAmountText(step.wantOver), "文案要写超出额度的部分")
				assert.Contains(t, last, quotaAmountText(threshold), "文案要写单日额度本身")
				assert.Contains(t, last, "spender@example.com")
				assert.Equal(t, model.DailySpendPeriodStart(), gotAt)
			}
		})
	}
}

// 阈值三态。-1 必须真的全程不发，否则用户关不掉提醒；0 要落到默认阈值上。
func TestNotifyTokenDailySpendThresholdModes(t *testing.T) {
	unit := int64(common.QuotaPerUnit)
	for _, tc := range []struct {
		name      string
		threshold int
		spend     int64
		wantSent  int
	}{
		{name: "关闭提醒(-1)即便花很多也不发", threshold: -1, spend: 10000 * unit, wantSent: 0},
		{name: "默认阈值(0)未到不发", threshold: 0, spend: model.DefaultDailySpendAlert() - 1, wantSent: 0},
		{name: "默认阈值(0)到了就发", threshold: 0, spend: model.DefaultDailySpendAlert(), wantSent: 1},
		{name: "自定义阈值按自己的算", threshold: int(2 * unit), spend: 2 * unit, wantSent: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := useDailySpendTestDB(t)
			capture := captureDailySpendNotices(t)
			token := alertToken(t, db, tc.threshold)
			spendTo(t, db, token, tc.spend)

			_, err := NotifyTokenDailySpend(context.Background())
			require.NoError(t, err)
			assert.Len(t, capture.sent(), tc.wantSent)
		})
	}
}

// 跨天靠读取侧把过期的档数当 0，没有重置任务；这条锁住那个判断不被写成只看 step。
func TestNotifyTokenDailySpendResetsAcrossDays(t *testing.T) {
	db := useDailySpendTestDB(t)
	capture := captureDailySpendNotices(t)
	unit := int64(common.QuotaPerUnit)
	token := alertToken(t, db, int(10*unit))
	spendTo(t, db, token, 36*unit)

	_, err := NotifyTokenDailySpend(context.Background())
	require.NoError(t, err)
	require.Len(t, capture.sent(), 1)
	step, _ := tokenAlertState(t, db, token.Id)
	require.Equal(t, 3, step)

	// 把记账挪到昨天：今天的消费又该从第一档开始提醒。
	require.NoError(t, db.Model(&model.Token{}).Where("id = ?", token.Id).
		Update("daily_alert_at", model.DailySpendPeriodStart()-1).Error)

	_, err = NotifyTokenDailySpend(context.Background())
	require.NoError(t, err)
	assert.Len(t, capture.sent(), 2, "跨天后要重新提醒")
	step, at := tokenAlertState(t, db, token.Id)
	assert.Equal(t, 3, step)
	assert.Equal(t, model.DailySpendPeriodStart(), at, "记账日期要跟着推到今天")
}

// 发失败必须不记档，否则这一档就被静默吞掉、再也不会补发。
func TestNotifyTokenDailySpendKeepsStepWhenSendFails(t *testing.T) {
	db := useDailySpendTestDB(t)
	capture := captureDailySpendNotices(t)
	unit := int64(common.QuotaPerUnit)
	token := alertToken(t, db, int(10*unit))
	spendTo(t, db, token, 10*unit)

	capture.failNext(http.StatusInternalServerError)
	result, err := NotifyTokenDailySpend(context.Background())
	require.Error(t, err, "失败要上报给系统任务，任务详情里才看得到")
	assert.Equal(t, 1, result["failed"])
	step, at := tokenAlertState(t, db, token.Id)
	require.Zero(t, step, "没发出去就不能记档")
	require.Zero(t, at)

	// 下一轮恢复：同一档补发成功。
	capture.failNext(http.StatusOK)
	_, err = NotifyTokenDailySpend(context.Background())
	require.NoError(t, err)
	assert.Len(t, capture.sent(), 2, "第一轮失败的那条也到过服务端，这里是重试的第二条")
	step, _ = tokenAlertState(t, db, token.Id)
	assert.Equal(t, 1, step)
}

func TestNotifyTokenDailySpendReadsLogsNotQuotaData(t *testing.T) {
	db := useDailySpendTestDB(t)
	capture := captureDailySpendNotices(t)
	unit := int64(common.QuotaPerUnit)
	token := alertToken(t, db, int(10*unit))
	spendTo(t, db, token, 12*unit)

	var quotaDataRows int64
	require.NoError(t, db.Model(&model.QuotaData{}).Count(&quotaDataRows).Error)
	require.Zero(t, quotaDataRows, "夹具故意不写汇总表")

	_, err := NotifyTokenDailySpend(context.Background())
	require.NoError(t, err)
	assert.Len(t, capture.sent(), 1, "汇总表为空也要能从消费日志算出今日消费")
}

func TestNotifyTokenDailySpendNotifiesManyKeysConcurrently(t *testing.T) {
	db := useDailySpendTestDB(t)
	capture := captureDailySpendNotices(t)
	unit := int64(common.QuotaPerUnit)
	const keys = 25

	for i := range keys {
		token := alertTokenNamed(t, db, int(10*unit), fmt.Sprintf("spender%02d", i))
		spendTo(t, db, token, 10*unit)
	}

	result, err := NotifyTokenDailySpend(context.Background())
	require.NoError(t, err)
	assert.Equal(t, keys, result["sent"], "限流不能把任务丢掉")
	assert.Equal(t, 0, result["failed"])
	assert.Len(t, capture.sent(), keys, "每把 Key 恰好一条，不漏不重")

	var unrecorded int64
	require.NoError(t, db.Model(&model.Token{}).
		Where("daily_alert_step <> 1 OR daily_alert_at <> ?", model.DailySpendPeriodStart()).
		Count(&unrecorded).Error)
	assert.Zero(t, unrecorded, "每把 Key 都要记上第 1 档")
}

// 通知地址没配时整个功能不动，也不该去查库。
func TestNotifyTokenDailySpendSkippedWithoutURL(t *testing.T) {
	useDailySpendTestDB(t)
	previous := common.TokenSpendNotifyUrl
	common.TokenSpendNotifyUrl = ""
	t.Cleanup(func() { common.TokenSpendNotifyUrl = previous })

	result, err := NotifyTokenDailySpend(context.Background())
	require.NoError(t, err)
	assert.Nil(t, result)
}
