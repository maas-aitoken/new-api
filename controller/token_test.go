package controller

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/autorouter_setting"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

type tokenAPIResponse struct {
	Success bool            `json:"success"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

type tokenPageResponse struct {
	Total int                 `json:"total"`
	Items []tokenResponseItem `json:"items"`
}

type tokenResponseItem struct {
	ID     int    `json:"id"`
	Name   string `json:"name"`
	Key    string `json:"key"`
	Status int    `json:"status"`
}

type tokenKeyResponse struct {
	Key string `json:"key"`
}

type sqliteColumnInfo struct {
	Name string `gorm:"column:name"`
	Type string `gorm:"column:type"`
}

type legacyToken struct {
	Id                 int    `gorm:"primaryKey"`
	UserId             int    `gorm:"index"`
	Key                string `gorm:"column:key;type:char(48);uniqueIndex"`
	Status             int    `gorm:"default:1"`
	Name               string `gorm:"index"`
	CreatedTime        int64  `gorm:"bigint"`
	AccessedTime       int64  `gorm:"bigint"`
	ExpiredTime        int64  `gorm:"bigint;default:-1"`
	RemainQuota        int    `gorm:"default:0"`
	UnlimitedQuota     bool
	ModelLimitsEnabled bool
	ModelLimits        string  `gorm:"type:text"`
	AllowIps           *string `gorm:"default:''"`
	UsedQuota          int     `gorm:"default:0"`
	Group              string  `gorm:"column:group;default:''"`
	CrossGroupRetry    bool
	DeletedAt          gorm.DeletedAt `gorm:"index"`
}

func (legacyToken) TableName() string {
	return "tokens"
}

func openTokenControllerTestDB(t *testing.T) *gorm.DB {
	t.Helper()

	gin.SetMode(gin.TestMode)
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	common.RedisEnabled = false

	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite db: %v", err)
	}
	model.DB = db
	model.LOG_DB = db

	t.Cleanup(func() {
		sqlDB, err := db.DB()
		if err == nil {
			_ = sqlDB.Close()
		}
	})

	return db
}

func migrateTokenControllerTestDB(t *testing.T, db *gorm.DB) {
	t.Helper()

	if err := db.AutoMigrate(&model.Token{}); err != nil {
		t.Fatalf("failed to migrate token table: %v", err)
	}
}

func setupTokenControllerTestDB(t *testing.T) *gorm.DB {
	t.Helper()

	db := openTokenControllerTestDB(t)
	migrateTokenControllerTestDB(t, db)
	return db
}

func openTokenControllerExternalDB(t *testing.T, dialect string, dsn string) (*gorm.DB, *bool) {
	t.Helper()

	gin.SetMode(gin.TestMode)
	common.RedisEnabled = false

	var (
		db     *gorm.DB
		dbType common.DatabaseType
		err    error
	)
	switch dialect {
	case "mysql":
		dbType = common.DatabaseTypeMySQL
		db, err = gorm.Open(mysql.Open(dsn), &gorm.Config{})
	case "postgres":
		dbType = common.DatabaseTypePostgreSQL
		db, err = gorm.Open(postgres.Open(dsn), &gorm.Config{})
	default:
		t.Fatalf("unsupported dialect %q", dialect)
	}
	common.SetDatabaseTypes(dbType, dbType)
	if err != nil {
		t.Fatalf("failed to open %s db: %v", dialect, err)
	}

	model.DB = db
	model.LOG_DB = db

	if db.Migrator().HasTable("tokens") {
		t.Skipf("refusing to run %s migration compatibility test against external database because tokens table already exists", dialect)
	}

	managedTokensTable := new(bool)

	t.Cleanup(func() {
		if *managedTokensTable && db.Migrator().HasTable("tokens") {
			_ = db.Migrator().DropTable("tokens")
		}
		sqlDB, err := db.DB()
		if err == nil {
			_ = sqlDB.Close()
		}
	})

	return db, managedTokensTable
}

func seedToken(t *testing.T, db *gorm.DB, userID int, name string, rawKey string) *model.Token {
	t.Helper()

	token := &model.Token{
		UserId:         userID,
		Name:           name,
		Key:            rawKey,
		Status:         common.TokenStatusEnabled,
		CreatedTime:    1,
		AccessedTime:   1,
		ExpiredTime:    -1,
		RemainQuota:    100,
		UnlimitedQuota: true,
		Group:          "default",
	}
	if err := db.Create(token).Error; err != nil {
		t.Fatalf("failed to create token: %v", err)
	}
	return token
}

func newAuthenticatedContext(t *testing.T, method string, target string, body any, userID int) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()

	var requestBody *bytes.Reader
	if body != nil {
		payload, err := common.Marshal(body)
		if err != nil {
			t.Fatalf("failed to marshal request body: %v", err)
		}
		requestBody = bytes.NewReader(payload)
	} else {
		requestBody = bytes.NewReader(nil)
	}

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(method, target, requestBody)
	if body != nil {
		ctx.Request.Header.Set("Content-Type", "application/json")
	}
	ctx.Set("id", userID)
	return ctx, recorder
}

func decodeAPIResponse(t *testing.T, recorder *httptest.ResponseRecorder) tokenAPIResponse {
	t.Helper()

	var response tokenAPIResponse
	if err := common.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("failed to decode api response: %v", err)
	}
	return response
}

func getSQLiteColumnType(t *testing.T, db *gorm.DB, tableName string, columnName string) string {
	t.Helper()

	var columns []sqliteColumnInfo
	if err := db.Raw("PRAGMA table_info(" + tableName + ")").Scan(&columns).Error; err != nil {
		t.Fatalf("failed to inspect %s schema: %v", tableName, err)
	}

	for _, column := range columns {
		if column.Name == columnName {
			return strings.ToLower(column.Type)
		}
	}

	t.Fatalf("column %s not found in %s schema", columnName, tableName)
	return ""
}

func getTokenKeyColumnType(t *testing.T, db *gorm.DB, dialect string) string {
	t.Helper()

	switch dialect {
	case "sqlite":
		return getSQLiteColumnType(t, db, "tokens", "key")
	case "mysql":
		var columnType string
		if err := db.Raw(`SELECT COLUMN_TYPE FROM information_schema.columns
			WHERE table_schema = DATABASE() AND table_name = ? AND column_name = ?`,
			"tokens", "key").Scan(&columnType).Error; err != nil {
			t.Fatalf("failed to inspect mysql token key column: %v", err)
		}
		return strings.ToLower(columnType)
	case "postgres":
		var dataType string
		var maxLength sql.NullInt64
		if err := db.Raw(`SELECT data_type, character_maximum_length
			FROM information_schema.columns
			WHERE table_schema = current_schema() AND table_name = ? AND column_name = ?`,
			"tokens", "key").Row().Scan(&dataType, &maxLength); err != nil {
			t.Fatalf("failed to inspect postgres token key column: %v", err)
		}
		switch strings.ToLower(dataType) {
		case "character varying":
			return fmt.Sprintf("varchar(%d)", maxLength.Int64)
		case "character":
			return fmt.Sprintf("char(%d)", maxLength.Int64)
		default:
			if maxLength.Valid {
				return fmt.Sprintf("%s(%d)", strings.ToLower(dataType), maxLength.Int64)
			}
			return strings.ToLower(dataType)
		}
	default:
		t.Fatalf("unsupported dialect %q", dialect)
		return ""
	}
}

func getTokenAutoGroupsColumnType(t *testing.T, db *gorm.DB, dialect string) string {
	t.Helper()

	switch dialect {
	case "sqlite":
		return getSQLiteColumnType(t, db, "tokens", "auto_groups")
	case "mysql":
		var columnType string
		if err := db.Raw(`SELECT DATA_TYPE FROM information_schema.columns
			WHERE table_schema = DATABASE() AND table_name = ? AND column_name = ?`,
			"tokens", "auto_groups").Scan(&columnType).Error; err != nil {
			t.Fatalf("failed to inspect mysql token auto_groups column: %v", err)
		}
		return strings.ToLower(columnType)
	case "postgres":
		var dataType string
		if err := db.Raw(`SELECT data_type FROM information_schema.columns
			WHERE table_schema = current_schema() AND table_name = ? AND column_name = ?`,
			"tokens", "auto_groups").Scan(&dataType).Error; err != nil {
			t.Fatalf("failed to inspect postgres token auto_groups column: %v", err)
		}
		return strings.ToLower(dataType)
	default:
		t.Fatalf("unsupported dialect %q", dialect)
		return ""
	}
}

func runTokenMigrationCompatibilityTest(t *testing.T, db *gorm.DB, dialect string, managedTokensTable *bool) {
	t.Helper()

	legacyKey := strings.Repeat("a", 48)
	longKey := strings.Repeat("b", 64)

	if err := db.AutoMigrate(&legacyToken{}); err != nil {
		t.Fatalf("failed to create legacy token schema: %v", err)
	}
	if managedTokensTable != nil {
		*managedTokensTable = true
	}
	if err := db.Create(&legacyToken{
		UserId:             7,
		Key:                legacyKey,
		Status:             common.TokenStatusEnabled,
		Name:               "legacy-token",
		CreatedTime:        1,
		AccessedTime:       1,
		ExpiredTime:        -1,
		RemainQuota:        100,
		UnlimitedQuota:     true,
		ModelLimitsEnabled: false,
		ModelLimits:        "",
		AllowIps:           common.GetPointer(""),
		UsedQuota:          0,
		Group:              "default",
		CrossGroupRetry:    false,
	}).Error; err != nil {
		t.Fatalf("failed to seed legacy token row: %v", err)
	}

	if got := getTokenKeyColumnType(t, db, dialect); got != "char(48)" {
		t.Fatalf("expected legacy key column type char(48), got %q", got)
	}

	migrateTokenControllerTestDB(t, db)

	if got := getTokenKeyColumnType(t, db, dialect); got != "varchar(128)" {
		t.Fatalf("expected migrated key column type varchar(128), got %q", got)
	}
	if !db.Migrator().HasColumn(&model.Token{}, "auto_groups") {
		t.Fatal("expected migration to add auto_groups column")
	}
	if got := getTokenAutoGroupsColumnType(t, db, dialect); got != "text" {
		t.Fatalf("expected migrated auto_groups column type text, got %q", got)
	}

	var migratedToken model.Token
	if err := db.First(&migratedToken, "name = ?", "legacy-token").Error; err != nil {
		t.Fatalf("failed to load migrated token row: %v", err)
	}
	if migratedToken.Key != legacyKey {
		t.Fatalf("expected migrated token key %q, got %q", legacyKey, migratedToken.Key)
	}
	if migratedToken.Name != "legacy-token" {
		t.Fatalf("expected migrated token name to be preserved, got %q", migratedToken.Name)
	}
	if migratedToken.AutoGroups != "" {
		t.Fatalf("expected legacy token to inherit global Auto groups, got %q", migratedToken.AutoGroups)
	}
	require.True(t, db.Migrator().HasColumn(&model.Token{}, "allow_user_quota_query"))
	assert.False(t, migratedToken.AllowUserQuotaQuery, "tokens created before the upgrade keep user quota queries off")
	require.True(t, db.Migrator().HasColumn(&model.Token{}, "auto_preference"))
	assert.Empty(t, migratedToken.AutoPreference, "tokens created before the upgrade follow the platform default preference")
	require.True(t, db.Migrator().HasColumn(&model.Token{}, "routing_mode"))
	assert.Empty(t, migratedToken.RoutingMode, "tokens created before the upgrade keep calling the models they could call, they are not moved to smart routing")
	assert.False(t, migratedToken.UsesSmartRouting())
	assert.Equal(t, common.TokenSceneOffice, migratedToken.Scene)

	inserted := model.Token{
		UserId:             8,
		Name:               "long-token",
		Key:                longKey,
		Status:             common.TokenStatusEnabled,
		CreatedTime:        1,
		AccessedTime:       1,
		ExpiredTime:        -1,
		RemainQuota:        200,
		UnlimitedQuota:     true,
		ModelLimitsEnabled: false,
		ModelLimits:        "",
		AllowIps:           common.GetPointer(""),
		UsedQuota:          0,
		Group:              "default",
		CrossGroupRetry:    false,
	}
	if err := db.Create(&inserted).Error; err != nil {
		t.Fatalf("failed to insert long token after migration: %v", err)
	}

	var fetched model.Token
	if err := db.First(&fetched, "id = ?", inserted.Id).Error; err != nil {
		t.Fatalf("failed to fetch long token after migration: %v", err)
	}
	if fetched.Key != longKey {
		t.Fatalf("expected long token key %q, got %q", longKey, fetched.Key)
	}
}

func TestTokenAutoMigrateUsesVarchar128KeyColumn(t *testing.T) {
	db := setupTokenControllerTestDB(t)

	if got := getTokenKeyColumnType(t, db, "sqlite"); got != "varchar(128)" {
		t.Fatalf("expected key column type varchar(128), got %q", got)
	}
	if got := getSQLiteColumnType(t, db, "tokens", "auto_groups"); got != "text" {
		t.Fatalf("expected auto_groups column type text, got %q", got)
	}
}

func TestTokenMigrationFromChar48ToVarchar128(t *testing.T) {
	db := openTokenControllerTestDB(t)
	runTokenMigrationCompatibilityTest(t, db, "sqlite", nil)
}

// 测试环境（dev 镜像）的库里 routing_mode 列已经建好，默认值是当时的 'smart'。升级后已有行原样保留，
// 但默认值要改成空：新建令牌不传 routing_mode 时 GORM 不写这一列、取数据库默认值，默认值留着 'smart'
// 的话，旧控制台和脚本建的令牌都会变成智能路由。SQLite 上改默认值是整表重建，唯一索引要留下来，
// 再迁移一次也不能再改表。
func TestTokenRoutingModeDefaultMovesOffSmartOnUpgrade(t *testing.T) {
	db := openTokenControllerTestDB(t)
	// 只有 routing_mode 的默认值与现在的 model.Token 不同；缺的列迁移时直接加。
	type devToken struct {
		Id          int            `gorm:"primaryKey"`
		UserId      int            `gorm:"index"`
		Key         string         `gorm:"column:key;type:varchar(128);uniqueIndex"`
		Status      int            `gorm:"default:1"`
		Name        string         `gorm:"index"`
		ExpiredTime int64          `gorm:"default:-1"`
		Scene       string         `gorm:"type:varchar(16);default:'office'"`
		RoutingMode string         `gorm:"type:varchar(16);default:'smart'"`
		DeletedAt   gorm.DeletedAt `gorm:"index"`
	}
	require.NoError(t, db.Table("tokens").AutoMigrate(&devToken{}))
	require.NoError(t, db.Table("tokens").Create(&devToken{
		UserId: 7, Key: "dev-row-key", Status: common.TokenStatusEnabled, Name: "dev-row", ExpiredTime: -1,
	}).Error)

	migrateTokenControllerTestDB(t, db)

	var existing model.Token
	require.NoError(t, db.First(&existing, "name = ?", "dev-row").Error)
	assert.Equal(t, common.TokenRoutingModeSmart, existing.RoutingMode, "existing rows keep what they hold")

	fresh := model.Token{UserId: 7, Key: "fresh-token-key", Name: "fresh", Status: common.TokenStatusEnabled, ExpiredTime: -1}
	require.NoError(t, db.Create(&fresh).Error)
	var reloaded model.Token
	require.NoError(t, db.First(&reloaded, fresh.Id).Error)
	assert.Empty(t, reloaded.RoutingMode, "a token created without a routing mode is locked to its models")
	assert.Error(t, db.Create(&model.Token{UserId: 8, Key: "fresh-token-key", Name: "duplicate"}).Error, "keys stay unique after the rebuild")

	var before, after int
	require.NoError(t, db.Raw("PRAGMA schema_version").Scan(&before).Error)
	migrateTokenControllerTestDB(t, db)
	require.NoError(t, db.Raw("PRAGMA schema_version").Scan(&after).Error)
	assert.Equal(t, before, after, "a second migration must not alter the table again")
}

func TestTokenMigrationFromChar48ToVarchar128MySQL(t *testing.T) {
	dsn := os.Getenv("TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("set TEST_MYSQL_DSN to run mysql migration compatibility test")
	}

	db, managedTokensTable := openTokenControllerExternalDB(t, "mysql", dsn)
	runTokenMigrationCompatibilityTest(t, db, "mysql", managedTokensTable)
}

func TestTokenMigrationFromChar48ToVarchar128Postgres(t *testing.T) {
	dsn := os.Getenv("TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set TEST_POSTGRES_DSN to run postgres migration compatibility test")
	}

	db, managedTokensTable := openTokenControllerExternalDB(t, "postgres", dsn)
	runTokenMigrationCompatibilityTest(t, db, "postgres", managedTokensTable)
}

func TestGetAllTokensMasksKeyInResponse(t *testing.T) {
	db := setupTokenControllerTestDB(t)
	token := seedToken(t, db, 1, "list-token", "abcd1234efgh5678")
	seedToken(t, db, 2, "other-user-token", "zzzz1234yyyy5678")

	ctx, recorder := newAuthenticatedContext(t, http.MethodGet, "/api/token/?p=1&size=10", nil, 1)
	GetAllTokens(ctx)

	response := decodeAPIResponse(t, recorder)
	if !response.Success {
		t.Fatalf("expected success response, got message: %s", response.Message)
	}

	var page tokenPageResponse
	if err := common.Unmarshal(response.Data, &page); err != nil {
		t.Fatalf("failed to decode token page response: %v", err)
	}
	if len(page.Items) != 1 {
		t.Fatalf("expected exactly one token, got %d", len(page.Items))
	}
	if page.Items[0].Key != token.GetMaskedKey() {
		t.Fatalf("expected masked key %q, got %q", token.GetMaskedKey(), page.Items[0].Key)
	}
	if strings.Contains(recorder.Body.String(), token.Key) {
		t.Fatalf("list response leaked raw token key: %s", recorder.Body.String())
	}
}

func TestSearchTokensMasksKeyInResponse(t *testing.T) {
	db := setupTokenControllerTestDB(t)
	token := seedToken(t, db, 1, "searchable-token", "ijkl1234mnop5678")

	ctx, recorder := newAuthenticatedContext(t, http.MethodGet, "/api/token/search?keyword=searchable-token&p=1&size=10", nil, 1)
	SearchTokens(ctx)

	response := decodeAPIResponse(t, recorder)
	if !response.Success {
		t.Fatalf("expected success response, got message: %s", response.Message)
	}

	var page tokenPageResponse
	if err := common.Unmarshal(response.Data, &page); err != nil {
		t.Fatalf("failed to decode search response: %v", err)
	}
	if len(page.Items) != 1 {
		t.Fatalf("expected exactly one search result, got %d", len(page.Items))
	}
	if page.Items[0].Key != token.GetMaskedKey() {
		t.Fatalf("expected masked search key %q, got %q", token.GetMaskedKey(), page.Items[0].Key)
	}
	if strings.Contains(recorder.Body.String(), token.Key) {
		t.Fatalf("search response leaked raw token key: %s", recorder.Body.String())
	}
}

func TestGetTokenMasksKeyInResponse(t *testing.T) {
	db := setupTokenControllerTestDB(t)
	token := seedToken(t, db, 1, "detail-token", "qrst1234uvwx5678")

	ctx, recorder := newAuthenticatedContext(t, http.MethodGet, "/api/token/"+strconv.Itoa(token.Id), nil, 1)
	ctx.Params = gin.Params{{Key: "id", Value: strconv.Itoa(token.Id)}}
	GetToken(ctx)

	response := decodeAPIResponse(t, recorder)
	if !response.Success {
		t.Fatalf("expected success response, got message: %s", response.Message)
	}

	var detail tokenResponseItem
	if err := common.Unmarshal(response.Data, &detail); err != nil {
		t.Fatalf("failed to decode token detail response: %v", err)
	}
	if detail.Key != token.GetMaskedKey() {
		t.Fatalf("expected masked detail key %q, got %q", token.GetMaskedKey(), detail.Key)
	}
	if strings.Contains(recorder.Body.String(), token.Key) {
		t.Fatalf("detail response leaked raw token key: %s", recorder.Body.String())
	}
}

func TestUpdateTokenMasksKeyInResponse(t *testing.T) {
	db := setupTokenControllerTestDB(t)
	token := seedToken(t, db, 1, "editable-token", "yzab1234cdef5678")

	body := map[string]any{
		"id":                   token.Id,
		"name":                 "updated-token",
		"expired_time":         -1,
		"remain_quota":         100,
		"unlimited_quota":      true,
		"model_limits_enabled": false,
		"model_limits":         "",
		"group":                "default",
		"cross_group_retry":    false,
	}

	ctx, recorder := newAuthenticatedContext(t, http.MethodPut, "/api/token/", body, 1)
	UpdateToken(ctx)

	response := decodeAPIResponse(t, recorder)
	if !response.Success {
		t.Fatalf("expected success response, got message: %s", response.Message)
	}

	var detail tokenResponseItem
	if err := common.Unmarshal(response.Data, &detail); err != nil {
		t.Fatalf("failed to decode token update response: %v", err)
	}
	if detail.Key != token.GetMaskedKey() {
		t.Fatalf("expected masked update key %q, got %q", token.GetMaskedKey(), detail.Key)
	}
	if strings.Contains(recorder.Body.String(), token.Key) {
		t.Fatalf("update response leaked raw token key: %s", recorder.Body.String())
	}
}

// user_rpm is the ceiling a key's owner sets for themselves, independent of the
// admin-only rpm column. Three things have to hold: a client that does not know
// the field cannot clear it (hence the pointer in tokenRequest), the owner can
// set it back to 0 (hence the single-column write, since Update()'s Select list
// skips zero values), and -1 stays an administrator's privilege.
func TestUpdateTokenAppliesTheOwnersOwnRateLimit(t *testing.T) {
	db := setupTokenControllerTestDB(t)
	token := seedToken(t, db, 1, "self-limited-token", "selfrpm1234token567")

	updateBody := func(extra map[string]any) map[string]any {
		body := map[string]any{
			"id":                   token.Id,
			"name":                 "self-limited-token",
			"expired_time":         -1,
			"unlimited_quota":      true,
			"model_limits_enabled": false,
			"model_limits":         "",
			"group":                "default",
			"cross_group_retry":    false,
		}
		maps.Copy(body, extra)
		return body
	}
	update := func(extra map[string]any) tokenAPIResponse {
		ctx, recorder := newAuthenticatedContext(t, http.MethodPut, "/api/token/", updateBody(extra), 1)
		UpdateToken(ctx)
		return decodeAPIResponse(t, recorder)
	}
	stored := func() (int, int) {
		var row model.Token
		require.NoError(t, db.First(&row, token.Id).Error)
		return row.UserRPM, row.UserTPM
	}
	assertStored := func(wantRPM, wantTPM int, msg string) {
		t.Helper()
		gotRPM, gotTPM := stored()
		assert.Equal(t, wantRPM, gotRPM, "user_rpm: "+msg)
		assert.Equal(t, wantTPM, gotTPM, "user_tpm: "+msg)
	}

	require.True(t, update(map[string]any{"user_rpm": 30, "user_tpm": 50000}).Success)
	assertStored(30, 50000, "both ceilings are stored")

	require.True(t, update(nil).Success)
	assertStored(30, 50000, "a request without the fields must keep both ceilings")

	require.True(t, update(map[string]any{"user_tpm": 0}).Success)
	assertStored(30, 0, "an explicit 0 clears only the field it names")

	require.True(t, update(map[string]any{"user_rpm": 0}).Success)
	assertStored(0, 0, "an explicit 0 must clear the ceiling")

	require.True(t, update(map[string]any{"user_rpm": 45, "user_tpm": 8000}).Success)
	for _, field := range []string{"user_rpm", "user_tpm"} {
		rejected := update(map[string]any{field: -1})
		assert.False(t, rejected.Success, "%s: -1 means unlimited and is the administrator's to set", field)
	}
	assertStored(45, 8000, "a refused request must not touch either stored ceiling")
}

// The owner sets the daily spend alert on the API keys page and an administrator
// then adjusts it from the key list, so the value the owner saved has to come back
// in the admin list response. A column missing from a write's Select or from the
// list response makes the admin form open blank and silently reset the threshold.
func TestOwnerDailySpendAlertIsReadableByTheAdminList(t *testing.T) {
	db := setupTokenControllerTestDB(t)
	token := seedToken(t, db, 1, "alerting-token", "dailyalert1234token5")

	// 拥有者在「API 密钥」页保存阈值。
	ctx, recorder := newAuthenticatedContext(t, http.MethodPut, "/api/token/", map[string]any{
		"id": token.Id, "name": "alerting-token", "expired_time": -1, "unlimited_quota": true,
		"model_limits_enabled": false, "model_limits": "", "group": "default", "cross_group_retry": false,
		"daily_spend_alert": 2500000,
	}, 1)
	UpdateToken(ctx)
	require.True(t, decodeAPIResponse(t, recorder).Success)

	var row model.Token
	require.NoError(t, db.First(&row, token.Id).Error)
	require.Equal(t, 2500000, row.DailySpendAlert, "owner's save must reach the column")

	// 管理员页读的是这个列表接口。
	listCtx, listRecorder := newAuthenticatedContext(t, http.MethodGet, "/api/token/admin?p=1&size=10", nil, 1)
	AdminListTokens(listCtx)
	require.Equal(t, http.StatusOK, listRecorder.Code)
	assert.Contains(t, listRecorder.Body.String(), "\"daily_spend_alert\":2500000",
		"the admin list must carry the threshold, or the admin form opens blank")
}

// An administrator provisioning a key edits the owner's own ceilings and the
// daily spend alert in the same form, so the admin config request has to carry
// all three. Leaving one out of the request struct or out of AdminUpdateConfig's
// Select makes the console accept the edit, report success and silently drop the
// value, which is why each one is asserted as stored here rather than returned.
func TestAdminUpdateTokenConfigStoresOwnerCeilingsAndDailyAlert(t *testing.T) {
	db := setupTokenControllerTestDB(t)
	token := seedToken(t, db, 1, "admin-configured-token", "adminconfig1234token")

	update := func(body map[string]any) tokenAPIResponse {
		ctx, recorder := newAuthenticatedContext(t, http.MethodPut, "/api/token/admin/1", body, 1)
		ctx.Params = gin.Params{{Key: "id", Value: strconv.Itoa(token.Id)}}
		AdminUpdateTokenConfig(ctx)
		return decodeAPIResponse(t, recorder)
	}
	assertStored := func(wantRPM, wantTPM, wantAlert int, msg string) {
		t.Helper()
		var row model.Token
		require.NoError(t, db.First(&row, token.Id).Error)
		assert.Equal(t, wantRPM, row.UserRPM, "user_rpm: "+msg)
		assert.Equal(t, wantTPM, row.UserTPM, "user_tpm: "+msg)
		assert.Equal(t, wantAlert, row.DailySpendAlert, "daily_spend_alert: "+msg)
	}

	require.True(t, update(map[string]any{"user_rpm": 30, "user_tpm": 50000, "daily_spend_alert": 2500000}).Success)
	assertStored(30, 50000, 2500000, "an administrator may set all three for the owner")

	require.True(t, update(map[string]any{"name": "renamed"}).Success)
	assertStored(30, 50000, 2500000, "a request without the fields must keep them")

	// 0 清除/跟默认、-1 关闭提醒，都是零值或负值，只有显式 Select 才落得了库。
	require.True(t, update(map[string]any{"user_rpm": 0, "user_tpm": 0, "daily_spend_alert": -1}).Success)
	assertStored(0, 0, -1, "clearing the ceilings and turning the alert off must persist")

	require.True(t, update(map[string]any{"user_rpm": 45, "user_tpm": 8000, "daily_spend_alert": 700}).Success)
	for _, field := range []string{"user_rpm", "user_tpm"} {
		rejected := update(map[string]any{field: -1})
		assert.False(t, rejected.Success, "%s: negative is not a ceiling the owner can have", field)
	}
	assert.False(t, update(map[string]any{"daily_spend_alert": -2}).Success, "-2 is not a valid alert state")
	assertStored(45, 8000, 700, "a refused request must not touch any of the three")
}

// The three quota modes are mutually exclusive and share three columns, so every
// switch has to clear the two columns it no longer owns. A leftover remain_quota
// would keep charging a monthly key against a stale one-time balance, and a
// leftover monthly_quota_limit would keep refusing a key switched back to
// unlimited. This is what UpdateQuotaLimit's explicit Select protects.
func TestAdminUpdateTokenQuotaLimitKeepsTheThreeModesExclusive(t *testing.T) {
	db := setupTokenControllerTestDB(t)
	token := seedToken(t, db, 1, "quota-limited-token", "quotalimit1234token5")

	setLimit := func(body map[string]any) tokenAPIResponse {
		ctx, recorder := newAuthenticatedContext(t, http.MethodPatch, "/api/token/admin/1/quota-limit", body, 1)
		ctx.Params = gin.Params{{Key: "id", Value: strconv.Itoa(token.Id)}}
		AdminUpdateTokenQuotaLimit(ctx)
		return decodeAPIResponse(t, recorder)
	}
	assertStored := func(wantUnlimited bool, wantRemain int, wantMonthly int, msg string) {
		t.Helper()
		var row model.Token
		require.NoError(t, db.First(&row, token.Id).Error)
		assert.Equal(t, wantUnlimited, row.UnlimitedQuota, "unlimited_quota: "+msg)
		assert.Equal(t, wantRemain, row.RemainQuota, "remain_quota: "+msg)
		assert.Equal(t, wantMonthly, row.MonthlyQuotaLimit, "monthly_quota_limit: "+msg)
	}

	require.True(t, setLimit(map[string]any{"mode": "monthly", "amount": 500000}).Success)
	assertStored(true, 0, 500000, "a monthly cap leaves the one-time balance gate open")

	require.True(t, setLimit(map[string]any{"mode": "onetime", "amount": 1200}).Success)
	assertStored(false, 1200, 0, "switching to one-time must clear the monthly cap")

	require.True(t, setLimit(map[string]any{"mode": "none"}).Success)
	assertStored(true, 0, 0, "switching to unlimited must clear both")

	require.True(t, setLimit(map[string]any{"mode": "monthly", "amount": 800}).Success)
	for _, tc := range []struct {
		name string
		body map[string]any
	}{
		{name: "unknown mode", body: map[string]any{"mode": "weekly", "amount": 100}},
		{name: "monthly without an amount", body: map[string]any{"mode": "monthly", "amount": 0}},
		{name: "one-time without an amount", body: map[string]any{"mode": "onetime", "amount": 0}},
		{name: "negative amount", body: map[string]any{"mode": "monthly", "amount": -1}},
		{name: "amount above the token ceiling", body: map[string]any{"mode": "monthly", "amount": maxTokenQuota() + 1}},
	} {
		assert.False(t, setLimit(tc.body).Success, tc.name)
	}
	assertStored(true, 0, 800, "a refused request must not touch any of the three columns")
}

// 管理员锁定的 Key 是「给用户单开一把能用隐藏分组模型、但他复刻不了」的载体，所以
// 拥有者既不能改配置也不能删除（删掉重建就绕过了管理员配的分组授权和额度），但必须
// 还能停用——Key 泄露时拥有者要能自己止损。
func TestConfigLockedKeyRejectsOwnerEditsButStillAllowsDisabling(t *testing.T) {
	db := setupTokenControllerTestDB(t)
	token := seedToken(t, db, 1, "locked-token", "locked1234token5678")
	require.NoError(t, db.Model(&model.Token{}).Where("id = ?", token.Id).
		Update("config_locked", true).Error)

	body := map[string]any{
		"id": token.Id, "name": "renamed-by-owner", "expired_time": -1,
		"unlimited_quota": true, "group": "default",
	}

	// 改配置：拒。断言到具体文案，免得这个用例因为别的校验失败而误过。
	ctx, recorder := newAuthenticatedContext(t, http.MethodPut, "/api/token/", body, 1)
	UpdateToken(ctx)
	editResp := decodeAPIResponse(t, recorder)
	assert.False(t, editResp.Success, "锁定的 Key 不允许拥有者改配置")
	assert.Contains(t, editResp.Message, "locked by an administrator")

	// 删除：拒。
	ctx, recorder = newAuthenticatedContext(t, http.MethodDelete, "/api/token/", nil, 1)
	ctx.Params = gin.Params{{Key: "id", Value: strconv.Itoa(token.Id)}}
	DeleteToken(ctx)
	deleteResp := decodeAPIResponse(t, recorder)
	assert.False(t, deleteResp.Success, "锁定的 Key 不允许拥有者删除")
	assert.Contains(t, deleteResp.Message, "locked by an administrator")

	// 批量删除也要挡住，否则单删的限制从这条路被绕过。
	deleted, err := model.BatchDeleteTokens([]int{token.Id}, 1)
	require.NoError(t, err)
	assert.Zero(t, deleted, "批量删除必须跳过锁定的 Key")

	var row model.Token
	require.NoError(t, db.First(&row, token.Id).Error)
	assert.Equal(t, "locked-token", row.Name, "被拒的请求不该改到任何字段")

	// 停用：放行（status_only）。
	ctx, recorder = newAuthenticatedContext(t, http.MethodPut,
		"/api/token/?status_only=1", map[string]any{"id": token.Id, "status": 2}, 1)
	ctx.Request.URL.RawQuery = "status_only=1"
	UpdateToken(ctx)
	require.True(t, decodeAPIResponse(t, recorder).Success, "锁定的 Key 仍要能被拥有者停用")
	require.NoError(t, db.First(&row, token.Id).Error)
	assert.Equal(t, 2, row.Status)
}

func TestGetTokenKeyRequiresOwnershipAndReturnsFullKey(t *testing.T) {
	db := setupTokenControllerTestDB(t)
	token := seedToken(t, db, 1, "owned-token", "owner1234token5678")

	authorizedCtx, authorizedRecorder := newAuthenticatedContext(t, http.MethodPost, "/api/token/"+strconv.Itoa(token.Id)+"/key", nil, 1)
	authorizedCtx.Params = gin.Params{{Key: "id", Value: strconv.Itoa(token.Id)}}
	GetTokenKey(authorizedCtx)

	authorizedResponse := decodeAPIResponse(t, authorizedRecorder)
	if !authorizedResponse.Success {
		t.Fatalf("expected authorized key fetch to succeed, got message: %s", authorizedResponse.Message)
	}

	var keyData tokenKeyResponse
	if err := common.Unmarshal(authorizedResponse.Data, &keyData); err != nil {
		t.Fatalf("failed to decode token key response: %v", err)
	}
	if keyData.Key != token.GetFullKey() {
		t.Fatalf("expected full key %q, got %q", token.GetFullKey(), keyData.Key)
	}

	unauthorizedCtx, unauthorizedRecorder := newAuthenticatedContext(t, http.MethodPost, "/api/token/"+strconv.Itoa(token.Id)+"/key", nil, 2)
	unauthorizedCtx.Params = gin.Params{{Key: "id", Value: strconv.Itoa(token.Id)}}
	GetTokenKey(unauthorizedCtx)

	unauthorizedResponse := decodeAPIResponse(t, unauthorizedRecorder)
	if unauthorizedResponse.Success {
		t.Fatalf("expected unauthorized key fetch to fail")
	}
	if strings.Contains(unauthorizedRecorder.Body.String(), token.Key) {
		t.Fatalf("unauthorized key response leaked raw token key: %s", unauthorizedRecorder.Body.String())
	}
}

func TestTokenAllowUserQuotaQueryOnCreateAndUpdate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		target string
		stored *bool // nil creates the token through the API
		field  any   // nil omits allow_user_quota_query from the request
		want   bool
	}{
		{name: "create without the field turns it on", target: "/api/token/", want: true},
		{name: "create with false keeps it off", target: "/api/token/", field: false},
		{name: "update without the field keeps it on", target: "/api/token/", stored: common.GetPointer(true), want: true},
		{name: "update without the field keeps it off", target: "/api/token/", stored: common.GetPointer(false)},
		{name: "update turns it off", target: "/api/token/", stored: common.GetPointer(true), field: false},
		{name: "update turns it on", target: "/api/token/", stored: common.GetPointer(false), field: true, want: true},
		{name: "status update leaves it alone", target: "/api/token/?status_only=true", stored: common.GetPointer(true), field: false, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupTokenControllerTestDB(t)
			body := map[string]any{"name": "quota-query", "expired_time": -1, "unlimited_quota": true, "status": common.TokenStatusEnabled}
			if tc.field != nil {
				body["allow_user_quota_query"] = tc.field
			}
			var recorder *httptest.ResponseRecorder
			if tc.stored == nil {
				var ctx *gin.Context
				ctx, recorder = newAuthenticatedContext(t, http.MethodPost, tc.target, body, 1)
				AddToken(ctx)
			} else {
				token := seedToken(t, db, 1, "quota-query", "quota-query-key")
				require.NoError(t, db.Model(token).Update("allow_user_quota_query", *tc.stored).Error)
				body["id"] = token.Id
				var ctx *gin.Context
				ctx, recorder = newAuthenticatedContext(t, http.MethodPut, tc.target, body, 1)
				UpdateToken(ctx)
			}
			response := decodeAPIResponse(t, recorder)
			require.True(t, response.Success, response.Message)

			var saved model.Token
			require.NoError(t, db.Where("name = ?", "quota-query").First(&saved).Error)
			assert.Equal(t, tc.want, saved.AllowUserQuotaQuery)
			if tc.stored != nil {
				var returned struct {
					AllowUserQuotaQuery bool `json:"allow_user_quota_query"`
				}
				require.NoError(t, common.Unmarshal(response.Data, &returned))
				assert.Equal(t, tc.want, returned.AllowUserQuotaQuery)
			}
		})
	}
}

func TestTokenAutoPreferenceOnCreateAndUpdate(t *testing.T) {
	for _, tc := range []struct {
		name     string
		target   string
		stored   *string // nil creates the token through the API
		field    any     // nil omits auto_preference from the request
		want     string
		rejected bool
	}{
		{name: "create without the field leaves the platform default", target: "/api/token/"},
		{name: "create with a preference", target: "/api/token/", field: "cost", want: "cost"},
		{name: "create with the retired adaptive preference is rejected", target: "/api/token/", field: "adaptive", rejected: true},
		{name: "create with an empty preference", target: "/api/token/", field: ""},
		{name: "create with an unknown preference is rejected", target: "/api/token/", field: "turbo", rejected: true},
		{name: "update without the field keeps the stored preference", target: "/api/token/", stored: common.GetPointer("cost"), want: "cost"},
		{name: "update changes it", target: "/api/token/", stored: common.GetPointer("cost"), field: "capability", want: "capability"},
		{name: "update with an empty value returns to the platform default", target: "/api/token/", stored: common.GetPointer("cost"), field: ""},
		{name: "update with an unknown preference is rejected and keeps the stored one", target: "/api/token/", stored: common.GetPointer("cost"), field: "turbo", want: "cost", rejected: true},
		{name: "status update leaves it alone", target: "/api/token/?status_only=true", stored: common.GetPointer("cost"), field: "capability", want: "cost"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupTokenControllerTestDB(t)
			body := map[string]any{"name": "auto-preference", "expired_time": -1, "unlimited_quota": true, "status": common.TokenStatusEnabled}
			if tc.field != nil {
				body["auto_preference"] = tc.field
			}
			var recorder *httptest.ResponseRecorder
			if tc.stored == nil {
				var ctx *gin.Context
				ctx, recorder = newAuthenticatedContext(t, http.MethodPost, tc.target, body, 1)
				AddToken(ctx)
			} else {
				token := seedToken(t, db, 1, "auto-preference", "auto-preference-key")
				require.NoError(t, db.Model(token).Update("auto_preference", *tc.stored).Error)
				body["id"] = token.Id
				var ctx *gin.Context
				ctx, recorder = newAuthenticatedContext(t, http.MethodPut, tc.target, body, 1)
				UpdateToken(ctx)
			}
			response := decodeAPIResponse(t, recorder)
			assert.Equal(t, !tc.rejected, response.Success, response.Message)

			var saved []model.Token
			require.NoError(t, db.Where("name = ?", "auto-preference").Find(&saved).Error)
			if tc.rejected && tc.stored == nil {
				assert.Empty(t, saved, "被拒绝的创建不留下令牌")
				return
			}
			require.Len(t, saved, 1)
			assert.Equal(t, tc.want, saved[0].AutoPreference)
			if !tc.rejected {
				var returned struct {
					AutoPreference string `json:"auto_preference"`
				}
				require.NoError(t, common.Unmarshal(response.Data, &returned))
				assert.Equal(t, tc.want, returned.AutoPreference)
			}
		})
	}
}

// auto_feedback_enabled 是 MaaS 加的字段：新建不传即允许在 auto 回复末尾插入反馈链接，
// 更新不传保留原值，老控制台改一次令牌不会把拥有者关掉的开关悄悄打开。
func TestTokenAutoFeedbackEnabledOnCreateAndUpdate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		target string
		stored *bool // nil 创建令牌；非 nil 先存下这个开关再更新
		field  *bool // nil 表示请求里不带 auto_feedback_enabled
		want   bool  // 期望的开关状态，true 为允许插入反馈链接
	}{
		{name: "create without the field allows feedback", target: "/api/token/", want: true},
		{name: "create with feedback turned off", target: "/api/token/", field: common.GetPointer(false), want: false},
		{name: "update without the field keeps the stored switch", target: "/api/token/", stored: common.GetPointer(false), want: false},
		{name: "update turns it back on", target: "/api/token/", stored: common.GetPointer(false), field: common.GetPointer(true), want: true},
		{name: "update turns it off", target: "/api/token/", stored: common.GetPointer(true), field: common.GetPointer(false), want: false},
		{name: "status update leaves it alone", target: "/api/token/?status_only=true", stored: common.GetPointer(false), field: common.GetPointer(true), want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupTokenControllerTestDB(t)
			body := map[string]any{"name": "auto-feedback", "expired_time": -1, "unlimited_quota": true, "status": common.TokenStatusEnabled}
			if tc.field != nil {
				body["auto_feedback_enabled"] = *tc.field
			}
			var recorder *httptest.ResponseRecorder
			if tc.stored == nil {
				var ctx *gin.Context
				ctx, recorder = newAuthenticatedContext(t, http.MethodPost, tc.target, body, 1)
				AddToken(ctx)
			} else {
				token := seedToken(t, db, 1, "auto-feedback", "auto-feedback-key")
				require.NoError(t, db.Model(token).Update("auto_feedback_disabled", !*tc.stored).Error)
				body["id"] = token.Id
				var ctx *gin.Context
				ctx, recorder = newAuthenticatedContext(t, http.MethodPut, tc.target, body, 1)
				UpdateToken(ctx)
			}
			response := decodeAPIResponse(t, recorder)
			require.True(t, response.Success, response.Message)

			var saved []model.Token
			require.NoError(t, db.Where("name = ?", "auto-feedback").Find(&saved).Error)
			require.Len(t, saved, 1)
			assert.Equal(t, !tc.want, saved[0].AutoFeedbackDisabled)
			var returned struct {
				AutoFeedbackEnabled bool `json:"auto_feedback_enabled"`
			}
			require.NoError(t, common.Unmarshal(response.Data, &returned))
			assert.Equal(t, tc.want, returned.AutoFeedbackEnabled)
		})
	}
}

// 管理员代拥有者改配置走的是另一条更新路径和另一份 Select，开关在那里同样要能落库、能保留。
func TestAdminUpdateTokenConfigStoresAutoFeedbackEnabled(t *testing.T) {
	db := setupTokenControllerTestDB(t)
	token := seedToken(t, db, 1, "admin-feedback-token", "adminfeedback1234token")

	update := func(body map[string]any) tokenAPIResponse {
		ctx, recorder := newAuthenticatedContext(t, http.MethodPut, "/api/token/admin/1", body, 1)
		ctx.Params = gin.Params{{Key: "id", Value: strconv.Itoa(token.Id)}}
		AdminUpdateTokenConfig(ctx)
		return decodeAPIResponse(t, recorder)
	}
	stored := func() bool {
		var row model.Token
		require.NoError(t, db.First(&row, token.Id).Error)
		return !row.AutoFeedbackDisabled
	}

	require.True(t, update(map[string]any{"auto_feedback_enabled": false}).Success)
	assert.False(t, stored(), "管理员替拥有者关闭反馈")
	require.True(t, update(map[string]any{"name": "renamed"}).Success)
	assert.False(t, stored(), "不带该字段的请求必须保留原值")
	require.True(t, update(map[string]any{"auto_feedback_enabled": true}).Success)
	assert.True(t, stored(), "重新打开是零值，只有显式 Select 才写得了库")
}

// 场景、模型配置方式和描述是 MaaS 加的字段，new-api 自带控制台和老脚本不传：
// 更新时没传必须保留原值，否则在旧控制台改一次，业务 key 就变成办公 key。
// 没传 routing_mode 建的令牌存空值（锁定模型），业务 key 一律锁定模型。
func TestTokenRoutingFieldsOnCreateAndUpdate(t *testing.T) {
	type fields struct {
		scene       common.TokenScene
		routingMode common.TokenRoutingMode
		description string
	}
	for _, tc := range []struct {
		name    string
		target  string
		stored  *fields        // nil creates the token through the API
		request map[string]any // only the routing fields; a missing key is omitted from the request
		want    fields
	}{
		{name: "create without the fields is an office key locked to its models", target: "/api/token/",
			want: fields{scene: common.TokenSceneOffice}},
		{name: "create a smart routing key", target: "/api/token/",
			request: map[string]any{"scene": "office", "routing_mode": "smart", "description": "notes"},
			want:    fields{scene: common.TokenSceneOffice, routingMode: common.TokenRoutingModeSmart, description: "notes"}},
		{name: "create a hybrid routing key", target: "/api/token/",
			request: map[string]any{"scene": "office", "routing_mode": "hybrid"},
			want:    fields{scene: common.TokenSceneOffice, routingMode: common.TokenRoutingModeHybrid}},
		{name: "create with an unknown routing mode stores an empty one", target: "/api/token/",
			request: map[string]any{"routing_mode": "turbo"},
			want:    fields{scene: common.TokenSceneOffice}},
		{name: "a business key is always locked to its models", target: "/api/token/",
			request: map[string]any{"scene": "business", "routing_mode": "smart"},
			want:    fields{scene: common.TokenSceneBusiness, routingMode: common.TokenRoutingModeFixed}},
		{name: "a business key cannot use hybrid routing", target: "/api/token/",
			request: map[string]any{"scene": "business", "routing_mode": "hybrid"},
			want:    fields{scene: common.TokenSceneBusiness, routingMode: common.TokenRoutingModeFixed}},
		{name: "update without the fields keeps a smart office key", target: "/api/token/",
			stored: &fields{scene: common.TokenSceneOffice, routingMode: common.TokenRoutingModeSmart, description: "notes"},
			want:   fields{scene: common.TokenSceneOffice, routingMode: common.TokenRoutingModeSmart, description: "notes"}},
		{name: "update without the fields keeps a business key", target: "/api/token/",
			stored: &fields{scene: common.TokenSceneBusiness, routingMode: common.TokenRoutingModeFixed, description: "notes"},
			want:   fields{scene: common.TokenSceneBusiness, routingMode: common.TokenRoutingModeFixed, description: "notes"}},
		{name: "update without the fields keeps an empty routing mode", target: "/api/token/",
			stored: &fields{scene: common.TokenSceneOffice},
			want:   fields{scene: common.TokenSceneOffice}},
		{name: "update changes the routing mode and clears the description", target: "/api/token/",
			stored:  &fields{scene: common.TokenSceneOffice, routingMode: common.TokenRoutingModeSmart, description: "notes"},
			request: map[string]any{"routing_mode": "fixed", "description": ""},
			want:    fields{scene: common.TokenSceneOffice, routingMode: common.TokenRoutingModeFixed}},
		{name: "moving a smart key to the business scene locks it", target: "/api/token/",
			stored:  &fields{scene: common.TokenSceneOffice, routingMode: common.TokenRoutingModeSmart},
			request: map[string]any{"scene": "business"},
			want:    fields{scene: common.TokenSceneBusiness, routingMode: common.TokenRoutingModeFixed}},
		{name: "status update leaves them alone", target: "/api/token/?status_only=true",
			stored:  &fields{scene: common.TokenSceneOffice, routingMode: common.TokenRoutingModeSmart, description: "notes"},
			request: map[string]any{"scene": "business", "routing_mode": "fixed", "description": ""},
			want:    fields{scene: common.TokenSceneOffice, routingMode: common.TokenRoutingModeSmart, description: "notes"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupTokenControllerTestDB(t)
			body := map[string]any{"name": "routing-fields", "expired_time": -1, "unlimited_quota": true, "status": common.TokenStatusEnabled}
			maps.Copy(body, tc.request)
			var recorder *httptest.ResponseRecorder
			if tc.stored == nil {
				var ctx *gin.Context
				ctx, recorder = newAuthenticatedContext(t, http.MethodPost, tc.target, body, 1)
				AddToken(ctx)
			} else {
				token := seedToken(t, db, 1, "routing-fields", "routing-fields-key")
				require.NoError(t, db.Model(token).UpdateColumns(map[string]any{
					"scene": string(tc.stored.scene), "routing_mode": string(tc.stored.routingMode), "description": tc.stored.description,
				}).Error)
				body["id"] = token.Id
				var ctx *gin.Context
				ctx, recorder = newAuthenticatedContext(t, http.MethodPut, tc.target, body, 1)
				UpdateToken(ctx)
			}
			response := decodeAPIResponse(t, recorder)
			require.True(t, response.Success, response.Message)

			var saved model.Token
			require.NoError(t, db.Where("name = ?", "routing-fields").First(&saved).Error)
			assert.Equal(t, tc.want, fields{scene: saved.Scene, routingMode: saved.RoutingMode, description: saved.Description})
		})
	}
}

// 智能路由 key 的模型池里没有一个 auto 能选的模型时，它的对话请求会全部失败，保存时就拒绝。
func TestSmartRoutingKeyRejectsAPoolAutoCannotChooseFrom(t *testing.T) {
	routerSetting := autorouter_setting.GetAutoRouterSetting()
	saved := *routerSetting
	t.Cleanup(func() { *routerSetting = saved })
	routerSetting.Enabled = true
	routerSetting.Strategies = []autorouter_setting.StrategyConfig{{
		ID:              "autorouter_v1",
		Type:            autorouter_setting.StrategyTypeRemoteHTTP,
		Endpoint:        "http://127.0.0.1:8310/v1/route",
		CandidateModels: []string{"ranked-model"},
	}}

	for _, tc := range []struct {
		name     string
		request  map[string]any
		disabled bool // the platform has turned auto off
		rejected bool
	}{
		{name: "a pool with a ranked model", request: map[string]any{"routing_mode": "smart", "model_limits_enabled": true, "model_limits": "ranked-model,private-model"}},
		{name: "a pool outside every strategy's candidates is routed by the built-in strategy", request: map[string]any{"routing_mode": "smart", "model_limits_enabled": true, "model_limits": "private-model,auto"}},
		{name: "a pool holding nothing but auto", request: map[string]any{"routing_mode": "smart", "model_limits_enabled": true, "model_limits": "auto"}, rejected: true},
		{name: "no pool", request: map[string]any{"routing_mode": "smart"}},
		{name: "a locked key may hold unranked models", request: map[string]any{"routing_mode": "fixed", "model_limits_enabled": true, "model_limits": "private-model"}},
		{name: "a hybrid key may hold unranked models for direct calls", request: map[string]any{"routing_mode": "hybrid", "model_limits_enabled": true, "model_limits": "private-model"}},
		{name: "a business key is locked whatever it asks for", request: map[string]any{"scene": "business", "routing_mode": "smart", "model_limits_enabled": true, "model_limits": "private-model"}},
		{name: "auto turned off passes the client's model through", request: map[string]any{"routing_mode": "smart", "model_limits_enabled": true, "model_limits": "private-model"}, disabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			routerSetting.Enabled = !tc.disabled
			db := setupTokenControllerTestDB(t)
			body := map[string]any{"name": "smart-pool", "expired_time": -1, "unlimited_quota": true, "status": common.TokenStatusEnabled}
			maps.Copy(body, tc.request)
			ctx, recorder := newAuthenticatedContext(t, http.MethodPost, "/api/token/", body, 1)
			AddToken(ctx)

			response := decodeAPIResponse(t, recorder)
			assert.Equal(t, !tc.rejected, response.Success, response.Message)
			var count int64
			require.NoError(t, db.Model(&model.Token{}).Where("name = ?", "smart-pool").Count(&count).Error)
			if tc.rejected {
				assert.Zero(t, count, "a rejected key is not created")
			} else {
				assert.EqualValues(t, 1, count)
			}
		})
	}

	t.Run("an update is checked too", func(t *testing.T) {
		routerSetting.Enabled = true
		db := setupTokenControllerTestDB(t)
		token := seedToken(t, db, 1, "smart-pool", "smart-pool-key")
		require.NoError(t, db.Model(token).UpdateColumns(map[string]any{"routing_mode": "smart"}).Error)
		body := map[string]any{"id": token.Id, "name": "smart-pool", "expired_time": -1, "unlimited_quota": true,
			"model_limits_enabled": true, "model_limits": "auto"}
		ctx, recorder := newAuthenticatedContext(t, http.MethodPut, "/api/token/", body, 1)
		UpdateToken(ctx)

		response := decodeAPIResponse(t, recorder)
		assert.False(t, response.Success)
		var reloaded model.Token
		require.NoError(t, db.First(&reloaded, token.Id).Error)
		assert.False(t, reloaded.ModelLimitsEnabled, "the rejected pool is not saved")
	})
}

// 列表里的本月用量来自看板的小时汇总表 quota_data，只算本自然月、按令牌汇总；
// 调用次数和消耗额度同源，汇总表查不到时字段不返回，前端显示占位而不是 0。
func TestTokenListShowsThisMonthsUsage(t *testing.T) {
	db := setupTokenControllerTestDB(t)
	busy := seedToken(t, db, 1, "busy-token", "busy1234busy5678")
	seedToken(t, db, 1, "idle-token", "idle1234idle5678")

	listUsage := func() map[string]map[string]any {
		t.Helper()
		ctx, recorder := newAuthenticatedContext(t, http.MethodGet, "/api/token/?p=1&size=10", nil, 1)
		GetAllTokens(ctx)
		response := decodeAPIResponse(t, recorder)
		require.True(t, response.Success, response.Message)
		var page struct {
			Items []map[string]any `json:"items"`
		}
		require.NoError(t, common.Unmarshal(response.Data, &page))
		byName := map[string]map[string]any{}
		for _, item := range page.Items {
			byName[item["name"].(string)] = item
		}
		return byName
	}

	// 没有汇总表：列表照常返回，用量字段不出现。
	items := listUsage()
	require.Len(t, items, 2)
	assert.NotContains(t, items["busy-token"], "monthly_calls")

	require.NoError(t, db.AutoMigrate(&model.QuotaData{}))
	now := time.Now()
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location()).Unix()
	require.NoError(t, db.Create(&[]model.QuotaData{
		{TokenID: busy.Id, CreatedAt: monthStart, Count: 3, Quota: 300},
		{TokenID: busy.Id, CreatedAt: monthStart + 3600, Count: 2, Quota: 50},
		{TokenID: busy.Id, CreatedAt: monthStart + 7200, Count: 0, Quota: 0, FailedCount: 4}, // 最终失败不计次数
		{TokenID: busy.Id, CreatedAt: monthStart - 3600, Count: 9, Quota: 900},               // 上个月
	}).Error)

	// 调用次数和消耗额度都来自汇总表：本月 300 + 50，上个月 900 不算。
	items = listUsage()
	assert.EqualValues(t, 5, items["busy-token"]["monthly_calls"])
	assert.EqualValues(t, 350, items["busy-token"]["monthly_quota"], "本月费用与调用次数同源，取汇总表")
	assert.EqualValues(t, 0, items["idle-token"]["monthly_calls"], "a key without calls this month shows 0, not a placeholder")
	assert.EqualValues(t, 0, items["idle-token"]["monthly_quota"])

	// 令牌上的实时计数器只服务月度上限，不再影响列表展示。
	require.NoError(t, db.Model(&model.Token{}).Where("id = ?", busy.Id).Updates(map[string]any{
		"monthly_quota_used": 420,
		"monthly_reset_at":   monthStart,
	}).Error)
	items = listUsage()
	assert.EqualValues(t, 350, items["busy-token"]["monthly_quota"], "列表金额不取令牌月度计数器")

	require.NoError(t, db.Model(&model.Token{}).Where("id = ?", busy.Id).Updates(map[string]any{
		"monthly_quota_used": 0,
		"monthly_reset_at":   monthStart - 1,
	}).Error)
	items = listUsage()
	assert.EqualValues(t, 350, items["busy-token"]["monthly_quota"], "计数器未回填或跨月时不影响列表金额")
}

func TestGetTokenUsageFollowsTheUserQuotaSwitchAndIPWhitelist(t *testing.T) {
	for _, tc := range []struct {
		name          string
		allow         bool
		expired       bool
		allowIps      string
		remoteAddr    string
		wantStatus    int
		wantUserQuota bool
	}{
		{name: "switch off", remoteAddr: "203.0.113.7:4321", wantStatus: http.StatusOK},
		{name: "switch on without IP whitelist", allow: true, remoteAddr: "203.0.113.7:4321", wantStatus: http.StatusOK, wantUserQuota: true},
		{name: "switch on with matching IP whitelist", allow: true, allowIps: "198.51.100.1\n203.0.113.0/24", remoteAddr: "203.0.113.7:4321", wantStatus: http.StatusOK, wantUserQuota: true},
		{name: "expired key with the switch on", allow: true, expired: true, remoteAddr: "203.0.113.7:4321", wantStatus: http.StatusOK, wantUserQuota: true},
		{name: "switch on from an IP outside the whitelist", allow: true, allowIps: "198.51.100.1", remoteAddr: "203.0.113.7:4321", wantStatus: http.StatusForbidden},
		{name: "switch off from an IP outside the whitelist", allowIps: "198.51.100.1", remoteAddr: "203.0.113.7:4321", wantStatus: http.StatusForbidden},
		{name: "unresolved client IP with a whitelist", allow: true, allowIps: "203.0.113.0/24", remoteAddr: "unresolved", wantStatus: http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupTokenControllerTestDB(t)
			require.NoError(t, db.AutoMigrate(&model.User{}))
			// Initialize production column quoting for the token key lookup.
			t.Setenv("LOG_SQL_DSN", "")
			require.NoError(t, model.InitLogDB())
			user := &model.User{Username: "quota-owner", Password: "placeholder", Role: common.RoleCommonUser, Status: common.UserStatusEnabled, Group: "default", Quota: 12345, UsedQuota: 678, AuthVersion: 1, AffCode: "quota-owner"}
			require.NoError(t, db.Create(user).Error)
			token := seedToken(t, db, user.Id, "usage-token", "usagekey1234")
			updates := map[string]any{"allow_user_quota_query": tc.allow, "allow_ips": tc.allowIps, "used_quota": 30}
			if tc.expired {
				updates["status"], updates["expired_time"] = common.TokenStatusExpired, 1
			}
			require.NoError(t, db.Model(token).Updates(updates).Error)

			router := gin.New()
			router.GET("/api/usage/token/", middleware.TokenAuthReadOnly(), GetTokenUsage)
			request := httptest.NewRequest(http.MethodGet, "/api/usage/token/", nil)
			request.Header.Set("Authorization", "Bearer sk-usagekey1234")
			request.RemoteAddr = tc.remoteAddr
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, request)

			require.Equal(t, tc.wantStatus, recorder.Code, recorder.Body.String())
			if tc.wantStatus != http.StatusOK {
				assert.NotContains(t, recorder.Body.String(), "total_available")
				return
			}
			var response struct {
				Code bool                       `json:"code"`
				Data map[string]json.RawMessage `json:"data"`
			}
			require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
			require.True(t, response.Code, recorder.Body.String())
			fields := []string{"expires_at", "model_limits", "model_limits_enabled", "name", "object", "total_available", "total_granted", "total_used", "unlimited_quota"}
			if tc.wantUserQuota {
				fields = append(fields, "user_quota")
			}
			assert.Equal(t, fields, slices.Sorted(maps.Keys(response.Data)))
			assert.JSONEq(t, `100`, string(response.Data["total_available"]))
			assert.JSONEq(t, `30`, string(response.Data["total_used"]))
			if tc.wantUserQuota {
				assert.JSONEq(t, `{"total_available":12345,"total_used":678}`, string(response.Data["user_quota"]))
			}
		})
	}
}

func TestAPITokenAuditDatabaseMatrix(t *testing.T) {
	for _, database := range []struct {
		name, env string
		typ       common.DatabaseType
	}{
		{"sqlite", "", common.DatabaseTypeSQLite},
		{"mysql", "AUDIT_MYSQL_DSN", common.DatabaseTypeMySQL},
		{"postgres", "AUDIT_POSTGRES_DSN", common.DatabaseTypePostgreSQL},
	} {
		for _, separateLog := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/separate_log=%v", database.name, separateLog), func(t *testing.T) {
				dsn := os.Getenv(database.env)
				if database.env != "" && dsn == "" {
					t.Skip(database.env + " is not configured")
				}
				previousDB, previousLogDB := model.DB, model.LOG_DB
				previousMain, previousLog := common.MainDatabaseType(), common.LogDatabaseType()
				previousRedis, previousMaster, previousSecret := common.RedisEnabled, common.IsMasterNode, common.SessionSecret
				t.Cleanup(func() {
					model.DB, model.LOG_DB = previousDB, previousLogDB
					common.SetDatabaseTypes(previousMain, previousLog)
					common.RedisEnabled, common.IsMasterNode, common.SessionSecret = previousRedis, previousMaster, previousSecret
				})
				common.RedisEnabled, common.IsMasterNode = false, true
				common.SessionSecret = "api-token-audit-test-secret"
				t.Setenv("LOG_SQL_DSN", "")
				db, _ := newAuditTestDatabase(t, database.name, dsn)
				model.DB = db
				common.SetDatabaseTypes(database.typ, database.typ)
				require.NoError(t, db.AutoMigrate(&model.User{}, &model.UserSession{}, &model.Token{}))
				// Initialize production column quoting as well as the existing audit table.
				require.NoError(t, model.InitLogDB())
				if separateLog {
					logDB, _ := newAuditTestDatabase(t, database.name, dsn)
					model.LOG_DB = logDB
					require.NoError(t, model.MigrateAuditLogs())
				}
				versionSQL := "SELECT version()"
				if database.name == "sqlite" {
					versionSQL = "SELECT sqlite_version()"
				}
				var version string
				require.NoError(t, db.Raw(versionSQL).Scan(&version).Error)
				t.Logf("database version: %s", version)
				verifyAPITokenAudit(t)
				if separateLog {
					var count int64
					require.NoError(t, db.Model(&model.AuditLog{}).Count(&count).Error)
					assert.Zero(t, count, "all audit events must use the configured log database")
				}
			})
		}
	}
}

func verifyAPITokenAudit(t *testing.T) {
	t.Helper()
	pat := "api-token-audit-pat-secret"
	user := &model.User{Username: "token-owner", Password: "placeholder", Role: common.RoleCommonUser, Status: common.UserStatusEnabled, Group: "default", AuthVersion: 1, AccessToken: &pat, AffCode: "token-owner"}
	require.NoError(t, model.DB.Create(user).Error)
	other := &model.User{Username: "other-owner", Password: "placeholder", Role: common.RoleCommonUser, Status: common.UserStatusEnabled, Group: "default", AuthVersion: 1, AffCode: "other-owner"}
	require.NoError(t, model.DB.Create(other).Error)
	session := &model.UserSession{SID: "token-audit-session", UserID: user.Id, Version: 1, UserAuthVersion: 1, Status: model.UserSessionStatusActive, RefreshHash: "placeholder", LoginMethod: "password", LastActiveAt: time.Now().Unix(), ExpiresAt: time.Now().Add(time.Hour).Unix()}
	require.NoError(t, model.CreateUserSession(session))
	jwt, _, err := service.IssueAccessToken(service.AuthIdentity{UserID: user.Id, SessionID: session.SID, UserAuthVersion: 1, SessionVersion: 1})
	require.NoError(t, err)
	router := gin.New()
	router.Use(middleware.RequestId(), middleware.AccessTokenAudit())
	tokenRoutes := router.Group("/api/token", middleware.UserAuth(), middleware.TokenOperationAudit())
	tokenRoutes.POST("/", AddToken)
	tokenRoutes.PUT("/", UpdateToken)
	tokenRoutes.DELETE("/:id", DeleteToken)
	tokenRoutes.POST("/batch", DeleteTokenBatch)
	tokenRoutes.POST("/batch/keys", GetTokenKeysBatch)
	tokenRoutes.POST("/:id/key", func(c *gin.Context) {
		if c.GetHeader("X-Test-Limit") != "" {
			c.AbortWithStatusJSON(429, gin.H{"success": false})
			return
		}
		c.Next()
	}, GetTokenKey)
	tokenRoutes.GET("/", GetAllTokens)
	tokenRoutes.GET("/:id", GetToken)
	tokenRoutes.GET("/search", SearchTokens)
	router.GET("/api/audit/self", middleware.UserAuth(), GetAuditLogs)

	for index, tc := range []struct {
		name, method, path, body, action string
		success                          bool
		params                           string
		initialStatus                    int
		failWrite, rateLimit, usePAT     bool
	}{
		{name: "create", method: "POST", path: "/", body: `{"name":"created","expired_time":-1,"unlimited_quota":true}`, action: "token.create", success: true},
		{name: "invalid create", method: "POST", path: "/", body: `{"name":"attempt","remain_quota":-1}`, action: "token.create", params: `{"name":"attempt"}`},
		{name: "malformed body", method: "POST", path: "/", body: `{"key":"raw-body-secret"`, action: "token.create", params: `{}`},
		{name: "validation error exceeds audit buffer", method: "POST", path: "/", body: `{"remain_quota":` + strings.Repeat("9", 64*1024) + `}`, action: "token.create", params: `{}`},
		{name: "create storage failure", method: "POST", path: "/", body: `{"name":"attempt","unlimited_quota":true}`, action: "token.create", params: `{"name":"attempt"}`, failWrite: true},
		{name: "normalized update", method: "PUT", path: "/", body: `{"id":$id,"name":"renamed","expired_time":-1,"remain_quota":200,"unlimited_quota":true,"group":"default","cross_group_retry":true,"allow_ips":""}`, action: "token.update", success: true, params: `{"id":$id,"name":"renamed","changed_fields":["name","remain_quota","group","cross_group_retry","auto_groups"]}`},
		{name: "configuration values stay private", method: "PUT", path: "/", body: `{"id":$id,"name":"owned","expired_time":42,"remain_quota":100,"unlimited_quota":false,"model_limits_enabled":true,"model_limits":"private-model-configuration","allow_ips":"203.0.113.57","group":"auto","cross_group_retry":true}`, action: "token.update", success: true, params: `{"id":$id,"name":"owned","changed_fields":["expired_time","unlimited_quota","model_limits_enabled","model_limits","allow_ips"]}`},
		{name: "unchanged update", method: "PUT", path: "/", body: `{"id":$id,"name":"owned","expired_time":-1,"remain_quota":100,"unlimited_quota":true,"group":"auto","cross_group_retry":true,"allow_ips":""}`, action: "token.update", success: true, params: `{"id":$id,"name":"owned","changed_fields":[]}`},
		{name: "user quota query update", method: "PUT", path: "/", body: `{"id":$id,"name":"owned","expired_time":-1,"remain_quota":100,"unlimited_quota":true,"group":"auto","cross_group_retry":true,"allow_ips":"","allow_user_quota_query":true}`, action: "token.update", success: true, params: `{"id":$id,"name":"owned","changed_fields":["allow_user_quota_query"]}`},
		{name: "successful response exceeds audit buffer", method: "PUT", path: "/", body: `{"id":$id,"name":"owned","expired_time":-1,"remain_quota":100,"unlimited_quota":true,"group":"auto","cross_group_retry":true,"allow_ips":"","model_limits":"` + strings.Repeat("m", 64*1024-128) + `"}`, action: "token.update", success: true, params: `{"id":$id,"name":"owned","changed_fields":["model_limits"]}`},
		{name: "update storage failure", method: "PUT", path: "/", body: `{"id":$id,"name":"failed-rename","unlimited_quota":true}`, action: "token.update", params: `{"id":$id,"name":"owned"}`, failWrite: true},
		{name: "foreign update", method: "PUT", path: "/", body: `{"id":$other,"name":"forged-name","unlimited_quota":true}`, action: "token.update", params: `{"id":$other}`},
		{name: "disable", method: "PUT", path: "/?status_only=true", body: `{"id":$id,"status":2}`, action: "token.status_update", success: true, params: `{"id":$id,"name":"owned","from":1,"to":2}`},
		{name: "enable", method: "PUT", path: "/?status_only=true", body: `{"id":$id,"status":1}`, action: "token.status_update", success: true, params: `{"id":$id,"name":"owned","from":2,"to":1}`, initialStatus: common.TokenStatusDisabled},
		{name: "expired enable", method: "PUT", path: "/?status_only=true", body: `{"id":$id,"status":1}`, action: "token.status_update", params: `{"id":$id,"name":"owned"}`, initialStatus: common.TokenStatusExpired},
		{name: "delete", method: "DELETE", path: "/$id", action: "token.delete", success: true, params: `{"id":$id,"name":"owned"}`},
		{name: "foreign delete", method: "DELETE", path: "/$other", action: "token.delete", params: `{"id":$other}`},
		{name: "missing delete", method: "DELETE", path: "/999999", action: "token.delete", params: `{"id":999999}`},
		{name: "key view", method: "POST", path: "/$id/key", action: "token.key_view", success: true, params: `{"id":$id,"name":"owned"}`},
		{name: "PAT key view", method: "POST", path: "/$id/key", action: "token.key_view", success: true, params: `{"id":$id,"name":"owned"}`, usePAT: true},
		{name: "foreign key view", method: "POST", path: "/$other/key", action: "token.key_view", params: `{"id":$other}`},
		{name: "rate limited key view", method: "POST", path: "/$id/key", action: "token.key_view", params: `{"id":$id}`, rateLimit: true},
		{name: "batch delete partial and duplicate", method: "POST", path: "/batch", body: `{"ids":[$id,$id,$other,999999]}`, action: "token.delete_batch", success: true, params: `{"requested_ids":[$id,$id,$other,999999],"total":4,"count":1}`},
		{name: "empty batch delete", method: "POST", path: "/batch", body: `{"ids":[]}`, action: "token.delete_batch", params: `{"requested_ids":[],"total":0}`},
		{name: "batch keys partial and duplicate", method: "POST", path: "/batch/keys", body: `{"ids":[$id,$id,$other,999999]}`, action: "token.key_view_batch", success: true, params: `{"requested_ids":[$id,$id,$other,999999],"total":4,"count":1,"returned_ids":[$id]}`},
		{name: "batch keys no matches", method: "POST", path: "/batch/keys", body: `{"ids":[$other,999999]}`, action: "token.key_view_batch", success: true, params: `{"requested_ids":[$other,999999],"total":2,"count":0,"returned_ids":[]}`},
		{name: "empty batch keys", method: "POST", path: "/batch/keys", body: `{"ids":[]}`, action: "token.key_view_batch", params: `{"requested_ids":[],"total":0}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			empty := ""
			owned := &model.Token{UserId: user.Id, Name: "owned", Key: fmt.Sprintf("owned-key-secret-%d", index), Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: 100, UnlimitedQuota: true, Group: "auto", CrossGroupRetry: true, AutoGroups: `["default"]`, AllowIps: &empty}
			if tc.initialStatus != 0 {
				owned.Status = tc.initialStatus
			}
			if owned.Status == common.TokenStatusExpired {
				owned.ExpiredTime = 1
			}
			foreign := &model.Token{UserId: other.Id, Name: "private-foreign-name", Key: fmt.Sprintf("foreign-key-secret-%d", index)}
			require.NoError(t, model.DB.Create(owned).Error)
			require.NoError(t, model.DB.Create(foreign).Error)
			replace := strings.NewReplacer("$id", strconv.Itoa(owned.Id), "$other", strconv.Itoa(foreign.Id))
			if tc.failWrite {
				fail := func(tx *gorm.DB) {
					if tx.Statement.Table == "tokens" {
						_ = tx.AddError(errors.New("raw-storage-error-secret"))
					}
				}
				if tc.method == "POST" {
					require.NoError(t, model.DB.Callback().Create().Before("gorm:create").Register("token-audit:fail", fail))
					t.Cleanup(func() { require.NoError(t, model.DB.Callback().Create().Remove("token-audit:fail")) })
				} else {
					require.NoError(t, model.DB.Callback().Update().Before("gorm:update").Register("token-audit:fail", fail))
					t.Cleanup(func() { require.NoError(t, model.DB.Callback().Update().Remove("token-audit:fail")) })
				}
			}
			request := httptest.NewRequest(tc.method, "/api/token"+replace.Replace(tc.path), strings.NewReader(replace.Replace(tc.body)))
			credential := jwt
			if tc.usePAT {
				credential = pat
			}
			request.Header.Set("Authorization", "Bearer "+credential)
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("User-Agent", "api-token-audit-client")
			request.RemoteAddr = "192.0.2.12:4321"
			if tc.rateLimit {
				request.Header.Set("X-Test-Limit", "1")
			}
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			if strings.Contains(tc.name, "exceeds audit buffer") {
				assert.Greater(t, response.Body.Len(), 64*1024)
			}
			var events []model.AuditLog
			require.NoError(t, model.LOG_DB.Where("request_id = ?", response.Header().Get(common.RequestIdKey)).Find(&events).Error)
			expectedEvents := 1
			if tc.usePAT {
				expectedEvents = 2
			}
			require.Len(t, events, expectedEvents)
			var operation *model.AuditLog
			for i := range events {
				if events[i].Category == model.AuditCategorySecurity {
					require.Nil(t, operation, "one operation event per request")
					operation = &events[i]
				} else {
					assert.Equal(t, model.AuditCategoryAccessToken, events[i].Category)
					assert.Equal(t, model.AccessTokenFingerprint(pat), events[i].TokenRef)
				}
			}
			require.NotNil(t, operation)
			assert.Equal(t, tc.action, operation.Action)
			assert.Equal(t, tc.success, operation.Success)
			assert.Equal(t, response.Code, operation.Status)
			if tc.rateLimit {
				assert.Equal(t, 429, response.Code)
			} else {
				assert.Equal(t, 200, response.Code)
				assert.Equal(t, tc.success, decodeAPIResponse(t, response).Success)
			}
			assert.Equal(t, user.Id, operation.UserId)
			assert.Equal(t, user.Username, operation.Username)
			assert.Equal(t, common.RoleCommonUser, operation.ActorRole)
			assert.Equal(t, "192.0.2.12", operation.Ip)
			assert.Equal(t, "api-token-audit-client", operation.UserAgent)
			assert.Equal(t, tc.method, operation.Method)
			expectedRoute := strings.NewReplacer("$id", ":id", "$other", ":id", "999999", ":id").Replace(strings.Split(tc.path, "?")[0])
			assert.Equal(t, "/api/token"+expectedRoute, operation.Route)
			assert.NotEmpty(t, operation.RequestId)
			assert.Empty(t, operation.TokenRef)
			assert.Nil(t, operation.Other.AdminInfo)
			authMethod := "session"
			if tc.usePAT {
				authMethod = "access_token"
			}
			assert.Equal(t, authMethod, operation.AuthMethod)
			require.NotNil(t, operation.Other.Op)
			assert.Equal(t, tc.action, operation.Other.Op.Action)
			params, err := common.Marshal(operation.Other.Op.Params)
			require.NoError(t, err)
			if tc.name == "create" {
				var created model.Token
				require.NoError(t, model.DB.Where("user_id = ? AND name = ?", user.Id, "created").First(&created).Error)
				assert.JSONEq(t, fmt.Sprintf(`{"id":%d,"name":"created"}`, created.Id), string(params))
				assert.NotContains(t, string(params), created.Key)
			} else if tc.params == `{}` {
				assert.Empty(t, operation.Other.Op.Params)
			} else {
				assert.JSONEq(t, replace.Replace(tc.params), string(params))
			}
			encoded, err := common.Marshal(events)
			require.NoError(t, err)
			for _, secret := range []string{pat, jwt, owned.Key, foreign.Key, foreign.Name, "raw-body-secret", "raw-storage-error-secret", "private-model-configuration", "203.0.113.57", "Authorization"} {
				assert.NotContains(t, string(encoded), secret)
			}
			if tc.action == "token.key_view" && tc.success {
				assert.Contains(t, response.Body.String(), owned.GetFullKey())
			}
		})
	}

	t.Run("bounded batch metadata", func(t *testing.T) {
		ids := make([]int, 101)
		for i := range ids {
			ids[i] = 10000 + i
		}
		body, err := common.Marshal(TokenBatch{Ids: ids})
		require.NoError(t, err)
		for _, path := range []string{"/api/token/batch", "/api/token/batch/keys"} {
			request := httptest.NewRequest("POST", path, bytes.NewReader(body))
			request.Header.Set("Authorization", "Bearer "+jwt)
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			var event model.AuditLog
			require.NoError(t, model.LOG_DB.Where("request_id = ?", response.Header().Get(common.RequestIdKey)).First(&event).Error)
			var params struct {
				IDs       []int `json:"requested_ids"`
				Truncated bool  `json:"requested_ids_truncated"`
				Total     int   `json:"total"`
				Count     *int  `json:"count"`
			}
			encoded, err := common.Marshal(event.Other.Op.Params)
			require.NoError(t, err)
			require.NoError(t, common.Unmarshal(encoded, &params))
			assert.Equal(t, ids[:100], params.IDs)
			assert.True(t, params.Truncated)
			assert.Equal(t, 101, params.Total)
			assert.Equal(t, path == "/api/token/batch", event.Success)
			if event.Success {
				require.NotNil(t, params.Count)
				assert.Zero(t, *params.Count)
			} else {
				assert.Nil(t, params.Count)
			}
		}
	})

	t.Run("reads and unauthenticated writes add no operation audit", func(t *testing.T) {
		for _, tc := range []struct{ method, path, credential string }{
			{"GET", "/api/token/", jwt}, {"GET", "/api/token/search?keyword=private-search", jwt},
			{"GET", "/api/token/999999", jwt}, {"POST", "/api/token/", ""},
		} {
			response := auditRequest(router, tc.method, tc.path, tc.credential)
			var count int64
			require.NoError(t, model.LOG_DB.Model(&model.AuditLog{}).Where("request_id = ?", response.Header().Get(common.RequestIdKey)).Count(&count).Error)
			assert.Zero(t, count)
		}
	})

	t.Run("self audit excludes other owners", func(t *testing.T) {
		model.RecordAuditLog(nil, model.AuditLog{UserId: other.Id, Username: other.Username, ActorRole: common.RoleCommonUser, Category: model.AuditCategorySecurity, Action: "token.delete", Content: "other-user-audit", Success: true})
		response := auditRequest(router, "GET", "/api/audit/self?category=security&page_size=100", jwt)
		assert.Equal(t, 200, response.Code)
		assert.Contains(t, response.Body.String(), "token.create")
		assert.NotContains(t, response.Body.String(), "other-user-audit")
	})

	t.Run("audit storage failure preserves operation result", func(t *testing.T) {
		require.NoError(t, model.LOG_DB.Callback().Create().Before("gorm:create").Register("token-audit:log-fail", func(tx *gorm.DB) {
			if tx.Statement.Table == "audit_logs" {
				_ = tx.AddError(errors.New("audit unavailable"))
			}
		}))
		t.Cleanup(func() { require.NoError(t, model.LOG_DB.Callback().Create().Remove("token-audit:log-fail")) })
		request := httptest.NewRequest("POST", "/api/token/", strings.NewReader(`{"name":"audit-down","unlimited_quota":true}`))
		request.Header.Set("Authorization", "Bearer "+jwt)
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		require.True(t, decodeAPIResponse(t, response).Success)
		var count int64
		require.NoError(t, model.DB.Model(&model.Token{}).Where("name = ?", "audit-down").Count(&count).Error)
		assert.EqualValues(t, 1, count)
	})
}

