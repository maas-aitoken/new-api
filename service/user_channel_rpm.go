package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"

	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
)

// 用户渠道限流：同一用户名下所有个人 Key、同一策略的全部纳管模型合计一个
// 滚动 60 秒的自建计数。自建满了以后，允许第三方的个人请求进入用户级保持（HOLD），直到
// 最短保持、连续低流量和自建空位同时满足才恢复。业务 Key、未纳管模型完全不经过这里。
//
// 一次逻辑请求的生命周期：Distribute 在实际模型和可用渠道确定后 PLAN（自建先预占一个名额，
// 第三方只记计划），把允许集合写成网关硬过滤和调度器白名单；第一次真正发往上游前 COMMIT
// （预占转为计数，或首次第三方发送建立 HOLD）；请求结束时 CANCEL 没有提交的预占。

const (
	userChannelRPMWindowMs     = int64(60000)
	userChannelRPMLeaseMs      = int64(30000)
	userChannelRPMRedisTimeout = 300 * time.Millisecond
	userChannelRPMKeyNamespace = "maas:channelrpm:v1:"

	ginKeyUserChannelRPMRequest   = "user_channel_rpm_request"
	ginKeyUserChannelRPMCommitted = "user_channel_rpm_committed"
	ginKeyUserChannelRPMPeek      = "user_channel_rpm_peek"

	userChannelRPMAffinityScopeFallback = "fallback"
)

// 返回给客户端的稳定机器识别码。
const (
	ErrorCodeUserChannelRPMExceeded            types.ErrorCode = "user_channel_rpm_exceeded"
	ErrorCodeUserChannelRPMHold                types.ErrorCode = "user_channel_rpm_hold"
	ErrorCodeUserChannelRPMBusy                types.ErrorCode = "user_channel_rpm_busy"
	ErrorCodeUserChannelRPMFallbackUnavailable types.ErrorCode = "user_channel_rpm_fallback_unavailable"
	ErrorCodeUserChannelRPMSelfUnavailable     types.ErrorCode = "user_channel_rpm_self_unavailable"
	ErrorCodeUserChannelRPMUnavailable         types.ErrorCode = "user_channel_rpm_unavailable"
	ErrorCodeUserChannelRPMScopeViolation      types.ErrorCode = "user_channel_rpm_scope_violation"
)

// IsUserChannelRPMError 报告错误是否来自本策略；这类错误不是上游故障，不能计入渠道熔断或自动禁用。
func IsUserChannelRPMError(err *types.NewAPIError) bool {
	return err != nil && strings.HasPrefix(string(err.GetErrorCode()), "user_channel_rpm_")
}

// Lua 返回的决定码。
const (
	rpmSelf                = 1
	rpmFallback            = 2
	rpmRejectFull          = 3
	rpmRejectHold          = 4
	rpmBusy                = 5
	rpmFallbackUnavailable = 6
	rpmSelfUnavailable     = 7
	rpmCommitted           = 10
	rpmCommitFailed        = 11
	rpmCancelled           = 12
)

// rpmSelfOutageFallback 只在网关内使用，不是脚本的返回码：自建全部不可用、用户在这把 Key 上为该模型
// 明确选了第三方时，本次只走所选的可用第三方。它不读写共享状态：不计自建用量、不建立保持、不发通知。
const rpmSelfOutageFallback = 20

