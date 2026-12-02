package service

import (
	"slices"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/pkg/autorouter"
	"github.com/gin-gonic/gin"
)

const ginKeyAutoFailedModels = "auto_failed_models"

// ResolveAutoRetryModel 在单次 Auto 请求的上游尝试失败后从 Top-K 备选队列顺延或重调策略换模。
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

// RememberAutoRetrySuccess 保留兼容签名；多轮路由状态现统一由 RecordAutoSessionSuccess 按实际结算写入会话账本。
func RememberAutoRetrySuccess(_ *gin.Context) {}

// ExcludeAutoModel 在当前请求上下文中拉黑已失败的基础模型（及其推理档位变体）。
func ExcludeAutoModel(c *gin.Context, modelName string) {
	if !common.GetContextKeyBool(c, constant.ContextKeyAutoRouted) || modelName == "" {
		return
	}
	if current := GetAutoRouterResult(c); current != nil && current.Route.Model != "" {
		modelName = current.Route.Model
	}
	failed := failedAutoModels(c)
	if !slices.Contains(failed, modelName) {
		c.Set(ginKeyAutoFailedModels, append(failed, modelName))
	}
}

func failedAutoModels(c *gin.Context) []string {
	failed, _ := c.Get(ginKeyAutoFailedModels)
	models, _ := failed.([]string)
	return models
}
