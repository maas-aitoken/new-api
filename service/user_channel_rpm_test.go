package service

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 状态机测试默认跑在 miniredis 上；设置 TEST_REDIS_ADDR（如 127.0.0.1:6391）时跑在真实 Redis 上，
// 验证真实 Lua 原子性和脚本缓存。每个用例用自己的策略 ID，键互不干扰。
func useUserChannelRPMRedis(t *testing.T) {
	t.Helper()
	previousRDB, previousEnabled := common.RDB, common.RedisEnabled
	addr := os.Getenv("TEST_REDIS_ADDR")
	if addr == "" {
		addr = miniredis.RunT(t).Addr()
	}
	client := redis.NewClient(&redis.Options{Addr: addr, PoolSize: 32})
	require.NoError(t, client.Ping(context.Background()).Err())
	// TEST_REDIS_ADDR 必须是专用的测试实例：上一轮留下的同名计数键会干扰确定性时序，先清掉。
	clearUserChannelRPMTestKeys(t, client)
	common.RDB, common.RedisEnabled = client, true
	t.Cleanup(func() {
		_ = client.Close()
		common.RDB, common.RedisEnabled = previousRDB, previousEnabled
	})
}

func clearUserChannelRPMTestKeys(t *testing.T, client *redis.Client) {
	t.Helper()
	keys, err := client.Keys(context.Background(), userChannelRPMKeyNamespace+"*").Result()
	require.NoError(t, err)
	if len(keys) > 0 {
		require.NoError(t, client.Del(context.Background(), keys...).Err())
	}
}

// rpmClock 是注入脚本的毫秒时钟，只在测试里使用。
type rpmClock struct{ now atomic.Int64 }

func useUserChannelRPMClock(t *testing.T, startMs int64) *rpmClock {
	clock := &rpmClock{}
	clock.now.Store(startMs)
	userChannelRPMTestNowMs = clock.now.Load
	t.Cleanup(func() { userChannelRPMTestNowMs = nil })
	return clock
}

func (c *rpmClock) at(ms int64) { c.now.Store(ms) }

var rpmPolicySeq atomic.Int64

// testRPMPolicy 编译一条执行模式策略；默认 R=30、80%/70%、保持 300 秒、连续低流量 180 秒。
func testRPMPolicy(t *testing.T, mutate func(*operation_setting.UserChannelRPMPolicy)) *operation_setting.UserChannelRPMRuntimePolicy {
	t.Helper()
	policy := operation_setting.UserChannelRPMPolicy{
		ID: fmt.Sprintf("t%d", rpmPolicySeq.Add(1)), Name: "Claude 自建渠道", Enabled: true, Mode: operation_setting.UserChannelRPMModeEnforce,
		Models: []string{"claude-test"}, LimitedChannelIDs: []int{1, 2}, FallbackChannelIDs: []int{3, 4},
		UserRPM: 30, WarningPercent: 80, RecoveryPercent: 70, FallbackHoldSeconds: 300, RecoveryStableSeconds: 180,
		NotifyCooldownSeconds: 1800, WarningEnabled: true, SwitchNotifyEnabled: true, Epoch: 1,
	}
	if mutate != nil {
		mutate(&policy)
	}
	setting := operation_setting.UserChannelRPMSetting{Enabled: true, RedisFailureAction: operation_setting.UserChannelRPMRedisFailureSelfOnly, Policies: []operation_setting.UserChannelRPMPolicy{policy}}
	require.NoError(t, setting.Validate())
	runtime := setting.Compile()
	require.Len(t, runtime.Policies, 1)
	return runtime.Policies[0]
}

// rpmUser 模拟一个用户的请求：plan 后立即 commit（相当于请求马上发往上游）。
type rpmUser struct {
	t     *testing.T
	scope userChannelRPMScope
	seq   int
}

func newRPMUser(t *testing.T, policy *operation_setting.UserChannelRPMRuntimePolicy, userID int) *rpmUser {
	return &rpmUser{t: t, scope: userChannelRPMScope{policy: policy, userID: userID, mode: operation_setting.UserChannelRPMModeEnforce}}
}

func (u *rpmUser) uid() string {
	u.seq++
	return fmt.Sprintf("req-%d", u.seq)
}

func (u *rpmUser) run(op, uid string, allowFallback, selfAvail, fallbackAvail bool, kind int) userChannelRPMOutcome {
	u.t.Helper()
	outcome, err := runUserChannelRPMScript(context.Background(), u.scope, op, uid, allowFallback, selfAvail, fallbackAvail, kind)
	require.NoError(u.t, err)
	return outcome
}

// send 是一次完整请求：返回 plan 的决定，以及 commit 的原因（未提交为空）。
func (u *rpmUser) send(allowFallback bool) (int, string) {
	u.t.Helper()
	uid := u.uid()
	planned := u.run("plan", uid, allowFallback, true, true, 0)
	if planned.Code != rpmSelf && planned.Code != rpmFallback {
		return planned.Code, ""
	}
	committed := u.run("commit", uid, allowFallback, true, true, planned.Code)
	require.Equal(u.t, rpmCommitted, committed.Code, committed.Reason)
	return planned.Code, committed.Reason
}

// peek 从当前快照独立判断下一条允许第三方的请求会走哪里，不改变任何状态。
func (u *rpmUser) peek() userChannelRPMOutcome {
	return u.run("peek", "peek", true, true, true, 0)
}

