package service

import (
	"strconv"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/common/limiter"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/gin-gonic/gin"
)

// TokenTPMBucket 是 Key 自设 TPM 的令牌桶：容量和每分钟补充量都等于 TPM
func TokenTPMBucket(tokenID, tpm int) limiter.Bucket {
	return limiter.Bucket{Key: "rateLimit:v3:token:tpm:" + strconv.Itoa(tokenID), RatePerMin: tpm, Capacity: tpm}
}

func ChargeTokenTPM(c *gin.Context, tokenID, totalTokens int) {
	if c == nil || c.Request == nil || tokenID <= 0 || totalTokens <= 0 || !common.RedisEnabled {
		return
	}
	tpm := common.GetContextKeyInt(c, constant.ContextKeyTokenUserTPM)
	if tpm <= 0 {
		return
	}
	if err := limiter.ChargeBuckets(c.Request.Context(), common.RDB, totalTokens, []limiter.Bucket{TokenTPMBucket(tokenID, tpm)}); err != nil {
		logger.LogError(c.Request.Context(), common.LogText(
			"failed to charge %d tokens to the tpm bucket of token %d: %v", totalTokens, tokenID, err))
	}
}
