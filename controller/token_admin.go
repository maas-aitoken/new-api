package controller

import (
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/ratio_setting"

	"github.com/gin-gonic/gin"
)

func adminToken(c *gin.Context) (*model.Token, bool) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		common.ApiErrorT(c, "Invalid parameters")
		return nil, false
	}
	token, err := model.GetTokenById(id)
	if err != nil {
		common.ApiError(c, err)
		return nil, false
	}
	params := tokenAuditParams(c)
	params["id"], params["name"] = token.Id, token.Name
	params["target_user_id"] = token.UserId
	return token, true
}

// AdminListTokens root 查看全站 Key
func AdminListTokens(c *gin.Context) {
	filter := model.AdminTokenFilter{
		Keyword: c.Query("keyword"),
		Owner:   c.Query("owner"),
		Key:     c.Query("token"),
	}
	if userIdParam := c.Query("user_id"); userIdParam != "" {
		userId, err := strconv.Atoi(userIdParam)
		if err != nil || userId <= 0 {
			common.ApiErrorT(c, "Invalid parameters")
			return
		}
		filter.UserId = userId
	}
	switch scene := c.Query("scene"); scene {
	case "":
	case string(common.TokenSceneOffice), string(common.TokenSceneBusiness):
		filter.Scene = common.TokenScene(scene)
	default:
		common.ApiErrorT(c, "Invalid scene filter")
		return
	}
	switch routingMode := c.Query("routing_mode"); routingMode {
	case "":
	case string(common.TokenRoutingModeSmart), string(common.TokenRoutingModeHybrid), string(common.TokenRoutingModeFixed):
		filter.RoutingMode = common.TokenRoutingMode(routingMode)
	default:
		common.ApiErrorT(c, "Invalid routing mode filter")
		return
	}
	if statusParam := c.Query("status"); statusParam != "" {
		status, err := strconv.Atoi(statusParam)
		if err != nil || !slices.Contains([]int{
			common.TokenStatusEnabled,
			common.TokenStatusDisabled,
			common.TokenStatusExpired,
			common.TokenStatusExhausted,
		}, status) {
			common.ApiErrorT(c, "Invalid status filter")
			return
		}
		filter.Status = status
	}

	pageInfo := common.GetPageQuery(c)
	tokens, total, err := model.ListAllTokens(filter, pageInfo.GetStartIdx(), pageInfo.GetPageSize())
	if err != nil {
		common.ApiError(c, err)
		return
	}

	responses := buildMaskedTokenResponses(tokens)
	attachTokenMonthlyUsage(responses)
	ownerIds := make([]int, 0, len(tokens))
	for _, token := range tokens {
		ownerIds = append(ownerIds, token.UserId)
	}
	briefs, err := model.GetUserBriefsByIds(ownerIds)
	if err != nil {
		common.SysError(common.LogText("failed to load token owners: %s", err.Error()))
		briefs = nil
	}
	for _, response := range responses {
		if response == nil || response.Token == nil {
			continue
		}
		if owner, found := briefs[response.UserId]; found {
			response.Owner = &owner
		}
	}

	pageInfo.SetTotal(int(total))
	pageInfo.SetItems(responses)
	common.ApiSuccess(c, pageInfo)
}

func AdminUpdateTokenStatus(c *gin.Context) {
	token, ok := adminToken(c)
	if !ok {
		return
	}
	request := struct {
		Status int `json:"status"`
	}{}
	if err := c.ShouldBindJSON(&request); err != nil {
		common.ApiError(c, err)
		return
	}

	previousStatus := token.Status
	switch request.Status {
	case common.TokenStatusDisabled:
		token.Status = common.TokenStatusDisabled
	case common.TokenStatusEnabled:
		if token.ExpiredTime != -1 && token.ExpiredTime <= common.GetTimestamp() {
			common.ApiErrorT(c, "Token has expired and cannot be enabled. Please modify the expiration time or set it to never expire")
			return
		}
		if !token.UnlimitedQuota && token.RemainQuota <= 0 {
			common.ApiErrorT(c, "Token quota is exhausted and cannot be enabled. Please modify the remaining quota or set it to unlimited")
			return
		}
		token.Status = common.TokenStatusEnabled
	default:
		common.ApiErrorT(c, "Invalid token status")
		return
	}

	if err := token.UpdateStatus(); err != nil {
		common.ApiError(c, err)
		return
	}
	params := tokenAuditParams(c)
	params["from"], params["to"] = previousStatus, token.Status
	common.SetContextKey(c, constant.ContextKeyTokenAuditSucceeded, true)
	common.ApiSuccess(c, buildMaskedTokenResponse(token))
}

