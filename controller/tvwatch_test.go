package controller

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type tvWatchRoundTripFunc func(*http.Request) (*http.Response, error)

func (f tvWatchRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func setupTvWatchControllerTest(t *testing.T) *gorm.DB {
	t.Helper()
	gin.SetMode(gin.TestMode)
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	common.RedisEnabled = false
	t.Setenv(operation_setting.EnvTvWatchAPIBase, "")
	t.Setenv(operation_setting.EnvTvWatchAPIKey, "")

	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.NewReplacer("/", "_", " ", "_").Replace(t.Name()))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	// 执行两次 AutoMigrate，验证表与复合唯一索引迁移幂等性
	for range 2 {
		require.NoError(t, db.AutoMigrate(
			&model.Option{},
			&model.User{},
			&model.Token{},
			&model.Channel{},
			&model.Ability{},
			&model.ChannelModelCapability{},
			&model.ChannelModelStatus{},
			&model.Model{},
			&model.AuditLog{},
			&model.TvWatchSubmission{},
		))
	}

	prevDB, prevLogDB, prevOptions := model.DB, model.LOG_DB, common.OptionMap
	prevCache := common.MemoryCacheEnabled
	prevClient := service.TvWatchHTTPClient
	prevSelfUse := operation_setting.SelfUseModeEnabled

	savedRatios := ratio_setting.ModelRatio2JSONString()
	savedPrices := ratio_setting.ModelPrice2JSONString()
	model.DB, model.LOG_DB = db, db
	common.OptionMap = map[string]string{}
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{}`))
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{}`))

	t.Cleanup(func() {
		model.DB, model.LOG_DB, common.OptionMap = prevDB, prevLogDB, prevOptions
		common.MemoryCacheEnabled = prevCache
		service.TvWatchHTTPClient = prevClient
		operation_setting.SelfUseModeEnabled = prevSelfUse
		_ = ratio_setting.UpdateModelRatioByJSONString(savedRatios)
		_ = ratio_setting.UpdateModelPriceByJSONString(savedPrices)
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return db
}

func invokeTvWatchAPI(t *testing.T, actor *model.User, method, target string, handler gin.HandlerFunc, body string, params gin.Params) (int, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(method, target, strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Params = params
	c.Set("id", actor.Id)
	c.Set("username", actor.Username)
	c.Set("role", actor.Role)
	handler(c)

	var resp map[string]any
	require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &resp))
	return rec.Code, resp
}

