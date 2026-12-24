package model

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTokenAutoGroupsRoundTripThroughRedisHashCache(t *testing.T) {
	useUserCacheMiniRedis(t)
	token := Token{
		Id:         42,
		UserId:     7,
		Key:        "token-auto-groups-cache-key",
		Name:       "auto-cache",
		Group:      "auto",
		AutoGroups: `["vip","default"]`,
	}

	require.NoError(t, cacheSetTokenForTest(token))
	cached, err := cacheGetTokenByKey(token.Key)
	require.NoError(t, err)
	assert.Equal(t, token.AutoGroups, cached.AutoGroups)
	groups, err := cached.GetAutoGroups()
	require.NoError(t, err)
	assert.Equal(t, []string{"vip", "default"}, groups)
}

func TestTokenAllowUserQuotaQueryRoundTripsThroughRedisHashCache(t *testing.T) {
	server := useUserCacheMiniRedis(t)
	token := Token{Id: 43, UserId: 7, Key: "token-user-quota-cache-key", Name: "user-quota-cache", AllowUserQuotaQuery: true}

	initialized, err := cacheInitToken(token)
	require.NoError(t, err)
	require.Equal(t, 1, initialized)
	cached, err := cacheGetTokenByKey(token.Key)
	require.NoError(t, err)
	assert.True(t, cached.AllowUserQuotaQuery)
	assert.Positive(t, server.TTL(getTokenCacheKey(token.Key)))
}

func TestTokenAutoPreferenceRoundTripsThroughRedisHashCache(t *testing.T) {
	server := useUserCacheMiniRedis(t)
	token := Token{Id: 44, UserId: 7, Key: "token-auto-preference-cache-key", Name: "auto-preference-cache", AutoPreference: "cost"}

	initialized, err := cacheInitToken(token)
	require.NoError(t, err)
	require.Equal(t, 1, initialized)
	cached, err := cacheGetTokenByKey(token.Key)
	require.NoError(t, err)
	assert.Equal(t, "cost", cached.AutoPreference)
	assert.Positive(t, server.TTL(getTokenCacheKey(token.Key)), "新字段占了 ARGV 位置，过期时间的下标要跟着后移")

	// 升级前写进缓存的哈希没有签名：完整性校验拒绝，调用方回落数据库并重建缓存。
	legacyKey := "token-auto-preference-legacy-key"
	server.HSet(getTokenCacheKey(legacyKey), "Id", "45", "UserId", "7", "Name", "legacy")
	_, err = cacheGetTokenByKey(legacyKey)
	require.Error(t, err)
}

func TestTokenSceneRoundTripsThroughRedisHashCache(t *testing.T) {
	server := useUserCacheMiniRedis(t)
	token := Token{Id: 44, UserId: 7, Key: "token-scene-cache-key", Name: "scene-cache", Scene: common.TokenSceneBusiness}

	initialized, err := cacheInitToken(token)
	require.NoError(t, err)
	require.Equal(t, 1, initialized)
	cached, err := cacheGetTokenByKey(token.Key)
	require.NoError(t, err)
	assert.Equal(t, common.TokenSceneBusiness, cached.Scene)
	assert.Positive(t, server.TTL(getTokenCacheKey(token.Key)))
}

