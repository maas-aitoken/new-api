package model

import (
	"cmp"
	"fmt"
	"net/mail"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// iSelf logs come in two formats. A legacy log keeps the forwarding account in
// username and the email in iself_email; a swapped log keeps the email prefix
// in username and the forwarding username in iself_email.
const (
	iselfColumn      = "TRIM(COALESCE(logs.iself_email, ''))"
	iselfLogCond     = iselfColumn + " <> ''"
	iselfLegacyCond  = iselfColumn + " LIKE '%@%'"
	iselfSwappedCond = "(" + iselfColumn + " <> '' AND " + iselfColumn + " NOT LIKE '%@%')"
	// iselfApplicantExpr is the email (legacy) or username (swapped) of the
	// person an iSelf log was made for, and '' on other logs.
	iselfApplicantExpr = "CASE WHEN " + iselfLegacyCond + " THEN LOWER(" + iselfColumn + ") WHEN " + iselfLogCond +
		" THEN logs.username ELSE '' END"
	// iselfForwarderExpr is the username of the account that recorded a log.
	iselfForwarderExpr = "CASE WHEN " + iselfSwappedCond + " THEN " + iselfColumn + " ELSE logs.username END"
)

// IsIselfEmail reports whether a header value is a bare email address.
func IsIselfEmail(value string) bool {
	address, err := mail.ParseAddress(value)
	return err == nil && address.Address == value
}

// iselfLogNames returns the username and iself_email a relay log stores.
func iselfLogNames(forwarder, email string) (username, iselfEmail string) {
	if !IsIselfEmail(email) {
		return forwarder, ""
	}
	if forwarder == "" {
		// Without a forwarding account only the legacy format keeps the email.
		return "", email
	}
	prefix, _, _ := strings.Cut(strings.ToLower(email), "@")
	return prefix, forwarder
}

// IselfUsageRow groups consumption by recorded email, not forwarding account.
type IselfUsageRow struct {
	Email        string `json:"email"`
	Source       string `json:"source"`
	ModelName    string `json:"model_name"`
	RequestCount int64  `json:"request_count"`
	Quota        int64  `json:"quota"`
	// InputTokens includes cache reads and writes, matching quota_data.
	InputTokens      int64 `json:"input_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
	CacheReadTokens  int64 `json:"cache_read_tokens"`
	CacheWriteTokens int64 `json:"cache_write_tokens"`
	TokenUsed        int64 `json:"token_used"`
	LastCalledAt     int64 `json:"last_called_at"`
}

type IselfUsageParams struct {
	Start     int64
	End       int64
	Username  string
	ModelName string
	UserID    int
}

// logOtherUsageExprs reads usage fields of logs.other; a missing field reads as 0.
func logOtherUsageExprs(column string) (cacheRead, cacheWrite, anthropic, listQuotaDelta string, ok bool) {
	var number, text string
	switch common.LogDatabaseType() {
	case common.DatabaseTypeSQLite:
		doc := "CASE WHEN json_valid(" + column + ") THEN " + column + " ELSE '{}' END"
		number = "COALESCE(CAST(json_extract(" + doc + ", '$.%[1]s') AS INTEGER), 0)"
		text = "json_extract(" + doc + ", '$.%[1]s')"
	case common.DatabaseTypeMySQL:
		doc := "CASE WHEN JSON_VALID(" + column + ") THEN " + column + " ELSE '{}' END"
		number = "COALESCE(CAST(JSON_UNQUOTE(JSON_EXTRACT(" + doc + ", '$.%[1]s')) AS SIGNED), 0)"
		text = "JSON_UNQUOTE(JSON_EXTRACT(" + doc + ", '$.%[1]s'))"
	case common.DatabaseTypePostgreSQL:
		isObject := column + " ~ '^\\s*\\{.*\\}\\s*$'"
		number = "COALESCE(CASE WHEN " + isObject + " THEN CASE WHEN jsonb_typeof(" + column + "::jsonb -> '%[1]s') = 'number' " +
			"THEN (" + column + "::jsonb ->> '%[1]s')::numeric::bigint END END, 0)"
		text = "CASE WHEN " + isObject + " THEN " + column + "::jsonb ->> '%[1]s' END"
	case common.DatabaseTypeClickHouse:
		number = "JSONExtractInt(" + column + ", '%[1]s')"
		text = "JSONExtractString(" + column + ", '%[1]s')"
	default:
		return "", "", "", "", false
	}
	cacheRead = fmt.Sprintf(number, "cache_tokens")
	written := fmt.Sprintf(number, "cache_write_tokens")
	cacheWrite = "CASE WHEN " + written + " > 0 THEN " + written + " ELSE " + fmt.Sprintf(number, "cache_creation_tokens") + " END"
	anthropic = "(" + fmt.Sprintf(text, "usage_semantic") + " = 'anthropic')"
	listQuotaDelta = fmt.Sprintf(number, "list_quota_delta")
	return cacheRead, cacheWrite, anthropic, listQuotaDelta, true
}

func GetIselfUsageAnalytics(params IselfUsageParams) ([]IselfUsageRow, error) {
	rows := make([]IselfUsageRow, 0)
	if !logsHaveIselfEmail() {
		return rows, nil
	}
	var keep func(iselfMove) bool
	if params.UserID > 0 {
		keys, err := iselfKeysOf(params.UserID)
		if err != nil {
			return nil, err
		}
		// A user without keys must never see every applicant.
		if len(keys) == 0 {
			return rows, nil
		}
		keep = func(move iselfMove) bool { return slices.Contains(keys, move.Applicant) }
	} else if username := strings.TrimSpace(params.Username); username != "" {
		keep = func(move iselfMove) bool { return move.Username == username }
	}
	// From the hourly cache, so a month of iSelf usage does not scan the logs.
	moves, err := cachedIselfMoves(params.Start, params.End, params.ModelName, true, false, keep)
	if err != nil {
		return nil, err
	}
	applicants := make([]string, 0, len(moves))
	for _, move := range moves {
		applicants = append(applicants, move.Applicant)
	}
	owners, err := resolveIselfOwners(applicants)
	if err != nil {
		return nil, err
	}
	// Legacy and swapped logs of one person merge under the email of the account.
	index := make(map[[2]string]int, len(moves))
	for _, move := range moves {
		email := move.Applicant
		if owner, ok := owners[move.Applicant]; ok && owner.Email != "" {
			email = owner.Email
		}
		key := [2]string{email, move.ModelName}
		i, ok := index[key]
		if !ok {
			rows = append(rows, IselfUsageRow{Email: email, Source: "iself", ModelName: move.ModelName})
			i = len(rows) - 1
			index[key] = i
		}
		rows[i].RequestCount += move.RequestCount
		rows[i].Quota += move.Quota
		rows[i].InputTokens += move.InputTokens
		rows[i].CompletionTokens += move.CompletionTokens
		rows[i].CacheReadTokens += move.CacheReadTokens
		rows[i].CacheWriteTokens += move.CacheWriteTokens
		rows[i].LastCalledAt = max(rows[i].LastCalledAt, move.LastCalledAt)
	}
	for i := range rows {
		rows[i].TokenUsed = rows[i].InputTokens + rows[i].CompletionTokens
	}
	slices.SortFunc(rows, func(a, b IselfUsageRow) int {
		return cmp.Or(cmp.Compare(b.Quota, a.Quota), cmp.Compare(a.Email, b.Email), cmp.Compare(a.ModelName, b.ModelName))
	})
	return rows, nil
}

var iselfColumnCache struct {
	sync.Mutex
	db        *gorm.DB
	rwSplit   bool
	present   bool
	checkedAt time.Time
}

func logsHaveIselfEmail() bool {
	rwSplit := clickHouseRWSplitEnabled()
	iselfColumnCache.Lock()
	defer iselfColumnCache.Unlock()
	if iselfColumnCache.db != LOG_DB || iselfColumnCache.rwSplit != rwSplit || time.Since(iselfColumnCache.checkedAt) > time.Minute {
		iselfColumnCache.db = LOG_DB
		iselfColumnCache.rwSplit = rwSplit
		db := LOG_DB
		if rwSplit {
			db = LOG_DB.Table(clickHouseLogsReadTable)
		}
		iselfColumnCache.present = db.Migrator().HasColumn(&Log{}, "iself_email")
		iselfColumnCache.checkedAt = time.Now()
	}
	return iselfColumnCache.present
}

type iselfOwner struct {
	UserID       int    `gorm:"column:user_id"`
	Username     string `gorm:"column:username"`
	DisplayName  string `gorm:"column:display_name"`
	Avatar       string `gorm:"column:avatar"`
	Email        string `gorm:"column:email"`
	UserStatus   int    `gorm:"column:user_status"`
	BusinessUnit string `gorm:"column:business_unit"`
	Department   string `gorm:"column:department"`
	Team         string `gorm:"column:team"`
	OrgPath      string `gorm:"column:org_path"`
}

const iselfOwnerSelect = "users.id AS user_id, users.username AS username, COALESCE(users.display_name, '') AS display_name, " +
	"COALESCE(users.avatar, '') AS avatar, LOWER(TRIM(users.email)) AS email, users.status AS user_status, " +
	usageBusinessUnitExpr + " AS business_unit, " + usageDepartmentExpr + " AS department, " +
	usageTeamExpr + " AS team, COALESCE(users.org_str, '') AS org_path"

// resolveIselfOwners maps applicant keys to live accounts: an email to its account,
// a username to its account or else to the one account with that email prefix.
func resolveIselfOwners(keys []string) (map[string]iselfOwner, error) {
	owners := make(map[string]iselfOwner, len(keys))
	emails, names := make([]string, 0, len(keys)), make([]string, 0, len(keys))
	for _, key := range keys {
		if strings.Contains(key, "@") {
			emails = append(emails, key)
		} else if key != "" {
			names = append(names, key)
		}
	}
	liveUsers := func(condition string, args ...any) ([]iselfOwner, error) {
		var users []iselfOwner
		err := DB.Table("users").Select(iselfOwnerSelect).Where("users.deleted_at IS NULL").Where(condition, args...).Scan(&users).Error
		return users, err
	}
	shared := make(map[string]bool)
	for chunk := range slices.Chunk(emails, 500) {
		users, err := liveUsers("LOWER(TRIM(users.email)) IN ?", chunk)
		if err != nil {
			return nil, err
		}
		for _, user := range users {
			if _, seen := owners[user.Email]; seen || shared[user.Email] {
				shared[user.Email] = true
				delete(owners, user.Email)
				continue
			}
			owners[user.Email] = user
		}
	}
	missing := make([]string, 0)
	for chunk := range slices.Chunk(names, 500) {
		users, err := liveUsers("users.username IN ?", chunk)
		if err != nil {
			return nil, err
		}
		for _, user := range users {
			// MySQL compares usernames case-insensitively; keep exact matches only.
			if slices.Contains(chunk, user.Username) {
				owners[user.Username] = user
			}
		}
		for _, name := range chunk {
			if _, ok := owners[name]; !ok {
				missing = append(missing, name)
			}
		}
	}
	// SSO cuts usernames to 16 characters, so a longer prefix names no account.
	prefixExpr := emailPrefixExpr(common.MainDatabaseType(), "LOWER(TRIM(users.email))")
	for chunk := range slices.Chunk(missing, 500) {
		var users []struct {
			Owner  iselfOwner `gorm:"embedded"`
			Prefix string     `gorm:"column:email_prefix"`
		}
		err := DB.Table("users").Select(iselfOwnerSelect+", "+prefixExpr+" AS email_prefix").
			Where("users.deleted_at IS NULL AND users.email LIKE ?", "%@%").
			Where(prefixExpr+" IN ?", chunk).
			Scan(&users).Error
		if err != nil {
			return nil, err
		}
		for _, user := range users {
			if _, seen := owners[user.Prefix]; seen || shared[user.Prefix] {
				shared[user.Prefix] = true
				delete(owners, user.Prefix)
				continue
			}
			owners[user.Prefix] = user.Owner
		}
	}
	return owners, nil
}

// iselfKeys are applicant keys: emails of legacy logs, usernames of swapped ones.
type iselfKeys []string

// iselfKeysOf lists the keys of the iSelf logs made for a user: the bound email,
// plus the username or email prefix when it resolves to the user.
func iselfKeysOf(userID int) (iselfKeys, error) {
	var user User
	if err := DB.Select("id", "username", "email").Where("id = ?", userID).Limit(1).Find(&user).Error; err != nil {
		return nil, err
	}
	if user.Id == 0 {
		return nil, nil
	}
	keys := make(iselfKeys, 0, 3)
	email := NormalizeEmail(user.Email)
	if email != "" {
		keys = append(keys, email)
	}
	names := []string{user.Username}
	if prefix, _, ok := strings.Cut(email, "@"); ok && prefix != "" && prefix != user.Username {
		names = append(names, prefix)
	}
	owners, err := resolveIselfOwners(names)
	if err != nil {
		return nil, err
	}
	for _, name := range names {
		if owner, ok := owners[name]; ok && owner.UserID == userID {
			keys = append(keys, name)
		}
	}
	return keys, nil
}

// condition matches the iSelf logs recorded under the keys; args is empty when
// there are no keys.
func (keys iselfKeys) condition() (string, []any) {
	var emails, names []string
	for _, key := range keys {
		if strings.Contains(key, "@") {
			emails = append(emails, key)
		} else {
			names = append(names, key)
		}
	}
	var parts []string
	var args []any
	if len(names) > 0 {
		parts = append(parts, "(logs.username IN ? AND "+iselfSwappedCond+")")
		args = append(args, names)
	}
	if len(emails) > 0 {
		parts = append(parts, "LOWER("+iselfColumn+") IN ?")
		args = append(args, emails)
	}
	if len(parts) == 0 {
		return "1 = 0", nil
	}
	return "(" + strings.Join(parts, " OR ") + ")", args
}

// loadIselfUsageRows is the iSelf usage made for q.Scope.UserID, from the hourly cache like
// GetIselfUsageAnalytics: logs of any forwarding account whose applicant is one of the user's keys.
// Rows carry the user as owner; latency and outcome counters stay with the forwarding account.
func loadIselfUsageRows(q attributedUsageQuery) ([]attributedUsageRow, error) {
	rows := make([]attributedUsageRow, 0)
	if q.Scope.UserID <= 0 || !logsHaveIselfEmail() {
		return rows, nil
	}
	keys, err := iselfKeysOf(q.Scope.UserID)
	if err != nil {
		return nil, err
	}
	// A user without keys must never see every applicant.
	if len(keys) == 0 {
		return rows, nil
	}
	moves, err := cachedIselfMoves(q.Start, q.End, q.ModelName, q.ByModel, q.ByHour,
		func(move iselfMove) bool { return slices.Contains(keys, move.Applicant) })
	if err != nil {
		return nil, err
	}
	type rowKey struct {
		model string
		hour  int64
	}
	index := make(map[rowKey]int, len(moves))
	for _, move := range moves {
		key := rowKey{move.ModelName, move.Hour}
		i, ok := index[key]
		if !ok {
			rows = append(rows, attributedUsageRow{UserID: q.Scope.UserID, ModelName: move.ModelName, Hour: move.Hour})
			i = len(rows) - 1
			index[key] = i
		}
		rows[i].UsageMetrics.add(move.metrics())
		rows[i].CacheCreationTokens += move.CacheWriteTokens
	}
	return rows, nil
}

// iselfOwnLogFilter matches the iSelf logs made for a user, whichever account recorded them.
func iselfOwnLogFilter(userID int) (condition string, args []any, err error) {
	if userID <= 0 || !logsHaveIselfEmail() {
		return "1 = 0", nil, nil
	}
	keys, err := iselfKeysOf(userID)
	if err != nil {
		return "", nil, err
	}
	keyCondition, keyArgs := keys.condition()
	return "(" + iselfLogCond + " AND " + keyCondition + ")", keyArgs, nil
}

// iselfMove is iSelf consumption recorded under UserID that belongs to Owner.
type iselfMove struct {
	UserID int `gorm:"column:user_id"`
	// Username is the forwarding account, as quota_data records it.
	Username         string     `gorm:"column:forwarder"`
	Applicant        string     `gorm:"column:applicant"`
	ModelName        string     `gorm:"column:model_name"`
	Hour             int64      `gorm:"column:hour_bucket"`
	RequestCount     int64      `gorm:"column:request_count"`
	Quota            int64      `gorm:"column:quota"`
	ListQuota        int64      `gorm:"column:list_quota"`
	InputTokens      int64      `gorm:"column:input_tokens"`
	CompletionTokens int64      `gorm:"column:completion_tokens"`
	CacheReadTokens  int64      `gorm:"column:cache_read_tokens"`
	CacheWriteTokens int64      `gorm:"column:cache_write_tokens"`
	LastCalledAt     int64      `gorm:"column:last_called_at"`
	Owner            iselfOwner `gorm:"-"`
}

// metrics leaves latency and outcome counters with the forwarding account.
func (m iselfMove) metrics() UsageMetrics {
	return UsageMetrics{
		RequestCount:     m.RequestCount,
		Quota:            m.Quota,
		ListQuota:        m.ListQuota,
		TokenUsed:        m.InputTokens + m.CompletionTokens,
		InputTokens:      m.InputTokens,
		CompletionTokens: m.CompletionTokens,
		CacheReadTokens:  m.CacheReadTokens,
		CacheWriteTokens: m.CacheWriteTokens,
		LastCalledAt:     m.LastCalledAt,
	}
}

// loadIselfMoves returns iSelf consumption recorded under another account than
// the applicant's; selfID > 0 keeps only moves into or out of that account,
// whose own iSelf logs carry selfKeys. tokenID > 0 keeps only moves of that API key.
func loadIselfMoves(start, end int64, modelName string, byModel, byHour bool, selfID int, selfKeys iselfKeys, tokenID int) ([]iselfMove, error) {
	if !logsHaveIselfEmail() {
		return nil, nil
	}
	var keep func(iselfMove) bool
	if selfID > 0 {
		// The cached rows of all accounts, narrowed to this one.
		keep = func(move iselfMove) bool { return move.UserID == selfID || slices.Contains(selfKeys, move.Applicant) }
	}
	var moves []iselfMove
	var err error
	if tokenID > 0 {
		// The hourly cache has no API key, so a key reads its own logs.
		moves, err = queryIselfMoves(start, end, modelName, byModel, byHour, tokenID)
		if err == nil && keep != nil {
			moves = slices.DeleteFunc(moves, func(move iselfMove) bool { return !keep(move) })
		}
	} else {
		moves, err = cachedIselfMoves(start, end, modelName, byModel, byHour, keep)
	}
	if err != nil {
		return nil, err
	}

	applicants := make([]string, 0)
	seen := make(map[string]bool)
	for _, move := range moves {
		if !seen[move.Applicant] {
			seen[move.Applicant] = true
			applicants = append(applicants, move.Applicant)
		}
	}
	owners, err := resolveIselfOwners(applicants)
	if err != nil {
		return nil, err
	}
	result := moves[:0]
	for _, move := range moves {
		owner, ok := owners[move.Applicant]
		if !ok || owner.UserID == move.UserID {
			continue
		}
		move.Owner = owner
		result = append(result, move)
	}
	return result, nil
}

// Finished hours stay cached for 93 days (the console asks for at most 92); start-up warms the last 31.
const (
	iselfMoveCacheMaxAge = 93 * 86400
	iselfMoveWarmDays    = 31
	// A log is written when its request ends, so an hour is final this long after it.
	iselfMoveSettleSeconds = 600
	// Each fill query covers at most a day, so an interrupted fill keeps its progress.
	iselfMoveFillHours = 24
)

type iselfMoveHourKey struct {
	hour      int64
	modelName string
}

// iselfMoveCache keeps the grouped iSelf logs of finished hours per model filter, so a read
// over 30 days does not parse every log. Owners are resolved on each read.
var iselfMoveCache struct {
	sync.Mutex
	db    *gorm.DB
	hours map[iselfMoveHourKey][]iselfMove
	// fill serializes the log queries, so concurrent cold reads scan once.
	fill sync.Mutex
}

// cachedIselfMoves groups the unresolved moves that keep accepts (nil keeps all): finished
// whole hours come from iselfMoveCache, partial and unfinished hours from the logs.
func cachedIselfMoves(start, end int64, modelName string, byModel, byHour bool, keep func(iselfMove) bool) ([]iselfMove, error) {
	modelName = strings.TrimSpace(modelName)
	now := common.GetTimestamp()
	// Hours older than the cache keeps are read live, so eviction never drops a needed hour.
	firstHour := max(start, now-iselfMoveCacheMaxAge+3600) + 3599
	firstHour -= firstHour % 3600
	hoursEnd := min((end+1)/3600*3600, (now-iselfMoveSettleSeconds)/3600*3600)
	if firstHour >= hoursEnd {
		moves, err := queryIselfMoves(start, end, modelName, byModel, byHour, 0)
		if err != nil || keep == nil {
			return moves, err
		}
		return slices.DeleteFunc(moves, func(move iselfMove) bool { return !keep(move) }), nil
	}
	hourly, err := loadIselfMoveHours(firstHour, hoursEnd, modelName)
	if err != nil {
		return nil, err
	}
	if start < firstHour {
		head, err := queryIselfMoves(start, firstHour-1, modelName, true, true, 0)
		if err != nil {
			return nil, err
		}
		hourly = append(hourly, head...)
	}
	if hoursEnd <= end {
		tail, err := queryIselfMoves(hoursEnd, end, modelName, true, true, 0)
		if err != nil {
			return nil, err
		}
		hourly = append(hourly, tail...)
	}

	type moveKey struct {
		userID                     int
		username, applicant, model string
		hour                       int64
	}
	moves := make([]iselfMove, 0, len(hourly))
	index := make(map[moveKey]int, len(hourly))
	for _, row := range hourly {
		if keep != nil && !keep(row) {
			continue
		}
		if !byModel {
			row.ModelName = ""
		}
		if !byHour {
			row.Hour = 0
		}
		key := moveKey{row.UserID, row.Username, row.Applicant, row.ModelName, row.Hour}
		i, ok := index[key]
		if !ok {
			index[key] = len(moves)
			moves = append(moves, row)
			continue
		}
		moves[i].RequestCount += row.RequestCount
		moves[i].Quota += row.Quota
		moves[i].ListQuota += row.ListQuota
		moves[i].InputTokens += row.InputTokens
		moves[i].CompletionTokens += row.CompletionTokens
		moves[i].CacheReadTokens += row.CacheReadTokens
		moves[i].CacheWriteTokens += row.CacheWriteTokens
		moves[i].LastCalledAt = max(moves[i].LastCalledAt, row.LastCalledAt)
	}
	return moves, nil
}

// loadIselfMoveHours returns the hourly per-model rows of the whole hours in
// [from, to), querying the logs only for hours not cached yet.
func loadIselfMoveHours(from, to int64, modelName string) ([]iselfMove, error) {
	cache := &iselfMoveCache
	missingHours := func() []int64 {
		cache.Lock()
		defer cache.Unlock()
		if cache.db != LOG_DB || cache.hours == nil {
			cache.db, cache.hours = LOG_DB, make(map[iselfMoveHourKey][]iselfMove)
		}
		missing := make([]int64, 0)
		for hour := from; hour < to; hour += 3600 {
			if _, ok := cache.hours[iselfMoveHourKey{hour, modelName}]; !ok {
				missing = append(missing, hour)
			}
		}
		return missing
	}
	if len(missingHours()) > 0 {
		cache.fill.Lock()
		defer cache.fill.Unlock()
		// Another read may have filled them while this one waited.
		missing := missingHours()
		if len(missing) > 0 {
			oldest := common.GetTimestamp() - iselfMoveCacheMaxAge
			cache.Lock()
			for key := range cache.hours {
				if key.hour < oldest {
					delete(cache.hours, key)
				}
			}
			cache.Unlock()
		}
		for i := 0; i < len(missing); {
			j := i + 1
			for j < len(missing) && j-i < iselfMoveFillHours && missing[j] == missing[j-1]+3600 {
				j++
			}
			rows, err := queryIselfMoves(missing[i], missing[j-1]+3599, modelName, true, true, 0)
			if err != nil {
				return nil, err
			}
			filled := make(map[int64][]iselfMove, j-i)
			for _, hour := range missing[i:j] {
				filled[hour] = nil
			}
			for _, row := range rows {
				filled[row.Hour] = append(filled[row.Hour], row)
			}
			cache.Lock()
			if cache.db != LOG_DB || cache.hours == nil {
				cache.db, cache.hours = LOG_DB, make(map[iselfMoveHourKey][]iselfMove)
			}
			for hour, hourRows := range filled {
				cache.hours[iselfMoveHourKey{hour, modelName}] = hourRows
			}
			cache.Unlock()
			i = j
		}
	}

	cache.Lock()
	defer cache.Unlock()
	rows := make([]iselfMove, 0)
	for hour := from; hour < to; hour += 3600 {
		rows = append(rows, cache.hours[iselfMoveHourKey{hour, modelName}]...)
	}
	return rows, nil
}

// WarmIselfMoveCache loads the finished hours of the last days, so the first
// dashboard read after a start does not scan them.
func WarmIselfMoveCache() {
	if !logsHaveIselfEmail() {
		return
	}
	now := common.GetTimestamp()
	if _, err := cachedIselfMoves(now-iselfMoveWarmDays*86400, now, "", true, true, nil); err != nil {
		common.SysError(common.LogText("failed to warm iSelf usage cache: %s", err.Error()))
	}
}

// resetIselfMoveCache drops every cached hour; tests call it after rewriting logs.
func resetIselfMoveCache() {
	iselfMoveCache.Lock()
	defer iselfMoveCache.Unlock()
	iselfMoveCache.db, iselfMoveCache.hours = nil, nil
}

// queryIselfMoves groups the iSelf logs in [start, end] without resolving their owners.
// tokenID > 0 keeps only the logs of that API key; the cache reads with 0.
func queryIselfMoves(start, end int64, modelName string, byModel, byHour bool, tokenID int) ([]iselfMove, error) {
	cacheRead, cacheWrite, anthropic, listQuotaDelta, ok := logOtherUsageExprs("logs.other")
	if !ok {
		return nil, fmt.Errorf("iself usage unsupported on log database type: %s", common.LogDatabaseType())
	}
	inputExpr := "logs.prompt_tokens + CASE WHEN " + anthropic + " THEN " + cacheRead + " + " + cacheWrite + " ELSE 0 END"

	// ClickHouse substitutes aliases into WHERE, so the hour alias is not created_at.
	keys := []string{"logs.user_id", iselfForwarderExpr, iselfApplicantExpr}
	selects := []string{"logs.user_id AS user_id", iselfForwarderExpr + " AS forwarder", iselfApplicantExpr + " AS applicant"}
	if byModel {
		keys = append(keys, "logs.model_name")
		selects = append(selects, "logs.model_name AS model_name")
	}
	if byHour {
		var hourExpr string
		switch common.LogDatabaseType() {
		case common.DatabaseTypeMySQL:
			hourExpr = "(logs.created_at DIV 3600) * 3600"
		case common.DatabaseTypeClickHouse:
			hourExpr = "intDiv(logs.created_at, 3600) * 3600"
		default:
			hourExpr = "(logs.created_at / 3600) * 3600"
		}
		keys = append(keys, hourExpr)
		selects = append(selects, hourExpr+" AS hour_bucket")
	}
	query := logReadTableDB().
		Where("logs.type = ?", LogTypeConsume).
		Where("logs.created_at >= ? AND logs.created_at <= ?", start, end).
		Where(iselfLogCond)
	if modelName = strings.TrimSpace(modelName); modelName != "" {
		query = query.Where("logs.model_name = ?", modelName)
	}
	if tokenID > 0 {
		query = query.Where("logs.token_id = ?", tokenID)
	}
	moves := make([]iselfMove, 0)
	err := query.Select(strings.Join(selects, ", ") + ", COUNT(*) AS request_count, " +
		"COALESCE(SUM(logs.quota), 0) AS quota, " +
		"COALESCE(SUM(logs.quota + " + listQuotaDelta + "), 0) AS list_quota, " +
		"COALESCE(SUM(" + inputExpr + "), 0) AS input_tokens, " +
		"COALESCE(SUM(logs.completion_tokens), 0) AS completion_tokens, " +
		"COALESCE(SUM(" + cacheRead + "), 0) AS cache_read_tokens, " +
		"COALESCE(SUM(" + cacheWrite + "), 0) AS cache_write_tokens, " +
		"MAX(logs.created_at) AS last_called_at").
		Group(strings.Join(keys, ", ")).
		Scan(&moves).Error
	if err != nil {
		return nil, err
	}
	return moves, nil
}

// emailPrefixExpr is the part of an email expression before '@'.
func emailPrefixExpr(dbType common.DatabaseType, email string) string {
	switch dbType {
	case common.DatabaseTypeMySQL:
		return "SUBSTRING_INDEX(" + email + ", '@', 1)"
	case common.DatabaseTypePostgreSQL:
		return "SPLIT_PART(" + email + ", '@', 1)"
	case common.DatabaseTypeClickHouse:
		return "splitByChar('@', " + email + ")[1]"
	default:
		return "SUBSTR(" + email + ", 1, INSTR(" + email + ", '@') - 1)"
	}
}

// logUserCondition matches the logs listed under username, legacy iSelf logs by
// their email prefix.
func logUserCondition(username string) (string, []any, error) {
	own, ownArg, err := logTextCondition("logs.username", username)
	if err != nil {
		return "", nil, err
	}
	if !logsHaveIselfEmail() {
		return own, []any{ownArg}, nil
	}
	legacy, legacyArg, err := logTextCondition(emailPrefixExpr(common.LogDatabaseType(), "LOWER("+iselfColumn+")"), strings.ToLower(username))
	if err != nil {
		return "", nil, err
	}
	return "((" + own + " AND NOT " + iselfLegacyCond + ") OR (" + iselfLegacyCond + " AND " + legacy + "))",
		[]any{ownArg, legacyArg}, nil
}

// logIselfCondition matches iSelf logs by the applicant's email, or by the
// forwarding account when the value has no '@'.
func logIselfCondition(value string) (string, []any) {
	value = strings.TrimSpace(value)
	if email := strings.ToLower(value); strings.Contains(email, "@") {
		prefix, _, _ := strings.Cut(email, "@")
		return "(LOWER(" + iselfColumn + ") = ? OR (logs.username = ? AND " + iselfSwappedCond + "))", []any{email, prefix}
	}
	return "((logs.username = ? AND " + iselfLegacyCond + ") OR (" + iselfSwappedCond + " AND " + iselfColumn + " = ?))", []any{value, value}
}

func userLogCondition(userID int, iselfOnly bool, memberTokenIDs []int) (string, []any, error) {
	own, ownArgs := "logs.user_id = ?", []any{userID}
	if len(memberTokenIDs) > 0 && !iselfOnly {
		own, ownArgs = "logs.user_id = ? OR logs.token_id IN ?", []any{userID, memberTokenIDs}
	}
	if !logsHaveIselfEmail() {
		if iselfOnly {
			return "1 = 0", nil, nil
		}
		return "(" + own + ")", ownArgs, nil
	}
	keys, err := iselfKeysOf(userID)
	if err != nil {
		return "", nil, err
	}
	condition, args := keys.condition()
	switch {
	case iselfOnly:
		return condition, args, nil
	case len(args) == 0:
		return "(" + own + ")", ownArgs, nil
	default:
		return "(" + own + " OR " + condition + ")", append(ownArgs, args...), nil
	}
}

// fillIselfApplicants shows each iSelf log with the avatar and name of the account it was made for.
func fillIselfApplicants(logs []*Log) {
	keys := make([]string, 0)
	for _, log := range logs {
		if key := log.iselfApplicant(); key != "" {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		return
	}
	owners, err := resolveIselfOwners(keys)
	if err != nil {
		common.SysError("failed to load iself log users: " + err.Error())
	}
	for _, log := range logs {
		key := log.iselfApplicant()
		if key == "" {
			continue
		}
		// An unmatched applicant keeps no profile rather than the forwarding account's.
		owner := owners[key]
		log.UserAvatar = owner.Avatar
		log.UserDisplayName = owner.DisplayName
	}
}

// iselfApplicant is the key of the account an iSelf log was made for, matching
// iselfApplicantExpr, and "" for other logs.
func (log *Log) iselfApplicant() string {
	recorded := strings.TrimSpace(log.IselfEmail)
	switch {
	case recorded == "":
		return ""
	case strings.Contains(recorded, "@"):
		return strings.ToLower(recorded)
	default:
		return log.Username
	}
}