func TestTvWatchTokenValidationMatrix(t *testing.T) {
	db := setupTvWatchControllerTest(t)

	rootA := &model.User{Username: "root_operator", AffCode: "aff_root_a", Role: common.RoleRootUser, Status: common.UserStatusEnabled}
	rootB := &model.User{Username: "root_billing", AffCode: "aff_root_b", Role: common.RoleRootUser, Status: common.UserStatusEnabled}
	commonUser := &model.User{Username: "normal_user", AffCode: "aff_common", Role: common.RoleCommonUser, Status: common.UserStatusEnabled}
	disabledRoot := &model.User{Username: "disabled_root", AffCode: "aff_disabled", Role: common.RoleRootUser, Status: common.UserStatusDisabled}
	for _, u := range []*model.User{rootA, rootB, commonUser, disabledRoot} {
		require.NoError(t, db.Create(u).Error)
	}

	officeTok := &model.Token{UserId: rootB.Id, Name: "office-key", Key: "officekey1111111111111111111111111111111111111111", Status: common.TokenStatusEnabled, Scene: common.TokenSceneOffice, UnlimitedQuota: true, ExpiredTime: -1}
	limitedBizTok := &model.Token{UserId: rootB.Id, Name: "limited-biz", Key: "limitedkey111111111111111111111111111111111111111", Status: common.TokenStatusEnabled, Scene: common.TokenSceneBusiness, ModelLimitsEnabled: true, ModelLimits: "gpt-4o", UnlimitedQuota: true, ExpiredTime: -1}
	commonUserBizTok := &model.Token{UserId: commonUser.Id, Name: "common-biz", Key: "commonkey1111111111111111111111111111111111111111", Status: common.TokenStatusEnabled, Scene: common.TokenSceneBusiness, UnlimitedQuota: true, ExpiredTime: -1}
	disabledTok := &model.Token{UserId: rootB.Id, Name: "disabled-biz", Key: "disabledkey11111111111111111111111111111111111111", Status: common.TokenStatusDisabled, Scene: common.TokenSceneBusiness, UnlimitedQuota: true, ExpiredTime: -1}
	disabledOwnerTok := &model.Token{UserId: disabledRoot.Id, Name: "disabled-owner-biz", Key: "downerkey1111111111111111111111111111111111111111", Status: common.TokenStatusEnabled, Scene: common.TokenSceneBusiness, UnlimitedQuota: true, ExpiredTime: -1}
	validBizTok := &model.Token{UserId: rootB.Id, Name: "purity-biz", Key: "validbizkey11111111111111111111111111111111111111", Status: common.TokenStatusEnabled, Scene: common.TokenSceneBusiness, ModelLimitsEnabled: false, UnlimitedQuota: true, ExpiredTime: -1}
	for _, tok := range []*model.Token{officeTok, limitedBizTok, commonUserBizTok, disabledTok, disabledOwnerTok, validBizTok} {
		require.NoError(t, db.Create(tok).Error)
	}

	rejectCases := []struct {
		name    string
		tokenId int
		wantMsg string
	}{
		{name: "missing token when enabled", tokenId: 0, wantMsg: "business API key is required"},
		{name: "non-existent token", tokenId: 99999, wantMsg: "does not exist"},
		{name: "office scene token", tokenId: officeTok.Id, wantMsg: "business scene key"},
		{name: "model-limited business token", tokenId: limitedBizTok.Id, wantMsg: "allow all models"},
		{name: "ordinary user business token cannot pin channel", tokenId: commonUserBizTok.Id, wantMsg: "administrator or super administrator role"},
		{name: "disabled token", tokenId: disabledTok.Id, wantMsg: "not enabled"},
		{name: "disabled owner", tokenId: disabledOwnerTok.Id, wantMsg: "disabled"},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			body := fmt.Sprintf(`{"enabled":true,"api_base":"https://tvw.example.com","gateway_base_url":"https://maas.example.com/v1","token_id":%d}`, tc.tokenId)
			_, resp := invokeTvWatchAPI(t, rootA, http.MethodPut, "/api/tvwatch/config", UpdateTvWatchConfig, body, nil)
			assert.Equal(t, false, resp["success"])
			assert.Contains(t, fmt.Sprint(resp["message"]), tc.wantMsg)
		})
	}

	// 超管 A 绑定超管 B 名下的模型全开业务 Key 成功，且不会回传任何明文密钥
	okBody := fmt.Sprintf(`{"enabled":true,"api_base":"https://tvw.example.com","api_key":"tvw_ak_secret_value","gateway_base_url":"https://maas.example.com/v1","token_id":%d,"debounce_seconds":25}`, validBizTok.Id)
	_, okResp := invokeTvWatchAPI(t, rootA, http.MethodPut, "/api/tvwatch/config", UpdateTvWatchConfig, okBody, nil)
	require.Equal(t, true, okResp["success"], okResp["message"])
	rawJSON, err := common.Marshal(okResp)
	require.NoError(t, err)
	assert.NotContains(t, string(rawJSON), "tvw_ak_secret_value")
	assert.NotContains(t, string(rawJSON), validBizTok.Key)
}

