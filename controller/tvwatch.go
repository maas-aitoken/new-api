package controller

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/gin-gonic/gin"
)

type tvWatchConfigResponse struct {
	Enabled                 bool                         `json:"enabled"`
	APIBase                 string                       `json:"api_base"`
	EffectiveAPIBase        string                       `json:"effective_api_base"`
	APIBaseSource           string                       `json:"api_base_source"`
	APIKeySet               bool                         `json:"api_key_set"`
	APIKeySource            string                       `json:"api_key_source"`
	GatewayBaseURL          string                       `json:"gateway_base_url"`
	EffectiveGatewayBaseURL string                       `json:"effective_gateway_base_url"`
	GatewayBaseURLSource    string                       `json:"gateway_base_url_source"`
	TokenId                 int                          `json:"token_id"`
	TokenSummary            *service.TvWatchTokenSummary `json:"token_summary,omitempty"`
	DebounceSeconds         int                          `json:"debounce_seconds"`
	BaselineInitialized     bool                         `json:"baseline_initialized"`
	StatusCounts            map[string]int64             `json:"status_counts"`
}

type tvWatchConfigUpdateRequest struct {
	Enabled         *bool   `json:"enabled"`
	APIBase         *string `json:"api_base"`
	APIKey          *string `json:"api_key"`
	ClearAPIKey     bool    `json:"clear_api_key"`
	GatewayBaseURL  *string `json:"gateway_base_url"`
	TokenId         *int    `json:"token_id"`
	DebounceSeconds *int    `json:"debounce_seconds"`
}

func buildTvWatchConfigResponse() (tvWatchConfigResponse, error) {
	cfg := operation_setting.GetTvWatchSetting()
	counts, err := model.GetTvWatchSubmissionStatusCounts()
	if err != nil {
		return tvWatchConfigResponse{}, err
	}
	return tvWatchConfigResponse{
		Enabled:                 cfg.Enabled,
		APIBase:                 cfg.APIBase,
		EffectiveAPIBase:        cfg.EffectiveAPIBase,
		APIBaseSource:           cfg.APIBaseSource,
		APIKeySet:               cfg.APIKeySet,
		APIKeySource:            cfg.APIKeySource,
		GatewayBaseURL:          cfg.GatewayBaseURL,
		EffectiveGatewayBaseURL: cfg.EffectiveGatewayBaseURL,
		GatewayBaseURLSource:    cfg.GatewayBaseURLSource,
		TokenId:                 cfg.TokenId,
		TokenSummary:            service.InspectTvWatchToken(cfg.TokenId),
		DebounceSeconds:         cfg.DebounceSeconds,
		BaselineInitialized:     cfg.BaselineInitialized,
		StatusCounts:            counts,
	}, nil
}

// GetTvWatchConfig 返回当前 TV-Watch 自动提测配置、绑定业务 Key 摘要与提测状态统计。
func GetTvWatchConfig(c *gin.Context) {
	resp, err := buildTvWatchConfigResponse()
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, resp)
}

// GetTvWatchCandidateTokens 返回全站符合 TV-Watch 自动提测条件的模型全开业务 Key 列表供选择器展示。
func GetTvWatchCandidateTokens(c *gin.Context) {
	items, err := service.ListCandidateTvWatchTokens(c.Query("keyword"), 100)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, items)
}

