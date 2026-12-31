package operation_setting

import (
	"strings"

	"github.com/QuantumNous/new-api/setting/config"
)

// QuotaTierSetting runs subscription plans as quota tiers: users get the lowest plan and a
// used-up tier moves up. Off by default.
type QuotaTierSetting struct {
	Enabled bool `json:"enabled"`
	// ManagersEnabled lets quota managers set and lock members' tiers and receive the leader
	// notices; off ignores every lock.
	ManagersEnabled bool `json:"managers_enabled"`
	// ManagerMaxAmount is the largest tier quota a non-admin manager may set; 0 = no limit.
	ManagerMaxAmount int64 `json:"manager_max_amount"`
	// ResetMaxAmount caps the tier everyone drops to at each monthly reset; 0 keeps the tier.
	// The key predates the rule covering members who are not locked.
	ResetMaxAmount int64 `json:"locked_reset_max_amount"`
	// ExcludedManagerEmails never manage quotas nor appear as a contact; comma or newline separated.
	ExcludedManagerEmails string `json:"excluded_manager_emails"`
	// ConsoleURL is the MaaS console address linked from notices to quota managers.
	ConsoleURL string `json:"console_url"`
}

var quotaTierSetting = QuotaTierSetting{}

func init() {
	config.GlobalConfig.Register("quota_tier_setting", &quotaTierSetting)
}

func IsQuotaTierEnabled() bool {
	return quotaTierSetting.Enabled
}

// SetQuotaTierEnabled is for tests.
func SetQuotaTierEnabled(enabled bool) {
	quotaTierSetting.Enabled = enabled
}

// IsQuotaManagerEnabled requires quota tiers too.
func IsQuotaManagerEnabled() bool {
	return quotaTierSetting.Enabled && quotaTierSetting.ManagersEnabled
}

func GetQuotaManagerMaxAmount() int64 {
	return max(quotaTierSetting.ManagerMaxAmount, 0)
}

func GetQuotaResetMaxAmount() int64 {
	return max(quotaTierSetting.ResetMaxAmount, 0)
}

// SetQuotaResetMaxAmount is for tests.
func SetQuotaResetMaxAmount(amount int64) {
	quotaTierSetting.ResetMaxAmount = amount
}

// QuotaManagerExcluded matches the email case-insensitively.
func QuotaManagerExcluded(email string) bool {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return false
	}
	for _, field := range strings.FieldsFunc(quotaTierSetting.ExcludedManagerEmails, func(r rune) bool {
		return r == ',' || r == '\n' || r == '\r' || r == ';' || r == ' ' || r == '\t'
	}) {
		if strings.ToLower(field) == email {
			return true
		}
	}
	return false
}

func GetQuotaConsoleURL() string {
	return strings.TrimRight(strings.TrimSpace(quotaTierSetting.ConsoleURL), "/")
}

// SetQuotaManagerSettings is for tests.
func SetQuotaManagerSettings(managers bool, managerMaxAmount int64, excludedEmails string) {
	quotaTierSetting.ManagersEnabled = managers
	quotaTierSetting.ManagerMaxAmount = managerMaxAmount
	quotaTierSetting.ExcludedManagerEmails = excludedEmails
}