// TestTokenListFiltersBySceneRoutingAndStatus 锁住场景/路由模式/状态的服务端过滤：
func TestTokenListFiltersBySceneRoutingAndStatus(t *testing.T) {
	db := setupTokenControllerTestDB(t)

	seedFilterToken := func(name string, scene common.TokenScene, routingMode common.TokenRoutingMode, status int) {
		t.Helper()
		require.NoError(t, db.Create(&model.Token{
			UserId:      1,
			Name:        name,
			Key:         name + "-key",
			Status:      status,
			CreatedTime: 1,
			ExpiredTime: -1,
			Scene:       scene,
			RoutingMode: routingMode,
		}).Error)
	}

	seedFilterToken("f-office-smart-on", common.TokenSceneOffice, common.TokenRoutingModeSmart, common.TokenStatusEnabled)
	seedFilterToken("f-office-hybrid-on", common.TokenSceneOffice, common.TokenRoutingModeHybrid, common.TokenStatusEnabled)
	seedFilterToken("f-office-fixed-off", common.TokenSceneOffice, common.TokenRoutingModeFixed, common.TokenStatusDisabled)
	seedFilterToken("f-biz-smart-on", common.TokenSceneBusiness, common.TokenRoutingModeSmart, common.TokenStatusEnabled)
	seedFilterToken("f-biz-hybrid-on", common.TokenSceneBusiness, common.TokenRoutingModeHybrid, common.TokenStatusEnabled)
	seedFilterToken("f-biz-fixed-expired", common.TokenSceneBusiness, common.TokenRoutingModeFixed, common.TokenStatusExpired)
	// 另一个用户的令牌，任何筛选都不该带出来。
	require.NoError(t, db.Create(&model.Token{
		UserId: 2, Name: "f-other-user", Key: "f-other-user-key",
		Status: common.TokenStatusEnabled, CreatedTime: 1, ExpiredTime: -1,
		Scene: common.TokenSceneBusiness, RoutingMode: common.TokenRoutingModeFixed,
	}).Error)

	seedFilterToken("f-legacy-empty", common.TokenSceneOffice, common.TokenRoutingModeSmart, common.TokenStatusEnabled)
	require.NoError(t, db.Model(&model.Token{}).Where("name = ?", "f-legacy-empty").
		UpdateColumns(map[string]any{"scene": "", "routing_mode": ""}).Error)

	for _, tc := range []struct {
		name      string
		query     string
		wantNames []string
	}{
		{
			name:      "no filter returns every token of the caller",
			query:     "",
			wantNames: []string{"f-biz-fixed-expired", "f-biz-hybrid-on", "f-biz-smart-on", "f-legacy-empty", "f-office-fixed-off", "f-office-hybrid-on", "f-office-smart-on"},
		},
		{
			// 空 scene 必须归到 office 桶，与 common.NormalizeTokenScene 一致。
			name:      "scene office includes rows with an empty scene",
			query:     "&scene=office",
			wantNames: []string{"f-legacy-empty", "f-office-fixed-off", "f-office-hybrid-on", "f-office-smart-on"},
		},
		{
			name:      "scene business",
			query:     "&scene=business",
			wantNames: []string{"f-biz-fixed-expired", "f-biz-hybrid-on", "f-biz-smart-on"},
		},
		{
			// 与 Token.UsesSmartRouting 一致：只有办公场景显式设成 smart 的才算智能路由。
			name:      "routing mode smart is only an office key set to smart",
			query:     "&routing_mode=smart",
			wantNames: []string{"f-office-smart-on"},
		},
		{
			name:      "routing mode hybrid is only an office key set to hybrid",
			query:     "&routing_mode=hybrid",
			wantNames: []string{"f-office-hybrid-on"},
		},
		{
			// 空值是升级前的旧令牌，保持原来的行为，即锁定模型；业务 key 一律锁定模型。
			name:      "routing mode fixed includes an empty routing mode and every business key",
			query:     "&routing_mode=fixed",
			wantNames: []string{"f-biz-fixed-expired", "f-biz-hybrid-on", "f-biz-smart-on", "f-legacy-empty", "f-office-fixed-off"},
		},
		{
			name:      "status disabled",
			query:     "&status=2",
			wantNames: []string{"f-office-fixed-off"},
		},
		{
			name:      "filters combine",
			query:     "&scene=business&routing_mode=fixed&status=3",
			wantNames: []string{"f-biz-fixed-expired"},
		},
		{
			name:      "combination with no match",
			query:     "&scene=business&routing_mode=smart",
			wantNames: nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, route := range []struct {
				label  string
				target string
				handle func(*gin.Context)
			}{
				{"list", "/api/token/?p=1&size=10" + tc.query, GetAllTokens},
				{"search", "/api/token/search?p=1&size=10&keyword=%25f-%25" + tc.query, SearchTokens},
			} {
				ctx, recorder := newAuthenticatedContext(t, http.MethodGet, route.target, nil, 1)
				route.handle(ctx)

				response := decodeAPIResponse(t, recorder)
				require.True(t, response.Success, "%s: %s", route.label, response.Message)

				var page tokenPageResponse
				require.NoError(t, common.Unmarshal(response.Data, &page))

				var gotNames []string
				for _, item := range page.Items {
					gotNames = append(gotNames, item.Name)
				}
				slices.Sort(gotNames)
				assert.Equal(t, tc.wantNames, gotNames, "%s: filtered rows", route.label)
				assert.Equal(t, len(tc.wantNames), page.Total, "%s: filtered total", route.label)
			}
		})
	}
}