// RPM decides whether TokenRateLimit throttles a key, so losing it in the cache
// is worse than losing a display field: RedisHGetObj leaves a field missing from
// the hash at its Go zero value, and 0 means "inherit the platform default".
// Dropping RPM from cacheInitToken would therefore silently ignore every key's
// own limit without raising an error, and -1 would flip from "never throttled"
// to "throttled at the platform rate". UserRPM, the ceiling the key's owner set
// for themselves, is lost the same way and in the same direction.
func TestTokenRPMRoundTripsThroughRedisHashCache(t *testing.T) {
	for _, tc := range []struct {
		name    string
		rpm     int
		userRPM int
		userTPM int
	}{
		{name: "own limit", rpm: 120},
		{name: "opted out", rpm: -1},
		{name: "inherits platform default", rpm: 0},
		{name: "owner ceiling only", rpm: 0, userRPM: 30},
		{name: "owner ceiling under an admin limit", rpm: 120, userRPM: 30},
		{name: "owner ceiling on an opted-out key", rpm: -1, userRPM: 30},
		{name: "owner token ceiling", rpm: 0, userRPM: 30, userTPM: 50000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := useUserCacheMiniRedis(t)
			token := Token{
				Id:      46,
				UserId:  7,
				Key:     "token-rpm-cache-key-" + tc.name,
				Name:    "rpm-cache",
				RPM:     tc.rpm,
				UserRPM: tc.userRPM,
				UserTPM: tc.userTPM,
			}

			initialized, err := cacheInitToken(token)
			require.NoError(t, err)
			require.Equal(t, 1, initialized)
			cached, err := cacheGetTokenByKey(token.Key)
			require.NoError(t, err)
			assert.Equal(t, tc.rpm, cached.RPM)
			assert.Equal(t, tc.userRPM, cached.UserRPM)
			assert.Equal(t, tc.userTPM, cached.UserTPM)
			assert.Positive(t, server.TTL(getTokenCacheKey(token.Key)), "新字段占了 ARGV 位置，过期时间的下标要跟着后移")

			refreshed, err := cacheInitToken(token)
			require.NoError(t, err)
			require.Equal(t, 2, refreshed)
			assert.Positive(t, server.TTL(getTokenCacheKey(token.Key)), "刷新分支不得把 TTL 设成 RPM")
			cached, err = cacheGetTokenByKey(token.Key)
			require.NoError(t, err, "刷新 TTL 不得删除哈希")
			assert.Equal(t, tc.rpm, cached.RPM)
			assert.Equal(t, tc.userRPM, cached.UserRPM)
			assert.Equal(t, tc.userTPM, cached.UserTPM)
		})
	}
}

// MonthlyQuotaLimit is the admin-set monthly spend cap, and losing it in the cache
// fails in two directions at once. The cache MAC covers the whole Token struct, so
// a limit written by cacheInitToken but missing from the hash comes back as 0 and
// the recomputed MAC no longer matches: every read of a capped key fails the
// integrity check and silently falls back to the database, while keys with no cap
// (0 on both sides) keep hitting the cache. Dropping it from the HSET would
// therefore both disable the cap and quietly de-cache exactly the keys using it.
func TestTokenMonthlyQuotaLimitRoundTripsThroughRedisHashCache(t *testing.T) {
	for _, tc := range []struct {
		name  string
		limit int
	}{
		{name: "no cap"},
		{name: "capped", limit: 500000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := useUserCacheMiniRedis(t)
			token := Token{
				Id:                49,
				UserId:            7,
				Key:               "token-monthly-quota-cache-key-" + tc.name,
				Name:              "monthly-quota-cache",
				UnlimitedQuota:    true,
				MonthlyQuotaLimit: tc.limit,
			}

			// 月度计数器刻意不进缓存哈希（闸门一律读库），所以它带着值也不能破坏签名。
			token.MonthlyQuotaUsed, token.MonthlyResetAt = 777, MonthlyQuotaPeriodStart()
			// 这两个是配置字段，必须原样进出缓存：AdminGrantedGroup 丢了会让这把 Key 的
			// 请求被拥有者的可用分组校验误拒，ConfigLocked 丢了锁就形同不存在。
			token.ConfigLocked = true
			require.NoError(t, token.SetGrantedGroups([]string{"hidden-vip"}))

			initialized, err := cacheInitToken(token)
			require.NoError(t, err)
			require.Equal(t, 1, initialized)
			cached, err := cacheGetTokenByKey(token.Key)
			require.NoError(t, err, "一个带月度上限的 Key 必须能通过完整性校验")
			assert.Equal(t, tc.limit, cached.MonthlyQuotaLimit)
			assert.True(t, cached.ConfigLocked, "锁标记必须从缓存原样回来")
			assert.Equal(t, []string{"hidden-vip"}, cached.GetGrantedGroups(),
				"分组授权必须从缓存原样回来，否则请求被误拒")
			assert.Zero(t, cached.MonthlyQuotaUsed, "热计数器不该从缓存回来，免得闸门读到旧值")
			assert.Positive(t, server.TTL(getTokenCacheKey(token.Key)), "新字段占了 ARGV 位置，过期时间的下标要跟着后移")

			refreshed, err := cacheInitToken(token)
			require.NoError(t, err)
			require.Equal(t, 2, refreshed)
			cached, err = cacheGetTokenByKey(token.Key)
			require.NoError(t, err, "刷新 TTL 不得删除哈希")
			assert.Equal(t, tc.limit, cached.MonthlyQuotaLimit)
		})
	}
}

