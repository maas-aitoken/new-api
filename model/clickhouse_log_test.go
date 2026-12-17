package model

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gormclickhouse "gorm.io/driver/clickhouse"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
	"gorm.io/gorm/utils/tests"
)

func TestIsClickHouseDSN(t *testing.T) {
	cases := []struct {
		dsn  string
		want bool
	}{
		{"clickhouse://default:pass@localhost:9000/logs", true},
		{"tcp://localhost:9000/logs", true},
		{"http://localhost:8123/logs", true},
		{"https://localhost:8443/logs", true},
		{"postgres://root:pass@localhost:5432/db", false},
		{"postgresql://root:pass@localhost:5432/db", false},
		{"root:pass@tcp(localhost:3306)/db", false},
		{"local", false},
		{"", false},
	}
	for _, c := range cases {
		assert.Equalf(t, c.want, isClickHouseDSN(c.dsn), "dsn=%q", c.dsn)
	}
}

func TestNormalizeClickHouseDSN(t *testing.T) {
	// https without secure gets secure=true appended
	normalized := normalizeClickHouseDSN("https://default:pass@localhost:8443/logs")
	assert.Contains(t, normalized, "secure=true")
	assert.True(t, strings.HasPrefix(normalized, "https://"))

	// https that already specifies secure is left untouched
	assert.Equal(t,
		"https://localhost:8443/logs?secure=false",
		normalizeClickHouseDSN("https://localhost:8443/logs?secure=false"),
	)

	// non-https schemes are returned verbatim
	assert.Equal(t, "clickhouse://localhost:9000/logs", normalizeClickHouseDSN("clickhouse://localhost:9000/logs"))
	assert.Equal(t, "tcp://localhost:9000/logs", normalizeClickHouseDSN("tcp://localhost:9000/logs"))
}

func TestChooseDBRejectsClickHouseForMainDatabase(t *testing.T) {
	original, had := os.LookupEnv("SQL_DSN")
	t.Cleanup(func() {
		if had {
			require.NoError(t, os.Setenv("SQL_DSN", original))
		} else {
			require.NoError(t, os.Unsetenv("SQL_DSN"))
		}
	})
	require.NoError(t, os.Setenv("SQL_DSN", "clickhouse://default:pass@localhost:9000/logs"))

	db, dbType, err := chooseDB("SQL_DSN", false)
	require.Error(t, err)
	assert.Nil(t, db)
	assert.Equal(t, common.DatabaseType(""), dbType)
	assert.Contains(t, err.Error(), "does not support ClickHouse")
}

func TestClickHouseMigrationDoesNotChangeTTL(t *testing.T) {
	previousDB := LOG_DB
	t.Cleanup(func() { LOG_DB = previousDB })

	t.Setenv("LOG_SQL_CLICKHOUSE_TTL_DAYS", "7")
	recorder := &migrationSQLRecorder{}
	db, err := gorm.Open(tests.DummyDialector{}, &gorm.Config{DryRun: true, Logger: recorder})
	require.NoError(t, err)
	LOG_DB = db

	require.NoError(t, migrateClickHouseLogDB())
	statements := recorder.schemaMutations()
	require.NotEmpty(t, statements)
	for _, statement := range statements {
		assert.NotContains(t, strings.ToUpper(statement), "TTL")
	}
	allStatements := strings.Join(statements, "\n")
	assert.Contains(t, allStatements, "ADD COLUMN IF NOT EXISTS fast_mode")
	assert.Contains(t, allStatements, "ADD COLUMN IF NOT EXISTS auto_routed")
	assert.Contains(t, allStatements, "ADD COLUMN IF NOT EXISTS iself_email")
	assert.Contains(t, allStatements, "ADD COLUMN IF NOT EXISTS request_params")
}

