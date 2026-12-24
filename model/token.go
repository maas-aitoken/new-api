package model

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/bytedance/gopkg/util/gopool"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const projectMemberSeparator = ","

type Token struct {
	Id                 int     `json:"id"`
	UserId             int     `json:"user_id" gorm:"index"`
	Key                string  `json:"key" gorm:"type:varchar(128);uniqueIndex"`
	Status             int     `json:"status" gorm:"default:1"`
	Name               string  `json:"name" gorm:"index" `
	CreatedTime        int64   `json:"created_time" gorm:"bigint"`
	AccessedTime       int64   `json:"accessed_time" gorm:"bigint"`
	ExpiredTime        int64   `json:"expired_time" gorm:"bigint;default:-1"` // -1 means never expired
	RemainQuota        int     `json:"remain_quota" gorm:"default:0"`
	UnlimitedQuota     bool    `json:"unlimited_quota"`
	ModelLimitsEnabled bool    `json:"model_limits_enabled"`
	ModelLimits        string  `json:"model_limits" gorm:"type:text"`
	AllowIps           *string `json:"allow_ips" gorm:"default:''"`
	UsedQuota          int     `json:"used_quota" gorm:"default:0"` // used quota
	Group              string  `json:"group" gorm:"default:''"`
	CrossGroupRetry    bool    `json:"cross_group_retry"` // 跨分组重试，仅auto分组有效
	AutoGroups         string  `json:"-" gorm:"type:text"`
	// Scheduler 路由倾向(JSON)。整体读写用 Get/SetRoutingPreference，
	// 只取排序模式用 Get/SetRoutingPreferenceMode。
	RoutingPreference string `json:"-" gorm:"type:text"`
	// auto 选模型时能力与价格的偏好，空为平台默认；与 Scheduler 路由倾向无关
	AutoPreference string `json:"auto_preference" gorm:"type:varchar(16)"`
	// 智能路由响应末尾反馈链接开关：存反向标志以便零值 false = 默认开启，避免各数据库 gorm:"default:true" 迁移差异。
	AutoFeedbackDisabled bool           `json:"-"`
	DeletedAt            gorm.DeletedAt `gorm:"index"`
	// 允许用此令牌查询所属用户的额度；新建令牌默认开启，已有令牌升级后保持关闭
	AllowUserQuotaQuery bool   `json:"allow_user_quota_query"`
	CacheExpiresAt      int64  `json:"-" gorm:"-"`
	CacheMAC            string `json:"-" gorm:"-"`
	// MaaS 改造字段
	Scene       common.TokenScene `json:"scene" gorm:"type:varchar(16);default:'office'"`
	Description string            `json:"description" gorm:"type:varchar(255);default:''"`
	// 默认值必须是空：加这一列时已有令牌全部取默认值，空值等同锁定模型，保持原来的行为。
	// 写成 smart 会让所有旧令牌的对话请求都被改成 auto。
	RoutingMode common.TokenRoutingMode `json:"routing_mode" gorm:"type:varchar(16);default:''"`
	// RPM 为该令牌每分钟允许的请求数：0 继承平台级配置（TokenRequestRateLimitCount），
	// -1 表示该令牌不限流，正数为该令牌自己的上限
	RPM int `json:"rpm" gorm:"default:0"`
	// UserRPM 是这把 Key 自身的每分钟请求上限：0 表示不额外限制，正数为上限。
	// 实际生效值 = RPM / 平台默认 与 UserRPM 里正数取最小，取 min 在 middleware.TokenRateLimit。
	UserRPM int `json:"user_rpm" gorm:"default:0"`
	// UserTPM 是这把 Key 自身的每分钟 token 上限（输入+输出），0 表示不限制。拥有者或管理员设。
	// 事后记账：请求照常放行，结束后按实际 usage 扣，扣成负数后下一个请求才被拦
	UserTPM int `json:"user_tpm" gorm:"default:0"`
	// MonthlyQuotaLimit 是管理员给该 Key 设的每月消费上限
	MonthlyQuotaLimit int `json:"monthly_quota_limit" gorm:"default:0"`
	// MonthlyQuotaUsed 是本计费月已消费额度
	MonthlyQuotaUsed int   `json:"monthly_quota_used" gorm:"default:0"`
	MonthlyResetAt   int64 `json:"monthly_reset_at" gorm:"bigint;default:0"`
	// ConfigLocked 由管理员置位：置位后配置只有管理员能改，拥有者既不能改配置也不能
	ConfigLocked   bool   `json:"config_locked"`
	GrantedGroups  string `json:"-" gorm:"type:text"`
	ProjectMembers string `json:"-" gorm:"type:text"`
	// ProjectEditors 是 ProjectMembers 的子集：在里面的成员能改配置和启停，不在的只读。
	ProjectEditors string `json:"-" gorm:"type:text"`
	// 配置的模型渠道
	ModelChannels string `json:"-" gorm:"type:text"`
	// 单日用量提醒
	// 0 用默认 DefaultDailySpendAlert()，-1 关闭提醒，正数为自己的阈值。
	DailySpendAlert int `json:"daily_spend_alert" gorm:"default:0"`
	// DailyAlertStep 所属那一天的零点
	DailyAlertAt int64 `json:"daily_alert_at" gorm:"bigint;default:0"`
	// 今天已提醒到第几档：阈值 500 时 1 表示已提过 500，3 表示已提过 1500
	DailyAlertStep int `json:"daily_alert_step" gorm:"default:0"`
}