func TestUserChannelRPMSettingValidation(t *testing.T) {
	base := func() operation_setting.UserChannelRPMSetting {
		return operation_setting.UserChannelRPMSetting{Enabled: true, RedisFailureAction: "self_only", Policies: []operation_setting.UserChannelRPMPolicy{{
			ID: "claude", Name: "Claude 自建渠道", Enabled: true, Mode: "enforce", Models: []string{"claude-x"},
			LimitedChannelIDs: []int{2, 1, 1}, FallbackChannelIDs: []int{3}, UserRPM: 30, WarningPercent: 80, RecoveryPercent: 70,
			FallbackHoldSeconds: 300, RecoveryStableSeconds: 180, NotifyCooldownSeconds: 1800,
		}}}
	}
	cases := []struct {
		name   string
		mutate func(*operation_setting.UserChannelRPMSetting)
		field  string
		code   string
	}{
		{"valid", nil, "", ""},
		{"id with separator", func(s *operation_setting.UserChannelRPMSetting) { s.Policies[0].ID = "a:b" }, "policies[0].id", "invalid_id"},
		{"empty name", func(s *operation_setting.UserChannelRPMSetting) { s.Policies[0].Name = "  " }, "policies[0].name", "name_required"},
		{"zero rpm", func(s *operation_setting.UserChannelRPMSetting) { s.Policies[0].UserRPM = 0 }, "policies[0].user_rpm", "rpm_out_of_range"},
		{"rpm above bound", func(s *operation_setting.UserChannelRPMSetting) { s.Policies[0].UserRPM = 100001 }, "policies[0].user_rpm", "rpm_out_of_range"},
		{"recovery not below warning", func(s *operation_setting.UserChannelRPMSetting) { s.Policies[0].RecoveryPercent = 80 }, "policies[0].recovery_percent", "recovery_out_of_range"},
		{"warning above 100", func(s *operation_setting.UserChannelRPMSetting) { s.Policies[0].WarningPercent = 101 }, "policies[0].warning_percent", "warning_out_of_range"},
		{"negative hold", func(s *operation_setting.UserChannelRPMSetting) { s.Policies[0].FallbackHoldSeconds = -1 }, "policies[0].fallback_hold_seconds", "hold_out_of_range"},
		{"zero stable", func(s *operation_setting.UserChannelRPMSetting) { s.Policies[0].RecoveryStableSeconds = 0 }, "policies[0].recovery_stable_seconds", "stable_out_of_range"},
		{"zero cooldown", func(s *operation_setting.UserChannelRPMSetting) { s.Policies[0].NotifyCooldownSeconds = 0 }, "policies[0].notify_cooldown_seconds", "cooldown_out_of_range"},
		{"channel in both sets", func(s *operation_setting.UserChannelRPMSetting) { s.Policies[0].FallbackChannelIDs = []int{1} }, "policies[0].fallback_channel_ids", "channel_in_both"},
		{"enabled without fallback", func(s *operation_setting.UserChannelRPMSetting) { s.Policies[0].FallbackChannelIDs = nil }, "policies[0].fallback_channel_ids", "fallback_required"},
		{"enabled without models", func(s *operation_setting.UserChannelRPMSetting) { s.Policies[0].Models = nil }, "policies[0].models", "models_required"},
		{"invalid mode", func(s *operation_setting.UserChannelRPMSetting) { s.Policies[0].Mode = "shadow" }, "policies[0].mode", "invalid_mode"},
		{"swapped roles across enabled policies", func(s *operation_setting.UserChannelRPMSetting) {
			second := s.Policies[0]
			second.ID, second.Models, second.LimitedChannelIDs, second.FallbackChannelIDs = "other", []string{"claude-y"}, []int{3}, []int{9}
			s.Policies = append(s.Policies, second)
		}, "policies[1].channels", "channel_conflict"},
		{"model in two enabled policies", func(s *operation_setting.UserChannelRPMSetting) {
			second := s.Policies[0]
			second.ID, second.LimitedChannelIDs, second.FallbackChannelIDs = "other", []int{7}, []int{8}
			s.Policies = append(s.Policies, second)
		}, "policies[1].models", "model_conflict"},
		{"disabled policy may reuse channels", func(s *operation_setting.UserChannelRPMSetting) {
			second := s.Policies[0]
			second.ID, second.Enabled = "draft", false
			s.Policies = append(s.Policies, second)
		}, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setting := base()
			if tc.mutate != nil {
				tc.mutate(&setting)
			}
			setting.Normalize()
			err := setting.Validate()
			if tc.code == "" {
				require.NoError(t, err)
				assert.Equal(t, []int{1, 2}, setting.Policies[0].LimitedChannelIDs, "ids are deduplicated and sorted")
				return
			}
			var verr *operation_setting.UserChannelRPMValidationError
			require.ErrorAs(t, err, &verr)
			assert.True(t, hasRPMFieldError(verr, tc.field, tc.code), "%+v", verr.Errors)
		})
	}

	// 早先版本保存过的 business_token_ids 已经去掉，带着它的配置仍能读取。
	_, err := operation_setting.ParseUserChannelRPMSetting(`{"enabled":true,"business_token_ids":[5],"policies":[]}`)
	require.NoError(t, err)

	// 非法类型、小数、溢出在解析时就被拒绝，不会落成 0 或截断值。
	for _, raw := range []string{`{"policies":[{"user_rpm":"30"}]}`, `{"policies":[{"user_rpm":30.5}]}`, `{"policies":[{"user_rpm":1e20}]}`} {
		_, err := operation_setting.ParseUserChannelRPMSetting(raw)
		assert.Error(t, err, raw)
	}

	// A = ceil(R×预警%)，H = floor(R×恢复%)，按整数运算。
	for _, tc := range []struct{ rpm, warn, recover, wantA, wantH int }{{30, 80, 70, 24, 21}, {1, 80, 70, 1, 0}, {7, 85, 33, 6, 2}} {
		policy := testRPMPolicy(t, func(p *operation_setting.UserChannelRPMPolicy) {
			p.UserRPM, p.WarningPercent, p.RecoveryPercent = tc.rpm, tc.warn, tc.recover
		})
		assert.Equal(t, tc.wantA, policy.WarningAt, "R=%d", tc.rpm)
		assert.Equal(t, tc.wantH, policy.RecoveryAt, "R=%d", tc.rpm)
	}
}