func TestClickHouseLogCreateTableSQL(t *testing.T) {
	ddl := clickHouseLogCreateTableSQL()
	assert.Contains(t, ddl, "CREATE TABLE IF NOT EXISTS logs")
	assert.Contains(t, ddl, "ENGINE = MergeTree()")
	assert.Contains(t, ddl, "PARTITION BY toYYYYMM(toDateTime(created_at))")
	assert.Contains(t, ddl, "ORDER BY (created_at, request_id)")
	assert.Contains(t, ddl, "fast_mode UInt8 DEFAULT 0")
	assert.Contains(t, ddl, "auto_routed UInt8 DEFAULT 0")
	assert.NotContains(t, ddl, "TTL ")
}

func TestClickHouseLogOrder(t *testing.T) {
	assert.Equal(t, "created_at desc, request_id desc", clickHouseLogOrder(""))
	assert.Equal(t, "logs.created_at desc, logs.request_id desc", clickHouseLogOrder("logs."))
}

func TestBuildLogLikeConditionUsesStandardEscape(t *testing.T) {
	originalLogDatabaseType := common.LogDatabaseType()
	t.Cleanup(func() {
		common.SetLogDatabaseType(originalLogDatabaseType)
	})
	common.SetLogDatabaseType(common.DatabaseTypeSQLite)

	condition, pattern, err := buildLogLikeCondition("logs.model_name", "gpt_4%")

	require.NoError(t, err)
	assert.Equal(t, "logs.model_name LIKE ? ESCAPE '!'", condition)
	assert.Equal(t, "gpt!_4%", pattern)
}

func TestBuildLogLikeConditionUsesClickHouseEscaping(t *testing.T) {
	originalLogDatabaseType := common.LogDatabaseType()
	t.Cleanup(func() {
		common.SetLogDatabaseType(originalLogDatabaseType)
	})
	common.SetLogDatabaseType(common.DatabaseTypeClickHouse)

	condition, pattern, err := buildLogLikeCondition("logs.model_name", `gpt_4\mini%`)

	require.NoError(t, err)
	assert.Equal(t, "logs.model_name LIKE ?", condition)
	assert.Equal(t, `gpt\_4\\mini%`, pattern)
}

func TestEnsureLogRequestId(t *testing.T) {
	empty := &Log{}
	ensureLogRequestId(empty)
	assert.NotEmpty(t, empty.RequestId, "empty request id should be backfilled")

	existing := &Log{RequestId: "fixed-request-id"}
	ensureLogRequestId(existing)
	assert.Equal(t, "fixed-request-id", existing.RequestId, "existing request id must be preserved")

	assert.NotPanics(t, func() { ensureLogRequestId(nil) })
}

// ClickHouse 绕过 AutoMigrate，建表语句靠手工维护；少一列会让整批 INSERT 失败。
func TestClickHouseTelemetryCreateTableSQLCoversEveryColumn(t *testing.T) {
	tests := []struct {
		name   string
		table  string
		entity any
		ddl    func() string
	}{
		{"capability gate events", "capability_gate_events", &CapabilityGateEvent{}, clickHouseCapabilityGateEventCreateTableSQL},
		{"auto route logs", "auto_route_logs", &AutoRouteLog{}, clickHouseAutoRouteLogCreateTableSQL},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parsed, err := schema.Parse(tt.entity, &sync.Map{}, schema.NamingStrategy{})
			require.NoError(t, err)

			ddl := tt.ddl()
			assert.Contains(t, ddl, "CREATE TABLE IF NOT EXISTS "+tt.table)
			assert.NotContains(t, ddl, "TTL ")
			for _, field := range parsed.Fields {
				assert.Regexp(t, "(?m)^\\s*`?"+field.DBName+"`? ", ddl, "column %s is missing from the ClickHouse DDL", field.DBName)
			}
		})
	}
}

func TestAssignDisplayLogIds(t *testing.T) {
	logs := []*Log{{}, {}, {}}

	assignDisplayLogIds(logs, 0)
	assert.Equal(t, []int{1, 2, 3}, []int{logs[0].Id, logs[1].Id, logs[2].Id})

	assignDisplayLogIds(logs, 20)
	assert.Equal(t, []int{21, 22, 23}, []int{logs[0].Id, logs[1].Id, logs[2].Id})

	assert.NotPanics(t, func() { assignDisplayLogIds(nil, 0) })
}

type clickHouseDriverRecorder struct {
	mu      sync.Mutex
	queries []string
}