func (token *Token) GetGrantedGroups() []string {
	if token.GrantedGroups == "" {
		return nil
	}
	var groups []string
	if err := common.UnmarshalJsonStr(token.GrantedGroups, &groups); err != nil {
		common.SysLog(common.LogText("failed to parse granted groups for token %d: %s", token.Id, err.Error()))
		return nil
	}
	return groups
}

func (token *Token) SetGrantedGroups(groups []string) error {
	if len(groups) == 0 {
		token.GrantedGroups = ""
		return nil
	}
	data, err := common.Marshal(groups)
	if err != nil {
		return err
	}
	token.GrantedGroups = string(data)
	return nil
}

// HasGrantedGroup 表示管理员把这个分组授权给了这把 Key，于是可用分组校验对它放行。
func (token *Token) HasGrantedGroup(group string) bool {
	if group == "" {
		return false
	}
	return slices.Contains(token.GetGrantedGroups(), group)
}

func (token *Token) GetAutoGroups() ([]string, error) {
	if token.AutoGroups == "" {
		return nil, nil
	}
	var groups []string
	if err := common.UnmarshalJsonStr(token.AutoGroups, &groups); err != nil {
		return nil, err
	}
	return groups, nil
}

func (token *Token) SetAutoGroups(groups []string) error {
	if len(groups) == 0 {
		token.AutoGroups = ""
		return nil
	}
	data, err := common.Marshal(groups)
	if err != nil {
		return err
	}
	token.AutoGroups = string(data)
	return nil
}

// GetRoutingPreference 解析 token 级 Scheduler 路由倾向；未配置时返回 nil。
func (token *Token) GetRoutingPreference() (*dto.RoutingPreference, error) {
	if token.RoutingPreference == "" {
		return nil, nil
	}
	var preference dto.RoutingPreference
	if err := common.UnmarshalJsonStr(token.RoutingPreference, &preference); err != nil {
		return nil, err
	}
	return &preference, nil
}

func (token *Token) SetRoutingPreference(preference *dto.RoutingPreference) error {
	if preference == nil {
		token.RoutingPreference = ""
		return nil
	}
	data, err := common.Marshal(preference)
	if err != nil {
		return err
	}
	token.RoutingPreference = string(data)
	return nil
}

func (token *Token) GetRoutingPreferenceMode() common.RoutingPreferenceMode {
	preference, err := token.GetRoutingPreference()
	if err != nil || preference == nil {
		return common.RoutingPreferenceModeBalanced
	}
	return common.NormalizeRoutingPreferenceMode(preference.Mode)
}

func (token *Token) SetRoutingPreferenceMode(mode common.RoutingPreferenceMode) error {
	return token.SetRoutingPreference(&dto.RoutingPreference{
		Mode: string(common.NormalizeRoutingPreferenceMode(string(mode))),
	})
}

// UpdateRoutingPreference 只写 routing_preference 列（允许写空值以清除），
// 与 Update() 的字段白名单分离，普通令牌编辑不会覆盖路由倾向。
func (token *Token) UpdateRoutingPreference() error {
	if cacheErr := invalidateTokenCacheForMutation(token.Key); cacheErr != nil {
		common.SysLog("failed to invalidate token cache before routing preference update: " + cacheErr.Error())
	}
	return DB.Model(token).Select("routing_preference").Updates(token).Error
}

func (token *Token) UpdateRateLimit() error {
	if cacheErr := invalidateTokenCacheForMutation(token.Key); cacheErr != nil {
		common.SysLog("failed to invalidate token cache before rate limit update: " + cacheErr.Error())
	}
	return DB.Model(token).Select("rpm").Updates(token).Error
}

func (token *Token) UpdateUserRateLimit() error {
	if cacheErr := invalidateTokenCacheForMutation(token.Key); cacheErr != nil {
		common.SysLog("failed to invalidate token cache before user rate limit update: " + cacheErr.Error())
	}
	return DB.Model(token).Select("user_rpm", "user_tpm", "daily_spend_alert").Updates(token).Error
}

func (token *Token) UpdateQuotaLimit() error {
	if cacheErr := invalidateTokenCacheForMutation(token.Key); cacheErr != nil {
		common.SysLog("failed to invalidate token cache before quota limit update: " + cacheErr.Error())
	}
	return DB.Model(token).Select("monthly_quota_limit", "unlimited_quota", "remain_quota").Updates(token).Error
}