// userChannelRPMScript 是全部状态迁移：一个脚本、按操作码分支，所有键同槽。
// 时间只用 Redis 服务端 TIME（测试可经 ARGV[3] 注入，生产恒为 -1）。窗口左开右闭：
// score <= now - W 的记录被移除。traffic 只保留最新 H+1 条，high_until 记录最近一段
// "60 秒内超过 H 次"的高流量自然结束的时刻。
const userChannelRPMScriptSource = `
pcall(redis.replicate_commands)
local op = ARGV[1]
local uid = ARGV[2]
local now = tonumber(ARGV[3])
if now < 0 then
  local t = redis.call('TIME')
  now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
end
local R = tonumber(ARGV[4])
local H = tonumber(ARGV[5])
local M = tonumber(ARGV[6])
local D = tonumber(ARGV[7])
local lease = tonumber(ARGV[8])
local allowFallback = ARGV[9] == '1'
local selfAvail = ARGV[10] == '1'
local fbAvail = ARGV[11] == '1'
local W = tonumber(ARGV[12])
local kind = tonumber(ARGV[13])
local usageKey, pendingKey, trafficKey, stateKey, decKey = KEYS[1], KEYS[2], KEYS[3], KEYS[4], KEYS[5]
local readonly = op == 'peek'

local usageN, pendingN
if readonly then
  usageN = redis.call('ZCOUNT', usageKey, '(' .. (now - W), '+inf')
  pendingN = redis.call('ZCOUNT', pendingKey, '(' .. now, '+inf')
else
  redis.call('ZREMRANGEBYSCORE', usageKey, '-inf', now - W)
  redis.call('ZREMRANGEBYSCORE', pendingKey, '-inf', now)
  redis.call('ZREMRANGEBYSCORE', trafficKey, '-inf', now - W)
  usageN = redis.call('ZCARD', usageKey)
  pendingN = redis.call('ZCARD', pendingKey)
end

local st = redis.call('HMGET', stateKey, 'hs', 'hu', 'hg', 'h', 'lt')
local hs = tonumber(st[1]) or 0
local hu = tonumber(st[2]) or 0
local hg = tonumber(st[3]) or 0
local storedH = tonumber(st[4])
local lt = tonumber(st[5]) or 0
local dirty = false
if storedH ~= H then
  -- 阈值变了：截断的样本不足以精确推算新阈值下的高流量，保守地把最近一条流量之后
  -- 的一个完整窗口都当作高流量。
  if storedH ~= nil and lt > now - W and lt + W > hu then
    hu = lt + W
  end
  dirty = true
  if not readonly then
    redis.call('ZREMRANGEBYRANK', trafficKey, 0, -(H + 2))
  end
end

local function result(code, reason, wait, readyAt)
  return {code, reason, math.floor(wait or 0), math.floor(readyAt or 0), usageN, pendingN, hg, hs, now}
end

local function saveState()
  if readonly then return end
  redis.call('HMSET', stateKey, 'hu', hu, 'hg', hg, 'h', H, 'lt', lt)
  if hs > 0 then
    redis.call('HSET', stateKey, 'hs', hs)
  else
    redis.call('HDEL', stateKey, 'hs')
  end
  local untilAt = math.max(now + W, hu + D)
  if hs > 0 then untilAt = math.max(untilAt, hs + M) end
  redis.call('PEXPIRE', stateKey, untilAt - now + 600000)
end

local function addTraffic()
  redis.call('ZADD', trafficKey, now, uid)
  local n = redis.call('ZCARD', trafficKey)
  if n > H then
    local anchor = redis.call('ZREVRANGE', trafficKey, H, H, 'WITHSCORES')
    local a = tonumber(anchor[2])
    if a and a + W > hu then hu = a + W end
    redis.call('ZREMRANGEBYRANK', trafficKey, 0, -(H + 2))
  end
  lt = now
  redis.call('PEXPIRE', trafficKey, W + 5000)
end

local function capacityWait(k)
  if k < 1 then return 1000 end
  local item = redis.call('ZRANGE', usageKey, k - 1, k - 1, 'WITHSCORES')
  if item[2] == nil then return 1000 end
  local wait = tonumber(item[2]) + W - now
  if wait < 1 then wait = 1 end
  return wait
end

local function reserve()
  redis.call('ZADD', pendingKey, now + lease, uid)
  redis.call('PEXPIRE', pendingKey, lease + 5000)
  redis.call('HMSET', decKey, 'd', 1, 'st', 'p', 'g', hg)
  redis.call('PEXPIRE', decKey, lease + 60000)
end

local function recordFallback()
  redis.call('HMSET', decKey, 'd', 2, 'st', 'p', 'g', hg)
  redis.call('PEXPIRE', decKey, lease + 60000)
end

if op == 'plan' or op == 'peek' then
  if op == 'plan' then
    local prior = redis.call('HMGET', decKey, 'd', 'g')
    if prior[1] then
      hg = tonumber(prior[2]) or hg
      return result(tonumber(prior[1]), 'replay', 0, 0)
    end
  end
  if hs > 0 then
    local lowSince = math.max(hs, hu)
    local readyAt = math.max(hs + M, lowSince + D)
    if now >= readyAt then
      if selfAvail and usageN + pendingN < R then
        if readonly then return result(1, 'recover', 0, readyAt) end
        hs = 0
        saveState()
        reserve()
        return result(1, 'recovered', 0, readyAt)
      end
      if (not selfAvail) and (not allowFallback) then
        if dirty then saveState() end
        return result(7, 'hold_ready_self_unavailable', 0, readyAt)
      end
    end
    if dirty then saveState() end
    if allowFallback then
      if fbAvail then
        if not readonly then recordFallback() end
        return result(2, 'hold', 0, readyAt)
      end
      return result(6, 'hold', 0, readyAt)
    end
    local wait = readyAt - now
    if wait <= 0 then wait = capacityWait(usageN + pendingN - R + 1) end
    return result(4, 'hold', wait, readyAt)
  end
  if dirty then saveState() end
  if usageN >= R then
    if allowFallback then
      if fbAvail then
        if not readonly then recordFallback() end
        return result(2, 'overflow', 0, 0)
      end
      return result(6, 'overflow', capacityWait(usageN - R + 1), 0)
    end
    return result(3, 'full', capacityWait(usageN - R + 1), 0)
  end
  if not selfAvail then return result(7, 'self_unavailable', 0, 0) end
  if usageN + pendingN >= R then return result(5, 'pending_full', 1000, 0) end
  if not readonly then reserve() end
  return result(1, 'normal', 0, 0)
end

if op == 'commit' then
  local prior = redis.call('HMGET', decKey, 'st', 'g')
  if prior[1] == 'c' then
    hg = tonumber(prior[2]) or hg
    return result(10, 'already_committed', 0, 0)
  end
  if prior[1] == 'x' then return result(11, 'cancelled', 1000, 0) end
  if kind == 1 then
    if redis.call('ZREM', pendingKey, uid) == 1 then
      pendingN = pendingN - 1
    elseif hs > 0 or usageN + pendingN >= R then
      if dirty then saveState() end
      return result(11, 'lease_lost', 1000, 0)
    end
    redis.call('ZADD', usageKey, now, uid)
    redis.call('PEXPIRE', usageKey, W + 5000)
    usageN = usageN + 1
    addTraffic()
    saveState()
    redis.call('HMSET', decKey, 'd', 1, 'st', 'c', 'g', hg)
    redis.call('PEXPIRE', decKey, 120000)
    return result(10, 'self', 0, 0)
  end
  local reason = 'hold_follow'
  if hs == 0 then
    if usageN < R then
      if dirty then saveState() end
      return result(11, 'basis_lost', 1000, 0)
    end
    hs = now
    hg = hg + 1
    reason = 'hold_started'
  end
  addTraffic()
  saveState()
  redis.call('HMSET', decKey, 'd', 2, 'st', 'c', 'g', hg)
  redis.call('PEXPIRE', decKey, 120000)
  return result(10, reason, 0, 0)
end

if op == 'cancel' then
  local stc = redis.call('HGET', decKey, 'st')
  if stc == 'c' then return result(12, 'committed_kept', 0, 0) end
  local removed = redis.call('ZREM', pendingKey, uid)
  if stc then
    redis.call('HSET', decKey, 'st', 'x')
    redis.call('PEXPIRE', decKey, 60000)
  end
  if removed == 1 then pendingN = pendingN - 1 end
  return result(12, removed == 1 and 'released' or 'nothing', 0, 0)
end

return redis.error_reply('unknown op')
`

var userChannelRPMScript = redis.NewScript(userChannelRPMScriptSource)

// userChannelRPMTestNowMs 只在测试里赋值，用确定的毫秒时钟重放事件序列；生产为 nil，脚本取 Redis TIME。
var userChannelRPMTestNowMs func() int64

type userChannelRPMOutcome struct {
	Code          int
	Reason        string
	RetryAfterMs  int64
	ReadyAtMs     int64
	Usage         int64
	Pending       int64
	HoldGen       int64
	HoldStartedAt int64
	NowMs         int64
}

// userChannelRPMScope 是一次脚本调用的计数桶：策略、用户、执行或观察、运行代次。
// 键里只有服务端认可的策略 ID 和数字用户 ID，Key、模型、渠道、会话都不进入共享桶维度。
type userChannelRPMScope struct {
	policy *operation_setting.UserChannelRPMRuntimePolicy
	userID int
	mode   string
}