func newClickHouseRecorderDB(t *testing.T) (*gorm.DB, *clickHouseDriverRecorder) {
	t.Helper()
	rec := &clickHouseDriverRecorder{}
	sqlDB := sql.OpenDB(rec)
	t.Cleanup(func() { _ = sqlDB.Close() })
	db, err := gorm.Open(gormclickhouse.New(gormclickhouse.Config{
		Conn:                       sqlDB,
		SkipInitializeWithVersion:  true,
		DontSupportColumnPrecision: true,
	}), &gorm.Config{})
	require.NoError(t, err)
	return db, rec
}

func (r *clickHouseDriverRecorder) record(query string) {
	r.mu.Lock()
	r.queries = append(r.queries, query)
	r.mu.Unlock()
}

func (r *clickHouseDriverRecorder) reset() {
	r.mu.Lock()
	r.queries = nil
	r.mu.Unlock()
}

func (r *clickHouseDriverRecorder) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.queries))
	copy(out, r.queries)
	return out
}

func (r *clickHouseDriverRecorder) Connect(context.Context) (driver.Conn, error) { return r, nil }
func (r *clickHouseDriverRecorder) Driver() driver.Driver                        { return nil }
func (r *clickHouseDriverRecorder) Close() error                                 { return nil }
func (r *clickHouseDriverRecorder) Begin() (driver.Tx, error)                    { return clickHouseNoopTx{}, nil }

type clickHouseNoopTx struct{}

func (clickHouseNoopTx) Commit() error   { return nil }
func (clickHouseNoopTx) Rollback() error { return nil }

func (r *clickHouseDriverRecorder) Prepare(query string) (driver.Stmt, error) {
	r.record(query)
	return clickHouseNoopStmt{}, nil
}

func (r *clickHouseDriverRecorder) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	r.record(query)
	return driver.RowsAffected(1), nil
}

func (r *clickHouseDriverRecorder) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	lower := strings.ToLower(strings.TrimSpace(query))
	if strings.Contains(lower, "from system.columns") && len(args) >= 2 {
		if table, ok := args[1].Value.(string); ok {
			r.record(query + " /* table=" + table + " */")
		} else {
			r.record(query)
		}
		return &clickHouseSingleValueRows{col: "count", val: int64(1)}, nil
	}
	r.record(query)
	if strings.HasPrefix(lower, "select currentdatabase()") {
		return &clickHouseSingleValueRows{col: "currentDatabase()", val: "ch_maas_log"}, nil
	}
	if strings.HasPrefix(lower, "select count(*) from") {
		return &clickHouseSingleValueRows{col: "count", val: int64(1)}, nil
	}
	return &clickHouseSingleValueRows{col: "id", done: true}, nil
}

type clickHouseNoopStmt struct{}

func (clickHouseNoopStmt) Close() error  { return nil }
func (clickHouseNoopStmt) NumInput() int { return -1 }
func (clickHouseNoopStmt) Exec([]driver.Value) (driver.Result, error) {
	return driver.RowsAffected(1), nil
}
func (clickHouseNoopStmt) Query([]driver.Value) (driver.Rows, error) {
	return &clickHouseSingleValueRows{col: "id", done: true}, nil
}

type clickHouseSingleValueRows struct {
	col  string
	val  driver.Value
	done bool
}

func (r *clickHouseSingleValueRows) Columns() []string { return []string{r.col} }
func (r *clickHouseSingleValueRows) Close() error      { return nil }
func (r *clickHouseSingleValueRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	dest[0] = r.val
	return nil
}

