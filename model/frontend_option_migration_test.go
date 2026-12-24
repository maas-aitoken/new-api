package model

import (
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

func useFrontendOptionMigrationDB(t *testing.T) *gorm.DB {
	t.Helper()
	previousDB := DB
	previousType := common.MainDatabaseType()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&Option{}))
	DB = db
	common.SetMainDatabaseType(common.DatabaseTypeSQLite)
	t.Cleanup(func() {
		DB = previousDB
		common.SetMainDatabaseType(previousType)
	})
	return db
}

func requireOptionValue(t *testing.T, db *gorm.DB, key string) string {
	t.Helper()
	var option Option
	require.NoError(t, db.Where(&Option{Key: key}).First(&option).Error)
	return option.Value
}

func requireOptionMissing(t *testing.T, db *gorm.DB, key string) {
	t.Helper()
	var option Option
	assert.ErrorIs(t, db.Where(&Option{Key: key}).First(&option).Error, gorm.ErrRecordNotFound)
}

func TestMigrateRetiredFrontendOptionsMigratesValidValuesIdempotently(t *testing.T) {
	db := useFrontendOptionMigrationDB(t)
	legacy := []Option{
		{Key: retiredThemeOptionKey, Value: "classic"},
		{Key: "ApiInfo", Value: `[{"url":"https://api.example.com","route":"primary","description":"API","color":"blue"}]`},
		{Key: "Announcements", Value: `[{"content":"maintenance","publishDate":"2026-07-20T00:00:00Z","type":"warning"}]`},
		{Key: "FAQ", Value: `[{"title":"Question","content":"Answer"}]`},
		{Key: "UptimeKumaUrl", Value: "https://status.example.com"},
		{Key: "UptimeKumaSlug", Value: "status"},
	}
	require.NoError(t, db.Create(&legacy).Error)

	require.NoError(t, MigrateRetiredFrontendOptions())
	assert.Equal(t, "default", requireOptionValue(t, db, retiredThemeOptionKey))
	assert.JSONEq(t, legacy[1].Value, requireOptionValue(t, db, "console_setting.api_info"))
	assert.Equal(t, legacy[2].Value, requireOptionValue(t, db, "console_setting.announcements"))
	assert.JSONEq(t, `[{"question":"Question","answer":"Answer"}]`, requireOptionValue(t, db, "console_setting.faq"))
	assert.JSONEq(t, `[{
		"id":1,"categoryName":"old","url":"https://status.example.com","slug":"status","description":""
	}]`, requireOptionValue(t, db, "console_setting.uptime_kuma_groups"))
	for _, key := range []string{"ApiInfo", "Announcements", "FAQ", "UptimeKumaUrl", "UptimeKumaSlug"} {
		requireOptionMissing(t, db, key)
	}

	before, err := AllOption()
	require.NoError(t, err)
	require.NoError(t, MigrateRetiredFrontendOptions())
	after, err := AllOption()
	require.NoError(t, err)
	assert.ElementsMatch(t, before, after)
}

func TestMigrateRetiredFrontendOptionsRenamesGPTRequestPolicy(t *testing.T) {
	db := useFrontendOptionMigrationDB(t)
	legacy := []Option{
		{Key: "global.codex2api.channel_tag", Value: "codex2api, sub2api"},
		{Key: "global.codex2api.fast_policy", Value: "disabled"},
		{Key: "global.codex2api.reasoning_policy", Value: "force_high"},
	}
	require.NoError(t, db.Create(&legacy).Error)

	require.NoError(t, MigrateRetiredFrontendOptions())
	assert.Equal(t, "codex2api, sub2api", requireOptionValue(t, db, "global.gpt_request_policy.tags"))
	assert.Equal(t, "disabled", requireOptionValue(t, db, "global.gpt_request_policy.fast_policy"))
	assert.Equal(t, "client", requireOptionValue(t, db, "global.gpt_request_policy.reasoning_policy"))
	for _, option := range legacy {
		requireOptionMissing(t, db, option.Key)
	}
	value, err := transformLegacyGPTFastPolicy("force")
	require.NoError(t, err)
	assert.Equal(t, "allow", value)
}

func TestMigrateRetiredFrontendOptionsNormalizesCurrentGPTRequestPolicy(t *testing.T) {
	db := useFrontendOptionMigrationDB(t)
	options := []Option{
		{Key: "global.gpt_request_policy.tags", Value: "  codex2api  "},
		{Key: "global.gpt_request_policy.fast_policy", Value: " FORCE "},
		{Key: "global.gpt_request_policy.reasoning_policy", Value: " FORCE_HIGH "},
	}
	require.NoError(t, db.Create(&options).Error)

	require.NoError(t, MigrateRetiredFrontendOptions())
	assert.Equal(t, "codex2api", requireOptionValue(t, db, "global.gpt_request_policy.tags"))
	assert.Equal(t, "allow", requireOptionValue(t, db, "global.gpt_request_policy.fast_policy"))
	assert.Equal(t, "client", requireOptionValue(t, db, "global.gpt_request_policy.reasoning_policy"))
}

