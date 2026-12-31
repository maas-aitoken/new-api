package common

import (
	"crypto/tls"
	"strings"

	//"os"
	//"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
)

var StartTime = time.Now().Unix() // unit: second
var Version = "v0.0.0"            // this hard coding will be replaced automatically when building, no need to manually change
var SystemName = "New API"
var Footer = ""
var Logo = ""
var TopUpLink = ""

// var ChatLink = ""
// var ChatLink2 = ""
var QuotaPerUnit = 500 * 1000.0 // $0.002 / 1K tokens
// 保留旧变量以兼容历史逻辑，实际展示由 general_setting.quota_display_type 控制
var DisplayInCurrencyEnabled = true
var DisplayTokenStatEnabled = true
var DrawingEnabled = true
var TaskEnabled = true
var DataExportEnabled = true
var DataExportInterval = 5         // unit: minute
var DataExportDefaultTime = "hour" // unit: minute
var DefaultCollapseSidebar = false // default value of collapse sidebar

// Any options with "Secret", "Token" in its key won't be return by GetOptions

var SessionSecret = uuid.New().String()
var CryptoSecret = uuid.New().String()
var SessionCookieSecure = false

// DefaultLanguage is the DEFAULT_LANGUAGE environment variable: the language of
// server log lines and of text for a reader who states no language: en, zh-CN
// or zh-TW. English when empty.
var DefaultLanguage string
var SessionCookieTrustedURLs []string

const (
	DefaultUserSessionActiveLimit           = 50
	DefaultUserSessionIssuanceLimit         = 100
	DefaultUserSessionIssuanceWindowSeconds = 24 * 60 * 60
	DefaultUserSessionRevokedRetentionDays  = 7
	DefaultUserSessionHourlyAlertThreshold  = 5000
)

var (
	UserSessionActiveLimit           = DefaultUserSessionActiveLimit
	UserSessionIssuanceLimit         = DefaultUserSessionIssuanceLimit
	UserSessionIssuanceWindowSeconds = int64(DefaultUserSessionIssuanceWindowSeconds)
	UserSessionRevokedRetentionDays  = DefaultUserSessionRevokedRetentionDays
	UserSessionHourlyAlertThreshold  = DefaultUserSessionHourlyAlertThreshold
)

var OptionMap map[string]string
var OptionMapRWMutex sync.RWMutex

var ItemsPerPage = 10
var MaxRecentItems = 1000

var PasswordLoginEnabled = true
var PasswordLoginEncryptionEnabled = false
var PasswordRegisterEnabled = true
var EmailVerificationEnabled = false
var GitHubOAuthEnabled = false
var LinuxDOOAuthEnabled = false
var WeChatAuthEnabled = false
var TelegramOAuthEnabled = false
var TurnstileCheckEnabled = false
var RegisterEnabled = true

var EmailDomainRestrictionEnabled = false // 是否启用邮箱域名限制
var EmailAliasRestrictionEnabled = false  // 是否启用邮箱别名限制
var EmailDomainWhitelist = []string{
	"gmail.com",
	"163.com",
	"126.com",
	"qq.com",
	"outlook.com",
	"hotmail.com",
	"icloud.com",
	"yahoo.com",
	"foxmail.com",
}
var EmailLoginAuthServerList = []string{
	"smtp.sendcloud.net",
	"smtp.azurecomm.net",
}

var DebugEnabled bool
var MemoryCacheEnabled bool

var LogConsumeEnabled = true

var TLSInsecureSkipVerify bool
var InsecureTLSConfig = &tls.Config{InsecureSkipVerify: true}

var SMTPServer = ""
var SMTPPort = 587
var SMTPSSLEnabled = false
var SMTPStartTLSEnabled = false
var SMTPInsecureSkipVerify = false
var SMTPForceAuthLogin = false
var SMTPAccount = ""
var SMTPFrom = ""
var SMTPToken = ""

var GitHubClientId = ""
var GitHubClientSecret = ""
var LinuxDOClientId = ""
var LinuxDOClientSecret = ""
var LinuxDOMinimumTrustLevel = 0

var WeChatServerAddress = ""
var WeChatServerToken = ""
var WeChatAccountQRCodeImageURL = ""

var TurnstileSiteKey = ""
var TurnstileSecretKey = ""

var TelegramBotToken = ""
var TelegramBotName = ""

var HoidcEnabled = false
var HoidcLoginPage = ""
var HoidcSsoApi = ""
var HoidcPlatformId = ""
var HoidcAllowSignup = false
var HoidcEnforceSso = false
var HoidcRedirectOrigin = ""
var SsoSyncEnabled = false
var SsoUserListApiUrl = ""
var SsoUserListPlatformId = ""
var SsoUserListSecret = ""

