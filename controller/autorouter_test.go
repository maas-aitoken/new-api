package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/autorouter"
	"github.com/QuantumNous/new-api/service"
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

// 从选路签发短码，到用户打开落地页、提交评价，再到选路日志上看到这条评价，走一遍完整链路。
func TestAutoRouteFeedbackLandingPageSubmitAndRouteLogBadge(t *testing.T) {
	db := setupAutoRouterControllerTest(t)
	require.NoError(t, db.AutoMigrate(&model.AutoRouteFeedback{}))

	// 一个每次都请求插入反馈链接的 mock 策略。
	strategy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		raw, err := common.Marshal(autorouter.RouteResponse{
			TaskType:  "code.build",
			Reusable:  true,
			Decisions: []autorouter.DecisionItem{{Model: "coder", EffortMode: autorouter.EffortModeSet, Effort: "xhigh"}},
			Feedback:  &autorouter.RouteFeedbackDirective{Request: true, Meta: json.RawMessage(`{"arm":"trial"}`)},
		})
		require.NoError(t, err)
		_, _ = w.Write(raw)
	}))
	t.Cleanup(strategy.Close)
	setting := autorouter_setting.GetAutoRouterSetting()
	setting.Enabled = true
	setting.FeedbackBaseURL = "https://maas.example.com"
	setting.FeedbackCooldownSeconds = 0
	setting.Strategies = []autorouter_setting.StrategyConfig{{
		ID:              "feedback_v1",
		Type:            autorouter_setting.StrategyTypeRemoteHTTP,
		Endpoint:        strategy.URL,
		TimeoutMs:       2000,
		CandidateModels: []string{"coder"},
	}}
	setting.TrafficPolicy = autorouter_setting.TrafficPolicy{
		ActiveStrategy:   "feedback_v1",
		FallbackStrategy: autorouter_setting.FallbackDisabled,
	}

	// 真实选路一次并签发反馈短码。
	body := `{"model":"auto","client_metadata":{"session_id":"ctl-feedback-session"},"messages":[{"role":"user","content":"把登录模块的单测补上"}]}`
	routed, _ := gin.CreateTestContext(httptest.NewRecorder())
	routed.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	storage, err := common.CreateBodyStorage([]byte(body))
	require.NoError(t, err)
	routed.Set(common.KeyBodyStorage, storage)
	routed.Set(common.RequestIdKey, "ctl-feedback-route-1")
	common.SetContextKey(routed, constant.ContextKeyTokenId, 9980)
	common.SetContextKey(routed, constant.ContextKeyUserId, 42)
	_, err = service.ResolveAutoModel(routed, service.AutoCandidates{
		Serves:    func(string, bool) bool { return true },
		Channels:  func(string) []int { return nil },
		AllModels: func() []string { return []string{"coder", "coder-xhigh"} },
	})
	require.NoError(t, err)
	footer := service.PrepareAutoFeedbackFooter(routed)
	_, query, found := strings.Cut(footer, autorouter.FeedbackPathPrefix)
	require.True(t, found, "footer has no feedback link: %q", footer)
	code, _, _ := strings.Cut(query, "&v=")
	require.NotEmpty(t, code)

	engine := gin.New()
	engine.GET("/api/f", GetAutoRouteFeedbackPage)
	engine.POST("/api/f", PostAutoRouteFeedback)
	engine.GET("/api/auto-route-logs/", func(c *gin.Context) { c.Set("id", 1); GetAutoRouteLogs(c) })
	engine.GET("/api/auto-route-logs/:request_id", func(c *gin.Context) { c.Set("id", 1); GetAutoRouteLog(c) })
	engine.GET("/api/auto-route-logs/self", func(c *gin.Context) { c.Set("id", 42); GetAutoRouteLogs(c) })
	engine.GET("/api/auto-route-logs/self/:request_id", func(c *gin.Context) { c.Set("id", 42); GetAutoRouteLog(c) })
	get := func(target string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
		return rec
	}

	// 未知短码：404 的失效提示页。
	missing := get("/api/f?c=no-such-code&v=1")
	assert.Equal(t, http.StatusNotFound, missing.Code)
	assert.Contains(t, missing.Body.String(), "反馈链接已失效")

	// 落地页带上短码与初始评分，声明不被收录，而且打开它本身不写入任何评价。
	landing := get("/api/f?c=" + code + "&v=-1")
	require.Equal(t, http.StatusOK, landing.Code)
	assert.Equal(t, "noindex, nofollow", landing.Header().Get("X-Robots-Tag"))
	assert.Contains(t, landing.Header().Get("Content-Type"), "text/html")
	assert.Contains(t, landing.Body.String(), "智能路由效果反馈")
	assert.Contains(t, landing.Body.String(), code)
	var before []model.AutoRouteFeedback
	require.NoError(t, db.Find(&before).Error)
	assert.Empty(t, before, "打开落地页不算提交，防止链接预览抓取误触")

	submit := func(payload string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/f", strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		engine.ServeHTTP(rec, req)
		return rec
	}
	submitted := submit(`{"c":"` + code + `","v":-1,"tags":["slow"],"comment":"等了很久"}`)
	require.Equal(t, http.StatusOK, submitted.Code)
	assert.Contains(t, submitted.Body.String(), `"success":true`)

	var rows []model.AutoRouteFeedback
	require.NoError(t, db.Where("route_request_id = ?", "ctl-feedback-route-1").Find(&rows).Error)
	require.Len(t, rows, 1)
	assert.Equal(t, "ctl-feedback-route-1", rows[0].RouteRequestId)
	assert.Equal(t, "ctl-feedback-route-1", rows[0].AnswerRequestId)
	assert.Equal(t, -1, rows[0].Rating)
	assert.JSONEq(t, `["slow"]`, rows[0].Tags)
	assert.Equal(t, "等了很久", rows[0].Comment)
	assert.Equal(t, "coder", rows[0].Model)
	assert.Equal(t, "xhigh", rows[0].Effort)
	assert.Equal(t, "feedback_v1", rows[0].StrategyId)
	assert.Equal(t, 9980, rows[0].TokenId)
	assert.Equal(t, 42, rows[0].UserId)
	assert.JSONEq(t, `{"arm":"trial"}`, rows[0].Meta)

	assert.Equal(t, http.StatusNotFound, submit(`{"c":"no-such-code","v":1}`).Code)
	assert.Equal(t, http.StatusBadRequest, submit(`{"c":"`+code+`","v":0}`).Code)

	// 选路日志按选路那次的 request_id 关联上这条评价。
	require.NoError(t, db.Create(&model.AutoRouteLog{
		CreatedAt: 1700000000,
		RequestId: "ctl-feedback-route-1",
		UserId:    42,
		TokenId:   9980,
		Outcome:   model.AutoRouteOutcomeRouted,
		Model:     "coder",
		Detail:    `{"result":{"model":"coder"}}`,
	}).Error)

	adminList := get("/api/auto-route-logs/")
	require.Equal(t, http.StatusOK, adminList.Code)
	assert.Contains(t, adminList.Body.String(), `"feedback":{"rating":-1`)
	assert.Contains(t, adminList.Body.String(), `"arm":"trial"`, "管理员能看到策略附带的诊断信息")
	adminDetail := get("/api/auto-route-logs/ctl-feedback-route-1")
	require.Equal(t, http.StatusOK, adminDetail.Code)
	assert.Contains(t, adminDetail.Body.String(), `"rating":-1`)
	assert.Contains(t, adminDetail.Body.String(), "等了很久")

	selfList := get("/api/auto-route-logs/self")
	require.Equal(t, http.StatusOK, selfList.Code)
	assert.Contains(t, selfList.Body.String(), `"feedback":{"rating":-1`, "用户看得到自己给出的评价")
	assert.NotContains(t, selfList.Body.String(), "trial", "策略内部的诊断信息不对用户展示")
	selfDetail := get("/api/auto-route-logs/self/ctl-feedback-route-1")
	require.Equal(t, http.StatusOK, selfDetail.Code)
	assert.Contains(t, selfDetail.Body.String(), `"rating":-1`)
	assert.NotContains(t, selfDetail.Body.String(), "trial")
}