func (s userChannelRPMScope) prefix() string {
	return fmt.Sprintf("%s{%s:%d}:%s:%d:", userChannelRPMKeyNamespace, s.policy.ID, s.userID, s.mode, s.policy.Epoch)
}

func (s userChannelRPMScope) keys(uid string) []string {
	prefix := s.prefix()
	return []string{prefix + "usage", prefix + "pending", prefix + "traffic", prefix + "state", prefix + "dec:" + uid}
}

func boolArg(value bool) string {
	if value {
		return "1"
	}
	return "0"
}

// userChannelRPMRedisBreaker：同一个 Redis 客户端连续 3 次调用（每次含一次重试）失败后打开，打开期间
// 直接按不可用处理，不让每个请求都再等两次超时；1 秒后只放一个探测调用，成功即关闭，失败再打开 1 秒。
// 偶发的一次超时不会让整个实例进入降级。按客户端区分，换了客户端（重连、测试）从头计数。
var userChannelRPMRedisBreaker struct {
	sync.Mutex
	client    *redis.Client
	failures  int
	openUntil time.Time
	probing   bool
}

const (
	userChannelRPMRedisFailureThreshold = 3
	userChannelRPMRedisOpenDuration     = time.Second
)

// 一次脚本调用对熔断器的结果；abandoned 是客户端自己离开导致的取消，不算 Redis 故障。
const (
	userChannelRPMRedisCallOK = iota
	userChannelRPMRedisCallFailed
	userChannelRPMRedisCallAbandoned
)

var errUserChannelRPMRedisCooling = errors.New("redis failed repeatedly; skipped until the next probe")

// userChannelRPMRedisAdmit 报告这次调用能否发往 Redis：熔断打开期间拒绝，到期后只放行一个探测。
func userChannelRPMRedisAdmit(client *redis.Client) bool {
	breaker := &userChannelRPMRedisBreaker
	breaker.Lock()
	defer breaker.Unlock()
	if breaker.client != client || breaker.failures < userChannelRPMRedisFailureThreshold {
		return true
	}
	if breaker.probing || time.Now().Before(breaker.openUntil) {
		return false
	}
	breaker.probing = true
	return true
}

func userChannelRPMRedisResult(client *redis.Client, result int) {
	breaker := &userChannelRPMRedisBreaker
	breaker.Lock()
	defer breaker.Unlock()
	if breaker.client != client {
		if result != userChannelRPMRedisCallFailed {
			return
		}
		breaker.client, breaker.failures, breaker.probing = client, 0, false
	}
	breaker.probing = false
	switch result {
	case userChannelRPMRedisCallOK:
		breaker.failures = 0
	case userChannelRPMRedisCallFailed:
		breaker.failures++
		if breaker.failures >= userChannelRPMRedisFailureThreshold {
			breaker.openUntil = time.Now().Add(userChannelRPMRedisOpenDuration)
		}
	}
}

// runUserChannelRPMScript 调一次脚本，传输失败时用同一个 uid 再试一次：脚本按 uid 幂等，
// 结果未知时重放不会重复扣减。客户端已离开导致的取消不重试。
func runUserChannelRPMScript(ctx context.Context, scope userChannelRPMScope, op, uid string, allowFallback, selfAvail, fbAvail bool, kind int) (userChannelRPMOutcome, error) {
	client := common.RDB
	if client == nil || !common.RedisEnabled {
		return userChannelRPMOutcome{}, errors.New("redis is not enabled")
	}
	if !userChannelRPMRedisAdmit(client) {
		userChannelRPMCount("redis_cooling")
		return userChannelRPMOutcome{}, errUserChannelRPMRedisCooling
	}
	nowArg := int64(-1)
	if userChannelRPMTestNowMs != nil {
		nowArg = userChannelRPMTestNowMs()
	}
	policy := scope.policy
	args := []any{op, uid, nowArg, policy.RPM, policy.RecoveryAt, policy.HoldMs, policy.StableMs, userChannelRPMLeaseMs,
		boolArg(allowFallback), boolArg(selfAvail), boolArg(fbAvail), userChannelRPMWindowMs, kind}
	var lastErr error
	for attempt := range 2 {
		callCtx, cancel := context.WithTimeout(ctx, userChannelRPMRedisTimeout)
		started := time.Now()
		values, err := userChannelRPMScript.Run(callCtx, client, scope.keys(uid), args...).Slice()
		cancel()
		userChannelRPMObserveLatency(time.Since(started))
		if err == nil {
			userChannelRPMRedisResult(client, userChannelRPMRedisCallOK)
			return parseUserChannelRPMOutcome(values)
		}
		lastErr = err
		if ctx.Err() != nil || attempt == 1 {
			break
		}
	}
	userChannelRPMCount("redis_error")
	// 客户端自己离开导致的取消不算 Redis 故障，但要释放可能占着的探测名额。
	result := userChannelRPMRedisCallFailed
	if ctx.Err() != nil {
		result = userChannelRPMRedisCallAbandoned
	}
	userChannelRPMRedisResult(client, result)
	return userChannelRPMOutcome{}, lastErr
}

func parseUserChannelRPMOutcome(values []any) (userChannelRPMOutcome, error) {
	if len(values) != 9 {
		return userChannelRPMOutcome{}, fmt.Errorf("unexpected user channel RPM reply length %d", len(values))
	}
	numbers := make([]int64, len(values))
	for i, value := range values {
		if i == 1 {
			continue
		}
		parsed, err := redisReplyInt64(value)
		if err != nil {
			return userChannelRPMOutcome{}, err
		}
		numbers[i] = parsed
	}
	reason, _ := values[1].(string)
	return userChannelRPMOutcome{
		Code: int(numbers[0]), Reason: reason, RetryAfterMs: numbers[2], ReadyAtMs: numbers[3],
		Usage: numbers[4], Pending: numbers[5], HoldGen: numbers[6], HoldStartedAt: numbers[7], NowMs: numbers[8],
	}, nil
}

func redisReplyInt64(value any) (int64, error) {
	switch typed := value.(type) {
	case int64:
		return typed, nil
	case string:
		return strconv.ParseInt(typed, 10, 64)
	default:
		return 0, fmt.Errorf("unexpected Redis integer reply type %T", value)
	}
}