// AdminUpdateTokenRateLimit 改 RPM：0 继承平台级配置，-1 不限流，正数为该 Key 上限
func AdminUpdateTokenRateLimit(c *gin.Context) {
	token, ok := adminToken(c)
	if !ok {
		return
	}
	request := struct {
		RPM *int `json:"rpm"`
	}{}
	if err := c.ShouldBindJSON(&request); err != nil {
		common.ApiError(c, err)
		return
	}
	if request.RPM == nil || *request.RPM < -1 {
		common.ApiErrorT(c, "Invalid parameters")
		return
	}

	params := tokenAuditParams(c)
	params["from"], params["to"] = token.RPM, *request.RPM
	token.RPM = *request.RPM
	if err := token.UpdateRateLimit(); err != nil {
		common.ApiError(c, err)
		return
	}
	common.SetContextKey(c, constant.ContextKeyTokenAuditSucceeded, true)
	common.ApiSuccess(c, buildMaskedTokenResponse(token))
}

// AdminUpdateTokenQuotaLimit 设该 Key 的额度模式
//
//	none    不限额
//	onetime 一次性额度：remain_quota，不自动刷新
//	monthly 每月上限：用 monthly_quota_limit，每月 1 号归零
func AdminUpdateTokenQuotaLimit(c *gin.Context) {
	token, ok := adminToken(c)
	if !ok {
		return
	}
	request := struct {
		Mode   string `json:"mode"`
		Amount *int   `json:"amount"` // quota 单位；none 时忽略
	}{}
	if err := c.ShouldBindJSON(&request); err != nil {
		common.ApiError(c, err)
		return
	}
	amount := 0
	if request.Amount != nil {
		amount = *request.Amount
	}
	if amount < 0 {
		common.ApiErrorT(c, "Quota value cannot be negative")
		return
	}
	if maxQuotaValue := maxTokenQuota(); amount > maxQuotaValue {
		common.ApiErrorT(c, "Quota value exceeds valid range, maximum is {{max}}",
			map[string]any{"max": logger.FormatQuota(maxQuotaValue)})
		return
	}

	params := tokenAuditParams(c)
	params["from"] = map[string]any{
		"unlimited_quota":     token.UnlimitedQuota,
		"remain_quota":        token.RemainQuota,
		"monthly_quota_limit": token.MonthlyQuotaLimit,
	}
	switch request.Mode {
	case "none":
		token.UnlimitedQuota, token.RemainQuota, token.MonthlyQuotaLimit = true, 0, 0
	case "onetime":
		if amount <= 0 {
			common.ApiErrorT(c, "Invalid parameters")
			return
		}
		token.UnlimitedQuota, token.RemainQuota, token.MonthlyQuotaLimit = false, amount, 0
	case "monthly":
		if amount <= 0 {
			common.ApiErrorT(c, "Invalid parameters")
			return
		}
		token.UnlimitedQuota, token.RemainQuota, token.MonthlyQuotaLimit = true, 0, amount
	default:
		common.ApiErrorT(c, "Invalid parameters")
		return
	}
	params["mode"] = request.Mode
	params["to"] = map[string]any{
		"unlimited_quota":     token.UnlimitedQuota,
		"remain_quota":        token.RemainQuota,
		"monthly_quota_limit": token.MonthlyQuotaLimit,
	}

	if err := token.UpdateQuotaLimit(); err != nil {
		common.ApiError(c, err)
		return
	}
	common.SetContextKey(c, constant.ContextKeyTokenAuditSucceeded, true)
	common.ApiSuccess(c, buildMaskedTokenResponse(token))
}