func (token *Token) AdminUpdateConfig() error {
	if cacheErr := invalidateTokenCacheForMutation(token.Key); cacheErr != nil {
		common.SysLog("failed to invalidate token cache before admin config update: " + cacheErr.Error())
	}
	return DB.Model(token).Select(
		"name", "group", "scene", "routing_mode", "description", "expired_time",
		"model_limits", "model_limits_enabled", "model_channels",
		"remain_quota", "unlimited_quota", "monthly_quota_limit", "daily_spend_alert",
		"user_rpm", "user_tpm",
		"config_locked", "granted_groups", "auto_groups", "cross_group_retry", "auto_feedback_disabled",
	).Updates(token).Error
}

func (token *Token) UpdateStatus() error {
	if cacheErr := invalidateTokenCacheForMutation(token.Key); cacheErr != nil {
		common.SysLog("failed to invalidate token cache before status update: " + cacheErr.Error())
	}
	return DB.Model(token).Select("status").Updates(token).Error
}

func (token *Token) Clean() {
	token.Key = ""
}

func parseMemberList(raw string) []int {
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, projectMemberSeparator)
	members := make([]int, 0, len(parts))
	seen := make(map[int]struct{}, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}

		id, err := strconv.Atoi(part)
		if err != nil || id <= 0 {
			continue
		}
		// 去重
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		members = append(members, id)
	}

	if len(members) == 0 {
		return nil
	}

	return members
}

func formatMemberList(ids []int) string {
	if len(ids) == 0 {
		return ""
	}
	slices.Sort(ids)
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		parts = append(parts, strconv.Itoa(id))
	}
	return projectMemberSeparator + strings.Join(parts, projectMemberSeparator) + projectMemberSeparator
}

// GetProjectMembers 返回去重的成员 user id 列表
func (token *Token) GetProjectMembers() []int {
	return parseMemberList(token.ProjectMembers)
}

// GetProjectEditors 返回可编辑成员的 user id 列表
func (token *Token) GetProjectEditors() []int {
	return parseMemberList(token.ProjectEditors)
}