// userChannelRPMRequest 是一次逻辑请求在一条策略下的决定，整个请求生命周期（含重试、长流）
// 都保存在 gin.Context 里，不依赖 Redis 的短时幂等记录。
type userChannelRPMRequest struct {
	scope            userChannelRPMScope
	revision         int64
	modelName        string
	uid              string
	allowFallback    bool
	selectedFallback bool // 见 userChannelRPMAuthorization.selectedFallback
	tokenID          int
	decision         int
	reason           string
	allowed          []int
	holdGen          int64
	planned          bool // Redis 里有这次请求的预占或计划，结束时要 CANCEL
	committed        bool
	degraded         bool
}

func (r *userChannelRPMRequest) enforce() bool {
	return r.scope.mode == operation_setting.UserChannelRPMModeEnforce
}

func getUserChannelRPMRequest(c *gin.Context) *userChannelRPMRequest {
	if c == nil {
		return nil
	}
	value, ok := c.Get(ginKeyUserChannelRPMRequest)
	if !ok {
		return nil
	}
	request, _ := value.(*userChannelRPMRequest)
	return request
}

// userChannelRPMCommitted 记这次逻辑请求已经在哪些策略上确认过（策略 ID → 决定），
// 换模型回到同一策略时沿用原决定，不再计数。
func userChannelRPMCommitted(c *gin.Context) map[string]int {
	if value, ok := c.Get(ginKeyUserChannelRPMCommitted); ok {
		if committed, ok := value.(map[string]int); ok {
			return committed
		}
	}
	committed := map[string]int{}
	c.Set(ginKeyUserChannelRPMCommitted, committed)
	return committed
}

// isPersonalKeyRequest 只认已认证的个人（office）API Key 请求：令牌 ID 和用户 ID 都必须有效，
// 身份缺失的请求不会落进用户 0 的共享桶。管理测试、游乐场等没有个人 Key 的请求旁路。
// 管理员列为按业务 Key 处理的密钥（BusinessTokenIDs）也旁路；不看请求自带的 iSelf 邮箱头，谁都能加。
func isPersonalKeyRequest(c *gin.Context) bool {
	tokenID := common.GetContextKeyInt(c, constant.ContextKeyTokenId)
	if tokenID <= 0 || c.GetInt("id") <= 0 {
		return false
	}
	scene, ok := common.GetContextKeyType[common.TokenScene](c, constant.ContextKeyTokenScene)
	return ok && scene == common.TokenSceneOffice && !operation_setting.GetUserChannelRPMRuntime().IsBusinessToken(tokenID)
}

// userChannelRPMAuthorization 是授权范围 E 与策略集合的交集：按渠道自身的分组和模型列表
// 判断，不看渠道是否启用、是否熔断，所以自建临时故障不会被当作"仅第三方"。
type userChannelRPMAuthorization struct {
	limited  []int
	fallback []int
	// selectedFallback：Key 在锁定模型模式下给该模型绑了渠道，且绑定里有策略的第三方渠道。
	// 只有分组授权、"全部渠道（自动调度）"或管理员固定渠道都不算用户的明确选择。
	selectedFallback bool
}

func userChannelRPMAuthorized(c *gin.Context, policy *operation_setting.UserChannelRPMRuntimePolicy, modelName, usingGroup string) (userChannelRPMAuthorization, bool) {
	auth := userChannelRPMAuthorization{}
	if pin, pinned, _ := GetChannelConstraints(c).ResolvedPin(); pinned {
		// 管理员把请求固定在某个渠道：授权范围就是这一个渠道。回原渠道续操作的异步任务不计数。
		if pin.Source == dto.PinSourceOriginTask {
			return auth, false
		}
		if _, ok := policy.Limited[pin.ChannelId]; ok {
			auth.limited = []int{pin.ChannelId}
		} else if _, ok := policy.Fallback[pin.ChannelId]; ok {
			auth.fallback = []int{pin.ChannelId}
		}
		return auth, true
	}
	groups := []string{usingGroup}
	if usingGroup == "auto" {
		groups = GetRequestAutoGroups(c, common.GetContextKeyString(c, constant.ContextKeyUserGroup))
	}
	locked, hasLock := TokenLockedChannels(c, modelName)
	authorized := func(id int) bool {
		channel, err := model.CacheGetChannel(id)
		if err != nil || channel == nil || !channel.SupportsModel(modelName) {
			return false
		}
		return slices.ContainsFunc(channel.GetGroups(), func(group string) bool { return slices.Contains(groups, group) })
	}
	for _, id := range policy.LimitedIDs {
		if authorized(id) && (!hasLock || slices.Contains(locked, id)) {
			auth.limited = append(auth.limited, id)
		}
	}
	for _, id := range policy.FallbackIDs {
		if authorized(id) && (!hasLock || slices.Contains(locked, id)) {
			auth.fallback = append(auth.fallback, id)
		}
	}
	// TokenLockedChannels 只在锁定模型模式、且该模型有渠道绑定时返回 hasLock，此时 fallback 就是绑定里的第三方。
	auth.selectedFallback = hasLock && len(auth.fallback) > 0
	return auth, true
}

func intersectChannelSet(ids []int, set map[int]struct{}) []int {
	out := make([]int, 0, len(ids))
	for _, id := range ids {
		if _, ok := set[id]; ok {
			out = append(out, id)
		}
	}
	return out
}

// ClearUserChannelRPMScope 去掉本策略加的硬过滤和亲和隔离，只动本策略创建的过滤器，
// 原有授权、能力和安全过滤保持不变。换模型重算可用渠道前调用。
func ClearUserChannelRPMScope(c *gin.Context) {
	constraints := GetChannelConstraints(c)
	constraints.Filters = slices.DeleteFunc(constraints.Filters, func(filter dto.ChannelFilter) bool {
		return filter.Kind == dto.FilterUserChannelRPM
	})
	c.Set(string(constant.ContextKeyUserChannelRPMAffinityScope), "")
}

// SuspendUserChannelRPMScope 暂时去掉本策略的硬过滤和亲和隔离，返回把它们原样放回的函数。
// 自动换模型时用：首轮没评估过的候选在这里第一次求可用渠道，不能被上一个模型的范围误判为无渠道；
// 但没换成模型时，后续重试仍要受原范围约束，所以必须能恢复。
func SuspendUserChannelRPMScope(c *gin.Context) (restore func()) {
	var saved []dto.ChannelFilter
	for _, filter := range GetChannelConstraints(c).Filters {
		if filter.Kind == dto.FilterUserChannelRPM {
			saved = append(saved, filter)
		}
	}
	affinityScope := c.GetString(string(constant.ContextKeyUserChannelRPMAffinityScope))
	ClearUserChannelRPMScope(c)
	return func() {
		constraints := GetChannelConstraints(c)
		constraints.Filters = append(constraints.Filters, saved...)
		c.Set(string(constant.ContextKeyUserChannelRPMAffinityScope), affinityScope)
	}
}