func hasRPMFieldError(verr *operation_setting.UserChannelRPMValidationError, field, code string) bool {
	for _, item := range verr.Errors {
		if item.Field == field && item.Code == code {
			return true
		}
	}
	return false
}

const rpmT0 = int64(10_000_000)

// enterHold 在 at 时刻用 30 条自建请求填满窗口，再由一条允许第三方的请求建立 HOLD。
func (u *rpmUser) enterHold(clock *rpmClock, at int64) {
	u.t.Helper()
	clock.at(at)
	for range 30 {
		code, _ := u.send(false)
		require.Equal(u.t, rpmSelf, code)
	}
	code, reason := u.send(true)
	require.Equal(u.t, rpmFallback, code)
	require.Equal(u.t, "hold_started", reason)
}

func TestUserChannelRPMSharedBucketAndHold(t *testing.T) {
	useUserChannelRPMRedis(t)
	clock := useUserChannelRPMClock(t, rpmT0)
	policy := testRPMPolicy(t, nil)
	user := newRPMUser(t, policy, 101)

	// T02/T05：同一用户所有个人 Key 共享 30 次；第 24 次确认后达到预警线，第 30 次仍走自建。
	var usageAfter []int64
	for i := range 30 {
		uid := user.uid()
		require.Equal(t, rpmSelf, user.run("plan", uid, i%2 == 0, true, true, 0).Code)
		committed := user.run("commit", uid, i%2 == 0, true, true, rpmSelf)
		usageAfter = append(usageAfter, committed.Usage)
	}
	assert.Equal(t, int64(policy.WarningAt), usageAfter[23], "the 24th confirmed self request reaches the warning line")
	assert.Less(t, usageAfter[22], int64(policy.WarningAt))

	// T06：先超限的是仅自建的 Key：429 带重试时间，不建立 HOLD。
	clock.at(rpmT0 + 1000)
	rejected := user.run("plan", user.uid(), false, true, true, 0)
	require.Equal(t, rpmRejectFull, rejected.Code)
	assert.Equal(t, int64(59000), rejected.RetryAfterMs)
	assert.Zero(t, user.peek().HoldStartedAt, "a self-only rejection never starts a hold")

	// T04：其他用户、其他策略独立计数。
	other := newRPMUser(t, policy, 102)
	code, _ := other.send(false)
	assert.Equal(t, rpmSelf, code)
	otherPolicy := newRPMUser(t, testRPMPolicy(t, nil), 101)
	code, _ = otherPolicy.send(false)
	assert.Equal(t, rpmSelf, code)

	// 允许第三方的请求在窗口仍满时触发全量 HOLD。
	code, reason := user.send(true)
	require.Equal(t, rpmFallback, code)
	require.Equal(t, "hold_started", reason)

	// T07：保持期间允许第三方的 Key 只走第三方，仅自建 Key 429；原窗口清零后仍然如此。
	for _, at := range []int64{rpmT0 + 2000, rpmT0 + 70_000, rpmT0 + 200_000} {
		clock.at(at)
		code, reason = user.send(true)
		assert.Equal(t, rpmFallback, code, at)
		assert.Equal(t, "hold_follow", reason)
		held := user.run("plan", user.uid(), false, true, true, 0)
		assert.Equal(t, rpmRejectHold, held.Code, at)
		assert.Positive(t, held.RetryAfterMs)
	}
}

