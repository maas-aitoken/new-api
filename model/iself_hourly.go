package model

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// IselfHourlyUsage is one hour of iSelf requests a forwarding account made for one person, by token,
// channel, model and group, read from the logs of this platform or an external one.
type IselfHourlyUsage struct {
	ID               int64  `json:"id" gorm:"primaryKey"`
	Platform         string `json:"platform" gorm:"type:varchar(32);not null;index:idx_iself_hourly_usage,priority:1"`
	Hour             int64  `json:"hour" gorm:"not null;index:idx_iself_hourly_usage,priority:2"`
	ForwarderID      int64  `json:"forwarder_id" gorm:"not null;default:0"` // user id of the forwarding account on its platform
	Forwarder        string `json:"forwarder" gorm:"type:varchar(128);not null;default:''"`
	Applicant        string `json:"applicant" gorm:"type:varchar(191);not null;default:''"` // email of a legacy log, email prefix of a swapped one
	TokenID          int    `json:"token_id" gorm:"not null;default:0"`
	ChannelID        int    `json:"channel_id" gorm:"not null;default:0"`
	ModelName        string `json:"model_name" gorm:"type:varchar(191);not null;default:''"`
	UseGroup         string `json:"use_group" gorm:"type:varchar(128);not null;default:''"`
	Count            int64  `json:"count" gorm:"not null;default:0"`
	Quota            int64  `json:"quota" gorm:"not null;default:0"`
	ListQuotaDelta   int64  `json:"list_quota_delta" gorm:"not null;default:0"`
	InputTokens      int64  `json:"input_tokens" gorm:"not null;default:0"`
	CompletionTokens int64  `json:"completion_tokens" gorm:"not null;default:0"`
	CacheReadTokens  int64  `json:"cache_read_tokens" gorm:"not null;default:0"`
	CacheWriteTokens int64  `json:"cache_write_tokens" gorm:"not null;default:0"`
	LastCalledAt     int64  `json:"last_called_at" gorm:"not null;default:0"`
}

func (IselfHourlyUsage) TableName() string { return "iself_hourly_usage" }

// IselfHourlyFill marks an hour whose iSelf usage is recorded, including hours without any.
type IselfHourlyFill struct {
	ID       int64  `json:"id" gorm:"primaryKey"`
	Platform string `json:"platform" gorm:"type:varchar(32);not null;uniqueIndex:idx_iself_hourly_fill,priority:1"`
	Hour     int64  `json:"hour" gorm:"not null;uniqueIndex:idx_iself_hourly_fill,priority:2"`
	FilledAt int64  `json:"filled_at" gorm:"not null;default:0"`
}

func (IselfHourlyFill) TableName() string { return "iself_hourly_fills" }

// IselfHourFinal reports whether the logs of hour are complete at now.
func IselfHourFinal(hour, now int64) bool {
	return hour+3600+iselfMoveSettleSeconds <= now
}

// ReplaceIselfHourlyUsage stores the iSelf usage of one hour and marks the hour filled.
func ReplaceIselfHourlyUsage(platform string, hour int64, rows []IselfHourlyUsage) error {
	return DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("platform = ? AND hour = ?", platform, hour).Delete(&IselfHourlyUsage{}).Error; err != nil {
			return err
		}
		if err := tx.Where("platform = ? AND hour = ?", platform, hour).Delete(&IselfHourlyFill{}).Error; err != nil {
			return err
		}
		for i := range rows {
			rows[i].ID, rows[i].Platform, rows[i].Hour = 0, platform, hour
		}
		if len(rows) > 0 {
			if err := tx.CreateInBatches(rows, 200).Error; err != nil {
				return err
			}
		}
		return tx.Create(&IselfHourlyFill{Platform: platform, Hour: hour, FilledAt: common.GetTimestamp()}).Error
	})
}