func (token *Token) SetProjectMembers(memberIds []int) error {
	members := make([]int, 0, len(memberIds))
	seen := make(map[int]struct{}, len(memberIds))
	for _, id := range memberIds {
		if id <= 0 {
			return common.NewMessage("Invalid member ID")
		}
		if id == token.UserId {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		members = append(members, id)
	}
	token.ProjectMembers = formatMemberList(members)
	return nil
}

func (token *Token) SetProjectEditors(editorIds []int) {
	members := token.GetProjectMembers()
	editors := make([]int, 0, len(editorIds))
	seen := make(map[int]struct{}, len(editorIds))
	for _, id := range editorIds {
		if _, dup := seen[id]; dup {
			continue
		}
		if !slices.Contains(members, id) {
			continue
		}
		seen[id] = struct{}{}
		editors = append(editors, id)
	}
	token.ProjectEditors = formatMemberList(editors)
}

func projectMemberLikePattern(userId int) string {
	return "%" + projectMemberSeparator + strconv.Itoa(userId) + projectMemberSeparator + "%"
}

// IsProjectKey 判断是否是带管理员与成员语义的业务 Key
func (token *Token) IsProjectKey() bool {
	return token.Scene == common.TokenSceneBusiness
}

// UsesSmartRouting 判断令牌是否走智能路由：只有办公场景且显式设成 smart 的才算。
// 业务 key 一律锁定模型，库里即使存着 smart（早期前端给业务 key 默认提交 smart）也不算。
func (token *Token) UsesSmartRouting() bool {
	return token.RoutingMode == common.TokenRoutingModeSmart && token.Scene != common.TokenSceneBusiness
}

// IsProjectMember 判断 userId 是否在该业务 Key 的成员列表里
func (token *Token) IsProjectMember(userId int) bool {
	if userId <= 0 || !token.IsProjectKey() {
		return false
	}
	return slices.Contains(token.GetProjectMembers(), userId)
}

func (token *Token) IsProjectEditor(userId int) bool {
	if userId <= 0 || !token.IsProjectKey() {
		return false
	}
	return slices.Contains(token.GetProjectEditors(), userId)
}

func MaskTokenKey(key string) string {
	if key == "" {
		return ""
	}
	if len(key) <= 4 {
		return strings.Repeat("*", len(key))
	}
	if len(key) <= 8 {
		return key[:2] + "****" + key[len(key)-2:]
	}
	return key[:4] + "**********" + key[len(key)-4:]
}

func (token *Token) GetFullKey() string {
	return token.Key
}

func (token *Token) GetMaskedKey() string {
	return MaskTokenKey(token.Key)
}

func (token *Token) GetIpLimits() []string {
	// delete empty spaces
	//split with \n
	ipLimits := make([]string, 0)
	if token.AllowIps == nil {
		return ipLimits
	}
	cleanIps := strings.ReplaceAll(*token.AllowIps, " ", "")
	if cleanIps == "" {
		return ipLimits
	}
	ips := strings.SplitSeq(cleanIps, "\n")
	for ip := range ips {
		ip = strings.TrimSpace(ip)
		ip = strings.ReplaceAll(ip, ",", "")
		if ip != "" {
			ipLimits = append(ipLimits, ip)
		}
	}
	return ipLimits
}

// TokenFilter 描述令牌列表的过滤条件
type TokenFilter struct {
	UserId      int
	Scene       common.TokenScene
	RoutingMode common.TokenRoutingMode
	Status      int
	Scope       common.TokenViewScope
	TeamUserIds []int
}

// apply 把过滤条件叠加到查询上
func (f TokenFilter) apply(query *gorm.DB) *gorm.DB {
	if f.UserId <= 0 {
		return query.Where("1 = 0")
	}
	switch f.Scope {
	case common.TokenScopePersonal, common.TokenScopeBusiness:
		userIds := make([]int, 0, len(f.TeamUserIds)+1)
		userIds = append(userIds, f.UserId)
		for _, id := range f.TeamUserIds {
			if id > 0 && id != f.UserId {
				userIds = append(userIds, id)
			}
		}
		query = query.Where("(user_id IN ? OR project_members LIKE ?)",
			userIds, projectMemberLikePattern(f.UserId))
	default:
		query = query.Where("user_id = ?", f.UserId)
	}
	switch f.Scene {
	case common.TokenSceneBusiness:
		query = query.Where("scene = ?", string(common.TokenSceneBusiness))
	case common.TokenSceneOffice:
		query = query.Where("(scene IS NULL OR scene <> ?)", string(common.TokenSceneBusiness))
	}
	// 三个分支覆盖全部有效模式，口径与 SetupContextForToken 一致：空值和业务 key 都归到锁定模型。
	switch f.RoutingMode {
	case common.TokenRoutingModeFixed:
		query = query.Where("(routing_mode IS NULL OR routing_mode NOT IN ? OR scene = ?)",
			[]string{string(common.TokenRoutingModeSmart), string(common.TokenRoutingModeHybrid)}, string(common.TokenSceneBusiness))
	case common.TokenRoutingModeSmart:
		query = query.Where("routing_mode = ? AND (scene IS NULL OR scene <> ?)",
			string(common.TokenRoutingModeSmart), string(common.TokenSceneBusiness))
	case common.TokenRoutingModeHybrid:
		query = query.Where("routing_mode = ? AND (scene IS NULL OR scene <> ?)",
			string(common.TokenRoutingModeHybrid), string(common.TokenSceneBusiness))
	}
	if f.Status != 0 {
		query = query.Where("status = ?", f.Status)
	}
	return query
}

// ListTokens 按过滤条件分页取令牌，并返回同一过滤条件下的总数，
func ListTokens(filter TokenFilter, offset int, limit int) (tokens []*Token, total int64, err error) {
	baseQuery := filter.apply(DB.Model(&Token{}))

	if err = baseQuery.Count(&total).Error; err != nil {
		common.SysError(common.LogText("failed to count tokens: %s", err.Error()))
		return nil, 0, common.NewMessage("Failed to get the token count")
	}

	if err = baseQuery.Order("id desc").Offset(offset).Limit(limit).Find(&tokens).Error; err != nil {
		common.SysError(common.LogText("failed to list tokens: %s", err.Error()))
		return nil, 0, common.NewMessage("Failed to get the token list")
	}
	return tokens, total, nil
}

// sanitizeLikePattern 校验并清洗用户输入的 LIKE 搜索模式。
// 规则：
//  1. 转义 ! 和 _（使用 ! 作为 ESCAPE 字符，兼容 MySQL/PostgreSQL/SQLite）
//  2. 连续的 % 合并为单个 %
//  3. 最多允许 2 个 %
//  4. 含 % 时（模糊搜索），去掉 % 后关键词长度必须 >= 2
//  5. 不含 % 时按精确匹配
func sanitizeLikePattern(input string) (string, error) {
	// 1. 先转义 ESCAPE 字符 ! 自身，再转义 _
	//    使用 ! 而非 \ 作为 ESCAPE 字符，避免 MySQL 中反斜杠的字符串转义问题
	input = strings.ReplaceAll(input, "!", "!!")
	input = strings.ReplaceAll(input, `_`, `!_`)

	if err := validateLikePattern(input); err != nil {
		return "", err
	}

	// 5. 无 % 时，精确全匹配
	return input, nil
}

func validateLikePattern(input string) error {
	// 1. 连续的 % 直接拒绝
	if strings.Contains(input, "%%") {
		return common.NewMessage("The search pattern cannot contain consecutive % wildcards")
	}

	// 2. 统计 % 数量，不得超过 2
	count := strings.Count(input, "%")
	if count > 2 {
		return common.NewMessage("The search pattern can contain at most 2 % wildcards")
	}

	// 3. 含 % 时，去掉 % 后关键词长度必须 >= 2
	if count > 0 {
		stripped := strings.ReplaceAll(input, "%", "")
		if len(stripped) < 2 {
			return common.NewMessage("Fuzzy search keywords must be at least 2 characters long")
		}
	}

	return nil
}

const searchHardLimit = 100

func SearchUserTokens(filter TokenFilter, keyword string, token string, offset int, limit int) (tokens []*Token, total int64, err error) {
	// model 层强制截断
	if limit <= 0 || limit > searchHardLimit {
		limit = searchHardLimit
	}
	if offset < 0 {
		offset = 0
	}

	if token != "" {
		token = strings.TrimPrefix(token, "sk-")
	}

	// 超量用户（令牌数超过上限）只允许精确搜索，禁止模糊搜索
	maxTokens := operation_setting.GetMaxUserTokens()
	hasFuzzy := strings.Contains(keyword, "%") || strings.Contains(token, "%")
	if hasFuzzy {
		count, err := CountUserTokens(filter.UserId)
		if err != nil {
			common.SysLog(common.LogText("failed to count user tokens: %s", err.Error()))
			return nil, 0, common.NewMessage("Failed to get the token count")
		}
		if int(count) > maxTokens {
			return nil, 0, common.NewMessage("Token count exceeds the limit. Only exact search is allowed, do not use the % wildcard")
		}
	}

	baseQuery := filter.apply(DB.Model(&Token{}))

	// 非空才加 LIKE 条件，空则跳过（不过滤该字段）
	if keyword != "" {
		keywordPattern, err := sanitizeLikePattern(keyword)
		if err != nil {
			return nil, 0, err
		}
		baseQuery = baseQuery.Where("name LIKE ? ESCAPE '!'", keywordPattern)
	}
	if token != "" {
		tokenPattern, err := sanitizeLikePattern(token)
		if err != nil {
			return nil, 0, err
		}
		baseQuery = baseQuery.Where(commonKeyCol+" LIKE ? ESCAPE '!'", tokenPattern)
	}

	// 先查匹配总数（用于分页，受 maxTokens 上限保护，避免全表 COUNT）
	err = baseQuery.Limit(maxTokens).Count(&total).Error
	if err != nil {
		common.SysError(common.LogText("failed to count search tokens: %s", err.Error()))
		return nil, 0, common.NewMessage("Failed to search tokens")
	}

	// 再分页查数据
	err = baseQuery.Order("id desc").Offset(offset).Limit(limit).Find(&tokens).Error
	if err != nil {
		common.SysError(common.LogText("failed to search tokens: %s", err.Error()))
		return nil, 0, common.NewMessage("Failed to search tokens")
	}
	return tokens, total, nil
}

func ValidateUserToken(key string) (token *Token, err error) {
	if key == "" {
		return nil, ErrTokenNotProvided
	}
	token, err = GetTokenByKey(key, false)
	if err == nil {
		if token.Status == common.TokenStatusExhausted ||
			token.Status == common.TokenStatusExpired ||
			token.Status != common.TokenStatusEnabled {
			return token, ErrTokenInvalid
		}
		if token.ExpiredTime != -1 && token.ExpiredTime < common.GetTimestamp() {
			if !common.RedisEnabled {
				token.Status = common.TokenStatusExpired
				err := token.SelectUpdate()
				if err != nil {
					common.SysLog(common.LogText("failed to update token status%s", err.Error()))
				}
			}
			return token, ErrTokenInvalid
		}
		if !token.UnlimitedQuota && token.RemainQuota <= 0 {
			if !common.RedisEnabled {
				token.Status = common.TokenStatusExhausted
				err := token.SelectUpdate()
				if err != nil {
					common.SysLog(common.LogText("failed to update token status%s", err.Error()))
				}
			}
			return token, ErrTokenInvalid
		}
		return token, nil
	}
	common.SysLog(common.LogText("ValidateUserToken: failed to get token: %s", err.Error()))
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrTokenInvalid
	}
	return nil, fmt.Errorf("%w: %v", ErrDatabase, err)
}