func TestUserChannelRPMRecoveryTiming(t *testing.T) {
	useUserChannelRPMRedis(t)
	clock := useUserChannelRPMClock(t, rpmT0)
	policy := testRPMPolicy(t, nil)

	t.Run("T10 minimum hold after silence", func(t *testing.T) {
		user := newRPMUser(t, policy, 201)
		user.enterHold(clock, rpmT0)
		clock.at(rpmT0 + 299_999)
		assert.Equal(t, rpmFallback, user.peek().Code)
		clock.at(rpmT0 + 300_000)
		ready := user.peek()
		assert.Equal(t, rpmSelf, ready.Code)
		assert.Equal(t, rpmT0+300_000, ready.ReadyAtMs)
		// 30 分钟后回来的第一条请求直接自建，无需定时扫描。
		clock.at(rpmT0 + 1_800_000)
		code, reason := user.send(false)
		assert.Equal(t, rpmSelf, code)
		assert.Equal(t, "self", reason)
		assert.Zero(t, user.peek().HoldStartedAt)
	})

	t.Run("burst at 220s moves recovery to 460s", func(t *testing.T) {
		user := newRPMUser(t, policy, 202)
		user.enterHold(clock, rpmT0)
		clock.at(rpmT0 + 220_000)
		for range 22 {
			code, _ := user.send(true)
			require.Equal(t, rpmFallback, code)
		}
		clock.at(rpmT0 + 459_999)
		assert.Equal(t, rpmFallback, user.peek().Code)
		clock.at(rpmT0 + 460_000)
		assert.Equal(t, rpmSelf, user.peek().Code)
	})

	t.Run("second burst at 400-410s moves recovery to 640s", func(t *testing.T) {
		user := newRPMUser(t, policy, 203)
		user.enterHold(clock, rpmT0)
		clock.at(rpmT0 + 220_000)
		for range 22 {
			user.send(true)
		}
		for i := range 22 {
			clock.at(rpmT0 + 400_000 + int64(i)*10_000/21)
			code, _ := user.send(true)
			require.Equal(t, rpmFallback, code, "still holding before 460s")
		}
		clock.at(rpmT0 + 639_999)
		assert.Equal(t, rpmFallback, user.peek().Code)
		clock.at(rpmT0 + 640_000)
		assert.Equal(t, rpmSelf, user.peek().Code)
	})

	t.Run("T12 the 22nd request at 179s of low traffic restarts the stable period", func(t *testing.T) {
		user := newRPMUser(t, policy, 204)
		user.enterHold(clock, rpmT0)
		// 高流量在 60s 结束，低流量已累计 179s。
		clock.at(rpmT0 + 239_000)
		for range 22 {
			user.send(true)
		}
		clock.at(rpmT0 + 300_000)
		assert.Equal(t, rpmFallback, user.peek().Code)
		clock.at(rpmT0 + 478_999)
		assert.Equal(t, rpmFallback, user.peek().Code)
		clock.at(rpmT0 + 479_000)
		assert.Equal(t, rpmSelf, user.peek().Code)
	})

	t.Run("T14 self-only retries do not extend the hold", func(t *testing.T) {
		user := newRPMUser(t, policy, 205)
		user.enterHold(clock, rpmT0)
		for at := rpmT0 + 1000; at < rpmT0+300_000; at += 1000 {
			clock.at(at)
			require.Equal(t, rpmRejectHold, user.run("plan", user.uid(), false, true, true, 0).Code, at)
		}
		clock.at(rpmT0 + 300_000)
		code, _ := user.send(false)
		assert.Equal(t, rpmSelf, code)
	})

	t.Run("ready but no self channel", func(t *testing.T) {
		user := newRPMUser(t, policy, 206)
		user.enterHold(clock, rpmT0)
		clock.at(rpmT0 + 300_000)
		// 仅自建且自建物理不可用：503，不给出 429 等待承诺；允许第三方的请求继续走第三方。
		assert.Equal(t, rpmSelfUnavailable, user.run("plan", user.uid(), false, false, true, 0).Code)
		assert.Equal(t, rpmFallback, user.run("plan", user.uid(), true, false, true, 0).Code)
		assert.Equal(t, rpmFallbackUnavailable, user.run("plan", user.uid(), true, false, false, 0).Code)
	})
}

// TestUserChannelRPMMatchesReferenceWindow 用同一条事件流比对脚本与逐毫秒的参考实现：
// 持续 29–31 RPM 震荡 20 分钟（T09）后降到 20 RPM（T11），恢复时刻必须等于
// "滚动 60 秒窗口最后一次超过 H 的时刻 + 1 毫秒 + 180 秒"之后的第一条请求。
func TestUserChannelRPMMatchesReferenceWindow(t *testing.T) {
	useUserChannelRPMRedis(t)
	clock := useUserChannelRPMClock(t, rpmT0)
	policy := testRPMPolicy(t, nil)
	user := newRPMUser(t, policy, 301)
	user.enterHold(clock, rpmT0)

	events := make([]int64, 0, 900)
	for range 31 {
		events = append(events, rpmT0)
	}
	at := rpmT0
	// 20 分钟内按 1935/2069 毫秒交替（约 29–31 RPM），之后按 3000 毫秒（20 RPM）。
	for i := 0; at < rpmT0+20*60_000; i++ {
		at += []int64{1935, 2069}[i%2]
		clock.at(at)
		code, _ := user.send(true)
		require.Equal(t, rpmFallback, code, "T09: no switch back while oscillating around the limit (t=%d)", at-rpmT0)
		events = append(events, at)
	}
	highRateEnd := at
	var recoveredAt int64
	for at < highRateEnd+600_000 {
		at += 3000
		clock.at(at)
		code, _ := user.send(true)
		if code == rpmSelf {
			recoveredAt = at
			break
		}
		events = append(events, at)
	}
	require.NotZero(t, recoveredAt, "traffic at 20 RPM must recover")

	// 参考实现：逐毫秒统计 (t-60s, t] 内的事件数。
	h, window := int64(policy.RecoveryAt), userChannelRPMWindowMs
	lastHigh := int64(0)
	start, count := 0, int64(0)
	next := 0
	for ms := rpmT0; ms <= recoveredAt; ms++ {
		for next < len(events) && events[next] <= ms {
			next++
			count++
		}
		for start < next && events[start] <= ms-window {
			start++
			count--
		}
		if count > h {
			lastHigh = ms
		}
	}
	readyAt := max(rpmT0+policy.HoldMs, lastHigh+1+policy.StableMs)
	firstEligible := highRateEnd
	for firstEligible < readyAt {
		firstEligible += 3000
	}
	t.Logf("high_rate_end=%d last_high=%d ready_at=%d recovered_at=%d", highRateEnd-rpmT0, lastHigh-rpmT0, readyAt-rpmT0, recoveredAt-rpmT0)
	assert.Equal(t, firstEligible, recoveredAt, "ready_at=%d last_high=%d", readyAt-rpmT0, lastHigh-rpmT0)
	assert.Greater(t, readyAt, highRateEnd, "T11: the stable period starts when the rolling window drops to H")
}