func TestMigrateRetiredFrontendOptionsReplacesHighReasoningCap(t *testing.T) {
	db := useFrontendOptionMigrationDB(t)
	require.NoError(t, db.Create(&Option{
		Key:   "global.gpt_request_policy.reasoning_policy",
		Value: "cap_high",
	}).Error)

	require.NoError(t, MigrateRetiredFrontendOptions())
	assert.Equal(t, "cap_xhigh", requireOptionValue(t, db, "global.gpt_request_policy.reasoning_policy"))
}

func TestLegacyConsoleListMigrationCapsAPIInfoAndFAQ(t *testing.T) {
	apiInfo := make([]map[string]any, 51)
	faq := make([]map[string]any, 51)
	for i := range apiInfo {
		apiInfo[i] = map[string]any{
			"url":         fmt.Sprintf("https://api-%d.example.com", i),
			"route":       fmt.Sprintf("route-%d", i),
			"description": "API",
			"color":       "blue",
		}
		faq[i] = map[string]any{"title": fmt.Sprintf("Question %d", i), "content": "Answer"}
	}
	apiBytes, err := common.Marshal(apiInfo)
	require.NoError(t, err)
	faqBytes, err := common.Marshal(faq)
	require.NoError(t, err)

	migratedAPI, err := transformLegacyAPIInfo(string(apiBytes))
	require.NoError(t, err)
	migratedFAQ, err := transformLegacyFAQ(string(faqBytes))
	require.NoError(t, err)
	var apiResult []map[string]any
	require.NoError(t, common.UnmarshalJsonStr(migratedAPI, &apiResult))
	var faqResult []map[string]any
	require.NoError(t, common.UnmarshalJsonStr(migratedFAQ, &faqResult))
	assert.Len(t, apiResult, 50)
	assert.Len(t, faqResult, 50)
}

func TestMigrateRetiredFrontendOptionsPreservesMalformedValuesAndContinues(t *testing.T) {
	db := useFrontendOptionMigrationDB(t)
	legacy := []Option{
		{Key: "ApiInfo", Value: `{invalid`},
		{Key: "FAQ", Value: `[{"question":"Question","answer":"Answer"}]`},
		{Key: "UptimeKumaUrl", Value: "https://status.example.com"},
	}
	require.NoError(t, db.Create(&legacy).Error)

	require.NoError(t, MigrateRetiredFrontendOptions())
	assert.Equal(t, `{invalid`, requireOptionValue(t, db, "ApiInfo"))
	requireOptionMissing(t, db, "console_setting.api_info")
	requireOptionMissing(t, db, "FAQ")
	assert.JSONEq(t, legacy[1].Value, requireOptionValue(t, db, "console_setting.faq"))
	assert.Equal(t, "https://status.example.com", requireOptionValue(t, db, "UptimeKumaUrl"))
	requireOptionMissing(t, db, "console_setting.uptime_kuma_groups")
}

func TestMigrateRetiredFrontendOptionsPreservesMixedInvalidFAQ(t *testing.T) {
	db := useFrontendOptionMigrationDB(t)
	legacyFAQ := `[{"question":"Valid question","answer":"Valid answer"},{"question":"Missing answer"}]`
	require.NoError(t, db.Create(&Option{Key: "FAQ", Value: legacyFAQ}).Error)

	require.NoError(t, MigrateRetiredFrontendOptions())
	assert.Equal(t, legacyFAQ, requireOptionValue(t, db, "FAQ"))
	requireOptionMissing(t, db, "console_setting.faq")
}

func TestMigrateRetiredFrontendOptionsKeepsAuthoritativeTargets(t *testing.T) {
	db := useFrontendOptionMigrationDB(t)
	options := []Option{
		{Key: "ApiInfo", Value: `{invalid`},
		{Key: "console_setting.api_info", Value: `[{"url":"https://new.example.com"}]`},
		{Key: "UptimeKumaUrl", Value: "https://old.example.com"},
		{Key: "UptimeKumaSlug", Value: "old"},
		{Key: "console_setting.uptime_kuma_groups", Value: `[{"url":"https://new.example.com"}]`},
	}
	require.NoError(t, db.Create(&options).Error)

	require.NoError(t, MigrateRetiredFrontendOptions())
	assert.Equal(t, options[1].Value, requireOptionValue(t, db, "console_setting.api_info"))
	assert.Equal(t, options[4].Value, requireOptionValue(t, db, "console_setting.uptime_kuma_groups"))
	for _, key := range []string{"ApiInfo", "UptimeKumaUrl", "UptimeKumaSlug"} {
		requireOptionMissing(t, db, key)
	}
}

