package controller

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

const (
	adminUsageAnalyticsMaxDays = 92
	selfUsageAnalyticsMaxDays  = 31
)

// parseUsageAnalyticsRange validates timestamps and the allowed time span.
func parseUsageAnalyticsRange(c *gin.Context, maxDays int64) (start int64, end int64, ok bool) {
	start, err := strconv.ParseInt(c.Query("start_timestamp"), 10, 64)
	if err != nil || start <= 0 {
		common.ApiErrorMsg(c, "invalid start_timestamp")
		return 0, 0, false
	}
	end, err = strconv.ParseInt(c.Query("end_timestamp"), 10, 64)
	if err != nil || end <= start {
		common.ApiErrorMsg(c, "invalid end_timestamp")
		return 0, 0, false
	}
	if end-start > maxDays*86400 {
		common.ApiErrorMsg(c, fmt.Sprintf("time range cannot exceed %d days", maxDays))
		return 0, 0, false
	}
	return start, end, true
}

func usageOrgFilterFromQuery(c *gin.Context) model.UsageOrgFilter {
	return model.UsageOrgFilter{
		BusinessUnit: c.Query("business_unit"),
		Department:   c.Query("department"),
		Team:         c.Query("team"),
	}
}

// usageTokenIDFromQuery reads the API key filter; anything but a positive id means every key.
func usageTokenIDFromQuery(c *gin.Context) int {
	id, err := strconv.Atoi(c.Query("token_id"))
	if err != nil || id <= 0 {
		return 0
	}
	return id
}

// usageIselfFromQuery reads the iSelf-only filter. It cannot combine with an API key, because
// iSelf requests belong to no key; the second result is false once the response is written.
func usageIselfFromQuery(c *gin.Context) (iself bool, ok bool) {
	if c.Query("iself") != "1" && c.Query("iself") != "true" {
		return false, true
	}
	if usageTokenIDFromQuery(c) > 0 {
		common.ApiErrorMsg(c, "iself cannot be combined with token_id")
		return false, false
	}
	return true, true
}

// usageKeyScopeFromQuery reads which of the caller's keys a self view counts. An
// unknown value falls back to "all" rather than erroring, so an older console
// keeps working. See model.UsageKeyScope for the meanings.
func usageKeyScopeFromQuery(c *gin.Context) model.UsageKeyScope {
	scope, _ := model.ParseUsageKeyScope(c.Query("key_scope"))
	return scope
}

func usagePlatformFromQuery(c *gin.Context) string {
	platform := strings.ToLower(strings.TrimSpace(c.Query("platform")))
	if platform == "" {
		return "local"
	}
	return platform
}

// GetUsagePlatforms hides external platforms without usage the viewer can see.
func GetUsagePlatforms(c *gin.Context) {
	platforms := []gin.H{{"value": "local", "label": "Local"}}
	configs, err := service.LoadExternalPlatformConfigs()
	if err != nil {
		common.ApiError(c, err)
		return
	}
	scope, _, err := usageViewerScope(c)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	var withUsage map[string]bool
	if scope.UserIDs != nil {
		names, err := model.ExternalPlatformsWithUsage(scope.UserIDs)
		if err != nil {
			common.ApiError(c, err)
			return
		}
		withUsage = make(map[string]bool, len(names))
		for _, name := range names {
			withUsage[name] = true
		}
	}
	for _, config := range configs {
		if withUsage != nil && !withUsage[config.Name] {
			continue
		}
		platforms = append(platforms, gin.H{"value": config.Name, "label": externalPlatformLabel(config)})
	}
	common.ApiSuccess(c, platforms)
}

func externalPlatformLabel(config service.ExternalPlatformConfig) string {
	if config.Label != "" {
		return config.Label
	}
	return strings.ToUpper(config.Name)
}

// usageViewerScope: everyone (nil UserIDs) for administrators and SSO accounts above every department;
// otherwise the caller plus granted people and departments and the department they head.
func usageViewerScope(c *gin.Context) (scope *model.UsageViewerScope, maxDays int64, err error) {
	if c.GetInt("role") >= common.RoleAdminUser {
		return &model.UsageViewerScope{}, adminUsageAnalyticsMaxDays, nil
	}
	userID := c.GetInt("id")
	if userID <= 0 {
		return nil, 0, errors.New("invalid user")
	}
	scope, err = model.GetUsageViewerScope(userID)
	if err != nil {
		return nil, 0, err
	}
	if scope.UserIDs == nil {
		return scope, adminUsageAnalyticsMaxDays, nil
	}
	return scope, selfUsageAnalyticsMaxDays, nil
}

