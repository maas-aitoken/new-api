package controller

import (
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

const (
	usageAPIMaxDays = 60
	// usageAPILocalPlatform names this deployment in the usage API.
	usageAPILocalPlatform = "maas"
)

// usageAPIMetrics are the usage page's figures: amounts in the display currency of the currency
// settings, averages per minute of the range.
type usageAPIMetrics struct {
	RequestCount int64   `json:"request_count"`
	Amount       float64 `json:"amount"`
	ListAmount   float64 `json:"list_amount"`
	TotalTokens  int64   `json:"total_tokens"`
	InputTokens  int64   `json:"input_tokens"`
	OutputTokens int64   `json:"output_tokens"`
	AvgRPM       float64 `json:"avg_rpm"`
	AvgTPM       float64 `json:"avg_tpm"`
}

type usageAPISummary struct {
	usageAPIMetrics
	// UserCount is the people with requests; team only.
	UserCount *int64 `json:"user_count,omitempty"`
}

type usageAPIModel struct {
	ModelName string `json:"model_name"`
	// UserCount is the people who used the model; team only.
	UserCount *int64 `json:"user_count,omitempty"`
	usageAPIMetrics
}

type usageAPIUser struct {
	// Email falls back to the username for accounts without one.
	Email      string `json:"email"`
	Org        string `json:"org"`
	Department string `json:"department"`
	Team       string `json:"team"`
	usageAPIMetrics
	Models []usageAPIModel `json:"models"`
}

type usageAPIReport struct {
	StartTimestamp int64           `json:"start_timestamp"`
	EndTimestamp   int64           `json:"end_timestamp"`
	Currency       string          `json:"currency"`
	Summary        usageAPISummary `json:"summary"`
	Models         []usageAPIModel `json:"models"`
	// Users is the team's people; absent for scope=self.
	Users *[]usageAPIUser `json:"users,omitempty"`
}

// usageDisplayAmount converts quota to the console's display currency.
func usageDisplayAmount(quota int64) float64 {
	displayType := operation_setting.GetQuotaDisplayType()
	if displayType == operation_setting.QuotaDisplayTypeTokens {
		return float64(quota)
	}
	perUnit := common.QuotaPerUnit
	if perUnit <= 0 {
		perUnit = 500 * 1000.0
	}
	rate := 1.0
	switch displayType {
	case operation_setting.QuotaDisplayTypeCNY:
		rate = operation_setting.USDExchangeRate
	case operation_setting.QuotaDisplayTypeCustom:
		rate = operation_setting.GetGeneralSetting().CustomCurrencyExchangeRate
	}
	if rate <= 0 {
		rate = 1
	}
	return decimal.NewFromInt(quota).Div(decimal.NewFromFloat(perUnit)).Mul(decimal.NewFromFloat(rate)).Round(6).InexactFloat64()
}

func newUsageAPIMetrics(m model.UsageMetrics, minutes float64) usageAPIMetrics {
	return usageAPIMetrics{
		RequestCount: m.RequestCount,
		Amount:       usageDisplayAmount(m.Quota),
		ListAmount:   usageDisplayAmount(m.ListQuota),
		TotalTokens:  m.TokenUsed,
		InputTokens:  m.InputTokens,
		OutputTokens: m.CompletionTokens,
		AvgRPM:       decimal.NewFromFloat(float64(m.RequestCount) / minutes).Round(2).InexactFloat64(),
		AvgTPM:       decimal.NewFromFloat(float64(m.TokenUsed) / minutes).Round(2).InexactFloat64(),
	}
}

func newUsageAPIModels(rows []model.UsageAnalyticsRow, minutes float64, team bool) []usageAPIModel {
	models := make([]usageAPIModel, 0, len(rows))
	for _, row := range rows {
		item := usageAPIModel{ModelName: *row.ModelName, usageAPIMetrics: newUsageAPIMetrics(row.UsageMetrics, minutes)}
		if team {
			item.UserCount = row.UserCount
		}
		models = append(models, item)
	}
	return models
}

// usageAPIPlatforms resolves ?platform= to stored platform names: "maas" (or "local") is this
// deployment, an external platform goes by its label or name, and empty or "all" is every
// platform. labels are the public names, for the error of an unknown one (ok false).
func usageAPIPlatforms(raw string, configs []service.ExternalPlatformConfig) (names, labels []string, ok bool) {
	names = []string{"local"}
	labels = []string{usageAPILocalPlatform}
	for _, config := range configs {
		names = append(names, config.Name)
		labels = append(labels, externalPlatformLabel(config))
	}
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.EqualFold(raw, "all") {
		return names, labels, true
	}
	for i := range names {
		if strings.EqualFold(raw, names[i]) || strings.EqualFold(raw, labels[i]) {
			return names[i : i+1], labels[i : i+1], true
		}
	}
	return names, labels, false
}

// usageAPIError answers a script, not the web console, so the message is translated here: in the
// caller's saved language, else the Accept-Language header, else DEFAULT_LANGUAGE.
func usageAPIError(c *gin.Context, status int, key string, args ...map[string]any) {
	common.ApiErrorStatus(c, status, errors.New(i18n.T(c, key, args...)))
}

func usageAPIFailed(c *gin.Context, err error) {
	common.SysError(common.LogText("usage API query failed: %v", err))
	usageAPIError(c, http.StatusInternalServerError, i18n.MsgUsageAPIFailed)
}

// GetUsageAPIAnalytics serves the usage page's data to scripts holding an access token:
// scope=self (default) is the caller's own usage, scope=team everyone the caller may see on the
// page's "All" view, optionally one business unit or department of it.
func GetUsageAPIAnalytics(c *gin.Context) {
	userID := c.GetInt("id")
	if userID <= 0 {
		usageAPIError(c, http.StatusUnauthorized, i18n.MsgUsageAPIInvalidUser)
		return
	}
	scope := c.DefaultQuery("scope", "self")
	if scope != "self" && scope != "team" {
		usageAPIError(c, http.StatusBadRequest, i18n.MsgUsageAPIInvalidScope)
		return
	}
	start, err := strconv.ParseInt(c.Query("start_timestamp"), 10, 64)
	if err != nil || start <= 0 {
		usageAPIError(c, http.StatusBadRequest, i18n.MsgUsageAPIInvalidStart)
		return
	}
	// The range ends now at the latest, so averages count elapsed minutes like the page.
	end := common.GetTimestamp()
	if raw := c.Query("end_timestamp"); raw != "" {
		requested, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			usageAPIError(c, http.StatusBadRequest, i18n.MsgUsageAPIInvalidEnd)
			return
		}
		end = min(end, requested)
	}
	if end <= start {
		usageAPIError(c, http.StatusBadRequest, i18n.MsgUsageAPIInvalidRange)
		return
	}
	if end-start > usageAPIMaxDays*86400 {
		usageAPIError(c, http.StatusBadRequest, i18n.MsgUsageAPIRangeTooLong, map[string]any{"Days": usageAPIMaxDays})
		return
	}

	// This deployment's usage does not depend on the external platform configuration.
	var configs []service.ExternalPlatformConfig
	if rawPlatform := strings.TrimSpace(c.Query("platform")); !strings.EqualFold(rawPlatform, usageAPILocalPlatform) && !strings.EqualFold(rawPlatform, "local") {
		if configs, err = service.LoadExternalPlatformConfigs(); err != nil {
			usageAPIFailed(c, err)
			return
		}
	}
	platformNames, platformLabels, ok := usageAPIPlatforms(c.Query("platform"), configs)
	if !ok {
		usageAPIError(c, http.StatusBadRequest, i18n.MsgUsageAPIUnknownPlatform,
			map[string]any{"Platforms": strings.Join(append([]string{"all"}, platformLabels...), ", ")})
		return
	}

	params := model.UsageAnalyticsParams{Start: start, End: end}
	org := model.UsageOrgFilter{BusinessUnit: c.Query("org"), Department: c.Query("department")}
	team := scope == "team"
	if !team {
		if !org.IsZero() {
			usageAPIError(c, http.StatusBadRequest, i18n.MsgUsageAPIOrgRequiresTeam)
			return
		}
		params.UserID = userID
	} else {
		// An administrator's token reaches everyone only with the "All users" permission.
		if c.GetBool("use_access_token") && !c.GetBool("access_token_legacy") && c.GetInt("role") >= common.RoleAdminUser {
			granted, _ := c.Get("access_token_scopes")
			scopes, _ := granted.([]string)
			if !service.AccessTokenScopeGranted(scopes, "usage_all:read") {
				usageAPIError(c, http.StatusForbidden, i18n.MsgUsageAPIAllUsersRequired)
				return
			}
		}
		viewer, _, err := usageViewerScope(c)
		if err != nil {
			usageAPIFailed(c, err)
			return
		}
		if viewer.UserIDs != nil && len(viewer.UserIDs) <= 1 {
			usageAPIError(c, http.StatusForbidden, i18n.MsgUsageAPINoTeam)
			return
		}
		if !org.IsZero() {
			options, err := model.GetUsageOrgOptions(viewer.UserIDs)
			if err != nil {
				usageAPIFailed(c, err)
				return
			}
			if !slices.ContainsFunc(options, func(option model.UsageOrgOption) bool {
				return org.Matches(option.BusinessUnit, option.Department, option.Team)
			}) {
				usageAPIError(c, http.StatusForbidden, i18n.MsgUsageAPIOrgForbidden)
				return
			}
		}
		params.Org, params.UserIDs = org, viewer.UserIDs
	}

	report, err := model.GetUsageReport(params, platformNames)
	if err != nil {
		usageAPIFailed(c, err)
		return
	}
	minutes := max(float64(end-start)/60, 1)
	data := usageAPIReport{
		StartTimestamp: start,
		EndTimestamp:   end,
		Currency:       operation_setting.GetQuotaDisplayType(),
		Summary:        usageAPISummary{usageAPIMetrics: newUsageAPIMetrics(report.Summary.UsageMetrics, minutes)},
		Models:         newUsageAPIModels(report.Models, minutes, team),
	}
	if team {
		data.Summary.UserCount = &report.Summary.ActiveUsers
		users := make([]usageAPIUser, 0, len(report.Users))
		for _, user := range report.Users {
			email := lo.FromPtr(user.Email)
			if email == "" {
				email = lo.FromPtr(user.Username)
			}
			users = append(users, usageAPIUser{
				Email: email, Org: lo.FromPtr(user.BusinessUnit), Department: lo.FromPtr(user.Department), Team: lo.FromPtr(user.Team),
				usageAPIMetrics: newUsageAPIMetrics(user.UsageMetrics, minutes),
				Models:          newUsageAPIModels(user.Models, minutes, false),
			})
		}
		data.Users = &users
	}
	common.ApiSuccess(c, data)
}