func TestUserChannelRPMWindowBoundaries(t *testing.T) {
	useUserChannelRPMRedis(t)
	clock := useUserChannelRPMClock(t, rpmT0)
	policy := testRPMPolicy(t, func(p *operation_setting.UserChannelRPMPolicy) { p.UserRPM = 1 })
	require.Equal(t, 0, policy.RecoveryAt)
	user := newRPMUser(t, policy, 401)

	code, _ := user.send(false)
	require.Equal(t, rpmSelf, code)
	clock.at(rpmT0 + 59_999)
	rejected := user.run("plan", user.uid(), false, true, true, 0)
	assert.Equal(t, rpmRejectFull, rejected.Code)
	assert.Equal(t, int64(1), rejected.RetryAfterMs)
	assert.Equal(t, int64(1), retryAfterSeconds(rejected.RetryAfterMs), "Retry-After is at least one second")
	// 窗口左开右闭：恰好 60 秒前的记录已移出。
	clock.at(rpmT0 + 60_000)
	code, _ = user.send(false)
	assert.Equal(t, rpmSelf, code)

	// H=0：任何第三方流量之后都要整窗口加稳定期的空闲。
	clock.at(rpmT0 + 60_500)
	code, reason := user.send(true)
	require.Equal(t, rpmFallback, code)
	require.Equal(t, "hold_started", reason)
	clock.at(rpmT0 + 60_500 + 60_000 + 180_000 + 5_000)
	assert.Equal(t, rpmFallback, user.peek().Code, "minimum hold of 300s still applies")
	clock.at(rpmT0 + 60_500 + 300_000)
	ready := user.peek()
	assert.Equal(t, rpmSelf, ready.Code)
	assert.Equal(t, rpmT0+60_500+300_000, ready.ReadyAtMs)
}

func TestUserChannelRPMReservationLifecycle(t *testing.T) {
	useUserChannelRPMRedis(t)
	clock := useUserChannelRPMClock(t, rpmT0)
	policy := testRPMPolicy(t, func(p *operation_setting.UserChannelRPMPolicy) { p.UserRPM = 1 })
	user := newRPMUser(t, policy, 501)

	// T16：预占后没发出（取消、预扣失败、调度拒绝）就归还，不会建立 HOLD。
	first := user.uid()
	require.Equal(t, rpmSelf, user.run("plan", first, true, true, true, 0).Code)
	assert.Equal(t, rpmBusy, user.run("plan", user.uid(), true, true, true, 0).Code, "a pending reservation is not an overflow")
	assert.Equal(t, "released", user.run("cancel", first, true, true, true, 0).Reason)
	assert.Equal(t, "nothing", user.run("cancel", first, true, true, true, 0).Reason, "cancel is idempotent")
	assert.Equal(t, rpmCommitFailed, user.run("commit", first, true, true, true, rpmSelf).Code, "a cancelled plan cannot be sent")

	// 进程在预占阶段退出：租约到期自动回收，过期的预占不能再直接发送。
	lost := user.uid()
	require.Equal(t, rpmSelf, user.run("plan", lost, true, true, true, 0).Code)
	clock.at(rpmT0 + userChannelRPMLeaseMs + 1)
	second := user.uid()
	require.Equal(t, rpmSelf, user.run("plan", second, true, true, true, 0).Code)
	assert.Equal(t, "lease_lost", user.run("commit", lost, true, true, true, rpmSelf).Reason)

	// T17：重复提交不重复计数，提交后的取消不能删掉已计数的请求。
	require.Equal(t, rpmCommitted, user.run("commit", second, true, true, true, rpmSelf).Code)
	again := user.run("commit", second, true, true, true, rpmSelf)
	assert.Equal(t, "already_committed", again.Reason)
	assert.Equal(t, "committed_kept", user.run("cancel", second, true, true, true, 0).Reason)
	assert.Equal(t, int64(1), user.peek().Usage)
	// plan 的响应丢失后用同一个 uid 重放，不会再预占一次。
	replayed := user.uid()
	clock.at(rpmT0 + userChannelRPMLeaseMs + 70_000)
	require.Equal(t, rpmSelf, user.run("plan", replayed, true, true, true, 0).Code)
	assert.Equal(t, "replay", user.run("plan", replayed, true, true, true, 0).Reason)
	assert.Equal(t, int64(1), user.peek().Pending)

	// 第三方计划在发出前取消：不建立 HOLD；自建窗口已释放时旧计划不能直接转去第三方。
	require.Equal(t, rpmCommitted, user.run("commit", replayed, true, true, true, rpmSelf).Code)
	fallback := user.uid()
	require.Equal(t, rpmFallback, user.run("plan", fallback, true, true, true, 0).Code)
	user.run("cancel", fallback, true, true, true, 0)
	assert.Zero(t, user.peek().HoldStartedAt)
	stale := user.uid()
	require.Equal(t, rpmFallback, user.run("plan", stale, true, true, true, 0).Code)
	clock.at(rpmT0 + userChannelRPMLeaseMs + 130_001)
	assert.Equal(t, "basis_lost", user.run("commit", stale, true, true, true, rpmFallback).Reason)
	assert.Zero(t, user.peek().HoldStartedAt)
}