// usageUserFilter narrows the scope by the "username" query; nil means everyone.
func usageUserFilter(c *gin.Context, scope *model.UsageViewerScope) ([]int, error) {
	keyword := strings.TrimSpace(c.Query("username"))
	if keyword == "" {
		return scope.UserIDs, nil
	}
	matched, err := model.MatchUsageUserIds(keyword)
	if err != nil || scope.UserIDs == nil {
		return matched, err
	}
	return slices.DeleteFunc(matched, func(id int) bool { return !slices.Contains(scope.UserIDs, id) }), nil
}

func GetUsageAnalytics(c *gin.Context) {
	scope, maxDays, err := usageViewerScope(c)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	start, end, ok := parseUsageAnalyticsRange(c, maxDays)
	if !ok {
		return
	}
	groupBy := c.Query("group_by")
	switch groupBy {
	case model.UsageAnalyticsGroupSummary, model.UsageAnalyticsGroupModel, model.UsageAnalyticsGroupUser,
		model.UsageAnalyticsGroupUserModel, model.UsageAnalyticsGroupModelChannel,
		model.UsageAnalyticsGroupBusinessUnit, model.UsageAnalyticsGroupDepartment, model.UsageAnalyticsGroupTeam:
	default:
		common.ApiErrorMsg(c, "invalid group_by")
		return
	}
	userIDs, err := usageUserFilter(c, scope)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	data, err := model.GetUsageAnalytics(model.UsageAnalyticsParams{
		Start:     start,
		End:       end,
		GroupBy:   groupBy,
		ModelName: c.Query("model"),
		Org:       usageOrgFilterFromQuery(c),
		UserIDs:   userIDs,
		Platform: func() string {
			if usagePlatformFromQuery(c) == "all" {
				return "local"
			}
			return usagePlatformFromQuery(c)
		}(),
	})
	if usagePlatformFromQuery(c) == "all" {
		localParams := model.UsageAnalyticsParams{Start: start, End: end, GroupBy: groupBy, ModelName: c.Query("model"), Org: usageOrgFilterFromQuery(c), UserIDs: userIDs, Platform: "local"}
		local, localErr := model.GetUsageAnalytics(localParams)
		if localErr != nil {
			common.ApiError(c, localErr)
			return
		}
		results := []*model.UsageAnalyticsResult{local}
		configs, configErr := service.LoadExternalPlatformConfigs()
		if configErr != nil {
			common.ApiError(c, configErr)
			return
		}
		for _, config := range configs {
			params := localParams
			params.Platform = config.Name
			external, externalErr := model.GetUsageAnalytics(params)
			if externalErr != nil {
				common.ApiError(c, externalErr)
				return
			}
			results = append(results, external)
		}
		data = model.MergeUsageAnalyticsResults(results...)
	}
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, data)
}

// GetUsageDataScope tells the console what the caller sees and which filters to start on.
func GetUsageDataScope(c *gin.Context) {
	scope, _, err := usageViewerScope(c)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	if c.GetBool("use_access_token") && !c.GetBool("access_token_legacy") && c.GetInt("role") >= common.RoleAdminUser {
		granted, _ := c.Get("access_token_scopes")
		scopes, _ := granted.([]string)
		if !service.AccessTokenScopeGranted(scopes, "usage_all:read") {
			scope = &model.UsageViewerScope{UserIDs: []int{c.GetInt("id")}}
		}
	}
	financeExport, err := usageFinanceExportAllowed(c, scope)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, gin.H{
		"all_users":             scope.UserIDs == nil,
		"user_count":            len(scope.UserIDs),
		"default_business_unit": scope.DefaultBusinessUnit,
		"default_department":    scope.DefaultDepartment,
		// The own-usage endpoints narrow by token_id and iself; an older new-api has no such flag.
		"self_filters": true,
		// The export may add the usage details sheet (GET /api/data/usage-detail).
		"finance_export": financeExport,
	})
}

// usageFinanceExportAllowed: administrators, accounts granted finance export in the permission
// settings, and viewers of the whole company or of every business unit get the usage details.
func usageFinanceExportAllowed(c *gin.Context, scope *model.UsageViewerScope) (bool, error) {
	if c.GetInt("role") >= common.RoleAdminUser || scope.UserIDs == nil || scope.AllBusinessUnits {
		return true, nil
	}
	return model.IsFinanceExporter(c.GetInt("id"))
}

