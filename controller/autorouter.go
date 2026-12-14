package controller

import (
	"net/http"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/autorouter_setting"

	"github.com/gin-gonic/gin"
)

// GetAutoRouterStatus 返回网关 Auto 选路中间件的实时就绪状态与只写凭证来源（绝不返回任何密钥原文）。
func GetAutoRouterStatus(c *gin.Context) {
	setting := autorouter_setting.GetAutoRouterSetting()
	common.ApiSuccess(c, gin.H{
		"enabled":              setting.Enabled,
		"ready":                setting.Ready(),
		"active_strategy":      setting.EffectiveActiveStrategy(),
		"strategy_count":       len(setting.Strategies),
		"strategy_key_sources": setting.StrategyKeySources(),
		"sources": map[string]string{
			"catalog_api_key": setting.CatalogToken().Source,
		},
	})
}

// GetAutoRouterCatalog 导出无敏感密钥的 Auto 选路聚合目录（价格、倍率、生效能力、容量、近 1h 性能与 15m 成功率）。
func GetAutoRouterCatalog(c *gin.Context) {
	snapshot, err := service.BuildAutoRouterCatalog()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "error": err.Error()})
		return
	}
	c.Header("ETag", `"`+snapshot.Version+`"`)
	c.JSON(http.StatusOK, snapshot)
}
