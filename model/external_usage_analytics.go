package model

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/samber/lo"
)

type externalUsageAnalyticsRow struct {
	UsageMetrics
	ModelName    string `gorm:"column:model_name"`
	UserID       int    `gorm:"column:user_id"`
	Username     string `gorm:"column:username"`
	ChannelID    int    `gorm:"column:channel_id"`
	ChannelName  string `gorm:"column:channel_name"`
	UserCount    int64  `gorm:"column:user_count"`
	DisplayName  string `gorm:"column:display_name"`
	Avatar       string `gorm:"column:avatar"`
	Email        string `gorm:"column:email"`
	UserStatus   int    `gorm:"column:user_status"`
	BusinessUnit string `gorm:"column:business_unit"`
	Department   string `gorm:"column:department"`
	Team         string `gorm:"column:team"`
	OrgPath      string `gorm:"column:org_path"`
}

// Columns are qualified because users is joined.
const externalUsageMetricsSelect = "COALESCE(SUM(external_quota_data.count), 0) AS request_count, " +
	"COALESCE(SUM(external_quota_data.quota), 0) AS quota, " +
	"COALESCE(SUM(external_quota_data.quota + external_quota_data.list_quota_delta), 0) AS list_quota, " +
	"COALESCE(SUM(external_quota_data.token_used), 0) AS token_used, " +
	"COALESCE(SUM(external_quota_data.input_tokens), 0) AS input_tokens, " +
	"COALESCE(SUM(external_quota_data.completion_tokens), 0) AS completion_tokens, " +
	"COALESCE(SUM(external_quota_data.cache_read_tokens), 0) AS cache_read_tokens, " +
	"COALESCE(SUM(external_quota_data.cache_write_tokens), 0) AS cache_write_tokens, " +
	"COALESCE(SUM(external_quota_data.use_time_total), 0) AS use_time_total, " +
	"COALESCE(SUM(external_quota_data.use_time_count), 0) AS use_time_count, " +
	"COALESCE(SUM(external_quota_data.stream_error_count), 0) AS stream_error_count, " +
	"COALESCE(SUM(external_quota_data.failed_count), 0) AS failed_count, " +
	"COALESCE(SUM(external_quota_data.tracked_count), 0) AS tracked_count, " +
	"COALESCE(MAX(external_quota_data.last_called_at), 0) AS last_called_at"

// The organization is the local account's, as on this platform's own user rows.
const externalUsageUserAttributesSelect = "COALESCE(MAX(users.display_name), '') AS display_name, " +
	"COALESCE(MAX(users.avatar), '') AS avatar, COALESCE(MAX(users.email), '') AS email, " +
	"COALESCE(MAX(users.status), 0) AS user_status, COALESCE(MAX(users.secondary_organization), '') AS business_unit, " +
	"COALESCE(MAX(users.tertiary_organization), '') AS department, COALESCE(MAX(users.team), '') AS team"