// GetUsageDetail is the usage details sheet of the export: per person, platform, model, channel and
// source, with the supplier of the channel. `month` reads a bill month with its settled shares instead
// of the timestamps; `self=1` keeps the caller's own usage.
func GetUsageDetail(c *gin.Context) {
	scope, maxDays, err := usageViewerScope(c)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	allowed, err := usageFinanceExportAllowed(c, scope)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	if !allowed {
		common.ApiErrorStatus(c, http.StatusForbidden, common.NewMessage("You are not allowed to export the usage details"))
		return
	}
	month := strings.TrimSpace(c.Query("month"))
	var start, end int64
	if month != "" {
		if start, end, err = model.UsageBillMonthWindow(month); err != nil {
			common.ApiError(c, err)
			return
		}
		settled, err := model.UsageBillMonthSettled(month)
		if err != nil {
			common.ApiError(c, err)
			return
		}
		if !settled {
			common.ApiErrorT(c, "The month is not billed yet")
			return
		}
	} else {
		var ok bool
		if start, end, ok = parseUsageAnalyticsRange(c, maxDays); !ok {
			return
		}
	}
	userIDs, err := usageUserFilter(c, scope)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	if c.Query("self") == "1" {
		userIDs = []int{c.GetInt("id")}
	}
	platform := usagePlatformFromQuery(c)
	platforms := []string{platform}
	if platform == "all" {
		configs, err := service.LoadExternalPlatformConfigs()
		if err != nil {
			common.ApiError(c, err)
			return
		}
		platforms = []string{model.PlatformLocal}
		for _, config := range configs {
			platforms = append(platforms, config.Name)
		}
	}
	rows, err := model.GetUsageDetail(model.UsageDetailParams{
		Start: start, End: end, ModelName: c.Query("model"), Org: usageOrgFilterFromQuery(c), UserIDs: userIDs,
		Platforms: platforms, Month: month, AllPlatforms: platform == "all",
	})
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, gin.H{"rows": rows})
}

func GetUsageOrgOptions(c *gin.Context) {
	scope, _, err := usageViewerScope(c)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	options, err := model.GetUsageOrgOptions(scope.UserIDs)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, options)
}

// GetSelfUsageAnalytics ignores client identity filters.
func GetSelfUsageAnalytics(c *gin.Context) {
	userID := c.GetInt("id")
	if userID <= 0 {
		common.ApiErrorMsg(c, "invalid user")
		return
	}
	start, end, ok := parseUsageAnalyticsRange(c, selfUsageAnalyticsMaxDays)
	if !ok {
		return
	}
	// User groupings are for the console export.
	groupBy := c.Query("group_by")
	switch groupBy {
	case model.UsageAnalyticsGroupSummary, model.UsageAnalyticsGroupModel, model.UsageAnalyticsGroupUser,
		model.UsageAnalyticsGroupUserModel, model.UsageAnalyticsGroupModelChannel:
	default:
		common.ApiErrorMsg(c, "invalid group_by")
		return
	}
	iself, ok := usageIselfFromQuery(c)
	if !ok {
		return
	}
	data, err := model.GetUsageAnalytics(model.UsageAnalyticsParams{
		Start:     start,
		End:       end,
		GroupBy:   groupBy,
		ModelName: c.Query("model"),
		UserID:    userID,
		Platform:  usagePlatformFromQuery(c),
		TokenID:   usageTokenIDFromQuery(c),
		Iself:     iself,
		KeyScope:  usageKeyScopeFromQuery(c),
	})
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, data)
}

func GetPeakTPM(c *gin.Context) {
	scope, maxDays, err := usageViewerScope(c)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	start, end, ok := parseUsageAnalyticsRange(c, maxDays)
	if !ok {
		return
	}
	userIDs, err := usageUserFilter(c, scope)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	platform := usagePlatformFromQuery(c)
	if platform != "local" {
		if c.GetInt("role") < common.RoleAdminUser {
			c.AbortWithStatus(http.StatusNotFound)
			return
		}
		points, err := model.GetExternalPeakTPM(start, end, 0, platform)
		if err != nil {
			common.ApiError(c, err)
			return
		}
		common.ApiSuccess(c, points)
		return
	}
	points, err := model.GetPeakTPM(model.PeakTPMParams{
		Start:     start,
		End:       end,
		ModelName: c.Query("model"),
		Org:       usageOrgFilterFromQuery(c),
		UserIDs:   userIDs,
	})
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, points)
}

// GetSelfPeakTPM ignores client identity filters.
func GetSelfPeakTPM(c *gin.Context) {
	userID := c.GetInt("id")
	if userID <= 0 {
		common.ApiErrorMsg(c, "invalid user")
		return
	}
	start, end, ok := parseUsageAnalyticsRange(c, selfUsageAnalyticsMaxDays)
	if !ok {
		return
	}
	platform := usagePlatformFromQuery(c)
	if platform != "local" {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	iself, ok := usageIselfFromQuery(c)
	if !ok {
		return
	}
	points, err := model.GetPeakTPM(model.PeakTPMParams{
		Start:     start,
		End:       end,
		ModelName: c.Query("model"),
		UserID:    userID,
		TokenID:   usageTokenIDFromQuery(c),
		Iself:     iself,
		KeyScope:  usageKeyScopeFromQuery(c),
	})
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, points)
}