func TestTvWatchLifecycleDeduplicationDebounceRetryAndAudit(t *testing.T) {
	db := setupTvWatchControllerTest(t)
	common.MemoryCacheEnabled = true

	rootOps := &model.User{Username: "ops_root", AffCode: "aff_ops_root", Role: common.RoleRootUser, Status: common.UserStatusEnabled}
	rootOwner := &model.User{Username: "biz_owner_root", AffCode: "aff_biz_owner", Role: common.RoleRootUser, Status: common.UserStatusEnabled}
	require.NoError(t, db.Create(rootOps).Error)
	require.NoError(t, db.Create(rootOwner).Error)

	bizTok := &model.Token{
		UserId:             rootOwner.Id,
		Name:               "purity-biz-key",
		Key:                "bizsecretkey0000000000000000000000000000000000000",
		Status:             common.TokenStatusEnabled,
		Scene:              common.TokenSceneBusiness,
		ModelLimitsEnabled: false,
		UnlimitedQuota:     true,
		ExpiredTime:        -1,
	}
	require.NoError(t, db.Create(bizTok).Error)

	// 准备初始价格：legacy-gpt、glm-5、gpt-5、gpt-5-high、qwen-4、qwen-4-max、text-embedding-3-small、flaky-llm 已有价格；unpriced-llm 尚无价格
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{
		"legacy-gpt": 1.0,
		"glm-5": 1.0,
		"glm-5-latest": 1.0,
		"gpt-5": 2.0,
		"gpt-5-high": 2.0,
		"qwen-4": 1.5,
		"qwen-4-max": 3.0,
		"deepseek-v3": 1.0,
		"text-embedding-3-small": 0.1,
		"flaky-llm": 1.0
	}`))

	// 历史存量渠道 #1：在开关打开前已启用且有价格
	legacyCh := &model.Channel{
		Name:   "Legacy-Relay",
		Type:   constant.ChannelTypeOpenAI,
		Key:    "up-key-1",
		Status: common.ChannelStatusEnabled,
		Models: "legacy-gpt",
		Group:  "default",
	}
	require.NoError(t, legacyCh.Insert())
	model.InitChannelCache()

	// 捕获所有发往 TV-Watch 的请求，并校验发起请求瞬间新渠道已存在于内存缓存中
	type capturedCall struct {
		AuthHeader    string
		Body          map[string]any
		ChannelCached bool
	}
	var mu sync.Mutex
	var outbound []capturedCall
	flakyFailLeft := 3 // 前 3 次返回 429 触发自动退避封顶转 failed，第 4 次手动重试成功

	service.TvWatchHTTPClient = &http.Client{
		Transport: tvWatchRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(req.Body)
			var payload map[string]any
			_ = common.Unmarshal(raw, &payload)

			chId := 0
			fmt.Sscanf(fmt.Sprint(payload["channel_key"]), "%d", &chId)
			cachedCh, cacheErr := model.CacheGetChannel(chId)

			mu.Lock()
			outbound = append(outbound, capturedCall{
				AuthHeader:    req.Header.Get("Authorization"),
				Body:          payload,
				ChannelCached: cacheErr == nil && cachedCh != nil && cachedCh.Status == common.ChannelStatusEnabled,
			})
			extModel := fmt.Sprint(payload["external_model"])
			if extModel == "flaky-llm" && flakyFailLeft > 0 {
				flakyFailLeft--
				mu.Unlock()
				return &http.Response{
					StatusCode: http.StatusTooManyRequests,
					Body:       io.NopCloser(strings.NewReader(`{"error":"daily quota exceeded"}`)),
					Header:     make(http.Header),
				}, nil
			}
			idx := len(outbound)
			mu.Unlock()

			if extModel == "text-embedding-3-small" {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"status":"ignored","ignored_reason":"embedding model"}`)),
					Header:     make(http.Header),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusCreated,
				Body:       io.NopCloser(strings.NewReader(fmt.Sprintf(`{"id":"sub_%d","status":"preparing"}`, idx))),
				Header:     make(http.Header),
			}, nil
		}),
	}

	// 1. 默认关闭状态下：执行协调器不应产生任何提测记录
	service.ReconcileTvWatchOnce(1000, service.TvWatchActor{UserId: rootOps.Id, Username: rootOps.Username})
	allRows, err := model.GetAllTvWatchSubmissions()
	require.NoError(t, err)
	assert.Empty(t, allRows)

	// 2. 首次开启开关：存量 legacy-gpt 自动冻结为 skipped_existing，不向 TV-Watch 发请求
	enableBody := fmt.Sprintf(`{"enabled":true,"api_base":"https://tvw.example.com","api_key":"tvw_ak_live","gateway_base_url":"https://maas.example.com/v1","token_id":%d,"debounce_seconds":20}`, bizTok.Id)
	_, enableResp := invokeTvWatchAPI(t, rootOps, http.MethodPut, "/api/tvwatch/config", UpdateTvWatchConfig, enableBody, nil)
	require.Equal(t, true, enableResp["success"])

	legacyRow, err := model.GetTvWatchSubmissionByPair(legacyCh.Id, "legacy-gpt")
	require.NoError(t, err)
	assert.Equal(t, model.TvWatchStatusSkippedExisting, legacyRow.Status)
	assert.Empty(t, outbound)

	// 3. 新建启用渠道 #2（故意不手动调 InitChannelCache，模拟 AddChannel 内存缓存延迟）：
	//    包含：
	//    - glm-5 与 glm-5-latest（都映射到同一上游 zai-org/GLM-5 -> 只测 1 次）
	//    - gpt-5-high 与 gpt-5（宿主推理后缀收敛到同一基础名 gpt-5，且优先选无后缀 gpt-5 -> 只测 1 次）
	//    - qwen-4 与 qwen-4-max（max 不是 qwen 思考后缀 -> 作为 2 个独立模型分别提测）
	//    - text-embedding-3-small（TV-Watch 返回 ignored -> 记为 ignored）
	//    - unpriced-llm（即使打开 SelfUseModeEnabled 也因无显式价格而不触发！）
	operation_setting.SelfUseModeEnabled = true
	mapping := `{"glm-5":"zai-org/GLM-5","glm-5-latest":"zai-org/GLM-5","deepseek-v3":"deepseek-ai/DeepSeek-V3-0324"}`
	ch2 := &model.Channel{
		Name:         "New-Provider",
		Type:         constant.ChannelTypeOpenAI,
		Key:          "up-key-2",
		Status:       common.ChannelStatusEnabled,
		Models:       "glm-5,gpt-5-high,gpt-5,qwen-4,qwen-4-max,deepseek-v3,text-embedding-3-small,unpriced-llm",
		ModelMapping: &mapping,
		Group:        "vip",
	}
	require.NoError(t, db.Create(ch2).Error)
	require.NoError(t, ch2.AddAbilities(nil))

	// 另建一个在 20 秒防抖窗口内被撤回的临时渠道 #3
	chTransient := &model.Channel{
		Name:   "Transient-Ch",
		Type:   constant.ChannelTypeOpenAI,
		Key:    "up-key-3",
		Status: common.ChannelStatusEnabled,
		Models: "glm-5",
		Group:  "default",
	}
	require.NoError(t, db.Create(chTransient).Error)
	require.NoError(t, chTransient.AddAbilities(nil))

	// t=2000 发现增量：全部处于 pending 防抖等待，尚未发往 TV-Watch
	service.ReconcileTvWatchOnce(2000, service.TvWatchActor{UserId: rootOps.Id, Username: rootOps.Username})
	assert.Empty(t, outbound)

	// 在防抖到期前（t=2010）禁用临时渠道 #3
	require.NoError(t, db.Model(chTransient).Update("status", common.ChannelStatusManuallyDisabled).Error)
	model.InitChannelCache()

	// t=2021 防抖到期：ch2 的 6 个真实上游模型发出（unpriced-llm 未触发，chTransient 被撤回清理）
	service.ReconcileTvWatchOnce(2021, service.TvWatchActor{UserId: rootOps.Id, Username: rootOps.Username})

	mu.Lock()
	require.Len(t, outbound, 6)
	sentByUpstream := map[string]capturedCall{}
	for _, c := range outbound {
		assert.Equal(t, "Bearer tvw_ak_live", c.AuthHeader)
		assert.True(t, c.ChannelCached, "channel must be warmed into memory cache before calling TV-Watch")
		assert.Equal(t, fmt.Sprintf("%d", ch2.Id), c.Body["channel_key"])
		ep := c.Body["endpoint"].(map[string]any)
		assert.Equal(t, fmt.Sprintf("sk-%s-%d", bizTok.Key, ch2.Id), ep["api_key"])
		assert.Equal(t, "https://maas.example.com/v1", ep["base_url"])
		sentByUpstream[fmt.Sprint(c.Body["upstream_model"])] = c
	}
	mu.Unlock()

	assert.Equal(t, "glm-5", sentByUpstream["zai-org/GLM-5"].Body["external_model"])
	assert.Equal(t, "gpt-5", sentByUpstream["gpt-5"].Body["external_model"], "unsuffixed base model must win over gpt-5-high")
	assert.Contains(t, sentByUpstream, "qwen-4")
	assert.Contains(t, sentByUpstream, "qwen-4-max")
	assert.Contains(t, sentByUpstream, "deepseek-ai/DeepSeek-V3-0324")

	// 验证 text-embedding-3-small 被记录为 ignored，且临时渠道 #3 的 pending 行已被清理
	embRow, err := model.GetTvWatchSubmissionByPair(ch2.Id, "text-embedding-3-small")
	require.NoError(t, err)
	assert.Equal(t, model.TvWatchStatusIgnored, embRow.Status)
	_, err = model.GetTvWatchSubmissionByPair(chTransient.Id, "glm-5")
	assert.ErrorIs(t, err, gorm.ErrRecordNotFound)

	// 4. 在同渠道新增别名 glm-5-latest（仍映射 zai-org/GLM-5）、修改 BaseURL、以及故障自动禁用再恢复启用：均不应重复提测！
	baseURL2 := "https://new-upstream.example.com"
	ch2.Models = ch2.Models + ",glm-5-latest"
	ch2.BaseURL = &baseURL2
	require.NoError(t, db.Save(ch2).Error)
	require.NoError(t, db.Model(ch2).Update("status", common.ChannelStatusAutoDisabled).Error)
	require.NoError(t, db.Model(ch2).Update("status", common.ChannelStatusEnabled).Error)
	service.ReconcileTvWatchOnce(2100, service.TvWatchActor{UserId: rootOps.Id, Username: rootOps.Username})
	service.ReconcileTvWatchOnce(2130, service.TvWatchActor{UserId: rootOps.Id, Username: rootOps.Username})
	assert.Len(t, outbound, 6, "same-upstream alias, base_url edit, and status flap must not retrigger")

	// 5. 先有渠道后补价格（给 unpriced-llm 补上显式价格）+ 修改 deepseek-v3 的映射指向新上游模型 v3-1226：两者都应触发！
	newMapping := `{"glm-5":"zai-org/GLM-5","glm-5-latest":"zai-org/GLM-5","deepseek-v3":"deepseek-ai/DeepSeek-V3-1226"}`
	ch2.ModelMapping = &newMapping
	ch2.Models = ch2.Models + ",flaky-llm"
	require.NoError(t, db.Save(ch2).Error)
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{
		"glm-5": 1.0,
		"glm-5-latest": 1.0,
		"gpt-5": 2.0,
		"gpt-5-high": 2.0,
		"qwen-4": 1.5,
		"qwen-4-max": 3.0,
		"deepseek-v3": 1.0,
		"text-embedding-3-small": 0.1,
		"unpriced-llm": 1.2,
		"flaky-llm": 1.0
	}`))

	service.ReconcileTvWatchOnce(3000, service.TvWatchActor{UserId: rootOps.Id, Username: rootOps.Username})
	service.ReconcileTvWatchOnce(3025, service.TvWatchActor{UserId: rootOps.Id, Username: rootOps.Username}) // flaky-llm 第 1 次 429 -> +60s
	service.ReconcileTvWatchOnce(3090, service.TvWatchActor{UserId: rootOps.Id, Username: rootOps.Username}) // flaky-llm 第 2 次 429 -> +300s
	service.ReconcileTvWatchOnce(3400, service.TvWatchActor{UserId: rootOps.Id, Username: rootOps.Username}) // flaky-llm 第 3 次 429 -> failed

	v3NewRow, err := model.GetTvWatchSubmissionByPair(ch2.Id, "deepseek-ai/DeepSeek-V3-1226")
	require.NoError(t, err)
	assert.Equal(t, model.TvWatchStatusSubmitted, v3NewRow.Status)

	pricedLateRow, err := model.GetTvWatchSubmissionByPair(ch2.Id, "unpriced-llm")
	require.NoError(t, err)
	assert.Equal(t, model.TvWatchStatusSubmitted, pricedLateRow.Status)

	flakyRow, err := model.GetTvWatchSubmissionByPair(ch2.Id, "flaky-llm")
	require.NoError(t, err)
	assert.Equal(t, model.TvWatchStatusFailed, flakyRow.Status)
	assert.Equal(t, 3, flakyRow.Attempts)
	assert.Contains(t, flakyRow.LastError, "429")

	// 6. 管理接口手动重试 failed 记录 -> 立即转为 submitted，并核对审计日志无任何密钥泄露
	_, retryResp := invokeTvWatchAPI(
		t,
		rootOps,
		http.MethodPost,
		fmt.Sprintf("/api/tvwatch/submissions/%d/retry", flakyRow.Id),
		RetryTvWatchSubmission,
		"",
		gin.Params{{Key: "id", Value: fmt.Sprintf("%d", flakyRow.Id)}},
	)
	require.Equal(t, true, retryResp["success"], retryResp["message"])

	reloadedFlaky, err := model.GetTvWatchSubmissionById(flakyRow.Id)
	require.NoError(t, err)
	assert.Equal(t, model.TvWatchStatusSubmitted, reloadedFlaky.Status)
	assert.NotEmpty(t, reloadedFlaky.SubmissionId)

	var audits []model.AuditLog
	require.NoError(t, db.Order("id ASC").Find(&audits).Error)
	var actions []string
	for _, a := range audits {
		actions = append(actions, a.Action)
		rawAudit, mErr := common.Marshal(a)
		require.NoError(t, mErr)
		assert.NotContains(t, string(rawAudit), bizTok.Key)
		assert.NotContains(t, string(rawAudit), "tvw_ak_live")
	}
	assert.Contains(t, actions, "tvwatch.setting.update")
	assert.Contains(t, actions, "tvwatch.submission.trigger")
	assert.Contains(t, actions, "tvwatch.submission.failed")
}