func TestMigrateRetiredFrontendOptionsKeepsEmptyAuthoritativeTargets(t *testing.T) {
	db := useFrontendOptionMigrationDB(t)
	options := []Option{
		{Key: "ApiInfo", Value: `[{"url":"https://old.example.com"}]`},
		{Key: "console_setting.api_info", Value: ""},
		{Key: "UptimeKumaUrl", Value: "https://old.example.com"},
		{Key: "UptimeKumaSlug", Value: "old"},
		{Key: "console_setting.uptime_kuma_groups", Value: ""},
	}
	require.NoError(t, db.Create(&options).Error)

	require.NoError(t, MigrateRetiredFrontendOptions())
	assert.Empty(t, requireOptionValue(t, db, "console_setting.api_info"))
	assert.Empty(t, requireOptionValue(t, db, "console_setting.uptime_kuma_groups"))
	for _, key := range []string{"ApiInfo", "UptimeKumaUrl", "UptimeKumaSlug"} {
		requireOptionMissing(t, db, key)
	}
}

func TestRetiredThemeOptionIsPersistedButNotPublished(t *testing.T) {
	db := useFrontendOptionMigrationDB(t)
	previousMap := common.OptionMap
	t.Cleanup(func() { common.OptionMap = previousMap })
	common.OptionMap = map[string]string{}

	require.NoError(t, UpdateOption(retiredThemeOptionKey, "default"))
	assert.Equal(t, "default", requireOptionValue(t, db, retiredThemeOptionKey))
	_, published := common.OptionMap[retiredThemeOptionKey]
	assert.False(t, published)
}

func TestModernQuotaDisplayTypeOverridesLegacyCurrencySwitch(t *testing.T) {
	db := useFrontendOptionMigrationDB(t)
	previousSettings := *operation_setting.GetGeneralSetting()
	previousMap := common.OptionMap
	previousConfigured := quotaDisplayTypeConfigured
	t.Cleanup(func() {
		*operation_setting.GetGeneralSetting() = previousSettings
		common.OptionMap = previousMap
		quotaDisplayTypeConfigured = previousConfigured
	})
	common.OptionMap = map[string]string{}
	require.NoError(t, db.Create(&[]Option{
		{Key: quotaDisplayTypeOptionKey, Value: "CNY"},
		{Key: "DisplayInCurrencyEnabled", Value: "true"},
	}).Error)

	require.NoError(t, LoadOptionsFromDatabase())
	assert.Equal(t, "CNY", operation_setting.GetQuotaDisplayType())
	require.NoError(t, UpdateOption("DisplayInCurrencyEnabled", "false"))
	assert.Equal(t, "CNY", operation_setting.GetQuotaDisplayType())

	require.NoError(t, db.Delete(&Option{}, "key = ?", quotaDisplayTypeOptionKey).Error)
	require.NoError(t, LoadOptionsFromDatabase())
	assert.Equal(t, "TOKENS", operation_setting.GetQuotaDisplayType())
}

