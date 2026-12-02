package middleware

import (
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/setting/autorouter_setting"
	"github.com/gin-gonic/gin"
)

// AutoRouterCatalogAuth 使用独立的只读机器令牌保护 GET /api/autorouter/catalog。
// 先做 SHA-256 再常量时间比对，避免长度差异带来的时序侧信道，且绝不要求把超管凭证发给外部算法服务。
func AutoRouterCatalogAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		expected := strings.TrimSpace(autorouter_setting.GetAutoRouterSetting().CatalogToken().Value)
		authorization := strings.TrimSpace(c.GetHeader("Authorization"))
		provided, hasBearer := strings.CutPrefix(authorization, "Bearer ")
		provided = strings.TrimSpace(provided)
		if expected == "" || !hasBearer || provided == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"success": false, "error": "autorouter catalog unauthorized"})
			return
		}
		expectedSum := sha256.Sum256([]byte(expected))
		providedSum := sha256.Sum256([]byte(provided))
		if subtle.ConstantTimeCompare(providedSum[:], expectedSum[:]) != 1 {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"success": false, "error": "autorouter catalog unauthorized"})
			return
		}
		c.Next()
	}
}