var QuotaIncreaseNotifyUrl = ""
var QuotaIncreaseNotifyPlatId = ""
var TokenSpendNotifyUrl = ""

// QuotaIncreaseNotifyDryRun logs quota notices instead of sending them (local testing).
var QuotaIncreaseNotifyDryRun = false

var QuotaForNewUser = 0
var QuotaForInviter = 0
var QuotaForInvitee = 0
var ChannelDisableThreshold = 5.0
var AutomaticDisableChannelEnabled = false
var AutomaticDisableFailureRateEnabled = false
var AutomaticDisableFailureRateWindowMinutes = 30
var AutomaticDisableFailureRateThreshold = 100
var AutomaticDisableFailureRateMinAttempts = 20
var AutomaticEnableChannelEnabled = false
var QuotaRemindEnabled = true
var QuotaRemindThreshold = 1000

// PreConsumedQuota is retained for old option clients; token reservations now
// use quota_setting.pre_consume_multiplier and the estimated input cost.
var PreConsumedQuota = 500

var RetryTimes = 0

//var RootUserEmail = ""

var IsMasterNode bool

const (
	NodeNameSourceManual   = "manual"
	NodeNameSourceHostname = "hostname"
)

// NodeName 节点名称，优先从 NODE_NAME 环境变量读取，未配置时回退主机名。
// 用于审计日志和后台任务中标识节点身份；多实例部署时建议显式配置稳定 NODE_NAME。
var NodeName = ""

// NodeNameSource records how NodeName was chosen so future instance-management
// reporting can distinguish operator-configured names from automatic fallback.
var NodeNameSource = NodeNameSourceHostname

var NodeNameManuallyConfigured bool

var requestInterval int
var RequestInterval time.Duration

var SyncFrequency int // unit is second

var BatchUpdateEnabled = false
var BatchUpdateInterval int

var RelayTimeout int // unit is second

var RelayIdleConnTimeout int // unit is second

var RelayHTTP2PingIdleTimeout int // seconds without incoming frames before probing; 0 disables probes
var RelayHTTP2PingTimeout int     // seconds to wait for a PING acknowledgement

// RelayResponseHeaderTimeout limits how long the relay transport waits for the
// upstream response headers after the request has been fully written.
// 0 disables it (previous behaviour: wait forever).
//
// Note this is NOT the same as RelayTimeout (http.Client.Timeout), which covers
// the whole response read and therefore breaks legitimate long streaming calls.
// ResponseHeaderTimeout only bounds the wait for the response headers; once the
// headers arrive, streaming is unaffected.
var RelayResponseHeaderTimeout int // unit is second
var RelayMaxIdleConns int
var RelayMaxIdleConnsPerHost int

var GeminiSafetySetting string

// https://docs.cohere.com/docs/safety-modes Type; NONE/CONTEXTUAL/STRICT
var CohereSafetySetting string

const (
	RequestIdKey         = "X-Oneapi-Request-Id"
	UpstreamRequestIdKey = "X-Upstream-Request-Id"
)

const (
	RoleGuestUser  = 0
	RoleCommonUser = 1
	RoleAdminUser  = 10
	RoleRootUser   = 100
)

func IsValidateRole(role int) bool {
	return role == RoleGuestUser || role == RoleCommonUser || role == RoleAdminUser || role == RoleRootUser
}

var (
	FileUploadPermission    = RoleGuestUser
	FileDownloadPermission  = RoleGuestUser
	ImageUploadPermission   = RoleGuestUser
	ImageDownloadPermission = RoleGuestUser
)

// All duration's unit is seconds
// Shouldn't larger then RateLimitKeyExpirationDuration
var (
	GlobalApiRateLimitEnable   bool
	GlobalApiRateLimitNum      int
	GlobalApiRateLimitDuration int64

	GlobalWebRateLimitEnable   bool
	GlobalWebRateLimitNum      int
	GlobalWebRateLimitDuration int64

	GlobalStaticRateLimitEnable   bool
	GlobalStaticRateLimitNum      int
	GlobalStaticRateLimitDuration int64

	CriticalRateLimitEnable   bool
	CriticalRateLimitNum            = 20
	CriticalRateLimitDuration int64 = 20 * 60

	UploadRateLimitNum            = 10
	UploadRateLimitDuration int64 = 60

	DownloadRateLimitNum            = 10
	DownloadRateLimitDuration int64 = 60

	// Per-user search rate limit (applies after authentication, keyed by user ID)
	SearchRateLimitEnable         = true
	SearchRateLimitNum            = 10
	SearchRateLimitDuration int64 = 60

	// Per-user limit of the usage API (GET /api/usage/analytics); 0 disables it
	UsageAPIRateLimitNum            = 30
	UsageAPIRateLimitDuration int64 = 60
)