// IselfHoursFilled returns the filled hours of platform in [from, to).
func IselfHoursFilled(platform string, from, to int64) (map[int64]bool, error) {
	var hours []int64
	if err := DB.Model(&IselfHourlyFill{}).Where("platform = ? AND hour >= ? AND hour < ?", platform, from, to).Pluck("hour", &hours).Error; err != nil {
		return nil, err
	}
	filled := make(map[int64]bool, len(hours))
	for _, hour := range hours {
		filled[hour] = true
	}
	return filled, nil
}

// IselfHourlyUsages returns the recorded iSelf usage of platform in the hours [from, to).
func IselfHourlyUsages(platform string, from, to int64) ([]IselfHourlyUsage, error) {
	var rows []IselfHourlyUsage
	err := DB.Where("platform = ? AND hour >= ? AND hour < ?", platform, from, to).Order("hour, id").Find(&rows).Error
	return rows, err
}

// iselfSplitComplete reports whether every hour of platform in [from, to) is recorded; a platform
// that never recorded any does not split iSelf usage.
func iselfSplitComplete(tx *gorm.DB, platform string, from, to int64) (bool, error) {
	var recorded int64
	if err := tx.Model(&IselfHourlyFill{}).Where("platform = ?", platform).Limit(1).Count(&recorded).Error; err != nil {
		return false, err
	}
	if recorded == 0 {
		return true, nil
	}
	var filled int64
	if err := tx.Model(&IselfHourlyFill{}).Where("platform = ? AND hour >= ? AND hour < ?", platform, from, to).Count(&filled).Error; err != nil {
		return false, err
	}
	return filled >= (to-from)/3600, nil
}