func TestTokenRoutingModeFilterDatabaseMatrix(t *testing.T) {
	for _, database := range []struct {
		name, env, dialect string
	}{
		{"sqlite", "", "sqlite"},
		{"mysql", "TEST_MYSQL_DSN", "mysql"},
		{"postgres", "TEST_POSTGRES_DSN", "postgres"},
	} {
		t.Run(database.name, func(t *testing.T) {
			dsn := os.Getenv(database.env)
			if database.env != "" && dsn == "" {
				t.Skip(database.env + " is not configured")
			}

			var db *gorm.DB
			if database.dialect == "sqlite" {
				db = setupTokenControllerTestDB(t)
			} else {
				var managedTokensTable *bool
				db, managedTokensTable = openTokenControllerExternalDB(t, database.dialect, dsn)
				require.NoError(t, db.AutoMigrate(&model.Token{}))
				*managedTokensTable = true
			}

			seed := func(name string, scene common.TokenScene, mode common.TokenRoutingMode) {
				t.Helper()
				require.NoError(t, db.Create(&model.Token{
					UserId: 1, Name: name, Key: name + "-key",
					Status: common.TokenStatusEnabled, CreatedTime: 1, ExpiredTime: -1,
					Scene: scene, RoutingMode: mode,
				}).Error)
			}
			seed("office-smart", common.TokenSceneOffice, common.TokenRoutingModeSmart)
			seed("office-hybrid", common.TokenSceneOffice, common.TokenRoutingModeHybrid)
			seed("office-fixed", common.TokenSceneOffice, common.TokenRoutingModeFixed)
			seed("business-hybrid", common.TokenSceneBusiness, common.TokenRoutingModeHybrid)
			seed("legacy-empty", common.TokenSceneOffice, common.TokenRoutingModeSmart)
			require.NoError(t, db.Model(&model.Token{}).Where("name = ?", "legacy-empty").
				UpdateColumns(map[string]any{"scene": "", "routing_mode": ""}).Error)

			for _, filter := range []struct {
				mode common.TokenRoutingMode
				want []string
			}{
				{common.TokenRoutingModeSmart, []string{"office-smart"}},
				{common.TokenRoutingModeHybrid, []string{"office-hybrid"}},
				{common.TokenRoutingModeFixed, []string{"business-hybrid", "legacy-empty", "office-fixed"}},
			} {
				tokens, total, err := model.ListTokens(model.TokenFilter{UserId: 1, RoutingMode: filter.mode}, 0, 10)
				require.NoError(t, err)
				var names []string
				for _, token := range tokens {
					names = append(names, token.Name)
				}
				slices.Sort(names)
				assert.Equal(t, filter.want, names, "routing_mode=%s", filter.mode)
				assert.EqualValues(t, len(filter.want), total, "routing_mode=%s", filter.mode)
			}

			for _, filter := range []struct {
				mode common.TokenRoutingMode
				want []string
			}{
				{common.TokenRoutingModeSmart, []string{"office-smart"}},
				{common.TokenRoutingModeHybrid, []string{"business-hybrid", "office-hybrid"}},
				{common.TokenRoutingModeFixed, []string{"office-fixed"}},
			} {
				tokens, total, err := model.ListAllTokens(model.AdminTokenFilter{RoutingMode: filter.mode}, 0, 10)
				require.NoError(t, err)
				var names []string
				for _, token := range tokens {
					names = append(names, token.Name)
				}
				slices.Sort(names)
				assert.Equal(t, filter.want, names, "admin routing_mode=%s", filter.mode)
				assert.EqualValues(t, len(filter.want), total, "admin routing_mode=%s", filter.mode)
			}
		})
	}
}

