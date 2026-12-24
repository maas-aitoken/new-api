package controller

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/gin-gonic/gin"
)

// GetUserChannelRPMSetting 返回用户渠道限流配置、revision、渠道清单和各实例的生效版本。仅 Root。
func GetUserChannelRPMSetting(c *gin.Context) {
	view, err := service.GetUserChannelRPMAdminView(c.Request.Context())
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, view)
}

type userChannelRPMSaveRequest struct {
	ExpectedRevision *int64                                   `json:"expected_revision"`
	Setting          *operation_setting.UserChannelRPMSetting `json:"setting"`
}

// UpdateUserChannelRPMSetting 整份保存。必须带读取时的 revision，别人先改过时返回 409，
// 前端要求刷新后再改，避免新旧渠道集合混合生效。
func UpdateUserChannelRPMSetting(c *gin.Context) {
	var request userChannelRPMSaveRequest
	if err := common.DecodeJson(c.Request.Body, &request); err != nil || request.ExpectedRevision == nil || request.Setting == nil {
		common.ApiErrorStatus(c, http.StatusBadRequest, common.NewMessage("Invalid parameters"))
		return
	}
	before := operation_setting.GetUserChannelRPMSetting()
	actor := c.GetString("username")
	if actor == "" {
		actor = "user#" + strconv.Itoa(c.GetInt("id"))
	}
	saved, err := service.SaveUserChannelRPMSetting(c.Request.Context(), actor, *request.ExpectedRevision, *request.Setting)
	if err != nil {
		var verr *operation_setting.UserChannelRPMValidationError
		switch {
		case errors.Is(err, model.ErrUserChannelRPMRevisionConflict):
			common.ApiErrorStatus(c, http.StatusConflict, common.NewMessage("The setting was changed by someone else. Refresh and try again."), gin.H{"code": "USER_CHANNEL_RPM_REVISION_CONFLICT"})
		case errors.As(err, &verr):
			common.ApiErrorStatus(c, http.StatusBadRequest, common.NewMessage("Invalid user channel RPM setting"), gin.H{"code": "USER_CHANNEL_RPM_INVALID", "errors": verr.Errors})
		default:
			common.ApiError(c, err)
		}
		return
	}
	recordManageAudit(c, "option.user_channel_rpm.update", map[string]any{
		"revision_before": before.Revision,
		"revision_after":  saved.Revision,
		"enabled_before":  before.Enabled,
		"enabled_after":   saved.Enabled,
		"policies":        userChannelRPMAuditSummary(saved),
	})
	common.ApiSuccess(c, saved)
}

// userChannelRPMAuditSummary 记录保存后每条策略的生效字段。
func userChannelRPMAuditSummary(setting operation_setting.UserChannelRPMSetting) []map[string]any {
	summary := make([]map[string]any, 0, len(setting.Policies))
	for _, policy := range setting.Policies {
		summary = append(summary, map[string]any{
			"id": policy.ID, "enabled": policy.Enabled, "mode": policy.Mode, "epoch": policy.Epoch,
			"limited": policy.LimitedChannelIDs, "fallback": policy.FallbackChannelIDs, "models": len(policy.Models),
			"user_rpm": policy.UserRPM, "warning_percent": policy.WarningPercent, "recovery_percent": policy.RecoveryPercent,
			"hold_seconds": policy.FallbackHoldSeconds, "stable_seconds": policy.RecoveryStableSeconds,
		})
	}
	return summary
}

// PreviewUserChannelRPMSetting 只做集合计算和校验，不扣减、不通知。
func PreviewUserChannelRPMSetting(c *gin.Context) {
	var request userChannelRPMSaveRequest
	if err := common.DecodeJson(c.Request.Body, &request); err != nil || request.Setting == nil {
		common.ApiErrorStatus(c, http.StatusBadRequest, common.NewMessage("Invalid parameters"))
		return
	}
	common.ApiSuccess(c, service.PreviewUserChannelRPMSetting(*request.Setting))
}