// SplitExternalIselfUsage moves an external platform's iSelf usage from its forwarding accounts' rows
// to the people it was made for who have an account here: flow rows by token, channel, model and
// group, quota rows by model and hour.
func SplitExternalIselfUsage(quota []ExternalQuotaData, flows []ExternalFlowData, usage []IselfHourlyUsage) ([]ExternalQuotaData, []ExternalFlowData, error) {
	if len(usage) == 0 {
		return quota, flows, nil
	}
	applicants := make([]string, 0, len(usage))
	for _, row := range usage {
		applicants = append(applicants, row.Applicant)
	}
	owners, err := resolveIselfOwners(applicants)
	if err != nil {
		return nil, nil, err
	}
	// A move never takes more than the forwarding account recorded.
	take := func(want int64, left *int64) int64 {
		moved := max(min(want, *left), 0)
		*left -= moved
		return moved
	}

	type flowKey struct {
		user                int64
		token, channel      int
		model, group, apply string
		hour                int64
	}
	flowAt := make(map[flowKey]int, len(flows))
	for i, row := range flows {
		flowAt[flowKey{row.RemoteUserID, row.RemoteTokenID, row.RemoteChannelID, row.ModelName, row.UseGroup, row.IselfApplicant, row.WindowStart}] = i
	}
	for _, move := range usage {
		owner, ok := owners[move.Applicant]
		if !ok {
			continue
		}
		key := flowKey{move.ForwarderID, move.TokenID, move.ChannelID, move.ModelName, move.UseGroup, "", move.Hour}
		i, ok := flowAt[key]
		if !ok || flows[i].LocalUserID == owner.UserID {
			continue
		}
		parent := &flows[i]
		child := ExternalFlowData{
			Platform: parent.Platform, RemoteUserID: parent.RemoteUserID, LocalUserID: owner.UserID, RemoteUsername: move.Applicant,
			RemoteTokenID: parent.RemoteTokenID, RemoteChannelID: parent.RemoteChannelID, RemoteChannelName: parent.RemoteChannelName,
			ModelName: parent.ModelName, UseGroup: parent.UseGroup, WindowStart: parent.WindowStart, WindowEnd: parent.WindowEnd,
			CostMultiplier: parent.CostMultiplier, IselfApplicant: move.Applicant,
			Count:          take(move.Count, &parent.Count),
			Quota:          take(move.Quota, &parent.Quota),
			ListQuotaDelta: take(move.ListQuotaDelta, &parent.ListQuotaDelta),
			TokenUsed:      take(move.InputTokens+move.CompletionTokens, &parent.TokenUsed),
		}
		key.apply = move.Applicant
		if j, ok := flowAt[key]; ok {
			flows[j].Count += child.Count
			flows[j].Quota += child.Quota
			flows[j].ListQuotaDelta += child.ListQuotaDelta
			flows[j].TokenUsed += child.TokenUsed
			continue
		}
		flowAt[key] = len(flows)
		flows = append(flows, child)
	}

	type quotaKey struct {
		user         int64
		model, apply string
		hour         int64
	}
	quotaAt := make(map[quotaKey]int, len(quota))
	for i, row := range quota {
		quotaAt[quotaKey{row.RemoteUserID, row.ModelName, row.IselfApplicant, row.CreatedAt}] = i
	}
	for _, move := range usage {
		owner, ok := owners[move.Applicant]
		if !ok {
			continue
		}
		key := quotaKey{move.ForwarderID, move.ModelName, "", move.Hour}
		i, ok := quotaAt[key]
		if !ok || quota[i].LocalUserID == owner.UserID {
			continue
		}
		parent := &quota[i]
		key.apply = move.Applicant
		j, ok := quotaAt[key]
		if !ok {
			j = len(quota)
			quotaAt[key] = j
			quota = append(quota, ExternalQuotaData{
				Platform: parent.Platform, RemoteUserID: parent.RemoteUserID, RemoteUsername: move.Applicant, LocalUserID: owner.UserID,
				ModelName: parent.ModelName, CreatedAt: parent.CreatedAt, NodeName: parent.NodeName,
				CostMultiplierSnapshot: parent.CostMultiplierSnapshot, IselfApplicant: move.Applicant,
			})
			parent = &quota[i]
		}
		child := &quota[j]
		child.Count += take(move.Count, &parent.Count)
		child.Quota += take(move.Quota, &parent.Quota)
		child.ListQuotaDelta += take(move.ListQuotaDelta, &parent.ListQuotaDelta)
		child.TokenUsed += take(move.InputTokens+move.CompletionTokens, &parent.TokenUsed)
		child.InputTokens += take(move.InputTokens, &parent.InputTokens)
		child.CompletionTokens += take(move.CompletionTokens, &parent.CompletionTokens)
		child.CacheReadTokens += take(move.CacheReadTokens, &parent.CacheReadTokens)
		cacheWrite := take(move.CacheWriteTokens, &parent.CacheWriteTokens)
		child.CacheWriteTokens += cacheWrite
		parent.CacheCreationTokens = max(parent.CacheCreationTokens-cacheWrite, 0)
		child.CacheCreationTokens += cacheWrite
		child.LastCalledAt = max(child.LastCalledAt, move.LastCalledAt)
	}
	// A forwarding account left without usage keeps no row.
	flows = slices.DeleteFunc(flows, func(row ExternalFlowData) bool { return row.Count <= 0 && row.Quota <= 0 && row.TokenUsed <= 0 })
	quota = slices.DeleteFunc(quota, func(row ExternalQuotaData) bool {
		return row.Count <= 0 && row.Quota <= 0 && row.TokenUsed <= 0 && row.FailedCount <= 0
	})
	return quota, flows, nil
}

// IselfLogForwarder is the account that recorded an iSelf log, in either format, and "" for other logs.
func IselfLogForwarder(log *Log) string {
	recorded := strings.TrimSpace(log.IselfEmail)
	switch {
	case recorded == "":
		return ""
	case strings.Contains(recorded, "@"):
		return log.Username
	default:
		return recorded
	}
}

