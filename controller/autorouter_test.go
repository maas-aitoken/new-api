package controller

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/autorouter_setting"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupAutoRouterControllerTest(t *testing.T) *gorm.DB {
	t.Helper()
	gin.SetMode(gin.TestMode)
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	common.RedisEnabled = false

	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.Option{}, &model.AuditLog{}, &model.User{}, &model.AutoRouteLog{}, &model.CapabilityGateEvent{}, &model.Ability{}))

	previousDB, previousLogDB, previousOptions := model.DB, model.LOG_DB, common.OptionMap
	model.DB, model.LOG_DB, common.OptionMap = db, db, map[string]string{}
	setting := autorouter_setting.GetAutoRouterSetting()
	savedSetting := *setting
	t.Cleanup(func() {
		*setting = savedSetting
		model.DB, model.LOG_DB, common.OptionMap = previousDB, previousLogDB, previousOptions
		sqlDB, err := db.DB()
		if err == nil {
			_ = sqlDB.Close()
		}
	})
	t.Setenv("AUTOROUTER_CATALOG_TOKEN", "")
	t.Setenv("AUTOROUTER_CATALOG_API_KEY", "")
	setting.Enabled = false
	setting.CatalogAPIKey = ""
	setting.Strategies = nil
	setting.TrafficPolicy = autorouter_setting.TrafficPolicy{}
	setting.StrategyAPIKey = nil
	return db
}