func GetTokenByIds(id int, userId int) (*Token, error) {
	if id == 0 || userId == 0 {
		return nil, common.NewMessage("Token ID or user ID is empty")
	}
	token := Token{Id: id, UserId: userId}
	var err error = nil
	err = DB.First(&token, "id = ? and user_id = ?", id, userId).Error
	return &token, err
}

// ExistingTokenIDs 返回 ids 中在库里存在的令牌 ID：含已禁用、已过期的令牌，不含已删除的。
func ExistingTokenIDs(ids []int) ([]int, error) {
	found := []int{}
	if len(ids) == 0 {
		return found, nil
	}
	err := DB.Model(&Token{}).Where("id IN ?", ids).Pluck("id", &found).Error
	return found, err
}

func GetTokenById(id int) (*Token, error) {
	if id == 0 {
		return nil, errors.New("token id is empty")
	}
	token := Token{Id: id}
	var err error = nil
	err = DB.First(&token, "id = ?", id).Error
	return &token, err
}

func GetTokenByKey(key string, fromDB bool) (token *Token, err error) {
	if !fromDB && common.RedisEnabled {
		// Try Redis first
		token, err := cacheGetTokenByKey(key)
		if err == nil {
			return token, nil
		}
		// Don't return error - fall through to DB
	}
	token = &Token{}
	if err = DB.Where(commonKeyCol+" = ?", key).First(token).Error; err != nil {
		return nil, err
	}
	if common.RedisEnabled {
		// 用数据库快照初始化或修复元数据，Lua 保留正在使用的额度计数。
		// 初始化失败不影响本次读取。
		if _, cacheErr := cacheInitToken(*token); cacheErr != nil {
			common.SysLog(common.LogText("failed to init token cache: %s", cacheErr.Error()))
		}
	}
	return token, nil
}