// TestSaveUserChannelRPMOptionDatabaseMatrix 在 SQLite、MySQL、PostgreSQL 上验证用户渠道限流
// 配置的整份保存：首次创建、revision 冲突、并发保存只成功一个、通用写入口被拒、重读发布。
// MySQL/PostgreSQL 由 TEST_MYSQL_DSN / TEST_POSTGRES_DSN 提供。
func TestSaveUserChannelRPMOptionDatabaseMatrix(t *testing.T) {
	policy := operation_setting.UserChannelRPMPolicy{
		ID: "claude", Name: "Claude", Mode: operation_setting.UserChannelRPMModeObserve, Models: []string{"claude-x"},
		LimitedChannelIDs: []int{1}, FallbackChannelIDs: []int{2}, UserRPM: 30, WarningPercent: 80, RecoveryPercent: 70,
		FallbackHoldSeconds: 300, RecoveryStableSeconds: 180, NotifyCooldownSeconds: 1800,
	}
	build := func(rpm int) func(operation_setting.UserChannelRPMSetting) (operation_setting.UserChannelRPMSetting, error) {
		return func(current operation_setting.UserChannelRPMSetting) (operation_setting.UserChannelRPMSetting, error) {
			next := operation_setting.DefaultUserChannelRPMSetting()
			next.Policies = []operation_setting.UserChannelRPMPolicy{policy}
			next.Policies[0].UserRPM = rpm
			return next, nil
		}
	}
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			var driver gorm.Dialector
			databaseType := common.DatabaseTypeSQLite
			switch dialect {
			case "sqlite":
				driver = sqlite.Open(fmt.Sprintf("file:rpm_option_%d?mode=memory&cache=shared", time.Now().UnixNano()))
			case "mysql":
				dsn := os.Getenv("TEST_MYSQL_DSN")
				if dsn == "" {
					t.Skip("TEST_MYSQL_DSN is not configured")
				}
				driver, databaseType = mysql.Open(dsn), common.DatabaseTypeMySQL
			case "postgres":
				dsn := os.Getenv("TEST_POSTGRES_DSN")
				if dsn == "" {
					t.Skip("TEST_POSTGRES_DSN is not configured")
				}
				driver, databaseType = postgres.Open(dsn), common.DatabaseTypePostgreSQL
			}
			prefix := fmt.Sprintf("rpm_opt_%d_", time.Now().UnixNano())
			db, err := gorm.Open(driver, &gorm.Config{NamingStrategy: schema.NamingStrategy{TablePrefix: prefix}})
			require.NoError(t, err)
			require.NoError(t, db.AutoMigrate(&Option{}, &SystemTask{}, &Token{}))
			versionSQL := "SELECT version()"
			if dialect == "sqlite" {
				versionSQL = "SELECT sqlite_version()"
			}
			var version string
			require.NoError(t, db.Raw(versionSQL).Scan(&version).Error)
			t.Logf("database version: %s", version)

			previousDB, previousType, previousMap := DB, common.MainDatabaseType(), common.OptionMap
			DB, common.OptionMap = db, map[string]string{}
			common.SetMainDatabaseType(databaseType)
			initCol()
			t.Cleanup(func() {
				assert.NoError(t, db.Migrator().DropTable(&Option{}, &SystemTask{}, &Token{}))
				DB, common.OptionMap = previousDB, previousMap
				common.SetMainDatabaseType(previousType)
				initCol()
				assert.NoError(t, operation_setting.LoadUserChannelRPMSettingJSON(operation_setting.DefaultUserChannelRPMSettingJSON()))
			})

			saved, err := SaveUserChannelRPMOption(0, build(30))
			require.NoError(t, err)
			assert.Equal(t, int64(1), saved.Revision)
			assert.Equal(t, int64(1), operation_setting.GetUserChannelRPMSetting().Revision, "the saving node publishes at once")

			_, err = SaveUserChannelRPMOption(0, build(40))
			require.ErrorIs(t, err, ErrUserChannelRPMRevisionConflict)
			_, err = SaveUserChannelRPMOption(1, build(0))
			var verr *operation_setting.UserChannelRPMValidationError
			require.ErrorAs(t, err, &verr, "an invalid result is not written")

			var wg sync.WaitGroup
			var succeeded atomic.Int32
			for rpm := range 4 {
				wg.Go(func() {
					if _, saveErr := SaveUserChannelRPMOption(1, build(50+rpm)); saveErr == nil {
						succeeded.Add(1)
					} else {
						assert.ErrorIs(t, saveErr, ErrUserChannelRPMRevisionConflict)
					}
				})
			}
			wg.Wait()
			assert.Equal(t, int32(1), succeeded.Load(), "concurrent saves with the same revision: exactly one wins")

			stored, err := operation_setting.ParseUserChannelRPMSetting(requireOptionValue(t, db, operation_setting.UserChannelRPMOptionKey))
			require.NoError(t, err)
			assert.Equal(t, int64(2), stored.Revision)

			assert.ErrorIs(t, UpdateOption(operation_setting.UserChannelRPMOptionKey, "{}"), operation_setting.ErrUserChannelRPMOptionReadOnly)
			assert.ErrorIs(t, UpdateOptionsBulk(map[string]string{operation_setting.UserChannelRPMOptionKey: "{}"}), operation_setting.ErrUserChannelRPMOptionReadOnly)

			require.NoError(t, operation_setting.LoadUserChannelRPMSettingJSON(operation_setting.DefaultUserChannelRPMSettingJSON()))
			require.NoError(t, ReloadUserChannelRPMOption())
			assert.Equal(t, int64(2), operation_setting.GetUserChannelRPMSetting().Revision)

			// 按业务 Key 处理的密钥 ID 保存前要确认存在：已禁用的算存在，已删除和不存在的不算。
			kept := Token{UserId: 1, Key: prefix + "kept", Name: "kept", Status: common.TokenStatusDisabled}
			removed := Token{UserId: 1, Key: prefix + "removed", Name: "removed", Status: common.TokenStatusEnabled}
			require.NoError(t, db.Create(&kept).Error)
			require.NoError(t, db.Create(&removed).Error)
			require.NoError(t, db.Delete(&removed).Error)
			found, err := ExistingTokenIDs([]int{kept.Id, removed.Id, kept.Id + removed.Id + 1000})
			require.NoError(t, err)
			assert.Equal(t, []int{kept.Id}, found)
			found, err = ExistingTokenIDs(nil)
			require.NoError(t, err)
			assert.Empty(t, found)
		})
	}
}