type adminTokenConfigRequest struct {
	UserId              int               `json:"user_id"`
	Name                string            `json:"name"`
	Group               string            `json:"group"`
	Scene               *string           `json:"scene"`
	RoutingMode         *string           `json:"routing_mode"`
	AutoFeedbackEnabled *bool             `json:"auto_feedback_enabled"`
	Description         *string           `json:"description"`
	ExpiredTime         *int64            `json:"expired_time"`
	ModelLimits         *string           `json:"model_limits"`
	ModelChannels       *map[string][]int `json:"model_channels"`
	QuotaMode           *string           `json:"quota_mode"`
	QuotaAmount         *int              `json:"quota_amount"`
	ConfigLocked        *bool             `json:"config_locked"`
	GrantedGroups       *[]string         `json:"granted_groups"`
	AutoGroups          *[]string         `json:"auto_groups"`
	// 单日消费提醒阈值：0 用平台默认，-1 关闭提醒，正数为自定义阈值。
	DailySpendAlert *int `json:"daily_spend_alert"`
	// 拥有者自设的 RPM / TPM 上限（0 表示不额外限制）。管理员可以代拥有者设，
	UserRPM *int `json:"user_rpm"`
	UserTPM *int `json:"user_tpm"`
}

func (r adminTokenConfigRequest) applyQuotaMode(c *gin.Context, token *model.Token) bool {
	if r.QuotaMode == nil {
		return true
	}
	amount := 0
	if r.QuotaAmount != nil {
		amount = *r.QuotaAmount
	}
	if amount < 0 {
		common.ApiErrorT(c, "Quota value cannot be negative")
		return false
	}
	if maxQuotaValue := maxTokenQuota(); amount > maxQuotaValue {
		common.ApiErrorT(c, "Quota value exceeds valid range, maximum is {{max}}",
			map[string]any{"max": logger.FormatQuota(maxQuotaValue)})
		return false
	}
	switch *r.QuotaMode {
	case "none":
		token.UnlimitedQuota, token.RemainQuota, token.MonthlyQuotaLimit = true, 0, 0
	case "onetime":
		if amount <= 0 {
			common.ApiErrorT(c, "Invalid parameters")
			return false
		}
		token.UnlimitedQuota, token.RemainQuota, token.MonthlyQuotaLimit = false, amount, 0
	case "monthly":
		if amount <= 0 {
			common.ApiErrorT(c, "Invalid parameters")
			return false
		}
		token.UnlimitedQuota, token.RemainQuota, token.MonthlyQuotaLimit = true, 0, amount
	default:
		common.ApiErrorT(c, "Invalid parameters")
		return false
	}
	return true
}

func (r adminTokenConfigRequest) applyConfig(c *gin.Context, token *model.Token) bool {
	if name := strings.TrimSpace(r.Name); name != "" {
		if len(name) > 50 {
			common.ApiErrorT(c, "Token name is too long")
			return false
		}
		token.Name = name
	}
	if r.Group != "" {
		if r.Group != "auto" && !ratio_setting.ContainsGroupRatio(r.Group) {
			common.ApiErrorT(c, "Group {{group}} does not exist", map[string]any{"group": r.Group})
			return false
		}
		token.Group = r.Group
	}
	if r.Scene != nil {
		token.Scene = common.NormalizeTokenScene(*r.Scene)
	}
	if r.RoutingMode != nil {
		token.RoutingMode = common.NormalizeTokenRoutingMode(*r.RoutingMode)
	}
	if token.Scene == common.TokenSceneBusiness {
		token.RoutingMode = common.TokenRoutingModeFixed
	}
	if r.AutoFeedbackEnabled != nil {
		token.AutoFeedbackDisabled = !*r.AutoFeedbackEnabled
	}
	if r.Description != nil {
		token.Description = *r.Description
	}
	if r.ExpiredTime != nil {
		token.ExpiredTime = *r.ExpiredTime
	}
	if r.ModelLimits != nil {
		limits := strings.TrimSpace(*r.ModelLimits)
		token.ModelLimits = limits
		token.ModelLimitsEnabled = limits != ""
	}
	if r.ModelChannels != nil {
		if err := token.SetModelChannelMap(*r.ModelChannels); err != nil {
			common.ApiError(c, err)
			return false
		}
	}
	if r.ConfigLocked != nil {
		token.ConfigLocked = *r.ConfigLocked
	}
	if r.GrantedGroups != nil {
		for _, group := range *r.GrantedGroups {
			if group != "auto" && !ratio_setting.ContainsGroupRatio(group) {
				common.ApiErrorT(c, "Group {{group}} does not exist", map[string]any{"group": group})
				return false
			}
		}
		if err := token.SetGrantedGroups(*r.GrantedGroups); err != nil {
			common.ApiError(c, err)
			return false
		}
	}
	if r.AutoGroups != nil {
		if err := token.SetAutoGroups(*r.AutoGroups); err != nil {
			common.ApiError(c, err)
			return false
		}
	}
	if r.DailySpendAlert != nil {
		if *r.DailySpendAlert < -1 {
			common.ApiErrorT(c, "Quota value cannot be negative")
			return false
		}
		token.DailySpendAlert = *r.DailySpendAlert
	}
	if (r.UserRPM != nil && *r.UserRPM < 0) || (r.UserTPM != nil && *r.UserTPM < 0) {
		common.ApiErrorT(c, "Invalid parameters")
		return false
	}
	if r.UserRPM != nil {
		token.UserRPM = *r.UserRPM
	}
	if r.UserTPM != nil {
		token.UserTPM = *r.UserTPM
	}
	return r.applyQuotaMode(c, token)
}