func TestTokenModelChannelsRoundTripsThroughRedisHashCache(t *testing.T) {
	server := useUserCacheMiniRedis(t)
	token := Token{
		Id:          50,
		UserId:      7,
		Key:         "token-model-channels-cache-key",
		Name:        "model-channels-cache",
		RoutingMode: common.TokenRoutingModeFixed,
	}
	require.NoError(t, token.SetModelChannelMap(map[string][]int{"gpt-5": {12}}))

	initialized, err := cacheInitToken(token)
	require.NoError(t, err)
	require.Equal(t, 1, initialized)
	cached, err := cacheGetTokenByKey(token.Key)
	require.NoError(t, err)
	assert.Equal(t, map[string][]int{"gpt-5": {12}}, cached.GetModelChannelMap(),
		"渠道锁定必须从缓存原样回来，否则请求会被路由到锁定之外的渠道")
	assert.Positive(t, server.TTL(getTokenCacheKey(token.Key)), "新字段占了 ARGV 位置，过期时间的下标要跟着后移")

	refreshed, err := cacheInitToken(token)
	require.NoError(t, err)
	require.Equal(t, 2, refreshed)
	cached, err = cacheGetTokenByKey(token.Key)
	require.NoError(t, err, "刷新 TTL 不得删除哈希")
	assert.Equal(t, map[string][]int{"gpt-5": {12}}, cached.GetModelChannelMap())

	// 绑定不进 Marshal，必须显式带进 MAC：否则改掉缓存里的渠道锁定不会被校验发现。
	server.HSet(getTokenCacheKey(token.Key), "ModelChannels", `{"gpt-5":[99]}`)
	_, err = cacheGetTokenByKey(token.Key)
	require.Error(t, err, "篡改缓存里的渠道锁定必须被完整性校验拒绝")
}

// RoutingMode decides whether a key's chat requests are moved to "auto". Redis is
// read first, and a field missing from the hash comes back empty, which means
// "locked to its models": without it in cacheInitToken a smart routing key would
// silently stop routing as soon as its cached copy is used.
func TestTokenRoutingModeRoundTripsThroughRedisHashCache(t *testing.T) {
	server := useUserCacheMiniRedis(t)
	token := Token{Id: 47, UserId: 7, Key: "token-routing-mode-cache-key", Name: "routing-mode-cache", Scene: common.TokenSceneOffice, RoutingMode: common.TokenRoutingModeSmart}

	initialized, err := cacheInitToken(token)
	require.NoError(t, err)
	require.Equal(t, 1, initialized)
	cached, err := cacheGetTokenByKey(token.Key)
	require.NoError(t, err)
	assert.Equal(t, common.TokenRoutingModeSmart, cached.RoutingMode)
	assert.True(t, cached.UsesSmartRouting())
	assert.Positive(t, server.TTL(getTokenCacheKey(token.Key)), "新字段占了 ARGV 位置，过期时间的下标要跟着后移")

	// 升级前写进缓存的哈希没有签名：完整性校验拒绝，调用方回落数据库并重建缓存。
	legacyKey := "token-routing-mode-legacy-key"
	server.HSet(getTokenCacheKey(legacyKey), "Id", "48", "UserId", "7", "Name", "legacy")
	_, err = cacheGetTokenByKey(legacyKey)
	require.Error(t, err)
}

// AutoFeedbackDisabled 决定一把 Key 的 auto 回复末尾是否插入路由反馈链接，零值表示允许插入。
// 缓存 MAC 覆盖整个 Token 结构：字段写进了结构却漏出 HSET，读出来恒为 false，
// 拥有者关掉的开关在走缓存时就会失效。
func TestTokenAutoFeedbackDisabledRoundTripsThroughRedisHashCache(t *testing.T) {
	for _, tc := range []struct {
		name     string
		disabled bool
	}{
		{name: "feedback allowed"},
		{name: "feedback turned off by the owner", disabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := useUserCacheMiniRedis(t)
			token := Token{Id: 50, UserId: 7, Key: "token-auto-feedback-cache-key-" + tc.name, Name: "auto-feedback-cache", AutoFeedbackDisabled: tc.disabled}

			initialized, err := cacheInitToken(token)
			require.NoError(t, err)
			require.Equal(t, 1, initialized)
			cached, err := cacheGetTokenByKey(token.Key)
			require.NoError(t, err)
			assert.Equal(t, tc.disabled, cached.AutoFeedbackDisabled)
			assert.Positive(t, server.TTL(getTokenCacheKey(token.Key)), "新字段占了 ARGV 位置，过期时间的下标要跟着后移")
		})
	}
}

