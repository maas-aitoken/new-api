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
	// Month is the bill month; bills only.
	Month          string          `json:"month,omitempty"`
	StartTimestamp int64           `json:"start_timestamp"`
	EndTimestamp   int64           `json:"end_timestamp"`
	Currency       string          `json:"currency"`
	Summary        usageAPISummary `json:"summary"`
	Models         []usageAPIModel `json:"models"`
	// Users is the team's people; absent for scope=self.
	Users *[]usageAPIUser `json:"users,omitempty"`
}

// usageAmount converts quota to the given display type; TOKENS is quota itself.
func usageAmount(quota int64, displayType string) float64 {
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

// newUsageAPIMetrics derives the page's figures; for bills, amount is the bill share and list amount is in CNY.
func newUsageAPIMetrics(row model.UsageReportRow, minutes float64, bill bool) usageAPIMetrics {
	m := row.UsageMetrics
	metrics := usageAPIMetrics{
		RequestCount: m.RequestCount,
		Amount:       usageAmount(m.Quota, operation_setting.GetQuotaDisplayType()),
		ListAmount:   usageAmount(m.ListQuota, operation_setting.GetQuotaDisplayType()),
		TotalTokens:  m.TokenUsed,
		InputTokens:  m.InputTokens,
		OutputTokens: m.CompletionTokens,
		AvgRPM:       decimal.NewFromFloat(float64(m.RequestCount) / minutes).Round(2).InexactFloat64(),
		AvgTPM:       decimal.NewFromFloat(float64(m.TokenUsed) / minutes).Round(2).InexactFloat64(),
	}
	if bill {
		metrics.Amount = decimal.NewFromInt(row.ActualMicros).Shift(-6).InexactFloat64()
		metrics.ListAmount = usageAmount(m.ListQuota, operation_setting.QuotaDisplayTypeCNY)
	}
	return metrics
}

func newUsageAPIModels(rows []model.UsageReportRow, minutes float64, team, bill bool) []usageAPIModel {
	models := make([]usageAPIModel, 0, len(rows))
	for _, row := range rows {
		item := usageAPIModel{ModelName: *row.ModelName, usageAPIMetrics: newUsageAPIMetrics(row, minutes, bill)}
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

// usageAPIAudience is who and which platforms one usage API call covers.
type usageAPIAudience struct {
	params       model.UsageAnalyticsParams
	platforms    []string
	allPlatforms bool
	team         bool
}

// parseUsageAPIAudience checks scope (self, or team = the page's "All" view), platform, org and
// department against what the caller may see; on failure it has already answered (ok false).
func parseUsageAPIAudience(c *gin.Context) (audience usageAPIAudience, ok bool) {
	userID := c.GetInt("id")
	if userID <= 0 {
		usageAPIError(c, http.StatusUnauthorized, i18n.MsgUsageAPIInvalidUser)
		return audience, false
	}
	scope := c.DefaultQuery("scope", "self")
	if scope != "self" && scope != "team" {
		usageAPIError(c, http.StatusBadRequest, i18n.MsgUsageAPIInvalidScope)
		return audience, false
	}

	// This deployment's usage does not depend on the external platform configuration.
	rawPlatform := strings.TrimSpace(c.Query("platform"))
	var configs []service.ExternalPlatformConfig
	if !strings.EqualFold(rawPlatform, usageAPILocalPlatform) && !strings.EqualFold(rawPlatform, "local") {
		var err error
		if configs, err = service.LoadExternalPlatformConfigs(); err != nil {
			usageAPIFailed(c, err)
			return audience, false
		}
	}
	platformNames, platformLabels, ok := usageAPIPlatforms(rawPlatform, configs)
	if !ok {
		usageAPIError(c, http.StatusBadRequest, i18n.MsgUsageAPIUnknownPlatform,
			map[string]any{"Platforms": strings.Join(append([]string{"all"}, platformLabels...), ", ")})
		return audience, false
	}
	audience.platforms = platformNames
	audience.allPlatforms = rawPlatform == "" || strings.EqualFold(rawPlatform, "all")

	org := model.UsageOrgFilter{BusinessUnit: c.Query("org"), Department: c.Query("department")}
	audience.team = scope == "team"
	if !audience.team {
		if !org.IsZero() {
			usageAPIError(c, http.StatusBadRequest, i18n.MsgUsageAPIOrgRequiresTeam)
			return audience, false
		}
		audience.params.UserID = userID
		return audience, true
	}
	// An administrator's token reaches everyone only with the "All users" permission.
	if c.GetBool("use_access_token") && !c.GetBool("access_token_legacy") && c.GetInt("role") >= common.RoleAdminUser {
		granted, _ := c.Get("access_token_scopes")
		scopes, _ := granted.([]string)
		if !service.AccessTokenScopeGranted(scopes, "usage_all:read") {
			usageAPIError(c, http.StatusForbidden, i18n.MsgUsageAPIAllUsersRequired)
			return audience, false
		}
	}
	viewer, _, err := usageViewerScope(c)
	if err != nil {
		usageAPIFailed(c, err)
		return audience, false
	}
	if viewer.UserIDs != nil && len(viewer.UserIDs) <= 1 {
		usageAPIError(c, http.StatusForbidden, i18n.MsgUsageAPINoTeam)
		return audience, false
	}
	if !org.IsZero() {
		options, err := model.GetUsageOrgOptions(viewer.UserIDs)
		if err != nil {
			usageAPIFailed(c, err)
			return audience, false
		}
		if !slices.ContainsFunc(options, func(option model.UsageOrgOption) bool {
			return org.Matches(option.BusinessUnit, option.Department, option.Team)
		}) {
			usageAPIError(c, http.StatusForbidden, i18n.MsgUsageAPIOrgForbidden)
			return audience, false
		}
	}
	audience.params.Org, audience.params.UserIDs = org, viewer.UserIDs
	return audience, true
}

// writeUsageAPIReport answers with the report over [start, end]; month is set for bills.
func writeUsageAPIReport(c *gin.Context, report *model.UsageReport, audience usageAPIAudience, start, end int64, month string) {
	bill := month != ""
	minutes := max(float64(end-start)/60, 1)
	data := usageAPIReport{
		Month:          month,
		StartTimestamp: start,
		EndTimestamp:   end,
		Currency:       operation_setting.GetQuotaDisplayType(),
		Summary: usageAPISummary{usageAPIMetrics: newUsageAPIMetrics(model.UsageReportRow{
			UsageAnalyticsRow: model.UsageAnalyticsRow{UsageMetrics: report.Summary.UsageMetrics},
			ActualMicros:      report.SummaryActualMicros,
		}, minutes, bill)},
		Models: newUsageAPIModels(report.Models, minutes, audience.team, bill),
	}
	if bill {
		data.Currency = operation_setting.QuotaDisplayTypeCNY
	}
	if audience.team {
		data.Summary.UserCount = &report.Summary.ActiveUsers
		users := make([]usageAPIUser, 0, len(report.Users))
		for _, user := range report.Users {
			email := lo.FromPtr(user.Email)
			if email == "" {
				email = lo.FromPtr(user.Username)
			}
			users = append(users, usageAPIUser{
				Email: email, Org: lo.FromPtr(user.BusinessUnit), Department: lo.FromPtr(user.Department), Team: lo.FromPtr(user.Team),
				usageAPIMetrics: newUsageAPIMetrics(user.UsageReportRow, minutes, bill),
				Models:          newUsageAPIModels(user.Models, minutes, false, bill),
			})
		}
		data.Users = &users
	}
	common.ApiSuccess(c, data)
}

type keyUsageTotals struct {
	RequestCount int64    `json:"request_count"`
	InputTokens  int64    `json:"input_tokens"`
	OutputTokens int64    `json:"output_tokens"`
	TotalTokens  int64    `json:"total_tokens"`
	ListAmount   float64  `json:"list_amount"`
	Amount       float64  `json:"amount"`
	DiscountRate *float64 `json:"discount_rate"`
}

func keyUsageAmounts(m model.UsageMetrics, currency string) keyUsageTotals {
	totals := keyUsageTotals{
		RequestCount: m.RequestCount,
		InputTokens:  m.InputTokens,
		OutputTokens: m.CompletionTokens,
		TotalTokens:  m.TokenUsed,
		ListAmount:   usageAmount(m.ListQuota, currency),
		Amount:       usageAmount(m.Quota, currency),
	}
	// Calculate the rate before rounding display amounts.
	if m.ListQuota > 0 {
		rate := decimal.NewFromInt(m.Quota).DivRound(decimal.NewFromInt(m.ListQuota), 8).InexactFloat64()
		totals.DiscountRate = &rate
	}
	return totals
}

// GetKeyUsageAPI reports usage by token ID or exact name.
func GetKeyUsageAPI(c *gin.Context) {
	userID := c.GetInt("id")
	if userID <= 0 {
		usageAPIError(c, http.StatusUnauthorized, i18n.MsgUsageAPIInvalidUser)
		return
	}
	query := c.Request.URL.Query()
	if len(query["token_id"])+len(query["token_name"]) != 1 {
		usageAPIError(c, http.StatusBadRequest, i18n.MsgUsageAPIKeySelector)
		return
	}
	tokenName := query.Get("token_name")
	var tokenID int
	if query.Has("token_id") {
		id, err := strconv.Atoi(query.Get("token_id"))
		if err != nil || id <= 0 {
			usageAPIError(c, http.StatusBadRequest, i18n.MsgUsageAPIKeySelector)
			return
		}
		tokenID = id
	} else if strings.TrimSpace(tokenName) == "" {
		usageAPIError(c, http.StatusBadRequest, i18n.MsgUsageAPIKeySelector)
		return
	}
	start, end, ok := usageAPIRange(c)
	if !ok {
		return
	}
	report, err := model.GetKeyUsage(c.Request.Context(), userID, tokenID, tokenName, start, end)
	if errors.Is(err, model.ErrAmbiguousTokenName) {
		usageAPIError(c, http.StatusConflict, i18n.MsgUsageAPIAmbiguousToken)
		return
	}
	if err != nil {
		usageAPIFailed(c, err)
		return
	}
	if report == nil {
		usageAPIError(c, http.StatusNotFound, i18n.MsgUsageAPIInvalidToken)
		return
	}
	type period struct {
		Model      string  `json:"model_name"`
		First      int64   `json:"first_request_at"`
		Last       int64   `json:"last_request_at"`
		Multiplier float64 `json:"cost_multiplier"`
		keyUsageTotals
	}
	type channel struct {
		ID   int    `json:"channel_id"`
		Name string `json:"channel_name"`
		keyUsageTotals
		Changed bool     `json:"discount_changed"`
		Periods []period `json:"discount_periods"`
	}
	currency := operation_setting.GetQuotaDisplayType()
	channels := make([]channel, 0, len(report.Channels))
	for _, row := range report.Channels {
		ch := channel{ID: row.ID, Name: row.Name, keyUsageTotals: keyUsageAmounts(row.UsageMetrics, currency), Changed: row.DiscountChanged}
		for _, p := range row.Periods {
			ch.Periods = append(ch.Periods, period{
				Model: p.Model, First: p.First, Last: p.Last,
				Multiplier:     p.Multiplier,
				keyUsageTotals: keyUsageAmounts(p.UsageMetrics, currency),
			})
		}
		channels = append(channels, ch)
	}
	common.ApiSuccess(c, gin.H{
		"token_id": report.TokenID, "token_name": report.TokenName,
		"start_timestamp": start, "end_timestamp": end,
		"currency": currency, "summary": keyUsageAmounts(report.UsageMetrics, currency),
		"channels": channels,
	})
}

// GetUsageAPIAnalytics serves the usage page's estimated cost between two timestamps.
func GetUsageAPIAnalytics(c *gin.Context) {
	start, end, ok := usageAPIRange(c)
	if !ok {
		return
	}
	audience, ok := parseUsageAPIAudience(c)
	if !ok {
		return
	}
	audience.params.Start, audience.params.End = start, end
	report, err := model.GetUsageReport(audience.params, audience.platforms)
	if err != nil {
		usageAPIFailed(c, err)
		return
	}
	writeUsageAPIReport(c, report, audience, start, end, "")
}

func usageAPIRange(c *gin.Context) (int64, int64, bool) {
	start, err := strconv.ParseInt(c.Query("start_timestamp"), 10, 64)
	if err != nil || start <= 0 {
		usageAPIError(c, http.StatusBadRequest, i18n.MsgUsageAPIInvalidStart)
		return 0, 0, false
	}
	// The range ends now at the latest, so averages count elapsed minutes like the page.
	end := common.GetTimestamp()
	if raw := c.Query("end_timestamp"); raw != "" {
		requested, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			usageAPIError(c, http.StatusBadRequest, i18n.MsgUsageAPIInvalidEnd)
			return 0, 0, false
		}
		end = min(end, requested)
	}
	if end <= start {
		usageAPIError(c, http.StatusBadRequest, i18n.MsgUsageAPIInvalidRange)
		return 0, 0, false
	}
	if end-start > usageAPIMaxDays*86400 {
		usageAPIError(c, http.StatusBadRequest, i18n.MsgUsageAPIRangeTooLong, map[string]any{"Days": usageAPIMaxDays})
		return 0, 0, false
	}
	return start, end, true
}

// GetUsageAPIBills serves a bill month's (month=YYYY-MM) shares of the settled supplier bills in CNY,
// shaped like GetUsageAPIAnalytics; until every supplier of the month is billed it answers "not billed".
func GetUsageAPIBills(c *gin.Context) {
	month := strings.TrimSpace(c.Query("month"))
	start, end, err := model.UsageBillMonthWindow(month)
	if err != nil {
		usageAPIError(c, http.StatusBadRequest, i18n.MsgUsageAPIInvalidMonth)
		return
	}
	audience, ok := parseUsageAPIAudience(c)
	if !ok {
		return
	}
	settled, err := model.UsageBillMonthSettled(month)
	if err != nil {
		usageAPIFailed(c, err)
		return
	}
	if !settled {
		// Not the caller's mistake: the bills are still being entered.
		usageAPIError(c, http.StatusOK, i18n.MsgUsageAPIUnbilled, map[string]any{"Month": month})
		return
	}
	report, err := model.GetUsageBillReport(audience.params, audience.platforms, month, audience.allPlatforms)
	if err != nil {
		usageAPIFailed(c, err)
		return
	}
	writeUsageAPIReport(c, report, audience, start, end, month)
}
