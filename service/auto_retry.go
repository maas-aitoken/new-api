package service

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/pkg/autorouter"
	"github.com/QuantumNous/new-api/pkg/cachex"
	"github.com/gin-gonic/gin"
	"github.com/samber/hot"
)

const (
	ginKeyAutoFailedModels = "auto_failed_models"
	// ginKeyAutoFailedModelsKey 是会话失败名单的缓存键，选路时由 conversationFailedModels 放进请求上下文；
	// 认不出会话时为空，失败只在本次请求内生效。
	ginKeyAutoFailedModelsKey = "auto_failed_models_key"
	// autoRouterFailedModelTTL 是请求在某个模型上失败后，同一会话后续请求跳过它的时长。会话里再有
	// 请求失败时整份名单续期；模型恢复后很快就能重新拿到流量。
	autoRouterFailedModelTTL  = 10 * time.Minute
	autoFailedModelsNamespace = "new-api:autorouter:failed:v1"
)

var (
	autoFailedModelsOnce  sync.Once
	autoFailedModelsCache *cachex.HybridCache[[]string]
)

func getAutoFailedModelsCache() *cachex.HybridCache[[]string] {
	autoFailedModelsOnce.Do(func() {
		autoFailedModelsCache = cachex.NewHybridCache[[]string](cachex.HybridCacheConfig[[]string]{
			Namespace: cachex.Namespace(autoFailedModelsNamespace),
			Redis:     common.RDB,
			RedisEnabled: func() bool {
				return common.RedisEnabled && common.RDB != nil
			},
			RedisCodec: cachex.JSONCodec[[]string]{},
			Memory: func() *hot.HotCache[string, []string] {
				return hot.NewHotCache[string, []string](hot.LRU, 50_000).
					WithTTL(autoRouterFailedModelTTL).
					WithJanitor().
					Build()
			},
		})
	})
	return autoFailedModelsCache
}

// ResolveAutoRetryModel 在单次 Auto 请求的上游尝试失败后从 Top-K 备选队列顺延或重调策略换模，
// 跳过本次请求和所在会话失败过的模型。
func ResolveAutoRetryModel(c *gin.Context, candidates AutoCandidates) (*autorouter.Result, bool) {
	if !common.GetContextKeyBool(c, constant.ContextKeyAutoRouted) {
		return nil, false
	}
	failed := failedAutoModels(c)
	if len(failed) == 0 {
		return nil, false
	}
	sess := getAutoRouteSession(c)
	if sess == nil || sess.effectiveStrategyID == "" {
		return nil, false
	}
	return sess.resolveRemoteRetry(c, candidates, failed)
}

// RememberAutoRetrySuccess 用实际回答的路由替换选路时乐观写下的同轮路由和会话账本。
func RememberAutoRetrySuccess(c *gin.Context) {
	if !common.GetContextKeyBool(c, constant.ContextKeyAutoRouted) {
		return
	}
	sess := getAutoRouteSession(c)
	if sess == nil {
		return
	}
	sess.rememberRoute(c)
	recordAutoSessionTurn(c)
}

// conversationFailedModels 读出会话失败名单：同一会话近期有请求失败过的模型。这次请求所有策略
// （主策略、外部兜底、内置兜底和 Shadow）都不把它们当候选，请求内换模型也不回到它们。
// 会话按 sessionID 认，与会话账本同一个标识，内置兜底策略沿用的"上一轮"刚失败时也就跳过了。
// 剔除后 pool（内置兜底策略的完整模型池）里一个能服务的模型都不剩时返回 nil、照常选路，
// 任何请求最后都还能落到某个模型上。
func conversationFailedModels(c *gin.Context, tokenID int, sessionID string, pool []string, candidates AutoCandidates) []string {
	if sessionID == "" {
		return nil
	}
	sum := sha256.Sum256([]byte(strconv.Itoa(tokenID) + "\x00" + sessionID))
	key := hex.EncodeToString(sum[:])
	c.Set(ginKeyAutoFailedModelsKey, key)
	stored, found, _ := getAutoFailedModelsCache().Get(key)
	if !found || len(stored) == 0 {
		return nil
	}
	overridable := func(name string) bool { return candidates.Serves(name, true) }
	remains := slices.ContainsFunc(pool, func(name string) bool {
		if slices.Contains(stored, name) {
			return false
		}
		_, _, ok := AutoServingModel(name, defaultMiddlewareEffort, overridable)
		return ok
	})
	if !remains {
		return nil
	}
	c.Set(ginKeyAutoFailedModels, slices.Clone(stored))
	return stored
}

// ExcludeAutoModel 记下请求失败的基础模型（连同它的推理档位变体）：本次请求后面换模型不再选它，
// 同一会话后续请求在 autoRouterFailedModelTTL 内也不选它，其他会话不受影响。
func ExcludeAutoModel(c *gin.Context, modelName string) {
	if !common.GetContextKeyBool(c, constant.ContextKeyAutoRouted) || modelName == "" {
		return
	}
	if current := GetAutoRouterResult(c); current != nil && current.Route.Model != "" {
		modelName = current.Route.Model
	}
	failed := failedAutoModels(c)
	if slices.Contains(failed, modelName) {
		return
	}
	failed = append(slices.Clone(failed), modelName)
	c.Set(ginKeyAutoFailedModels, failed)
	key := c.GetString(ginKeyAutoFailedModelsKey)
	if key == "" {
		return
	}
	// 本次请求选路之后，同一会话的其他请求可能也记了失败，合并进现存的名单而不是覆盖它。
	cache := getAutoFailedModelsCache()
	stored := failed
	if existing, found, _ := cache.Get(key); found {
		stored = slices.Clone(existing)
		for _, name := range failed {
			if !slices.Contains(stored, name) {
				stored = append(stored, name)
			}
		}
	}
	_ = cache.SetWithTTL(key, stored, autoRouterFailedModelTTL)
}

func failedAutoModels(c *gin.Context) []string {
	failed, _ := c.Get(ginKeyAutoFailedModels)
	models, _ := failed.([]string)
	return models
}