func TestTokenUpdatesPersistAutoFeedbackDisabled(t *testing.T) {
	truncateTables(t)
	useUserCacheMiniRedis(t)
	token := Token{
		UserId:         7,
		Key:            "token-auto-feedback-update-key",
		Name:           "auto-feedback-update",
		Status:         common.TokenStatusEnabled,
		ExpiredTime:    -1,
		UnlimitedQuota: true,
	}
	require.NoError(t, token.Insert())

	// Update 与 AdminUpdateConfig 的 Select 都是手工维护的白名单，漏列字段会静默不落库。
	token.AutoFeedbackDisabled = true
	require.NoError(t, token.Update())
	reloaded, err := GetTokenByKey(token.Key, false)
	require.NoError(t, err)
	assert.True(t, reloaded.AutoFeedbackDisabled, "关闭反馈必须落库")

	token.AutoFeedbackDisabled = false
	require.NoError(t, token.AdminUpdateConfig())
	reloaded, err = GetTokenByKey(token.Key, false)
	require.NoError(t, err)
	assert.False(t, reloaded.AutoFeedbackDisabled, "重新打开是零值，只有显式 Select 才写得了库")
}

func TestTokenUsesSmartRoutingOnlyForAnOfficeKeySetToSmart(t *testing.T) {
	for _, tc := range []struct {
		scene common.TokenScene
		mode  common.TokenRoutingMode
		want  bool
	}{
		{scene: common.TokenSceneOffice, mode: common.TokenRoutingModeSmart, want: true},
		{scene: "", mode: common.TokenRoutingModeSmart, want: true}, // 空 scene 按办公处理
		{scene: common.TokenSceneOffice, mode: common.TokenRoutingModeFixed},
		{scene: common.TokenSceneOffice, mode: ""}, // 升级前的旧令牌
		{scene: common.TokenSceneBusiness, mode: common.TokenRoutingModeSmart},
		{scene: common.TokenSceneBusiness, mode: common.TokenRoutingModeFixed},
	} {
		token := Token{Scene: tc.scene, RoutingMode: tc.mode}
		assert.Equal(t, tc.want, token.UsesSmartRouting(), "scene=%q mode=%q", tc.scene, tc.mode)
	}
}

func TestTokenUpdatePersistsScene(t *testing.T) {
	truncateTables(t)
	useUserCacheMiniRedis(t)
	token := Token{
		UserId:         7,
		Key:            "token-scene-update-key",
		Name:           "scene-update",
		Status:         common.TokenStatusEnabled,
		ExpiredTime:    -1,
		UnlimitedQuota: true,
		Scene:          common.TokenSceneOffice,
	}
	require.NoError(t, token.Insert())

	token.Scene = common.TokenSceneBusiness
	require.NoError(t, token.Update())

	// Update 的 Select 是手工维护的白名单，漏列字段会静默不落库。
	reloaded, err := GetTokenByKey(token.Key, false)
	require.NoError(t, err)
	assert.Equal(t, common.TokenSceneBusiness, reloaded.Scene)
}

func TestTokenUpdateSynchronouslyNarrowsPreheatedAutoGroupsCache(t *testing.T) {
	truncateTables(t)
	useUserCacheMiniRedis(t)
	token := Token{
		UserId:          7,
		Key:             "token-auto-groups-update-cache-key",
		Name:            "auto-cache-update",
		Status:          common.TokenStatusEnabled,
		ExpiredTime:     -1,
		UnlimitedQuota:  true,
		Group:           "auto",
		CrossGroupRetry: true,
		AutoGroups:      `["default","vip"]`,
	}
	require.NoError(t, token.Insert())
	require.NoError(t, cacheSetTokenForTest(token))

	preheated, err := cacheGetTokenByKey(token.Key)
	require.NoError(t, err)
	assert.JSONEq(t, `["default","vip"]`, preheated.AutoGroups)

	require.NoError(t, token.SetAutoGroups([]string{"vip"}))
	require.NoError(t, token.Update())
	// Update 是限制性变更：写库前删除缓存并设置 fence。缓存不再提供旧的
	// 宽分组值，下一次读取必须看到收紧后的分组。
	_, cacheErr := cacheGetTokenByKey(token.Key)
	require.Error(t, cacheErr, "the pre-update cache entry must be invalidated")
	reloaded, err := GetTokenByKey(token.Key, false)
	require.NoError(t, err)
	assert.JSONEq(t, `["vip"]`, reloaded.AutoGroups)
}

// cacheSetTokenForTest 以测试身份写入完整 token 缓存（含额度字段），
// 模拟“已水合”的缓存状态。
func cacheSetTokenForTest(token Token) error {
	_, err := cacheInitToken(token)
	return err
}