// IselfHourlyUsageFromLogs groups one hour of an external platform's iSelf consume logs like queryIselfHour.
func IselfHourlyUsageFromLogs(logs []*Log) []IselfHourlyUsage {
	type usageKey struct {
		forwarderID          int64
		forwarder, applicant string
		token, channel       int
		model, group         string
	}
	index := make(map[usageKey]int)
	rows := make([]IselfHourlyUsage, 0)
	for _, log := range logs {
		applicant := log.iselfApplicant()
		if log.Type != LogTypeConsume || applicant == "" {
			continue
		}
		var other map[string]any
		_ = common.UnmarshalJsonStr(log.Other, &other)
		number := func(key string) int64 {
			value, _ := other[key].(float64)
			return int64(value)
		}
		cacheRead, cacheWrite := number("cache_tokens"), number("cache_write_tokens")
		if cacheWrite <= 0 {
			cacheWrite = number("cache_creation_tokens")
		}
		input := int64(log.PromptTokens)
		if semantic, _ := other["usage_semantic"].(string); semantic == "anthropic" {
			input += cacheRead + cacheWrite
		}
		key := usageKey{int64(log.UserId), IselfLogForwarder(log), applicant, log.TokenId, log.ChannelId, log.ModelName, log.Group}
		i, ok := index[key]
		if !ok {
			i = len(rows)
			index[key] = i
			rows = append(rows, IselfHourlyUsage{ForwarderID: key.forwarderID, Forwarder: key.forwarder, Applicant: applicant,
				TokenID: log.TokenId, ChannelID: log.ChannelId, ModelName: log.ModelName, UseGroup: log.Group})
		}
		row := &rows[i]
		row.Count++
		row.Quota += int64(log.Quota)
		row.ListQuotaDelta += number("list_quota_delta")
		row.InputTokens += input
		row.CompletionTokens += int64(log.CompletionTokens)
		row.CacheReadTokens += cacheRead
		row.CacheWriteTokens += cacheWrite
		row.LastCalledAt = max(row.LastCalledAt, log.CreatedAt)
	}
	return rows
}

// FormatExternalUserLogs strips an external platform's admin logs to what the user's own logs show.
func FormatExternalUserLogs(logs []*Log, startIdx, userID int) {
	for _, log := range logs {
		log.ChannelId, log.ChannelName = 0, ""
		log.UserAvatar, log.UserDisplayName = "", ""
		log.Other = formatLogOtherJSON(log.Other, logOtherVisibilityUser)
		if log.IselfEmail != "" {
			log.UserId, log.Ip = 0, ""
		} else {
			log.UserId = userID
		}
	}
	assignDisplayLogIds(logs, startIdx)
}

// Hours the local fill task records per run, so a first run catches up over several runs.
const iselfLocalFillHours = 48

// FillLocalIselfHours records this platform's unrecorded final hours since the previous month
// started, oldest first, and returns how many it recorded.
func FillLocalIselfHours(now int64) (int, error) {
	if !logsHaveIselfEmail() {
		return 0, nil
	}
	monthStart := time.Unix(now, 0).In(time.Local)
	from := time.Date(monthStart.Year(), monthStart.Month()-1, 1, 0, 0, 0, 0, time.Local).Unix()
	to := (now - iselfMoveSettleSeconds) / 3600 * 3600
	filled, err := IselfHoursFilled(PlatformLocal, from, to)
	if err != nil {
		return 0, err
	}
	count := 0
	for hour := from; hour+3600 <= to && count < iselfLocalFillHours; hour += 3600 {
		if filled[hour] {
			continue
		}
		rows, err := queryIselfHour(hour)
		if err != nil {
			return count, err
		}
		if err := ReplaceIselfHourlyUsage(PlatformLocal, hour, rows); err != nil {
			return count, err
		}
		count++
	}
	return count, nil
}