func TestUserChannelRPMConfigChanges(t *testing.T) {
	useUserChannelRPMRedis(t)
	clock := useUserChannelRPMClock(t, rpmT0)
	policy := testRPMPolicy(t, nil)
	user := newRPMUser(t, policy, 601)
	for i := range 30 {
		clock.at(rpmT0 + int64(i)*1000)
		code, _ := user.send(false)
		require.Equal(t, rpmSelf, code)
	}

	// T18：降额后保留原有计数，重试时间看第 (已确认量 − 新上限 + 1) 条记录何时离开窗口。
	clock.at(rpmT0 + 29_500)
	lowered := *policy
	lowered.RPM, lowered.RecoveryAt = 20, 14
	user.scope.policy = &lowered
	rejected := user.run("plan", user.uid(), false, true, true, 0)
	require.Equal(t, rpmRejectFull, rejected.Code)
	assert.Equal(t, int64(10_000+60_000-29_500), rejected.RetryAfterMs)
	// 升额立即放行。
	raised := *policy
	raised.RPM, raised.RecoveryAt = 40, 28
	user.scope.policy = &raised
	code, _ := user.send(false)
	assert.Equal(t, rpmSelf, code)

	// 进入 HOLD 后改恢复阈值：保持不丢，缺失的历史保守地按最近一条流量后整窗口计算。
	user.scope.policy = policy
	clock.at(rpmT0 + 30_000)
	for range 2 {
		user.send(true)
	}
	clock.at(rpmT0 + 31_000)
	code, reason := user.send(true)
	require.Equal(t, rpmFallback, code)
	require.Equal(t, "hold_follow", reason, "the hold started at 30s keeps running")
	changed := *policy
	changed.RecoveryAt = 25
	user.scope.policy = &changed
	clock.at(rpmT0 + 32_000)
	held := user.peek()
	assert.Equal(t, rpmFallback, held.Code)
	assert.Equal(t, rpmT0+30_000+300_000, held.ReadyAtMs, "minimum hold dominates")
	clock.at(rpmT0 + 330_000)
	assert.Equal(t, rpmSelf, user.peek().Code)

	// 新运行代次（关闭再开启、观察转执行、角色集合变化）读不到旧 HOLD。
	nextEpoch := *policy
	nextEpoch.Epoch = 2
	user.scope.policy = &nextEpoch
	clock.at(rpmT0 + 40_000)
	assert.Zero(t, user.peek().HoldStartedAt)
	assert.Zero(t, user.peek().Usage)
	// 观察模式使用独立命名空间。
	observe := newRPMUser(t, policy, 601)
	observe.scope.mode = operation_setting.UserChannelRPMModeObserve
	assert.Zero(t, observe.peek().Usage)
}

// TestUserChannelRPMConcurrentAdmission：剩 1 个名额时 100 个并发请求最多 1 个拿到自建，
// 其余都走第三方，只建立一次 HOLD（T15）。纯预占只让请求短等后重判，不被当作超限。
func TestUserChannelRPMConcurrentAdmission(t *testing.T) {
	useUserChannelRPMRedis(t)
	useUserChannelRPMClock(t, rpmT0)
	policy := testRPMPolicy(t, nil)
	user := newRPMUser(t, policy, 701)
	for range 29 {
		user.send(false)
	}

	var self, fallback, holdStarted atomic.Int64
	var wg sync.WaitGroup
	for i := range 100 {
		wg.Go(func() {
			scope := user.scope
			uid := fmt.Sprintf("concurrent-%d", i)
			for {
				planned, err := runUserChannelRPMScript(context.Background(), scope, "plan", uid, true, true, true, 0)
				if !assert.NoError(t, err) {
					return
				}
				if planned.Code == rpmBusy {
					continue
				}
				committed, err := runUserChannelRPMScript(context.Background(), scope, "commit", uid, true, true, true, planned.Code)
				if !assert.NoError(t, err) || !assert.Equal(t, rpmCommitted, committed.Code, committed.Reason) {
					return
				}
				if planned.Code == rpmSelf {
					self.Add(1)
				} else {
					fallback.Add(1)
				}
				if committed.Reason == "hold_started" {
					holdStarted.Add(1)
				}
				return
			}
		})
	}
	wg.Wait()
	assert.Equal(t, int64(1), self.Load())
	assert.Equal(t, int64(99), fallback.Load())
	assert.Equal(t, int64(1), holdStarted.Load())
	assert.Equal(t, int64(30), user.peek().Usage, "confirmed self requests never exceed R")
}