// TestAdminListUserTokensFiltersTargetUser 锁住管理员接口 GET /api/user/:id/tokens：
func TestAdminListUserTokensFiltersTargetUser(t *testing.T) {
	db := setupTokenControllerTestDB(t)

	// 共用的 fixture 只建 tokens 表，这个接口要查用户来过权限，所以本用例自己补 users。
	require.NoError(t, db.AutoMigrate(&model.User{}))
	require.NoError(t, db.Create(&model.User{
		Id: 7, Username: "target-user", Role: common.RoleCommonUser, Status: common.UserStatusEnabled,
	}).Error)

	seedAdminToken := func(userID int, name string, scene common.TokenScene) {
		t.Helper()
		require.NoError(t, db.Create(&model.Token{
			UserId: userID, Name: name, Key: name + "-key",
			Status: common.TokenStatusEnabled, CreatedTime: 1, ExpiredTime: -1,
			Scene: scene, RoutingMode: common.TokenRoutingModeSmart,
		}).Error)
	}
	seedAdminToken(7, "a-target-office", common.TokenSceneOffice)
	seedAdminToken(7, "a-target-biz", common.TokenSceneBusiness)
	seedAdminToken(9, "a-admin-own-biz", common.TokenSceneBusiness)

	newAdminContext := func(target string) (*gin.Context, *httptest.ResponseRecorder) {
		ctx, recorder := newAuthenticatedContext(t, http.MethodGet, target, nil, 9)
		ctx.Set("role", common.RoleRootUser)
		ctx.Params = gin.Params{{Key: "id", Value: "7"}}
		return ctx, recorder
	}

	t.Run("scene filter applies to the target user", func(t *testing.T) {
		ctx, recorder := newAdminContext("/api/user/7/tokens?p=1&size=10&scene=business")
		ListUserTokens(ctx)

		response := decodeAPIResponse(t, recorder)
		require.True(t, response.Success, response.Message)

		var page tokenPageResponse
		require.NoError(t, common.Unmarshal(response.Data, &page))

		require.Len(t, page.Items, 1)
		assert.Equal(t, "a-target-biz", page.Items[0].Name)
		assert.Equal(t, 1, page.Total, "total must reflect the filter, not the user's whole list")
	})

	t.Run("invalid filter is rejected", func(t *testing.T) {
		ctx, recorder := newAdminContext("/api/user/7/tokens?p=1&size=10&scene=warehouse")
		ListUserTokens(ctx)

		response := decodeAPIResponse(t, recorder)
		assert.False(t, response.Success)
	})
}