func (token *Token) Insert() error {
	var err error
	err = DB.Create(token).Error
	return err
}

// Update Make sure your token's fields is completed, because this will update non-zero values
func (token *Token) Update() (err error) {
	// 写库前失效缓存并设置 fence，防止并发读者把过期快照重新写回缓存。
	if cacheErr := invalidateTokenCacheForMutation(token.Key); cacheErr != nil {
		common.SysLog(common.LogText("failed to invalidate token cache before update: %s", cacheErr.Error()))
	}
	return DB.Model(token).Select("name", "status", "expired_time", "remain_quota", "unlimited_quota",
		"model_limits_enabled", "model_limits", "allow_ips", "group", "cross_group_retry", "auto_groups",
		"allow_user_quota_query", "auto_preference", "auto_feedback_disabled", "scene", "description",
		"routing_mode", "project_members", "project_editors", "model_channels",
		"user_id").Updates(token).Error
}

func (token *Token) SelectUpdate() (err error) {
	if cacheErr := invalidateTokenCacheForMutation(token.Key); cacheErr != nil {
		common.SysLog(common.LogText("failed to invalidate token cache before status update: %s", cacheErr.Error()))
	}
	// This can update zero values
	return DB.Model(token).Select("accessed_time", "status").Updates(token).Error
}

func (token *Token) Delete() (err error) {
	if cacheErr := invalidateTokenCacheForMutation(token.Key); cacheErr != nil {
		common.SysLog(common.LogText("failed to invalidate token cache before delete: %s", cacheErr.Error()))
	}
	return DB.Delete(token).Error
}

func (token *Token) IsModelLimitsEnabled() bool {
	return token.ModelLimitsEnabled
}

func (token *Token) GetModelLimits() []string {
	if token.ModelLimits == "" {
		return []string{}
	}
	return strings.Split(token.ModelLimits, ",")
}

func (token *Token) GetModelLimitsMap() map[string]bool {
	limits := token.GetModelLimits()
	limitsMap := make(map[string]bool)
	for _, limit := range limits {
		limitsMap[limit] = true
	}
	return limitsMap
}

func DisableModelLimits(tokenId int) error {
	token, err := GetTokenById(tokenId)
	if err != nil {
		return err
	}
	token.ModelLimitsEnabled = false
	token.ModelLimits = ""
	return token.Update()
}

func DeleteTokenById(id int, userId int) (err error) {
	// Why we need userId here? In case user want to delete other's token.
	if id == 0 || userId == 0 {
		return common.NewMessage("Token ID or user ID is empty")
	}
	token := Token{Id: id, UserId: userId}
	err = DB.Where(token).First(&token).Error
	if err != nil {
		return err
	}
	return token.Delete()
}

func IncreaseTokenQuota(tokenId int, key string, quota int) (err error) {
	if quota < 0 {
		return errors.New("quota cannot be negative")
	}
	if common.RedisEnabled {
		gopool.Go(func() {
			// 守卫式增量：哈希不存在时跳过，由下次读取从数据库水合，
			// 绝不创建只有配额字段的残缺哈希。
			if _, err := cacheApplyTokenQuotaDelta(tokenId, key, int64(quota)); err != nil {
				common.SysLog(common.LogText("failed to increase token quota: %s", err.Error()))
			}
		})
	}
	if common.BatchUpdateEnabled {
		addNewRecord(BatchUpdateTypeTokenQuota, tokenId, quota)
		return chargeTokenMonthlyQuota(tokenId, -quota)
	}
	return increaseTokenQuota(tokenId, quota)
}

func MonthlyQuotaPeriodStart() int64 {
	now := time.Now()
	return time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location()).Unix()
}

func monthlyQuotaUsedExpr(delta int, periodStart int64) clause.Expr {
	return gorm.Expr(
		"CASE WHEN monthly_reset_at < ? THEN ? ELSE monthly_quota_used + ? END",
		periodStart, delta, delta)
}

func monthlyResetAtExpr(periodStart int64) clause.Expr {
	return gorm.Expr(
		"CASE WHEN monthly_reset_at < ? THEN ? ELSE monthly_reset_at END",
		periodStart, periodStart)
}