func TestClickHouseRWSplitSkipsDDLAndDeleteCleanup(t *testing.T) {
	previousDB, previousLogType := LOG_DB, common.LogDatabaseType()
	t.Cleanup(func() {
		LOG_DB = previousDB
		common.SetLogDatabaseType(previousLogType)
	})

	db, recorder := newClickHouseRecorderDB(t)
	LOG_DB = db
	common.SetLogDatabaseType(common.DatabaseTypeClickHouse)

	t.Setenv(clickHouseRWSplitEnv, "true")
	require.True(t, clickHouseRWSplitEnabled())

	require.NoError(t, migrateLOGDB())
	assert.Empty(t, recorder.snapshot(), "cluster RW-split mode must not issue single-node ClickHouse DDL")

	count, err := CountOldLog(context.Background(), 1700000000)
	require.NoError(t, err)
	assert.Zero(t, count)
	deleted, err := DeleteOldLogBatch(context.Background(), 1700000000, 100)
	require.NoError(t, err)
	assert.Zero(t, deleted)
	assert.Empty(t, recorder.snapshot(), "cluster RW-split mode must leave expiration to table TTL")

	// Non-ClickHouse log stores ignore LOG_SQL_CLICKHOUSE_RW_SPLIT.
	common.SetLogDatabaseType(common.DatabaseTypeSQLite)
	assert.False(t, clickHouseRWSplitEnabled())

	// Single-node ClickHouse still runs its schema setup.
	common.SetLogDatabaseType(common.DatabaseTypeClickHouse)
	t.Setenv(clickHouseRWSplitEnv, "false")
	require.NoError(t, migrateLOGDB())
	allDDL := strings.Join(recorder.snapshot(), "\n")
	assert.Contains(t, allDDL, "CREATE TABLE IF NOT EXISTS audit_logs")
	assert.Contains(t, allDDL, "CREATE TABLE IF NOT EXISTS logs")
	assert.Contains(t, allDDL, "CREATE TABLE IF NOT EXISTS relay_attempts")
	assert.Contains(t, allDDL, "CREATE TABLE IF NOT EXISTS capability_gate_events")
	assert.Contains(t, allDDL, "CREATE TABLE IF NOT EXISTS auto_route_logs")
}

