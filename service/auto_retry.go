package service

import (
	"slices"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/pkg/autorouter"
	"github.com/gin-gonic/gin"
)

const ginKeyAutoFailedModels = "auto_failed_models"

// ResolveAutoRetryModel 在单次 Auto 请求的上游尝试失败后从 Top-K 备选队列顺延或重调策略换模，
// 跳过本次请求和所属会话失败过的模型。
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

// ExcludeAutoModel 记下请求失败的榜单基础模型（含它的全部推理档位变体）。本次请求余下的尝试，
// 以及 autoFailedModelTTL 内同一会话的后续请求都不再选它；其他会话不受影响。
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
	// 本次请求选路之后，同一会话的其他请求可能已经记下了失败，所以合并进现存的列表而不是覆盖。
	cache := getAutoRouteCache()
	stored := failed
	if entry, found, _ := cache.Get(key); found {
		stored = slices.Clone(entry.FailedModels)
		for _, name := range failed {
			if !slices.Contains(stored, name) {
				stored = append(stored, name)
			}
		}
	}
	_ = cache.SetWithTTL(key, autoRouteCacheEntry{FailedModels: stored}, autoFailedModelTTL)
}

func failedAutoModels(c *gin.Context) []string {
	failed, _ := c.Get(ginKeyAutoFailedModels)
	models, _ := failed.([]string)
	return models
}