var RateLimitKeyExpirationDuration = 20 * time.Minute

const (
	UserStatusEnabled  = 1 // don't use 0, 0 is the default value!
	UserStatusDisabled = 2 // also don't use 0
	UserStatusResigned = 3 // SSO user not seen in sync for 3+ days
)

const (
	TokenStatusEnabled   = 1 // don't use 0, 0 is the default value!
	TokenStatusDisabled  = 2 // also don't use 0
	TokenStatusExpired   = 3
	TokenStatusExhausted = 4
)

const (
	RedemptionCodeStatusEnabled  = 1 // don't use 0, 0 is the default value!
	RedemptionCodeStatusDisabled = 2 // also don't use 0
	RedemptionCodeStatusUsed     = 3 // also don't use 0
)

const (
	ChannelStatusUnknown          = 0
	ChannelStatusEnabled          = 1 // don't use 0, 0 is the default value!
	ChannelStatusManuallyDisabled = 2 // also don't use 0
	ChannelStatusAutoDisabled     = 3
)

const (
	TopUpStatusPending = "pending"
	TopUpStatusSuccess = "success"
	TopUpStatusFailed  = "failed"
	TopUpStatusExpired = "expired"
)

// 决定令牌的可见范围
type TokenViewScope int

const (
	TokenScopeOwned TokenViewScope = iota
	TokenScopePersonal
	TokenScopeBusiness
)

type TokenScene string

const (
	TokenSceneOffice   TokenScene = "office"   // 办公：消耗个人配额
	TokenSceneBusiness TokenScene = "business" // 业务：不扣费，但是记录费用
)

func NormalizeTokenScene(scene string) TokenScene {
	if strings.TrimSpace(scene) == string(TokenSceneBusiness) {
		return TokenSceneBusiness
	}
	return TokenSceneOffice
}

// TokenRoutingMode 是令牌的模型配置方式。smart 会把对话请求的模型改成 auto；
// hybrid 允许 auto 或模型池内的具体模型；fixed 和空值都按客户端传的模型调用，并拒绝 auto。
// 空值是这一列出现之前建的旧令牌，以及不传这个字段的旧控制台、脚本建的令牌，
// 保持原来"能调的模型都能调"的行为。
type TokenRoutingMode string

const (
	TokenRoutingModeSmart  TokenRoutingMode = "smart"  // 智能路由
	TokenRoutingModeHybrid TokenRoutingMode = "hybrid" // 内部测试：auto 或具体模型
	TokenRoutingModeFixed  TokenRoutingMode = "fixed"  // 锁定模型
)

// NormalizeTokenRoutingMode 只认 smart、hybrid 和 fixed，其它值（含空串）一律存成空值，即锁定模型。
func NormalizeTokenRoutingMode(mode string) TokenRoutingMode {
	switch TokenRoutingMode(strings.TrimSpace(mode)) {
	case TokenRoutingModeSmart:
		return TokenRoutingModeSmart
	case TokenRoutingModeHybrid:
		return TokenRoutingModeHybrid
	case TokenRoutingModeFixed:
		return TokenRoutingModeFixed
	default:
		return ""
	}
}

type RoutingPreferenceMode string

const (
	RoutingPreferenceModeBalanced   RoutingPreferenceMode = "balanced"   // 均衡（平台默认）
	RoutingPreferenceModePrice      RoutingPreferenceMode = "price"      // 价格最低优先
	RoutingPreferenceModeThroughput RoutingPreferenceMode = "throughput" // 吞吐量最高优先
	RoutingPreferenceModeLatency    RoutingPreferenceMode = "latency"    // 延迟最低优先
	RoutingPreferenceModeQuality    RoutingPreferenceMode = "quality"    // 质量（工具调用）优先
)

// 非法值一律 balanced
func NormalizeRoutingPreferenceMode(mode string) RoutingPreferenceMode {
	switch RoutingPreferenceMode(strings.TrimSpace(mode)) {
	case RoutingPreferenceModePrice, RoutingPreferenceModeThroughput,
		RoutingPreferenceModeLatency, RoutingPreferenceModeQuality:
		return RoutingPreferenceMode(strings.TrimSpace(mode))
	default:
		return RoutingPreferenceModeBalanced
	}
}

const (
	TokenRoleOwner  = "owner"
	TokenRoleEditor = "editor"
	TokenRoleMember = "member"
	TokenRoleLeader = "leader"
)