// UserChannelRPMScopeActive 报告这次请求是否被本策略限定了渠道范围。
func UserChannelRPMScopeActive(c *gin.Context) bool {
	request := getUserChannelRPMRequest(c)
	return request != nil && request.enforce() && request.allowed != nil
}

// releaseUserChannelRPMPlan 放弃前一个模型留下的未提交预占（自动换模型时）。
func releaseUserChannelRPMPlan(c *gin.Context) {
	request := getUserChannelRPMRequest(c)
	ClearUserChannelRPMScope(c)
	if request == nil {
		return
	}
	c.Set(ginKeyUserChannelRPMRequest, (*userChannelRPMRequest)(nil))
	if request.planned && !request.committed {
		cancelUserChannelRPMPlan(request)
	}
}

func cancelUserChannelRPMPlan(request *userChannelRPMRequest) {
	// 请求可能已被客户端取消，归还名额用独立的有界上下文。
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	outcome, err := runUserChannelRPMScript(ctx, request.scope, "cancel", request.uid, false, false, false, 0)
	request.planned = false
	if err != nil {
		common.SysError(common.LogText("user_channel_rpm cancel failed: policy=%s user=%d err=%v", request.scope.policy.ID, request.scope.userID, err))
		return
	}
	if outcome.Reason == "released" {
		userChannelRPMCount(request.metricPrefix() + "pending_cancelled")
	}
}

func (r *userChannelRPMRequest) metricPrefix() string {
	if r.enforce() {
		return ""
	}
	return "observe_"
}

// ApplyUserChannelRPM 在实际模型、分组和可用渠道 usable（已按授权、路由、锁定、能力收窄）
// 确定后执行本策略。返回本次允许的渠道：未命中策略、业务 Key、观察模式时原样返回 usable；
// 执行模式下只返回自建集合 S 或第三方集合 P，并写入网关硬过滤。拒绝时返回协议无关的错误，
// 429 已设置 Retry-After。
func ApplyUserChannelRPM(c *gin.Context, modelName, usingGroup string, usable []int) ([]int, *types.NewAPIError) {
	releaseUserChannelRPMPlan(c)
	// 没有任何可用渠道时交给原有逻辑报原来的权限或无候选错误，不借本策略改变错误语义。
	if len(usable) == 0 || !isPersonalKeyRequest(c) {
		return usable, nil
	}
	checkUserChannelRPMRevision(operation_setting.GetUserChannelRPMRuntime().Revision)
	runtime := operation_setting.GetUserChannelRPMRuntime()
	if !runtime.HasEnabledPolicy() {
		return usable, nil
	}
	policy := runtime.PolicyForModel(modelName, ratio_setting.RoutingMatchModelName(modelName))
	if policy == nil {
		return usable, nil
	}
	auth, managed := userChannelRPMAuthorized(c, policy, modelName, usingGroup)
	if !managed || len(auth.limited) == 0 {
		// 授权里没有本策略的自建渠道：模型尚未接入自建、Key 只绑了第三方或策略外渠道，按原授权运行。
		return usable, nil
	}
	mode := operation_setting.UserChannelRPMModeObserve
	if policy.Enforce {
		mode = operation_setting.UserChannelRPMModeEnforce
	}
	selfSet := intersectChannelSet(usable, policy.Limited)
	fallbackSet := intersectChannelSet(usable, policy.Fallback)
	request := &userChannelRPMRequest{
		scope:            userChannelRPMScope{policy: policy, userID: c.GetInt("id"), mode: mode},
		revision:         runtime.Revision,
		modelName:        modelName,
		uid:              common.GetUUID(),
		allowFallback:    len(auth.fallback) > 0,
		selectedFallback: auth.selectedFallback,
		tokenID:          common.GetContextKeyInt(c, constant.ContextKeyTokenId),
	}
	c.Set(ginKeyUserChannelRPMRequest, request)

	if decision, ok := userChannelRPMCommitted(c)[policy.ID]; ok && request.enforce() {
		// 同一逻辑请求已在这条策略上确认过：沿用原决定，按新模型重新求可用集合，不再计数。
		request.decision, request.reason, request.committed = decision, "reused", true
		return installUserChannelRPMScope(c, request, selfSet, fallbackSet)
	}

	outcome, err := planUserChannelRPM(c, request, len(selfSet) > 0, len(fallbackSet) > 0)
	if err != nil {
		return degradeUserChannelRPM(c, request, runtime, usable, selfSet, fallbackSet, err)
	}
	request.decision, request.reason, request.holdGen = outcome.Code, outcome.Reason, outcome.HoldGen
	request.planned = outcome.Code == rpmSelf || outcome.Code == rpmFallback
	if !request.enforce() {
		logUserChannelRPMDecision(c, request, outcome, nil)
		return usable, nil
	}
	switch outcome.Code {
	case rpmSelf, rpmFallback:
		allowed, apiErr := installUserChannelRPMScope(c, request, selfSet, fallbackSet)
		logUserChannelRPMDecision(c, request, outcome, nil)
		return allowed, apiErr
	case rpmSelfUnavailable:
		// 未超限但自建全部不可用：用户为该模型明确选了第三方、且所选的此刻可用时才改走它们
		// （fallbackSet 已按 Key 的绑定收窄）。
		if request.selectedFallback && len(fallbackSet) > 0 {
			return installUserChannelRPMSelfOutage(c, request, fallbackSet)
		}
		logUserChannelRPMDecision(c, request, outcome, nil)
		return nil, userChannelRPMRejection(c, request, outcome)
	default:
		logUserChannelRPMDecision(c, request, outcome, nil)
		return nil, userChannelRPMRejection(c, request, outcome)
	}
}