// TestUserChannelRPMRedisBreaker（T30）：同一个 Redis 客户端连续 3 次调用失败才打开熔断；中间成功一次就重新计数；
// 打开后直接按不可用处理，到期只放一个探测，探测成功即关闭；客户端自己取消的调用不算故障，也不占住探测。
func TestUserChannelRPMRedisBreaker(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr(), MaxRetries: -1})
	previousRDB, previousEnabled := common.RDB, common.RedisEnabled
	common.RDB, common.RedisEnabled = client, true
	t.Cleanup(func() {
		_ = client.Close()
		common.RDB, common.RedisEnabled = previousRDB, previousEnabled
	})
	user := newRPMUser(t, testRPMPolicy(t, nil), 501)
	call := func(ctx context.Context) error {
		_, err := runUserChannelRPMScript(ctx, user.scope, "peek", "peek", true, true, true, 0)
		return err
	}
	fail := func(times int) {
		server.SetError("simulated outage")
		for range times {
			err := call(context.Background())
			require.Error(t, err)
			require.NotErrorIs(t, err, errUserChannelRPMRedisCooling, "fewer than 3 failures in a row still reach Redis")
		}
		server.SetError("")
	}
	expireOpen := func() {
		userChannelRPMRedisBreaker.Lock()
		userChannelRPMRedisBreaker.openUntil = time.Now().Add(-time.Millisecond)
		userChannelRPMRedisBreaker.Unlock()
	}

	fail(2)
	require.NoError(t, call(context.Background()), "a success in between resets the count")
	fail(3)
	assert.ErrorIs(t, call(context.Background()), errUserChannelRPMRedisCooling, "open after 3 failures in a row")

	expireOpen()
	assert.True(t, userChannelRPMRedisAdmit(client), "one probe after the open period")
	assert.False(t, userChannelRPMRedisAdmit(client), "only one probe at a time")
	userChannelRPMRedisResult(client, userChannelRPMRedisCallOK)
	require.NoError(t, call(context.Background()), "a successful probe closes the breaker")

	fail(3)
	expireOpen()
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	require.Error(t, call(cancelled))
	require.NoError(t, call(context.Background()), "an abandoned probe neither counts as a failure nor keeps the probe slot")
}

// TestUserChannelRPMFallbackAffinityIsIsolated（T27）：第三方期间的会话亲和记在独立的键下，
// 不覆盖、不读到原自建绑定；恢复后仍然命中原自建渠道。
func TestUserChannelRPMFallbackAffinityIsIsolated(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rule := operation_setting.ChannelAffinityRule{
		Name: "rpm-affinity", ModelRegex: []string{"^claude-.*$"}, PathRegex: []string{"/v1/messages"},
		KeySources: []operation_setting.ChannelAffinityKeySource{{Type: "request_header", Key: "X-Session"}}, IncludeRuleName: true,
	}
	setting := operation_setting.GetChannelAffinitySetting()
	originalRules, originalEnabled := setting.Rules, setting.Enabled
	setting.Rules, setting.Enabled = append([]operation_setting.ChannelAffinityRule{rule}, originalRules...), true
	t.Cleanup(func() { setting.Rules, setting.Enabled = originalRules, originalEnabled })
	session := fmt.Sprintf("session-%d", time.Now().UnixNano())
	request := func(scope string) *gin.Context {
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		ctx.Request.Header.Set("X-Session", session)
		if scope != "" {
			ctx.Set(string(constant.ContextKeyUserChannelRPMAffinityScope), scope)
		}
		return ctx
	}
	served := func(ctx *gin.Context, channelID int) {
		ctx.Set("channel_id", channelID)
		RecordChannelAffinity(ctx, channelID)
	}

	normal := request("")
	_, found := GetPreferredChannelByAffinity(normal, "claude-x", "default")
	require.False(t, found)
	served(normal, 1)

	held := request(userChannelRPMAffinityScopeFallback)
	_, found = GetPreferredChannelByAffinity(held, "claude-x", "default")
	assert.False(t, found, "the self-built binding is not offered during the hold")
	served(held, 3)
	held = request(userChannelRPMAffinityScopeFallback)
	channelID, found := GetPreferredChannelByAffinity(held, "claude-x", "default")
	require.True(t, found)
	assert.Equal(t, 3, channelID, "fallback requests keep their own binding")

	recovered := request("")
	channelID, found = GetPreferredChannelByAffinity(recovered, "claude-x", "default")
	require.True(t, found)
	assert.Equal(t, 1, channelID, "after recovery the original self-built channel is preferred again")
	t.Cleanup(func() {
		suffix := buildChannelAffinityCacheKeySuffix(rule, "claude-x", "default", session)
		_, _ = getChannelAffinityCache().DeleteMany([]string{suffix, suffix + ":rpm_" + userChannelRPMAffinityScopeFallback})
	})
}