func getExternalUsageAnalytics(params UsageAnalyticsParams) (*UsageAnalyticsResult, error) {
	platform := strings.ToLower(strings.TrimSpace(params.Platform))
	if platform == "" || platform == "local" || platform == "all" {
		return nil, fmt.Errorf("external usage query requires a platform")
	}
	query := DB.Table("external_quota_data").
		Where("external_quota_data.platform = ? AND external_quota_data.created_at >= ? AND external_quota_data.created_at <= ?", platform, params.Start, params.End)
	query = query.Joins("LEFT JOIN users ON users.id = external_quota_data.local_user_id AND users.deleted_at IS NULL")
	if params.UserID > 0 {
		query = query.Where("external_quota_data.local_user_id = ?", params.UserID)
	}
	if params.UserIDs != nil {
		query = query.Where("external_quota_data.local_user_id IN ?", params.UserIDs)
	}
	if params.ModelName = strings.TrimSpace(params.ModelName); params.ModelName != "" {
		query = query.Where("external_quota_data.model_name = ?", params.ModelName)
	}
	if !params.Org.IsZero() {
		query = params.Org.apply(query)
	}
	result := &UsageAnalyticsResult{Rows: []UsageAnalyticsRow{}}
	if params.GroupBy == UsageAnalyticsGroupSummary {
		var summary UsageAnalyticsSummary
		if err := query.Select(externalUsageMetricsSelect).Scan(&summary.UsageMetrics).Error; err != nil {
			return nil, err
		}
		result.Summary = &summary
		return result, nil
	}

	selects := externalUsageMetricsSelect
	groupBy := ""
	switch params.GroupBy {
	case UsageAnalyticsGroupModel:
		selects = "external_quota_data.model_name AS model_name, COUNT(DISTINCT external_quota_data.local_user_id) AS user_count, " + selects
		groupBy = "external_quota_data.model_name"
	case UsageAnalyticsGroupUser:
		selects = "external_quota_data.local_user_id AS user_id, MAX(external_quota_data.remote_username) AS username, " + externalUsageUserAttributesSelect + ", " + selects
		groupBy = "external_quota_data.local_user_id"
	case UsageAnalyticsGroupUserModel:
		selects = "external_quota_data.local_user_id AS user_id, MAX(external_quota_data.remote_username) AS username, external_quota_data.model_name AS model_name, " + externalUsageUserAttributesSelect + ", " + selects
		groupBy = "external_quota_data.local_user_id, external_quota_data.model_name"
	case UsageAnalyticsGroupModelChannel:
		selects = "external_quota_data.model_name AS model_name, external_quota_data.remote_channel_id AS channel_id, MAX(external_quota_data.remote_channel_name) AS channel_name, " + selects
		groupBy = "external_quota_data.model_name, external_quota_data.remote_channel_id"
	case UsageAnalyticsGroupBusinessUnit:
		selects = "COALESCE(MAX(users.secondary_organization), '') AS business_unit, COUNT(DISTINCT external_quota_data.local_user_id) AS user_count, " + selects
		groupBy = "users.secondary_organization"
	case UsageAnalyticsGroupDepartment:
		selects = "COALESCE(MAX(users.secondary_organization), '') AS business_unit, COALESCE(MAX(users.tertiary_organization), '') AS department, COUNT(DISTINCT external_quota_data.local_user_id) AS user_count, " + selects
		groupBy = "users.secondary_organization, users.tertiary_organization"
	case UsageAnalyticsGroupTeam:
		selects = "COALESCE(MAX(users.secondary_organization), '') AS business_unit, COALESCE(MAX(users.tertiary_organization), '') AS department, COALESCE(MAX(users.team), '') AS team, COUNT(DISTINCT external_quota_data.local_user_id) AS user_count, " + selects
		groupBy = "users.secondary_organization, users.tertiary_organization, users.team"
	default:
		return nil, fmt.Errorf("unsupported external group_by: %s", params.GroupBy)
	}
	rows := make([]externalUsageAnalyticsRow, 0)
	if err := query.Select(selects).Group(groupBy).Order("quota DESC").Scan(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		item := UsageAnalyticsRow{UsageMetrics: row.UsageMetrics}
		item.Platform = &platform
		switch params.GroupBy {
		case UsageAnalyticsGroupModel:
			item.ModelName = &row.ModelName
			item.UserCount = &row.UserCount
		case UsageAnalyticsGroupUser, UsageAnalyticsGroupUserModel:
			item.UserID = &row.UserID
			item.Username = &row.Username
			item.DisplayName = &row.DisplayName
			item.Avatar = &row.Avatar
			item.Email = &row.Email
			item.UserStatus = &row.UserStatus
			item.BusinessUnit = &row.BusinessUnit
			item.Department = &row.Department
			item.Team = &row.Team
			if params.GroupBy == UsageAnalyticsGroupUserModel {
				item.ModelName = &row.ModelName
			}
		case UsageAnalyticsGroupModelChannel:
			item.ModelName = &row.ModelName
			item.ChannelID = &row.ChannelID
			item.ChannelName = &row.ChannelName
		case UsageAnalyticsGroupBusinessUnit, UsageAnalyticsGroupDepartment, UsageAnalyticsGroupTeam:
			item.BusinessUnit = &row.BusinessUnit
			item.Department = &row.Department
			item.Team = &row.Team
			item.UserCount = &row.UserCount
		}
		result.Rows = append(result.Rows, item)
	}
	return result, nil
}

// UsageReportUser is one person's usage with the models it went to.
type UsageReportUser struct {
	UsageAnalyticsRow
	Models []UsageAnalyticsRow
}

// UsageReport is the usage page in one piece: totals, per model and per person.
type UsageReport struct {
	Summary UsageAnalyticsSummary
	// Models carry UserCount, the people who used them.
	Models []UsageAnalyticsRow
	Users  []UsageReportUser
}

