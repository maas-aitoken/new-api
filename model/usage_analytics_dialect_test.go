package model

import (
	"os"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// TEST_MYSQL_DSN / TEST_POSTGRES_DSN must point to disposable databases.
// TEST_*_LOG_DSN optionally selects a separate log database.

func useDialectAnalyticsDB(t *testing.T, mainDB, logDB *gorm.DB, dbType common.DatabaseType) {
	t.Helper()
	previousDB, previousLogDB := DB, LOG_DB
	previousMain, previousLog := common.MainDatabaseType(), common.LogDatabaseType()
	DB, LOG_DB = mainDB, logDB
	common.SetDatabaseTypes(dbType, dbType)
	initCol()
	t.Cleanup(func() {
		DB, LOG_DB = previousDB, previousLogDB
		common.SetDatabaseTypes(previousMain, previousLog)
		initCol()
	})

	require.NoError(t, mainDB.AutoMigrate(&User{}, &Channel{}, &Token{}, &QuotaData{}, &Log{}))
	if logDB == mainDB {
		require.NoError(t, mainDB.AutoMigrate(&RelayAttempt{}))
	} else {
		require.NoError(t, logDB.AutoMigrate(&Log{}, &RelayAttempt{}))
	}
}

func openDialectAnalyticsDB(t *testing.T, dbType common.DatabaseType, dsn string) *gorm.DB {
	t.Helper()
	var db *gorm.DB
	var err error
	if dbType == common.DatabaseTypePostgreSQL {
		db, err = gorm.Open(postgres.New(postgres.Config{DSN: dsn, PreferSimpleProtocol: true}), &gorm.Config{})
	} else {
		db, err = gorm.Open(mysql.Open(dsn), &gorm.Config{})
	}
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

func runUsageAnalyticsDialectSuite(t *testing.T, dbType common.DatabaseType, mainEnv, logEnv string) {
	mainDSN := strings.TrimSpace(os.Getenv(mainEnv))
	if mainDSN == "" {
		t.Skip(mainEnv + " is not configured")
	}
	mainDB := openDialectAnalyticsDB(t, dbType, mainDSN)
	logDB := mainDB
	if logDSN := strings.TrimSpace(os.Getenv(logEnv)); logDSN != "" {
		logDB = openDialectAnalyticsDB(t, dbType, logDSN)
	}
	useDialectAnalyticsDB(t, mainDB, logDB, dbType)

	for name, run := range map[string]func(*testing.T){
		"summary closed range":       TestGetUsageAnalyticsSummaryAggregatesClosedRange,
		"summary filters":            TestGetUsageAnalyticsSummaryAppliesFilters,
		"group by model":             TestGetUsageAnalyticsGroupByModel,
		"group by user":              TestGetUsageAnalyticsGroupByUserJoinsUserAttributes,
		"group by user model":        TestGetUsageAnalyticsGroupByUserModel,
		"organization dimensions":    TestGetUsageAnalyticsOrganizationDimensions,
		"user quota trend":           TestGetUserQuotaTrendByDimension,
		"org options":                TestGetUsageOrgOptionsListsDistinctPaths,
		"user filter matching":       TestMatchUsageUserIdsByNameOrEmail,
		"group by model channel":     TestGetUsageAnalyticsGroupByModelChannelJoinsChannel,
		"peak tpm":                   TestGetPeakTPMTakesHourlyMaxOfMinuteTotals,
		"consume log columns":        TestRecordConsumeLogWritesExtendedQuotaDataColumns,
		"relay log email":            TestRecordRelayLogsListIselfRequestsUnderTheEmailPrefix,
		"iself logs listed":          TestIselfLogsAreListedForTheirApplicant,
		"iself formats merge":        TestIselfUsageMergesBothLogFormatsPerApplicant,
		"failure flush increments":   TestLogQuotaDataFinalFailureAccumulatesAcrossFlushes,
		"legacy readers skip failed": TestLegacyQuotaDataReadersSkipFailureOnlyRows,
		"availability":               testModelAvailabilityOnLogDB,
		"model health":               TestQueryModelHealthSumsChannelsPerModel,
		"iself usage":                TestGetIselfUsageAnalytics,
		"iself cache tokens":         TestGetIselfUsageAnalyticsCacheTokens,
		"iself attribution":          TestIselfUsageIsAttributedToTheEmailAccount,
		"iself cached hours":         TestIselfAttributionAcrossCachedAndLiveHours,
		"iself hourly split":         TestIselfHourlyUsageSplitsByPerson,
		"external platform":          TestGetUsageAnalyticsForExternalPlatform,
		"external pricing":           TestPriceExternalUsageChargesListPriceOnce,
	} {
		t.Run(name, run)
	}
}

func testModelAvailabilityOnLogDB(t *testing.T) {
	clearDialectTestLogs(t)
	t.Cleanup(func() { clearDialectTestLogs(t) })
	inputTokens := int32(10)
	outputTokens := int32(5)
	require.NoError(t, LOG_DB.Create(&[]RelayAttempt{
		{ModelName: "m-ok", CreatedAt: 1100, Ok: true, InputTokensActual: &inputTokens, OutputTokensActual: &outputTokens},
		{ModelName: "m-fail", CreatedAt: 1200, Ok: false, OutcomeCode: "upstream_5xx"},
		{ModelName: "m-fault", CreatedAt: 1300, Ok: false, OutcomeCode: "invalid_request", InternalErrCode: "400"},
		{ModelName: "m-auto", CreatedAt: 1400, Ok: false, OutcomeCode: "invalid_request", InternalErrCode: "400", AutoRouted: true},
	}).Error)

	models, err := queryModelAvailability(1000, 2000)
	require.NoError(t, err)
	assert.Equal(t, []ModelAvailability{
		{ModelName: "m-auto", FailedCount: 1, LastCalledAt: 1400},
		{ModelName: "m-fail", FailedCount: 1, LastCalledAt: 1200},
		{ModelName: "m-fault", ClientFaultCount: 1, LastCalledAt: 1300},
		{ModelName: "m-ok", SuccessCount: 1, TotalTokens: 15, LastCalledAt: 1100},
	}, models)
}

// ClickHouse DELETE is asynchronous; TRUNCATE keeps test cleanup synchronous.
func clearDialectTestLogs(t *testing.T) {
	t.Helper()
	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		require.NoError(t, LOG_DB.Exec("TRUNCATE TABLE logs").Error)
		if LOG_DB.Migrator().HasTable(&RelayAttempt{}) {
			require.NoError(t, LOG_DB.Exec("TRUNCATE TABLE relay_attempts").Error)
		}
	} else {
		require.NoError(t, LOG_DB.Exec("DELETE FROM logs").Error)
		if LOG_DB.Migrator().HasTable(&RelayAttempt{}) {
			require.NoError(t, LOG_DB.Exec("DELETE FROM relay_attempts").Error)
		}
	}
	resetIselfMoveCache()
}

// ClickHouse covers the log database; the main database remains SQLite.
func TestUsageAnalyticsClickHouseLogDB(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("TEST_CLICKHOUSE_LOG_DSN"))
	if dsn == "" {
		t.Skip("TEST_CLICKHOUSE_LOG_DSN is not configured")
	}
	previousLogDB, previousLogType, previousMaster := LOG_DB, common.LogDatabaseType(), common.IsMasterNode
	common.IsMasterNode = true
	require.NoError(t, InitLogDBWithDSN(dsn))
	require.True(t, common.UsingLogDatabase(common.DatabaseTypeClickHouse))
	t.Cleanup(func() {
		if sqlDB, err := LOG_DB.DB(); err == nil {
			_ = sqlDB.Close()
		}
		LOG_DB = previousLogDB
		common.SetLogDatabaseType(previousLogType)
		common.IsMasterNode = previousMaster
		initCol()
	})

	for name, run := range map[string]func(*testing.T){
		"peak tpm":            TestGetPeakTPMTakesHourlyMaxOfMinuteTotals,
		"availability":        testModelAvailabilityOnLogDB,
		"model health":        TestQueryModelHealthSumsChannelsPerModel,
		"iself usage":         TestGetIselfUsageAnalytics,
		"iself cache tokens":  TestGetIselfUsageAnalyticsCacheTokens,
		"relay log email":     TestRecordRelayLogsListIselfRequestsUnderTheEmailPrefix,
		"iself logs listed":   TestIselfLogsAreListedForTheirApplicant,
		"iself formats merge": TestIselfUsageMergesBothLogFormatsPerApplicant,
		"iself attribution":   TestIselfUsageIsAttributedToTheEmailAccount,
		"iself cached hours":  TestIselfAttributionAcrossCachedAndLiveHours,
		"iself hourly split":  TestIselfHourlyUsageSplitsByPerson,
	} {
		t.Run(name, func(t *testing.T) {
			clearDialectTestLogs(t)
			t.Cleanup(func() { clearDialectTestLogs(t) })
			run(t)
		})
	}
}

func TestUsageAnalyticsMySQL(t *testing.T) {
	runUsageAnalyticsDialectSuite(t, common.DatabaseTypeMySQL, "TEST_MYSQL_DSN", "TEST_MYSQL_LOG_DSN")
}

func TestUsageAnalyticsPostgreSQL(t *testing.T) {
	runUsageAnalyticsDialectSuite(t, common.DatabaseTypePostgreSQL, "TEST_POSTGRES_DSN", "TEST_POSTGRES_LOG_DSN")
}