// applyTokenQuotaDelta writes only the batched balance counters; the monthly
// counter is charged immediately by IncreaseTokenQuota/DecreaseTokenQuota and
// must not be applied again when the batch flushes.
func applyTokenQuotaDelta(id int, delta int) (err error) {
	err = DB.Model(&Token{}).Where("id = ?", id).Updates(
		map[string]any{
			"remain_quota":  gorm.Expr("remain_quota + ?", delta),
			"used_quota":    gorm.Expr("used_quota - ?", delta),
			"accessed_time": common.GetTimestamp(),
		},
	).Error
	return err
}

func increaseTokenQuota(id int, quota int) (err error) {
	periodStart := MonthlyQuotaPeriodStart()
	err = DB.Model(&Token{}).Where("id = ?", id).Updates(
		map[string]any{
			"remain_quota":       gorm.Expr("remain_quota + ?", quota),
			"used_quota":         gorm.Expr("used_quota - ?", quota),
			"accessed_time":      common.GetTimestamp(),
			"monthly_quota_used": monthlyQuotaUsedExpr(-quota, periodStart),
			"monthly_reset_at":   monthlyResetAtExpr(periodStart),
		},
	).Error
	return err
}

func DecreaseTokenQuota(id int, key string, quota int) (err error) {
	if quota < 0 {
		return errors.New("quota cannot be negative")
	}
	if common.RedisEnabled {
		gopool.Go(func() {
			if _, err := cacheApplyTokenQuotaDelta(id, key, int64(-quota)); err != nil {
				common.SysLog(common.LogText("failed to decrease token quota: %s", err.Error()))
			}
		})
	}
	if common.BatchUpdateEnabled {
		addNewRecord(BatchUpdateTypeTokenQuota, id, -quota)
		return chargeTokenMonthlyQuota(id, quota)
	}
	return decreaseTokenQuota(id, quota)
}

func decreaseTokenQuota(id int, quota int) (err error) {
	periodStart := MonthlyQuotaPeriodStart()
	err = DB.Model(&Token{}).Where("id = ?", id).Updates(
		map[string]any{
			"remain_quota":       gorm.Expr("remain_quota - ?", quota),
			"used_quota":         gorm.Expr("used_quota + ?", quota),
			"accessed_time":      common.GetTimestamp(),
			"monthly_quota_used": monthlyQuotaUsedExpr(quota, periodStart),
			"monthly_reset_at":   monthlyResetAtExpr(periodStart),
		},
	).Error
	return err
}

func chargeTokenMonthlyQuota(id int, delta int) error {
	periodStart := MonthlyQuotaPeriodStart()
	return DB.Model(&Token{}).Where("id = ?", id).Updates(
		map[string]any{
			"monthly_quota_used": monthlyQuotaUsedExpr(delta, periodStart),
			"monthly_reset_at":   monthlyResetAtExpr(periodStart),
		},
	).Error
}

func tokenMonthlyUsed(id int) (int64, error) {
	var row struct {
		MonthlyQuotaUsed int64
		MonthlyResetAt   int64
	}
	err := DB.Model(&Token{}).
		Select("monthly_quota_used", "monthly_reset_at").
		Where("id = ?", id).
		Scan(&row).Error
	if err != nil {
		return 0, err
	}
	if row.MonthlyResetAt < MonthlyQuotaPeriodStart() {
		return 0, nil
	}
	return row.MonthlyQuotaUsed, nil
}

func TokenMonthlyUsedQuota(tokenId int) (int64, error) {
	return tokenMonthlyUsed(tokenId)
}

const tokenMonthlyQuotaBackfilledKey = "TokenMonthlyQuotaBackfilledAt"

var errTokenMonthlyQuotaBackfilledReadOnly = errors.New(tokenMonthlyQuotaBackfilledKey + " is managed by the server")

// BackfillTokenMonthlyQuota resets every token's monthly counter to the current
// month's quota_data total once. The counter shipped mid-month without history,
// and batch mode had double-counted capped keys; this makes existing counters
// match the usage rollup the API list and monthly cap are expected to agree on.
func BackfillTokenMonthlyQuota() error {
	if DB == nil {
		return errors.New("database is not initialized")
	}
	var migrated int64
	if err := DB.Model(&Option{}).Where(&Option{Key: tokenMonthlyQuotaBackfilledKey}).Count(&migrated).Error; err != nil {
		return err
	}
	if migrated > 0 {
		return nil
	}

	periodStart := MonthlyQuotaPeriodStart()
	var affected int64
	err := DB.Transaction(func(tx *gorm.DB) error {
		var check int64
		if err := tx.Model(&Option{}).Where(&Option{Key: tokenMonthlyQuotaBackfilledKey}).Count(&check).Error; err != nil {
			return err
		}
		if check > 0 {
			return nil
		}
		result := tx.Model(&Token{}).Where("id > 0").Updates(map[string]any{
			"monthly_quota_used": gorm.Expr(
				"COALESCE((SELECT SUM(quota) FROM quota_data WHERE quota_data.token_id = tokens.id AND quota_data.created_at >= ? AND quota_data.token_id > 0), 0)",
				periodStart,
			),
			"monthly_reset_at": periodStart,
		})
		if result.Error != nil {
			return result.Error
		}
		affected = result.RowsAffected
		marker := Option{Key: tokenMonthlyQuotaBackfilledKey, Value: strconv.FormatInt(time.Now().Unix(), 10)}
		return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&marker).Error
	})
	if err != nil {
		return err
	}
	common.SysLog(common.LogText("backfilled monthly quota counters for %d tokens", affected))
	return nil
}