// queryIselfHour groups this platform's iSelf logs of one hour by forwarding account, person,
// token, channel, model and group.
func queryIselfHour(hour int64) ([]IselfHourlyUsage, error) {
	cacheRead, cacheWrite, anthropic, listQuotaDelta, ok := logOtherUsageExprs("logs.other")
	if !ok {
		return nil, fmt.Errorf("iself usage unsupported on log database type: %s", common.LogDatabaseType())
	}
	inputExpr := "logs.prompt_tokens + CASE WHEN " + anthropic + " THEN " + cacheRead + " + " + cacheWrite + " ELSE 0 END"
	group := "logs." + logGroupCol
	keys := []string{"logs.user_id", iselfForwarderExpr, iselfApplicantExpr, "logs.token_id", "logs.channel_id", "logs.model_name", group}
	var scanned []struct {
		ForwarderID      int64  `gorm:"column:forwarder_id"`
		Forwarder        string `gorm:"column:forwarder"`
		Applicant        string `gorm:"column:applicant"`
		TokenID          int    `gorm:"column:token_id"`
		ChannelID        int    `gorm:"column:channel_id"`
		ModelName        string `gorm:"column:model_name"`
		UseGroup         string `gorm:"column:use_group"`
		RequestCount     int64  `gorm:"column:request_count"`
		Quota            int64  `gorm:"column:quota"`
		ListQuotaDelta   int64  `gorm:"column:list_quota_delta"`
		InputTokens      int64  `gorm:"column:input_tokens"`
		CompletionTokens int64  `gorm:"column:completion_tokens"`
		CacheReadTokens  int64  `gorm:"column:cache_read_tokens"`
		CacheWriteTokens int64  `gorm:"column:cache_write_tokens"`
		LastCalledAt     int64  `gorm:"column:last_called_at"`
	}
	err := logReadTableDB().
		Where("logs.type = ?", LogTypeConsume).
		Where("logs.created_at >= ? AND logs.created_at <= ?", hour, hour+3599).
		Where(iselfLogCond).
		Select("logs.user_id AS forwarder_id, " + iselfForwarderExpr + " AS forwarder, " + iselfApplicantExpr + " AS applicant, " +
			"logs.token_id AS token_id, logs.channel_id AS channel_id, logs.model_name AS model_name, " + group + " AS use_group, " +
			"COUNT(*) AS request_count, COALESCE(SUM(logs.quota), 0) AS quota, " +
			"COALESCE(SUM(" + listQuotaDelta + "), 0) AS list_quota_delta, " +
			"COALESCE(SUM(" + inputExpr + "), 0) AS input_tokens, " +
			"COALESCE(SUM(logs.completion_tokens), 0) AS completion_tokens, " +
			"COALESCE(SUM(" + cacheRead + "), 0) AS cache_read_tokens, " +
			"COALESCE(SUM(" + cacheWrite + "), 0) AS cache_write_tokens, " +
			"MAX(logs.created_at) AS last_called_at").
		Group(strings.Join(keys, ", ")).
		Scan(&scanned).Error
	if err != nil {
		return nil, err
	}
	rows := make([]IselfHourlyUsage, 0, len(scanned))
	for _, row := range scanned {
		if strings.TrimSpace(row.Applicant) == "" {
			continue
		}
		rows = append(rows, IselfHourlyUsage{
			ForwarderID: row.ForwarderID, Forwarder: row.Forwarder, Applicant: row.Applicant, TokenID: row.TokenID, ChannelID: row.ChannelID,
			ModelName: row.ModelName, UseGroup: row.UseGroup, Count: row.RequestCount, Quota: row.Quota, ListQuotaDelta: row.ListQuotaDelta,
			InputTokens: row.InputTokens, CompletionTokens: row.CompletionTokens, CacheReadTokens: row.CacheReadTokens,
			CacheWriteTokens: row.CacheWriteTokens, LastCalledAt: row.LastCalledAt,
		})
	}
	return rows, nil
}