func TestGetAutoRouterStatusAndStrategyAPIKeyMerge(t *testing.T) {
	setupAutoRouterControllerTest(t)
	setting := autorouter_setting.GetAutoRouterSetting()

	setting.Enabled = true
	setting.CatalogAPIKey = "cat-secret"
	setting.Strategies = []autorouter_setting.StrategyConfig{
		{ID: "autorouter_v1", Type: autorouter_setting.StrategyTypeRemoteHTTP, Endpoint: "http://127.0.0.1:8310/v1/route"},
		{ID: "algo_b", Type: autorouter_setting.StrategyTypeRemoteHTTP, Endpoint: "http://127.0.0.1:8311/v1/route", APIKeyEnv: "ALGO_B_ENV_KEY"},
	}
	setting.StrategyAPIKey = map[string]string{"autorouter_v1": "sk-v1"}
	t.Setenv("ALGO_B_ENV_KEY", "sk-env-b")

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/autorouter/status", nil)
	GetAutoRouterStatus(c)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.NotContains(t, rec.Body.String(), "cat-secret")
	assert.NotContains(t, rec.Body.String(), "sk-v1")
	assert.NotContains(t, rec.Body.String(), "sk-env-b")

	var statusResp struct {
		Success bool `json:"success"`
		Data    struct {
			Enabled            bool              `json:"enabled"`
			Ready              bool              `json:"ready"`
			ActiveStrategy     string            `json:"active_strategy"`
			StrategyCount      int               `json:"strategy_count"`
			StrategyKeySources map[string]string `json:"strategy_key_sources"`
			Sources            map[string]string `json:"sources"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &statusResp))
	require.True(t, statusResp.Success)
	assert.True(t, statusResp.Data.Ready)
	assert.Equal(t, "autorouter_v1", statusResp.Data.ActiveStrategy)
	assert.Equal(t, 2, statusResp.Data.StrategyCount)
	assert.Equal(t, "option", statusResp.Data.Sources["catalog_api_key"])
	assert.Equal(t, map[string]string{"autorouter_v1": "option", "algo_b": "env"}, statusResp.Data.StrategyKeySources)
}

func TestAutoRouteLogSelfStripsInternalGovernanceAndBlocksProbe(t *testing.T) {
	db := setupAutoRouterControllerTest(t)

	row := &model.AutoRouteLog{
		CreatedAt:     1700000000,
		RequestId:     "req-gray-1",
		RequestParams: `{"_auto_exp":"exp_q4","_auto_fallback":"algo_b","_auto_strategy":"autorouter_v1","_auto_var":"treatment","temperature":0.2}`,
		UserId:        42,
		TokenId:       7,
		UsingGroup:    "default",
		Outcome:       model.AutoRouteOutcomeRouted,
		Judgment:      "remote",
		Source:        "remote",
		TaskType:      "code.build",
		Model:         "gpt-5",
		Effort:        "high",
		Preference:    "balanced",
		Detail:        `{"result":{"model":"gpt-5","effort":"high","resolved_model":"gpt-5-high","source":"remote","strategy_id":"autorouter_v1","experiment_id":"exp_q4","variant":"treatment","fallback_from":"algo_b","fallback_reason":"strategy_timeout","strategy_latency_ms":18},"decisions":[{"model":"gpt-5","effort_mode":"set","effort":"high"}],"strategy_trace":{"secret_score":0.99},"shadows":[{"strategy_id":"shadow_x","model":"claude-sonnet","agreed_with_live":false,"latency_ms":12},{"strategy_id":"shadow_y","abstained":true,"agreed_with_live":false,"latency_ms":8}]}`,
	}
	require.NoError(t, db.Create(row).Error)

	engine := gin.New()
	engine.GET("/api/auto-route-logs/", func(c *gin.Context) {
		c.Set("id", 1)
		GetAutoRouteLogs(c)
	})
	engine.GET("/api/auto-route-logs/self", func(c *gin.Context) {
		c.Set("id", 42)
		GetAutoRouteLogs(c)
	})
	engine.GET("/api/auto-route-logs/self/:request_id", func(c *gin.Context) {
		c.Set("id", 42)
		GetAutoRouteLog(c)
	})
	engine.GET("/api/auto-route-logs/:request_id", func(c *gin.Context) {
		c.Set("id", 1)
		GetAutoRouteLog(c)
	})

	// 1. 普通用户探测 _auto_* 子串被直接拦截为空结果
	probeRec := httptest.NewRecorder()
	engine.ServeHTTP(probeRec, httptest.NewRequest(http.MethodGet, "/api/auto-route-logs/self?request_params=_auto_exp", nil))
	require.Equal(t, http.StatusOK, probeRec.Code)
	assert.Contains(t, probeRec.Body.String(), `"total":0`)

	// 2. 普通用户正常查列表：_auto_* 标签被剥离，仅保留业务参数 temperature
	selfListRec := httptest.NewRecorder()
	engine.ServeHTTP(selfListRec, httptest.NewRequest(http.MethodGet, "/api/auto-route-logs/self", nil))
	require.Equal(t, http.StatusOK, selfListRec.Code)
	assert.NotContains(t, selfListRec.Body.String(), "_auto_")
	assert.NotContains(t, selfListRec.Body.String(), "exp_q4")
	var selfList struct {
		Data struct {
			Items []model.AutoRouteLog `json:"items"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(selfListRec.Body.Bytes(), &selfList))
	require.Len(t, selfList.Data.Items, 1)
	assert.Equal(t, `{"temperature":0.2}`, selfList.Data.Items[0].RequestParams)

	// 3. 普通用户查详情：内部策略 ID、实验分组、Fallback、Shadow 与 strategy_trace 全部剥离
	selfDetailRec := httptest.NewRecorder()
	engine.ServeHTTP(selfDetailRec, httptest.NewRequest(http.MethodGet, "/api/auto-route-logs/self/req-gray-1", nil))
	require.Equal(t, http.StatusOK, selfDetailRec.Code)
	bodyStr := selfDetailRec.Body.String()
	for _, hidden := range []string{"autorouter_v1", "exp_q4", "treatment", "algo_b", "strategy_trace", "secret_score", "shadow_x", "shadow_y", `"shadows"`, `"decisions"`} {
		assert.NotContains(t, bodyStr, hidden)
	}
	assert.Contains(t, bodyStr, `"resolved_model":"gpt-5-high"`)

	// 4. 管理员支持按 strategy 快捷筛选并能看到完整灰度/Shadow/Trace 详情
	adminListRec := httptest.NewRecorder()
	engine.ServeHTTP(adminListRec, httptest.NewRequest(http.MethodGet, "/api/auto-route-logs/?strategy=autorouter_v1", nil))
	require.Equal(t, http.StatusOK, adminListRec.Code)
	assert.Contains(t, adminListRec.Body.String(), `"total":1`)

	adminDetailRec := httptest.NewRecorder()
	engine.ServeHTTP(adminDetailRec, httptest.NewRequest(http.MethodGet, "/api/auto-route-logs/req-gray-1", nil))
	require.Equal(t, http.StatusOK, adminDetailRec.Code)
	assert.Contains(t, adminDetailRec.Body.String(), `"strategy_id":"autorouter_v1"`)
	assert.Contains(t, adminDetailRec.Body.String(), `"shadow_x"`)
	assert.Contains(t, adminDetailRec.Body.String(), `"secret_score"`)
}