// TestUserChannelRPMNotices（T29）：通知只发给本人；仅自建预警统一引导用户在「API 密钥」里自选第三方；
// 同类型在冷却期内只发一次；切换通知只在本轮保持仍在时发一次；投递全部失败时释放租约，之后可以补发。
func TestUserChannelRPMNotices(t *testing.T) {
	useUserChannelRPMRedis(t)
	clock := useUserChannelRPMClock(t, rpmT0)
	var mu sync.Mutex
	var delivered []quotaIncreaseNotice
	failuresLeft := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var notice quotaIncreaseNotice
		assert.NoError(t, common.DecodeJson(r.Body, &notice))
		mu.Lock()
		defer mu.Unlock()
		if failuresLeft > 0 {
			failuresLeft--
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		delivered = append(delivered, notice)
	}))
	defer server.Close()
	previousURL, previousDryRun, previousLanguage := common.TokenSpendNotifyUrl, common.QuotaIncreaseNotifyDryRun, common.DefaultLanguage
	previousClient, previousBackoff := quotaIncreaseNotifyHTTPClient, userChannelRPMNoticeBackoff
	common.TokenSpendNotifyUrl, common.QuotaIncreaseNotifyDryRun, common.DefaultLanguage = server.URL, false, "zh-CN"
	quotaIncreaseNotifyHTTPClient = server.Client
	userChannelRPMNoticeBackoff = func(int) time.Duration { return 0 }
	t.Cleanup(func() {
		common.TokenSpendNotifyUrl, common.QuotaIncreaseNotifyDryRun, common.DefaultLanguage = previousURL, previousDryRun, previousLanguage
		quotaIncreaseNotifyHTTPClient, userChannelRPMNoticeBackoff = previousClient, previousBackoff
	})
	newUser := func(name string) int {
		user := model.User{Username: name, Email: name + "@example.test", Password: "unused-password", Status: common.UserStatusEnabled, AffCode: name}
		require.NoError(t, model.DB.Create(&user).Error)
		t.Cleanup(func() { model.DB.Unscoped().Delete(&user) })
		return user.Id
	}
	policy := testRPMPolicy(t, nil)
	scopeFor := func(userID int) userChannelRPMScope {
		return userChannelRPMScope{policy: policy, userID: userID, mode: operation_setting.UserChannelRPMModeEnforce}
	}
	last := func() quotaIncreaseNotice {
		mu.Lock()
		defer mu.Unlock()
		require.NotEmpty(t, delivered)
		return delivered[len(delivered)-1]
	}
	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(delivered)
	}

	selfOnly := newUser("rpm-notice-a")
	failuresLeft = 1
	deliverUserChannelRPMNotice(userChannelRPMNotice{scope: scopeFor(selfOnly), event: "warning_self_only", model: "claude-test"})
	require.Equal(t, 1, count(), "a transient failure is retried")
	assert.Equal(t, "rpm-notice-a@example.test", last().Email)
	// 文案写模型名和渠道限速，策略名只给管理员看；仅自建预警只有这一种文案，引导用户在「API 密钥」里自选第三方。
	assert.Equal(t, "【Maas平台频率提醒】您的claude-test模型调用已超过当前渠道限速的80%（渠道限速 30 RPM），该上限按您所有个人密钥合计。"+
		"当前密钥仅允许自建，超限后请求将被拒绝。如需使用第三方渠道，请前往「API 密钥」，在该模型的渠道选项中选择第三方渠道。", last().Message)
	deliverUserChannelRPMNotice(userChannelRPMNotice{scope: scopeFor(selfOnly), event: "warning_self_only", model: "claude-test"})
	assert.Equal(t, 1, count(), "the same type stays quiet during the cooldown")
	deliverUserChannelRPMNotice(userChannelRPMNotice{scope: scopeFor(selfOnly), event: "warning_with_fallback", model: "claude-test"})
	assert.Equal(t, 2, count(), "the other warning type is sent once")
	assert.Equal(t, "【Maas平台频率提醒】您的claude-test模型调用已超过当前渠道限速的80%（渠道限速 30 RPM），该上限按您所有个人密钥合计。"+
		"超过上限后，允许第三方的请求将临时切换至第三方，按实际渠道价格计费；仅自建的请求可能被拒绝。业务密钥不受影响。", last().Message)

	switched := newUser("rpm-notice-c")
	deliverUserChannelRPMNotice(userChannelRPMNotice{scope: scopeFor(switched), event: "switch", holdGen: 1})
	assert.Equal(t, 2, count(), "no switch notice without an active hold")
	newRPMUser(t, policy, switched).enterHold(clock, rpmT0)
	deliverUserChannelRPMNotice(userChannelRPMNotice{scope: scopeFor(switched), event: "switch", model: "claude-test", holdGen: 1})
	deliverUserChannelRPMNotice(userChannelRPMNotice{scope: scopeFor(switched), event: "switch", model: "claude-test", holdGen: 1})
	assert.Equal(t, 3, count(), "one switch notice per hold")
	assert.Equal(t, "【Maas平台渠道切换通知】您的claude-test模型调用已超过渠道限速 30 RPM，允许使用第三方的个人请求已切换至第三方，按实际渠道价格计费。"+
		"至少保持 5 分钟，连续 3 分钟不高于 21 RPM 且自建可用后恢复，持续高频时会继续保持。期间仅自建请求将被拒绝，业务密钥不受影响。", last().Message)
	assert.NotContains(t, last().Message, policy.Name, "the policy name is for administrators only")

	failing := newUser("rpm-notice-d")
	failuresLeft = 3
	deliverUserChannelRPMNotice(userChannelRPMNotice{scope: scopeFor(failing), event: "warning_with_fallback", model: "claude-test"})
	assert.Equal(t, 3, count())
	deliverUserChannelRPMNotice(userChannelRPMNotice{scope: scopeFor(failing), event: "warning_with_fallback", model: "claude-test"})
	assert.Equal(t, 4, count(), "a failed delivery leaves no cooldown behind")

	// 其他语言的页面名称跟 maas-ui 菜单一致：繁体「API 金鑰」，英文 API Key。
	for language, guidance := range map[string]string{
		"zh-TW": "如需使用第三方通道，請前往「API 金鑰」，在該模型的通道選項中選擇第三方通道。",
		"en":    "To use third-party channels, go to API Key and select a third-party channel in this model's channel options.",
	} {
		common.DefaultLanguage = language
		assert.True(t, strings.HasSuffix(userChannelRPMNoticeMessage(userChannelRPMNotice{scope: scopeFor(selfOnly), event: "warning_self_only", model: "claude-test"}), guidance), language)
	}
}