// GetUsageReport sums the user x model usage of several platforms ("local" or external names).
// A person is one account on every platform, with the attributes of the first platform listing
// it; user counts are distinct people. Everything is ordered by quota, highest first.
func GetUsageReport(params UsageAnalyticsParams, platforms []string) (*UsageReport, error) {
	type person struct {
		userID   int
		username string
	}
	type modelUsage struct {
		row    UsageAnalyticsRow
		people map[person]bool
	}
	type personUsage struct {
		row    UsageAnalyticsRow
		models map[string]*UsageAnalyticsRow
	}
	report := &UsageReport{}
	models := make(map[string]*modelUsage)
	people := make(map[person]*personUsage)
	activePeople := make(map[person]bool)
	for _, platform := range platforms {
		query := params
		query.GroupBy, query.Platform = UsageAnalyticsGroupUserModel, platform
		result, err := GetUsageAnalytics(query)
		if err != nil {
			return nil, err
		}
		for _, row := range result.Rows {
			// Accounts are matched by id; rows without a local account by name.
			who := person{userID: lo.FromPtr(row.UserID)}
			if who.userID == 0 {
				who.username = lo.FromPtr(row.Username)
			}
			modelName := lo.FromPtr(row.ModelName)
			report.Summary.UsageMetrics.add(row.UsageMetrics)

			m, ok := models[modelName]
			if !ok {
				m = &modelUsage{row: UsageAnalyticsRow{ModelName: &modelName}, people: make(map[person]bool)}
				models[modelName] = m
			}
			m.row.UsageMetrics.add(row.UsageMetrics)

			p, ok := people[who]
			if !ok {
				p = &personUsage{row: row, models: make(map[string]*UsageAnalyticsRow)}
				p.row.UsageMetrics, p.row.Platform, p.row.ModelName = UsageMetrics{}, nil, nil
				people[who] = p
			}
			p.row.UsageMetrics.add(row.UsageMetrics)
			personModel, ok := p.models[modelName]
			if !ok {
				personModel = &UsageAnalyticsRow{ModelName: &modelName}
				p.models[modelName] = personModel
			}
			personModel.UsageMetrics.add(row.UsageMetrics)

			if row.RequestCount > 0 {
				m.people[who] = true
				activePeople[who] = true
			}
		}
	}
	report.Summary.ActiveUsers = int64(len(activePeople))

	byQuota := func(a, b UsageAnalyticsRow) int {
		return cmp.Or(cmp.Compare(b.Quota, a.Quota), cmp.Compare(lo.FromPtr(a.ModelName), lo.FromPtr(b.ModelName)),
			cmp.Compare(lo.FromPtr(a.Username), lo.FromPtr(b.Username)), cmp.Compare(lo.FromPtr(a.UserID), lo.FromPtr(b.UserID)))
	}
	for _, m := range models {
		userCount := int64(len(m.people))
		m.row.UserCount = &userCount
		report.Models = append(report.Models, m.row)
		if m.row.RequestCount > 0 {
			report.Summary.ModelCount++
		}
	}
	slices.SortFunc(report.Models, byQuota)
	for _, p := range people {
		user := UsageReportUser{UsageAnalyticsRow: p.row}
		for _, row := range p.models {
			user.Models = append(user.Models, *row)
		}
		slices.SortFunc(user.Models, byQuota)
		report.Users = append(report.Users, user)
	}
	slices.SortFunc(report.Users, func(a, b UsageReportUser) int { return byQuota(a.UsageAnalyticsRow, b.UsageAnalyticsRow) })
	return report, nil
}

func MergeUsageAnalyticsResults(results ...*UsageAnalyticsResult) *UsageAnalyticsResult {
	merged := &UsageAnalyticsResult{Rows: []UsageAnalyticsRow{}}
	groups := make(map[string]int)
	for _, result := range results {
		if result == nil {
			continue
		}
		if result.Summary != nil {
			if merged.Summary == nil {
				merged.Summary = &UsageAnalyticsSummary{}
			}
			merged.Summary.UsageMetrics.add(result.Summary.UsageMetrics)
			merged.Summary.ActiveUsers += result.Summary.ActiveUsers
			merged.Summary.ModelCount += result.Summary.ModelCount
		}
		for _, row := range result.Rows {
			key := usageAnalyticsRowKey(row)
			if index, ok := groups[key]; ok {
				merged.Rows[index].UsageMetrics.add(row.UsageMetrics)
				continue
			}
			groups[key] = len(merged.Rows)
			merged.Rows = append(merged.Rows, row)
		}
	}
	return merged
}

func usageAnalyticsRowKey(row UsageAnalyticsRow) string {
	modelName, username, userID, channelID := "", "", 0, 0
	if row.ModelName != nil {
		modelName = *row.ModelName
	}
	if row.Username != nil {
		username = *row.Username
	}
	if row.UserID != nil {
		userID = *row.UserID
	}
	if row.ChannelID != nil {
		channelID = *row.ChannelID
	}
	return fmt.Sprintf("%s|%s|%d|%d", modelName, username, userID, channelID)
}