func TestAdminTokenListFiltersHybridRoutingMode(t *testing.T) {
	db := setupTokenControllerTestDB(t)
	seedToken(t, db, 1, "admin-hybrid", "admin-hybrid-key")
	require.NoError(t, db.Model(&model.Token{}).Where("name = ?", "admin-hybrid").
		UpdateColumn("routing_mode", common.TokenRoutingModeHybrid).Error)
	seedToken(t, db, 1, "admin-smart", "admin-smart-key")
	require.NoError(t, db.Model(&model.Token{}).Where("name = ?", "admin-smart").
		UpdateColumn("routing_mode", common.TokenRoutingModeSmart).Error)

	ctx, recorder := newAuthenticatedContext(t, http.MethodGet, "/api/token/admin?p=1&size=10&routing_mode=hybrid", nil, 1)
	AdminListTokens(ctx)

	response := decodeAPIResponse(t, recorder)
	require.True(t, response.Success, response.Message)
	var page tokenPageResponse
	require.NoError(t, common.Unmarshal(response.Data, &page))
	require.Len(t, page.Items, 1)
	assert.Equal(t, "admin-hybrid", page.Items[0].Name)
	assert.EqualValues(t, 1, page.Total)
}

// TestTokenFilterWithoutUserScopeReturnsNothing 锁住 TokenFilter 漏设 UserId 时查不到数据。
func TestTokenFilterWithoutUserScopeReturnsNothing(t *testing.T) {
	db := setupTokenControllerTestDB(t)
	seedToken(t, db, 1, "scope-user-one", "scope1234scope56")
	seedToken(t, db, 2, "scope-user-two", "scope7890scope12")

	for _, userID := range []int{0, -1} {
		tokens, total, err := model.ListTokens(model.TokenFilter{UserId: userID}, 0, 10)
		require.NoError(t, err)
		assert.Empty(t, tokens, "UserId=%d must not return rows", userID)
		assert.Zero(t, total, "UserId=%d must not report a total", userID)
	}
}

// TestTokenListRejectsInvalidFilterValues 锁住非法筛选值要报错而不是静默返回全量数据。
func TestTokenListRejectsInvalidFilterValues(t *testing.T) {
	db := setupTokenControllerTestDB(t)
	seedToken(t, db, 1, "f-invalid-guard", "guard1234guard56")

	for _, tc := range []struct {
		name  string
		query string
	}{
		{"unknown scene", "&scene=warehouse"},
		{"unknown routing mode", "&routing_mode=manual"},
		{"status out of range", "&status=9"},
		{"status not a number", "&status=enabled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, recorder := newAuthenticatedContext(t, http.MethodGet, "/api/token/?p=1&size=10"+tc.query, nil, 1)
			GetAllTokens(ctx)

			response := decodeAPIResponse(t, recorder)
			assert.False(t, response.Success, "invalid filter must not silently return unfiltered data")
			assert.Empty(t, response.Data)
		})
	}
}