// installUserChannelRPMSelfOutage 让这次请求只走用户所选的可用第三方。它不是超限切换：
// 不计入自建用量和流量、不建立保持、不发通知；硬过滤、调度器白名单和亲和隔离与第三方相同。
func installUserChannelRPMSelfOutage(c *gin.Context, request *userChannelRPMRequest, fallbackSet []int) ([]int, *types.NewAPIError) {
	request.decision, request.reason, request.planned = rpmSelfOutageFallback, "self_outage_fallback", false
	allowed, apiErr := installUserChannelRPMScope(c, request, nil, fallbackSet)
	logUserChannelRPMDecision(c, request, userChannelRPMOutcome{Code: rpmSelfOutageFallback, Reason: request.reason}, nil)
	return allowed, apiErr
}

// planUserChannelRPM 在只差未提交预占时有界短等后原子重判，不因纯预占把请求推去第三方收费。
// 观察模式不等待，避免改变真实请求的延迟。
func planUserChannelRPM(c *gin.Context, request *userChannelRPMRequest, selfAvail, fallbackAvail bool) (userChannelRPMOutcome, error) {
	waits := []time.Duration{20 * time.Millisecond, 40 * time.Millisecond, 80 * time.Millisecond, 160 * time.Millisecond, 320 * time.Millisecond, 400 * time.Millisecond}
	ctx := c.Request.Context()
	for attempt := 0; ; attempt++ {
		outcome, err := runUserChannelRPMScript(ctx, request.scope, "plan", request.uid, request.allowFallback, selfAvail, fallbackAvail, 0)
		if err != nil || outcome.Code != rpmBusy || !request.enforce() || attempt >= len(waits) {
			return outcome, err
		}
		select {
		case <-ctx.Done():
			return outcome, nil
		case <-time.After(waits[attempt]):
		}
	}
}

func installUserChannelRPMScope(c *gin.Context, request *userChannelRPMRequest, selfSet, fallbackSet []int) ([]int, *types.NewAPIError) {
	onFallback := request.decision == rpmFallback || request.decision == rpmSelfOutageFallback
	allowed := selfSet
	if onFallback {
		allowed = fallbackSet
	}
	if len(allowed) == 0 {
		// 沿用的决定在新模型上没有可用渠道。
		code := rpmSelfUnavailable
		if request.decision == rpmFallback {
			code = rpmFallbackUnavailable
		}
		return nil, userChannelRPMRejection(c, request, userChannelRPMOutcome{Code: code, Reason: "reused_scope_empty"})
	}
	request.allowed = slices.Clone(allowed)
	GetChannelConstraints(c).AddFilter(dto.ChannelFilter{Kind: dto.FilterUserChannelRPM, AllowedChannelIDs: request.allowed})
	scope := ""
	if onFallback {
		// 第三方期间的会话亲和记在独立的键下，不覆盖、不清除原自建亲和。
		scope = userChannelRPMAffinityScopeFallback
	}
	c.Set(string(constant.ContextKeyUserChannelRPMAffinityScope), scope)
	return request.allowed, nil
}

// degradeUserChannelRPM：Redis 不可用时不读写共享状态。默认只放行原授权下的自建候选
// （共享上限暂时失效，记录并告警），绝不因故障切到第三方或放开权限；配置为 reject 时直接 503。
func degradeUserChannelRPM(c *gin.Context, request *userChannelRPMRequest, runtime *operation_setting.UserChannelRPMRuntime, usable, selfSet, fallbackSet []int, cause error) ([]int, *types.NewAPIError) {
	request.degraded = true
	logUserChannelRPMDecision(c, request, userChannelRPMOutcome{Reason: "redis_degraded"}, cause)
	if !request.enforce() {
		return usable, nil
	}
	if runtime.RedisFailureReject {
		return nil, userChannelRPMError(c, http.StatusServiceUnavailable, ErrorCodeUserChannelRPMUnavailable, i18n.MsgUserChannelRPMUnavailable, nil)
	}
	if len(selfSet) == 0 {
		// 改走第三方的原因是自建全部不可用加上用户的明确选择，与 Redis 故障无关，降级时同样适用。
		if request.selectedFallback && len(fallbackSet) > 0 {
			return installUserChannelRPMSelfOutage(c, request, fallbackSet)
		}
		return nil, userChannelRPMError(c, http.StatusServiceUnavailable, ErrorCodeUserChannelRPMSelfUnavailable, i18n.MsgUserChannelRPMSelfUnavailable, nil)
	}
	request.decision, request.reason = rpmSelf, "redis_degraded"
	return installUserChannelRPMScope(c, request, selfSet, nil)
}

func userChannelRPMError(c *gin.Context, status int, code types.ErrorCode, messageID string, params map[string]any) *types.NewAPIError {
	return types.NewErrorWithStatusCode(errors.New(i18n.T(c, messageID, params)), code, status, types.ErrOptionWithSkipRetry())
}

func retryAfterSeconds(ms int64) int64 {
	return max((ms+999)/1000, 1)
}

func userChannelRPMRejection(c *gin.Context, request *userChannelRPMRequest, outcome userChannelRPMOutcome) *types.NewAPIError {
	policy := request.scope.policy
	switch outcome.Code {
	case rpmRejectFull:
		seconds := retryAfterSeconds(outcome.RetryAfterMs)
		c.Header("Retry-After", strconv.FormatInt(seconds, 10))
		return userChannelRPMError(c, http.StatusTooManyRequests, ErrorCodeUserChannelRPMExceeded, i18n.MsgUserChannelRPMExceeded,
			map[string]any{"Policy": policy.Name, "Limit": policy.RPM, "Seconds": seconds})
	case rpmRejectHold:
		seconds := retryAfterSeconds(outcome.RetryAfterMs)
		c.Header("Retry-After", strconv.FormatInt(seconds, 10))
		return userChannelRPMError(c, http.StatusTooManyRequests, ErrorCodeUserChannelRPMHold, i18n.MsgUserChannelRPMHold,
			map[string]any{"Policy": policy.Name, "Seconds": seconds})
	case rpmBusy, rpmCommitFailed:
		c.Header("Retry-After", strconv.FormatInt(retryAfterSeconds(outcome.RetryAfterMs), 10))
		return userChannelRPMError(c, http.StatusTooManyRequests, ErrorCodeUserChannelRPMBusy, i18n.MsgUserChannelRPMBusy, map[string]any{"Policy": policy.Name})
	case rpmFallbackUnavailable:
		return userChannelRPMError(c, http.StatusServiceUnavailable, ErrorCodeUserChannelRPMFallbackUnavailable, i18n.MsgUserChannelRPMFallbackUnavailable, map[string]any{"Policy": policy.Name})
	case rpmSelfUnavailable:
		return userChannelRPMError(c, http.StatusServiceUnavailable, ErrorCodeUserChannelRPMSelfUnavailable, i18n.MsgUserChannelRPMSelfUnavailable, map[string]any{"Policy": policy.Name})
	default:
		return userChannelRPMError(c, http.StatusServiceUnavailable, ErrorCodeUserChannelRPMUnavailable, i18n.MsgUserChannelRPMUnavailable, nil)
	}
}