func DefaultDailySpendAlert() int64 {
	if configured := operation_setting.GetQuotaSetting().DailySpendDefaultQuota; configured > 0 {
		return int64(configured)
	}
	return int64(500 * common.QuotaPerUnit)
}

func DailySpendPeriodStart() int64 {
	now := time.Now()
	return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).Unix()
}

// TokensDailySpendAlertCandidates 取这些 Key 里还开着提醒的（-1 是关闭）。
func TokensDailySpendAlertCandidates(ids []int) ([]Token, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var tokens []Token
	err := DB.Where("id IN ? AND daily_spend_alert >= 0", ids).Order("id asc").Find(&tokens).Error
	return tokens, err
}

func MarkTokenDailySpendAlerted(id int, dayStart int64, step int) error {
	return DB.Model(&Token{}).Where("id = ?", id).
		Updates(map[string]any{"daily_alert_at": dayStart, "daily_alert_step": step}).Error
}

// CountUserTokens returns total number of tokens for the given user, used for pagination
func CountUserTokens(userId int) (int64, error) {
	var total int64
	err := DB.Model(&Token{}).Where("user_id = ?", userId).Count(&total).Error
	return total, err
}

// BatchDeleteTokens 删除指定用户的一组令牌，返回成功删除数量
func BatchDeleteTokens(ids []int, userId int) (int, error) {
	if len(ids) == 0 {
		return 0, common.NewMessage("Token IDs cannot be empty")
	}

	tx := DB.Begin()

	var tokens []Token
	if err := tx.Where("user_id = ? AND id IN (?) AND config_locked = ?", userId, ids, commonFalseVal).
		Find(&tokens).Error; err != nil {
		tx.Rollback()
		return 0, err
	}
	if err := invalidateTokensCache(tokens); err != nil {
		common.SysLog(common.LogText("failed to invalidate token cache before batch delete: %s", err.Error()))
	}

	if err := tx.Where("user_id = ? AND id IN (?) AND config_locked = ?", userId, ids, commonFalseVal).
		Delete(&Token{}).Error; err != nil {
		tx.Rollback()
		return 0, err
	}

	if err := tx.Commit().Error; err != nil {
		return 0, err
	}

	return len(tokens), nil
}

func GetTokenKeysByIds(ids []int, userId int) ([]Token, error) {
	var tokens []Token
	err := DB.Select("id", commonKeyCol).
		Where("user_id = ? AND id IN (?)", userId, ids).
		Find(&tokens).Error
	return tokens, err
}

// InvalidateUserTokensCache 清理指定用户所有令牌在 Redis 中的缓存，
// 配合 InvalidateUserCache 使用，可在用户被禁用/删除时立即阻断其令牌的请求。
// 下一次请求将从数据库重新加载令牌及用户状态，从而立即识别出被禁用的用户。
func InvalidateUserTokensCache(userId int) error {
	if !common.RedisEnabled {
		return nil
	}
	if userId <= 0 {
		return errors.New("invalid user id")
	}
	var tokens []Token
	if err := DB.Unscoped().
		Select("id", commonKeyCol).
		Where("user_id = ?", userId).
		Find(&tokens).Error; err != nil {
		return err
	}
	return invalidateTokensCache(tokens)
}

func invalidateTokensCache(tokens []Token) error {
	if !common.RedisEnabled {
		return nil
	}
	var firstErr error
	for _, t := range tokens {
		if t.Key == "" {
			continue
		}
		if err := invalidateTokenCacheForMutation(t.Key); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func TokenRoleFor(token *Token, userId int) string {
	switch {
	case token.UserId == userId:
		return common.TokenRoleOwner
	case token.IsProjectEditor(userId):
		return common.TokenRoleEditor
	case token.IsProjectMember(userId):
		return common.TokenRoleMember
	default:
		return common.TokenRoleLeader
	}
}

func (token *Token) GetModelChannelMap() map[string][]int {
	if token.ModelChannels == "" {
		return nil
	}
	m := make(map[string][]int)
	if err := common.UnmarshalJsonStr(token.ModelChannels, &m); err != nil {
		return nil
	}
	for name, ids := range m {
		if len(ids) == 0 {
			delete(m, name)
		}
	}
	if len(m) == 0 {
		return nil
	}
	return m
}

func (token *Token) SetModelChannelMap(m map[string][]int) error {
	clean := make(map[string][]int, len(m))
	for name, ids := range m {
		if len(ids) > 0 {
			clean[name] = ids
		}
	}
	if len(clean) == 0 {
		token.ModelChannels = ""
		return nil
	}
	b, err := common.Marshal(clean)
	if err != nil {
		return err
	}
	token.ModelChannels = string(b)
	return nil
}