func TestClickHouseRWSplitTableRouting(t *testing.T) {
	previousLogDB, previousLogType := LOG_DB, common.LogDatabaseType()
	t.Cleanup(func() {
		LOG_DB = previousLogDB
		common.SetLogDatabaseType(previousLogType)
	})

	db, recorder := newClickHouseRecorderDB(t)
	LOG_DB = db
	common.SetLogDatabaseType(common.DatabaseTypeClickHouse)

	// Seed one user with a legacy access token in DB so GetUserAccessTokenStatus reaches LOG_DB.
	legacyToken := strings.Repeat("a", 32)
	user := User{Username: "ck_rw_split_audit_user", Email: "applicant@example.com", Password: "password123", Role: common.RoleCommonUser}
	user.SetAccessToken(legacyToken)
	require.NoError(t, DB.Create(&user).Error)
	t.Cleanup(func() { DB.Unscoped().Delete(&user) })

	autoRouted := true
	cases := []struct {
		name        string
		run         func(t *testing.T)
		singleTable string
		splitTable  string
		forbidSplit string
	}{
		{
			name: "logs write",
			run: func(t *testing.T) {
				require.NoError(t, createLog(&Log{UserId: 1, Type: LogTypeConsume, RequestId: "req-1"}))
			},
			singleTable: "INSERT INTO `logs`",
			splitTable:  "INSERT INTO `buffer_logs`",
			forbidSplit: "INSERT INTO `logs`",
		},
		{
			name: "logs read by token",
			run: func(t *testing.T) {
				_, err := GetLogByTokenId(7)
				require.NoError(t, err)
			},
			singleTable: "FROM `logs`",
			splitTable:  "FROM `view_logs_distri` AS `logs`",
			forbidSplit: "FROM `logs`",
		},
		{
			name: "logs list, user list and streaming export",
			run: func(t *testing.T) {
				filter := LogFilter{
					Type:        LogTypeConsume,
					ModelName:   "gpt-4o",
					StreamError: true,
					Retry:       true,
					AutoRouted:  &autoRouted,
				}
				_, _, err := GetAllLogs(filter, 0, 20)
				require.NoError(t, err)
				_, _, err = GetUserLogs(user.Id, filter, 0, 20)
				require.NoError(t, err)
				require.NoError(t, StreamAllLogs(context.Background(), filter, common.RoleRootUser, func(*Log) error { return nil }))
				require.NoError(t, StreamUserLogs(context.Background(), user.Id, filter, func(*Log) error { return nil }))
			},
			singleTable: "FROM `logs`",
			splitTable:  "FROM `view_logs_distri` AS `logs`",
			forbidSplit: "FROM `logs`",
		},
		{
			name: "logs quota stats and used token sum",
			run: func(t *testing.T) {
				_, err := SumUsedQuota(LogTypeConsume, 100, 200, "gpt-4o", "", 0, false, false, "", 0, "", true, true, &autoRouted, "req-1")
				require.NoError(t, err)
				_ = SumUsedToken(LogTypeConsume, 100, 200, "gpt-4o", "alice", "")
			},
			singleTable: "FROM `logs`",
			splitTable:  "FROM `view_logs_distri` AS `logs`",
			forbidSplit: "FROM `logs`",
		},
		{
			name: "channel health, model health and model availability",
			run: func(t *testing.T) {
				_, err := GetChannelHealthBuckets([]int{1, 2}, 1000)
				require.NoError(t, err)
				_, err = queryModelHealth(1000, 2000)
				require.NoError(t, err)
				_, err = queryModelAvailability(1000, 2000)
				require.NoError(t, err)
			},
			singleTable: "FROM `logs`",
			splitTable:  "FROM `view_logs_distri` AS `logs`",
			forbidSplit: "FROM `logs`",
		},
		{
			name: "iself analytics, peak TPM and supplier monitoring",
			run: func(t *testing.T) {
				_, err := GetIselfUsageAnalytics(IselfUsageParams{Start: 1000, End: 2000, UserID: user.Id})
				require.NoError(t, err)
				_, err = GetPeakTPM(PeakTPMParams{Start: 1000, End: 2000, UserID: user.Id, ModelName: "gpt-4o"})
				require.NoError(t, err)
				start := time.Unix(1000, 0)
				_, err = QuerySupplierMonitoring([]int{1}, "24h", start, start.Add(time.Hour))
				require.NoError(t, err)
			},
			singleTable: "FROM `logs`",
			splitTable:  "FROM `view_logs_distri` AS `logs`",
			forbidSplit: "FROM `logs`",
		},
		{
			name: "relay_attempts write",
			run: func(t *testing.T) {
				require.NoError(t, BatchInsertRelayAttempts([]*RelayAttempt{{RequestId: "req-1", ChannelId: 1}}))
			},
			singleTable: "INSERT INTO `relay_attempts`",
			splitTable:  "INSERT INTO `buffer_relay_attempts`",
			forbidSplit: "INSERT INTO `relay_attempts`",
		},
		{
			name: "capability_gate_events write keeps local table",
			run: func(t *testing.T) {
				require.NoError(t, BatchInsertCapabilityGateEvents([]*CapabilityGateEvent{{RequestId: "req-1", Action: CapabilityGateEventRejected}}))
			},
			singleTable: "INSERT INTO `capability_gate_events`",
			splitTable:  "INSERT INTO `capability_gate_events`",
			forbidSplit: "buffer_capability_gate_events",
		},
		{
			name: "capability_gate_events read",
			run: func(t *testing.T) {
				_, _, err := GetCapabilityGateEvents(CapabilityGateEventQuery{Model: "gpt-4o", Action: CapabilityGateEventRejected, RequestId: "req-1", UserId: 3})
				require.NoError(t, err)
			},
			singleTable: "FROM `capability_gate_events`",
			splitTable:  "FROM `view_capability_gate_events_distri`",
			forbidSplit: "FROM `capability_gate_events`",
		},
		{
			name: "auto_route_logs write keeps local table",
			run: func(t *testing.T) {
				require.NoError(t, BatchInsertAutoRouteLogs([]*AutoRouteLog{{RequestId: "req-1", Outcome: AutoRouteOutcomeRouted, Detail: "{}"}}))
			},
			singleTable: "INSERT INTO `auto_route_logs`",
			splitTable:  "INSERT INTO `auto_route_logs`",
			forbidSplit: "buffer_auto_route_logs",
		},
		{
			name: "auto_route_logs list and detail read",
			run: func(t *testing.T) {
				_, _, err := GetAutoRouteLogs(AutoRouteLogQuery{UserId: 2, Model: "gpt-4o", RequestParams: "exp-1"})
				require.NoError(t, err)
				_, _, err = GetAutoRouteLogByRequestId("req-1")
				require.NoError(t, err)
			},
			singleTable: "FROM `auto_route_logs`",
			splitTable:  "FROM `view_auto_route_logs_distri`",
			forbidSplit: "FROM `auto_route_logs`",
		},
		{
			name: "audit_logs write keeps local table",
			run: func(t *testing.T) {
				RecordAuditLog(nil, AuditLog{UserId: user.Id, Username: user.Username, ActorRole: common.RoleCommonUser, Category: AuditCategorySecurity, RequestId: "req-audit"})
			},
			singleTable: "INSERT INTO `audit_logs`",
			splitTable:  "INSERT INTO `audit_logs`",
			forbidSplit: "buffer_audit_logs",
		},
		{
			name: "audit_logs list and legacy token status read",
			run: func(t *testing.T) {
				_, _, err := GetAuditLogs(AuditLogFilter{UserId: user.Id, RequestId: "req-audit"}, 0, 20, common.RoleRootUser)
				require.NoError(t, err)
				_, err = GetUserAccessTokenStatus(user.Id)
				require.NoError(t, err)
			},
			singleTable: "FROM `audit_logs`",
			splitTable:  "FROM `view_audit_logs_distri`",
			forbidSplit: "FROM `audit_logs`",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(clickHouseRWSplitEnv, "false")
			recorder.reset()
			tc.run(t)
			singleQueries := recorder.snapshot()
			require.NotEmpty(t, singleQueries)
			for _, stmt := range singleQueries {
				trimmed := strings.ToLower(strings.TrimSpace(stmt))
				if strings.HasPrefix(trimmed, "select currentdatabase()") {
					continue
				}
				if strings.Contains(trimmed, "from system.columns") {
					assert.Contains(t, stmt, "/* table=logs */")
					continue
				}
				assert.Contains(t, stmt, tc.singleTable)
			}

			t.Setenv(clickHouseRWSplitEnv, "true")
			recorder.reset()
			tc.run(t)
			splitQueries := recorder.snapshot()
			require.NotEmpty(t, splitQueries)
			for _, stmt := range splitQueries {
				trimmed := strings.ToLower(strings.TrimSpace(stmt))
				if strings.HasPrefix(trimmed, "select currentdatabase()") {
					continue
				}
				if strings.Contains(trimmed, "from system.columns") {
					assert.Contains(t, stmt, "/* table=view_logs_distri */")
					continue
				}
				assert.Contains(t, stmt, tc.splitTable)
				if tc.forbidSplit != "" {
					assert.NotContains(t, stmt, tc.forbidSplit)
				}
			}
		})
	}
}

// ClickHouse refuses a plain IN whose outer query and subquery both read the distributed view.
func TestClickHouseRWSplitAvailabilityUsesGlobalIn(t *testing.T) {
	previousLogDB, previousLogType := LOG_DB, common.LogDatabaseType()
	t.Cleanup(func() {
		LOG_DB = previousLogDB
		common.SetLogDatabaseType(previousLogType)
	})
	db, recorder := newClickHouseRecorderDB(t)
	LOG_DB = db
	common.SetLogDatabaseType(common.DatabaseTypeClickHouse)

	for _, tt := range []struct {
		split, global bool
	}{{false, false}, {true, true}} {
		t.Setenv(clickHouseRWSplitEnv, strconv.FormatBool(tt.split))
		recorder.reset()
		_, err := queryModelAvailability(1000, 2000)
		require.NoError(t, err)
		subqueries := 0
		for _, stmt := range recorder.snapshot() {
			if strings.Contains(stmt, "NOT IN (SELECT") {
				subqueries++
				assert.Equal(t, tt.global, strings.Contains(stmt, "GLOBAL NOT IN"), "split=%v: %s", tt.split, stmt)
			}
		}
		assert.Equal(t, 1, subqueries, "split=%v", tt.split)
	}
}