// UserChannelRPMBeforeUpstream 在每条协议路径第一次真正向上游发送之前调用（HTTP、表单、
// 任务、WebSocket、AWS SDK）。它核对选中渠道仍在本次允许的范围内，并原子提交本次决定：
// 自建预占转为计数，或首个第三方发送建立用户级 HOLD。已提交的请求（重试、同一次尝试里的
// 多次发送）直接放行，不再计数。
func UserChannelRPMBeforeUpstream(c *gin.Context) *types.NewAPIError {
	request := getUserChannelRPMRequest(c)
	if request == nil || request.committed ||
		(request.decision != rpmSelf && request.decision != rpmFallback && request.decision != rpmSelfOutageFallback) {
		return nil
	}
	if request.enforce() {
		channelID := common.GetContextKeyInt(c, constant.ContextKeyChannelId)
		if !slices.Contains(request.allowed, channelID) {
			userChannelRPMCount("scope_violation")
			logger.LogError(c, common.LogText("user_channel_rpm event=scope_violation policy=%s channel_id=%d allowed=%v", request.scope.policy.ID, channelID, request.allowed))
			return userChannelRPMError(c, http.StatusServiceUnavailable, ErrorCodeUserChannelRPMScopeViolation, i18n.MsgUserChannelRPMScopeViolation, nil)
		}
	}
	// 降级时 Redis 不可用；自建故障转第三方本来就不进共享状态。两者都只核对范围，不提交。
	if request.degraded || request.decision == rpmSelfOutageFallback {
		request.committed = true
		return nil
	}
	return commitUserChannelRPM(c, request, false)
}

func commitUserChannelRPM(c *gin.Context, request *userChannelRPMRequest, late bool) *types.NewAPIError {
	ctx := c.Request.Context()
	if ctx.Err() != nil {
		// 客户端已离开时提交仍要落地（上游可能已在接收），改用独立上下文。
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
	}
	outcome, err := runUserChannelRPMScript(ctx, request.scope, "commit", request.uid, request.allowFallback, true, true, request.decision)
	if err != nil {
		logUserChannelRPMDecision(c, request, userChannelRPMOutcome{Reason: "commit_redis_error"}, err)
		if request.enforce() && request.decision == rpmFallback {
			// 已选第三方却无法确认状态：不猜测允许收费。
			return userChannelRPMError(c, http.StatusServiceUnavailable, ErrorCodeUserChannelRPMUnavailable, i18n.MsgUserChannelRPMUnavailable, nil)
		}
		request.committed, request.degraded = true, true
		return nil
	}
	if outcome.Code != rpmCommitted {
		logUserChannelRPMDecision(c, request, outcome, nil)
		if !request.enforce() {
			request.committed = true
			return nil
		}
		return userChannelRPMRejection(c, request, outcome)
	}
	request.committed, request.planned, request.holdGen = true, false, outcome.HoldGen
	if request.enforce() {
		userChannelRPMCommitted(c)[request.scope.policy.ID] = request.decision
	}
	if late {
		userChannelRPMCount("commit_boundary_missed")
		logger.LogWarn(c, common.LogText("user_channel_rpm event=commit_boundary_missed policy=%s channel_id=%d", request.scope.policy.ID, common.GetContextKeyInt(c, constant.ContextKeyChannelId)))
	}
	logUserChannelRPMDecision(c, request, outcome, nil)
	if request.enforce() && request.decision == rpmSelf && request.scope.policy.WarningEnabled && outcome.Usage >= int64(request.scope.policy.WarningAt) {
		queueUserChannelRPMWarning(request, outcome.Usage)
	}
	return nil
}

// UserChannelRPMAfterSuccessfulAttempt 兜底：一次尝试成功返回却没经过发送钩子（未覆盖的适配器路径），
// 补交并告警，保证已转发的请求被计数。
func UserChannelRPMAfterSuccessfulAttempt(c *gin.Context) {
	request := getUserChannelRPMRequest(c)
	if request == nil || request.committed || request.degraded || (request.decision != rpmSelf && request.decision != rpmFallback) {
		return
	}
	_ = commitUserChannelRPM(c, request, true)
}

// FinishUserChannelRPM 在请求完全结束后调用：归还未提交的预占；第三方请求成功被上游接受时，
// 按本轮保持去重后发切换通知。
func FinishUserChannelRPM(c *gin.Context) {
	request := getUserChannelRPMRequest(c)
	if request == nil {
		return
	}
	if request.planned && !request.committed {
		cancelUserChannelRPMPlan(request)
	}
	if request.enforce() && request.committed && !request.degraded && request.decision == rpmFallback &&
		request.scope.policy.SwitchNotifyEnabled && c.Writer != nil && c.Writer.Status() < http.StatusBadRequest {
		queueUserChannelRPMSwitchNotice(request)
	}
}

// UserChannelRPMAffinityScope 返回会话亲和的隔离后缀：第三方期间为 fallback，其余为空。
func UserChannelRPMAffinityScope(c *gin.Context) string {
	if c == nil {
		return ""
	}
	return c.GetString(string(constant.ContextKeyUserChannelRPMAffinityScope))
}