// UpdateTvWatchConfig 保存 TV-Watch 自动提测配置：
// 1) 强校验地址格式与绑定的模型全开业务 Key；
// 2) 首次将开关从关闭切为开启时，自动把当前存量可调用对子冻结为 skipped_existing；
// 3) 记录管理审计日志并唤醒协调器。
func UpdateTvWatchConfig(c *gin.Context) {
	var req tvWatchConfigUpdateRequest
	if err := common.DecodeJson(c.Request.Body, &req); err != nil {
		common.ApiErrorT(c, "Invalid parameters")
		return
	}

	current := operation_setting.GetTvWatchSetting()
	nextEnabled := current.Enabled
	if req.Enabled != nil {
		nextEnabled = *req.Enabled
	}
	nextAPIBase := current.APIBase
	if req.APIBase != nil {
		nextAPIBase = strings.TrimRight(strings.TrimSpace(*req.APIBase), "/")
		if nextAPIBase != "" && !strings.HasPrefix(nextAPIBase, "http://") && !strings.HasPrefix(nextAPIBase, "https://") {
			common.ApiErrorT(c, "TV-Watch API base URL must start with http:// or https://")
			return
		}
	}
	nextGatewayBase := current.GatewayBaseURL
	if req.GatewayBaseURL != nil {
		nextGatewayBase = strings.TrimRight(strings.TrimSpace(*req.GatewayBaseURL), "/")
		if nextGatewayBase != "" && !strings.HasPrefix(nextGatewayBase, "http://") && !strings.HasPrefix(nextGatewayBase, "https://") {
			common.ApiErrorT(c, "Gateway base URL must start with http:// or https://")
			return
		}
	}
	nextTokenId := current.TokenId
	if req.TokenId != nil {
		if *req.TokenId < 0 {
			common.ApiErrorT(c, "Invalid parameters")
			return
		}
		nextTokenId = *req.TokenId
	}
	nextDebounce := current.DebounceSeconds
	if req.DebounceSeconds != nil {
		if *req.DebounceSeconds < operation_setting.MinTvWatchDebounceSeconds || *req.DebounceSeconds > operation_setting.MaxTvWatchDebounceSeconds {
			common.ApiErrorT(c, "Debounce seconds must be between 0 and 300")
			return
		}
		nextDebounce = *req.DebounceSeconds
	}

	// 只要显式选择了 token_id 或准备开启自动提测，就强校验业务 Key 条件
	if nextTokenId > 0 || nextEnabled {
		if _, _, err := service.ValidateTvWatchToken(nextTokenId); err != nil {
			common.ApiError(c, err)
			return
		}
	}

	effectiveAPIBase := nextAPIBase
	if effectiveAPIBase == "" && current.APIBaseSource == "env" {
		effectiveAPIBase = current.EffectiveAPIBase
	}
	if nextEnabled && effectiveAPIBase == "" {
		common.ApiErrorT(c, "TV-Watch API base URL is required when enabling auto-submission")
		return
	}

	effectiveGateway := nextGatewayBase
	if effectiveGateway == "" {
		effectiveGateway = current.EffectiveGatewayBaseURL
	}
	if nextEnabled && effectiveGateway == "" {
		common.ApiErrorT(c, "Gateway base URL is required when enabling auto-submission")
		return
	}

	updates := map[string]string{
		operation_setting.TvWatchOptionEnabled:         strconv.FormatBool(nextEnabled),
		operation_setting.TvWatchOptionAPIBase:         nextAPIBase,
		operation_setting.TvWatchOptionGatewayBaseURL:  nextGatewayBase,
		operation_setting.TvWatchOptionTokenId:         strconv.Itoa(nextTokenId),
		operation_setting.TvWatchOptionDebounceSeconds: strconv.Itoa(nextDebounce),
	}
	if req.ClearAPIKey {
		updates[operation_setting.TvWatchOptionAPIKey] = ""
	} else if req.APIKey != nil && strings.TrimSpace(*req.APIKey) != "" {
		updates[operation_setting.TvWatchOptionAPIKey] = strings.TrimSpace(*req.APIKey)
	}

	actor := service.TvWatchActor{
		UserId:   c.GetInt("id"),
		Username: c.GetString("username"),
	}
	skippedCount := 0
	// 首次开启瞬间自动冻结当前存量，防止历史存量渠道瞬间灌入 TV-Watch
	if !current.Enabled && nextEnabled && !current.BaselineInitialized {
		n, err := service.FreezeCurrentTvWatchPairsAsSkipped(actor)
		if err != nil {
			common.ApiError(c, err)
			return
		}
		skippedCount = n
		updates[operation_setting.TvWatchOptionBaselineInitialized] = "true"
	}

	if err := model.UpdateOptionsBulk(updates); err != nil {
		common.ApiError(c, err)
		return
	}

	recordManageAudit(c, "tvwatch.setting.update", map[string]any{
		"enabled":          nextEnabled,
		"api_base":         nextAPIBase,
		"gateway_base_url": nextGatewayBase,
		"token_id":         nextTokenId,
		"debounce_seconds": nextDebounce,
		"skipped_existing": skippedCount,
	})
	if nextEnabled {
		service.NotifyTvWatchReconcile(actor.UserId, actor.Username)
	}

	resp, err := buildTvWatchConfigResponse()
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, resp)
}

// SkipExistingTvWatchPairs 手动将当前全库未登记的存量渠道模型标记为 skipped_existing。
func SkipExistingTvWatchPairs(c *gin.Context) {
	actor := service.TvWatchActor{
		UserId:   c.GetInt("id"),
		Username: c.GetString("username"),
	}
	skipped, err := service.FreezeCurrentTvWatchPairsAsSkipped(actor)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	if !operation_setting.GetTvWatchSetting().BaselineInitialized {
		_ = model.UpdateOption(operation_setting.TvWatchOptionBaselineInitialized, "true")
	}
	recordManageAudit(c, "tvwatch.submissions.skip_existing", map[string]any{
		"skipped_count": skipped,
	})
	common.ApiSuccess(c, gin.H{"skipped_count": skipped})
}

// GetTvWatchSubmissions 分页查询主库 TV-Watch 提测状态记录。
func GetTvWatchSubmissions(c *gin.Context) {
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	if page < 1 {
		page = 1
	}
	pageSize, _ := strconv.Atoi(c.DefaultQuery("page_size", "20"))
	if pageSize < 1 {
		pageSize = 20
	}
	if pageSize > 100 {
		pageSize = 100
	}
	channelId, _ := strconv.Atoi(c.Query("channel_id"))
	filter := model.TvWatchSubmissionFilter{
		Status:    strings.TrimSpace(c.Query("status")),
		ChannelId: channelId,
		Keyword:   strings.TrimSpace(c.Query("keyword")),
	}
	items, total, err := model.ListTvWatchSubmissions(filter, (page-1)*pageSize, pageSize)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data": gin.H{
			"items":     items,
			"total":     total,
			"page":      page,
			"page_size": pageSize,
		},
	})
}

// RetryTvWatchSubmission 手动立即对单条失败或存量跳过记录发起 TV-Watch 提测。
func RetryTvWatchSubmission(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		common.ApiErrorT(c, "Invalid parameters")
		return
	}
	actor := service.TvWatchActor{
		UserId:   c.GetInt("id"),
		Username: c.GetString("username"),
	}
	row, err := service.ManualRetryTvWatchSubmission(id, actor)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	markAuditLogged(c)
	common.ApiSuccess(c, row)
}