func AdminCreateToken(c *gin.Context) {
	request := adminTokenConfigRequest{}
	if err := c.ShouldBindJSON(&request); err != nil {
		common.ApiError(c, err)
		return
	}
	if request.UserId <= 0 {
		common.ApiErrorT(c, "Invalid parameters")
		return
	}
	if strings.TrimSpace(request.Name) == "" {
		common.ApiErrorT(c, "Invalid parameters")
		return
	}
	owner, err := model.GetUserById(request.UserId, false)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	key, err := common.GenerateKey()
	if err != nil {
		common.ApiErrorT(c, "Failed to generate token")
		common.SysLog(common.LogText("failed to generate token key: %s", err.Error()))
		return
	}

	token := model.Token{
		UserId:              owner.Id,
		Key:                 key,
		CreatedTime:         common.GetTimestamp(),
		AccessedTime:        common.GetTimestamp(),
		ExpiredTime:         -1,
		UnlimitedQuota:      true,
		Status:              common.TokenStatusEnabled,
		AllowUserQuotaQuery: true,
	}
	if !request.applyConfig(c, &token) {
		return
	}

	params := tokenAuditParams(c)
	params["name"], params["target_user_id"] = token.Name, token.UserId
	params["group"], params["config_locked"] = token.Group, token.ConfigLocked
	params["granted_groups"] = token.GetGrantedGroups()

	if err := token.Insert(); err != nil {
		common.ApiError(c, err)
		return
	}
	params["id"] = token.Id
	common.SetContextKey(c, constant.ContextKeyTokenAuditSucceeded, true)
	common.ApiSuccess(c, buildMaskedTokenResponse(&token))
}

func AdminUpdateTokenConfig(c *gin.Context) {
	token, ok := adminToken(c)
	if !ok {
		return
	}
	request := adminTokenConfigRequest{}
	if err := c.ShouldBindJSON(&request); err != nil {
		common.ApiError(c, err)
		return
	}
	params := tokenAuditParams(c)
	params["from"] = map[string]any{
		"group": token.Group, "config_locked": token.ConfigLocked,
		"granted_groups":      token.GetGrantedGroups(),
		"monthly_quota_limit": token.MonthlyQuotaLimit, "remain_quota": token.RemainQuota,
	}
	if !request.applyConfig(c, token) {
		return
	}
	params["to"] = map[string]any{
		"group": token.Group, "config_locked": token.ConfigLocked,
		"granted_groups":      token.GetGrantedGroups(),
		"monthly_quota_limit": token.MonthlyQuotaLimit, "remain_quota": token.RemainQuota,
	}

	if err := token.AdminUpdateConfig(); err != nil {
		common.ApiError(c, err)
		return
	}
	common.SetContextKey(c, constant.ContextKeyTokenAuditSucceeded, true)
	common.ApiSuccess(c, buildMaskedTokenResponse(token))
}

func AdminListGroupModels(c *gin.Context) {
	all := make([]string, 0)
	for group := range ratio_setting.GetGroupRatioCopy() {
		all = append(all, group)
	}
	slices.Sort(all)

	groups := make([]string, 0)
	for _, group := range strings.Split(c.Query("groups"), ",") {
		if group = strings.TrimSpace(group); group != "" {
			groups = append(groups, group)
		}
	}
	if len(groups) == 0 {
		groups = all
	}
	common.ApiSuccess(c, gin.H{
		"groups": all,
		"models": service.GetGroupsEnabledModels(groups),
	})
}

func AdminDeleteToken(c *gin.Context) {
	token, ok := adminToken(c)
	if !ok {
		return
	}
	if err := token.Delete(); err != nil {
		common.ApiError(c, err)
		return
	}
	common.SetContextKey(c, constant.ContextKeyTokenAuditSucceeded, true)
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
	})
}