// PreviewUserChannelRPMChannels 供 auto 选模型估价：只读地查当前状态，把候选模型的渠道收窄到
// 这次会走的集合（自建或第三方），不计数、不预占、不写状态。每条策略每个请求只查一次。
func PreviewUserChannelRPMChannels(c *gin.Context, modelName, usingGroup string, channelIDs []int) []int {
	runtime := operation_setting.GetUserChannelRPMRuntime()
	if !runtime.HasEnabledPolicy() || !isPersonalKeyRequest(c) {
		return channelIDs
	}
	policy := runtime.PolicyForModel(modelName, ratio_setting.RoutingMatchModelName(modelName))
	if policy == nil || !policy.Enforce {
		return channelIDs
	}
	auth, managed := userChannelRPMAuthorized(c, policy, modelName, usingGroup)
	if !managed || len(auth.limited) == 0 {
		return channelIDs
	}
	selfSet := intersectChannelSet(channelIDs, policy.Limited)
	fallbackSet := intersectChannelSet(channelIDs, policy.Fallback)
	allowFallback := len(auth.fallback) > 0
	memo, _ := c.Get(ginKeyUserChannelRPMPeek)
	peeks, _ := memo.(map[string]userChannelRPMOutcome)
	if peeks == nil {
		peeks = map[string]userChannelRPMOutcome{}
		c.Set(ginKeyUserChannelRPMPeek, peeks)
	}
	memoKey := fmt.Sprintf("%s|%t|%t|%t", policy.ID, allowFallback, len(selfSet) > 0, len(fallbackSet) > 0)
	outcome, seen := peeks[memoKey]
	if !seen {
		scope := userChannelRPMScope{policy: policy, userID: c.GetInt("id"), mode: operation_setting.UserChannelRPMModeEnforce}
		var err error
		outcome, err = runUserChannelRPMScript(c.Request.Context(), scope, "peek", "peek", allowFallback, len(selfSet) > 0, len(fallbackSet) > 0, 0)
		if err != nil {
			return channelIDs
		}
		peeks[memoKey] = outcome
	}
	switch outcome.Code {
	case rpmSelf, rpmBusy:
		return selfSet
	case rpmFallback:
		return fallbackSet
	case rpmSelfUnavailable:
		// 与正式准入一致：自建全部不可用时，只有用户为该模型明确选中的第三方可用。
		if auth.selectedFallback {
			return slices.DeleteFunc(slices.Clone(fallbackSet), func(id int) bool { return !slices.Contains(auth.fallback, id) })
		}
		return []int{}
	default:
		return []int{}
	}
}

func logUserChannelRPMDecision(c *gin.Context, request *userChannelRPMRequest, outcome userChannelRPMOutcome, cause error) {
	event := userChannelRPMEventName(request, outcome)
	userChannelRPMCount(request.metricPrefix() + event)
	policy := request.scope.policy
	line := common.LogText("user_channel_rpm event=%s mode=%s policy=%s revision=%d epoch=%d user=%d token=%d model=%s decision=%d reason=%s usage=%d pending=%d limit=%d warn_at=%d recovery_at=%d retry_after_ms=%d ready_at_ms=%d hold_gen=%d allowed=%v degraded=%t",
		event, request.scope.mode, policy.ID, request.revision, policy.Epoch, request.scope.userID, request.tokenID, request.modelName,
		request.decision, outcome.Reason, outcome.Usage, outcome.Pending, policy.RPM, policy.WarningAt, policy.RecoveryAt,
		outcome.RetryAfterMs, outcome.ReadyAtMs, outcome.HoldGen, request.allowed, request.degraded)
	if cause != nil {
		logger.LogWarn(c, "%s error=%s", line, common.MaskSensitiveInfo(cause.Error()))
		return
	}
	if event == "normal_self" || event == "committed_self" || event == "rpm_hold_follow" {
		logger.LogDebug(c, "%s", line)
		return
	}
	logger.LogInfo(c, line)
}

func userChannelRPMEventName(request *userChannelRPMRequest, outcome userChannelRPMOutcome) string {
	switch {
	case outcome.Reason == "redis_degraded" || outcome.Reason == "commit_redis_error":
		return "redis_degraded"
	case outcome.Code == rpmSelfOutageFallback:
		return "self_outage_fallback"
	case outcome.Code == rpmCommitted && outcome.Reason == "hold_started":
		return "rpm_overflow"
	case outcome.Code == rpmCommitted && outcome.Reason == "hold_follow":
		return "rpm_hold_follow"
	case outcome.Code == rpmCommitted:
		return "committed_self"
	case outcome.Code == rpmCommitFailed:
		return "commit_failed"
	case outcome.Code == rpmSelf && outcome.Reason == "recovered":
		return "rpm_recovered"
	case outcome.Code == rpmSelf:
		return "normal_self"
	case outcome.Code == rpmFallback && outcome.Reason == "overflow":
		return "rpm_overflow_planned"
	case outcome.Code == rpmFallback:
		return "rpm_hold"
	case outcome.Code == rpmRejectFull || outcome.Code == rpmRejectHold:
		return "rpm_rejected"
	case outcome.Code == rpmBusy:
		return "rpm_busy"
	case outcome.Code == rpmFallbackUnavailable:
		return "fallback_unavailable"
	case outcome.Code == rpmSelfUnavailable:
		return "self_unavailable"
	default:
		return "unknown"
	}
}

// RecordUserChannelRPMSchedulerOutOfScope 记录调度器返回了白名单以外的候选（契约异常）。
func RecordUserChannelRPMSchedulerOutOfScope(c *gin.Context, channelID int) {
	userChannelRPMCount("scheduler_out_of_scope")
	request := getUserChannelRPMRequest(c)
	policyID := ""
	var allowed []int
	if request != nil {
		policyID, allowed = request.scope.policy.ID, request.allowed
	}
	logger.LogError(c, common.LogText("user_channel_rpm event=scheduler_out_of_scope policy=%s channel_id=%d allowed=%v", policyID, channelID, allowed))
}

// UserChannelRPMWebSocketManaged 报告 Responses WebSocket 这条请求是否落在执行模式的策略范围内。
// 这条协议不经过 Distribute 的准入与发送前提交，首期明确隔离：受管请求直接拒绝，不留可绕过的入口。
func UserChannelRPMWebSocketManaged(c *gin.Context, modelName string) bool {
	runtime := operation_setting.GetUserChannelRPMRuntime()
	if !runtime.HasEnabledPolicy() || !isPersonalKeyRequest(c) {
		return false
	}
	policy := runtime.PolicyForModel(modelName, ratio_setting.RoutingMatchModelName(modelName))
	if policy == nil || !policy.Enforce {
		return false
	}
	auth, managed := userChannelRPMAuthorized(c, policy, modelName, common.GetContextKeyString(c, constant.ContextKeyUsingGroup))
	return managed && len(auth.limited) > 0
}

// UserChannelRPMWebSocketError 是受管模型走 Responses WebSocket 时返回的错误。
func UserChannelRPMWebSocketError(c *gin.Context) *types.NewAPIError {
	return userChannelRPMError(c, http.StatusForbidden, ErrorCodeUserChannelRPMUnavailable, i18n.MsgUserChannelRPMWebSocketUnsupported, nil)
}
