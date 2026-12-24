package controller

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupModelSquareControllerTest(t *testing.T) *gorm.DB {
	t.Helper()
	previousDB, previousLogDB := model.DB, model.LOG_DB
	previousMainType, previousLogType := common.MainDatabaseType(), common.LogDatabaseType()
	previousMaster, previousCache, previousRedis, previousSQLite := common.IsMasterNode, common.MemoryCacheEnabled, common.RedisEnabled, common.SQLitePath
	t.Setenv("SQL_DSN", "")
	t.Setenv("LOG_SQL_DSN", "")
	common.IsMasterNode, common.MemoryCacheEnabled, common.RedisEnabled = false, false, false
	common.SQLitePath = filepath.Join(t.TempDir(), "model_square.db")
	require.NoError(t, model.InitDB())
	db := model.DB
	model.LOG_DB = db
	common.SetLogDatabaseType(common.MainDatabaseType())
	require.NoError(t, db.AutoMigrate(
		&model.Option{},
		&model.Model{},
		&model.Vendor{},
		&model.Channel{},
		&model.Ability{},
		&model.ChannelModelCapability{},
		&model.QuotaData{},
	))
	model.InvalidatePricingCache()
	model.InvalidateCapabilityCache()
	t.Cleanup(func() {
		sqlDB, dbErr := db.DB()
		if dbErr == nil {
			require.NoError(t, sqlDB.Close())
		}
		model.DB, model.LOG_DB = previousDB, previousLogDB
		common.SetDatabaseTypes(previousMainType, previousLogType)
		common.IsMasterNode, common.MemoryCacheEnabled, common.RedisEnabled, common.SQLitePath = previousMaster, previousCache, previousRedis, previousSQLite
		model.InvalidatePricingCache()
		model.InvalidateCapabilityCache()
	})
	return db
}

func seedModelSquareModel(t *testing.T, db *gorm.DB, id int, name string, capabilities string) {
	t.Helper()
	require.NoError(t, db.Create(&model.Model{
		Id:           id,
		ModelName:    name,
		Status:       1,
		NameRule:     model.NameRuleExact,
		Capabilities: capabilities,
	}).Error)
	require.NoError(t, db.Create(&model.Channel{
		Id:     id,
		Name:   fmt.Sprintf("channel-%d", id),
		Group:  "default",
		Models: name,
		Status: common.ChannelStatusEnabled,
	}).Error)
	require.NoError(t, db.Create(&model.Ability{
		Group:     "default",
		Model:     name,
		ChannelId: id,
		Enabled:   true,
	}).Error)
}

func TestGetModelSquareSupportsPagination(t *testing.T) {
	db := setupModelSquareControllerTest(t)
	for index := 1; index <= 3; index++ {
		seedModelSquareModel(t, db, index, fmt.Sprintf("catalog-model-%d", index), "")
	}
	model.InvalidatePricingCache()

	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(recorder)
	context.Request = httptest.NewRequest(http.MethodGet, "/api/model-square?offset=1&limit=1", nil)

	GetModelSquare(context)

	assert.Equal(t, http.StatusOK, recorder.Code)
	var response struct {
		Data struct {
			Items  []modelSquareItem `json:"items"`
			Total  int64             `json:"total"`
			Offset int               `json:"offset"`
			Limit  int               `json:"limit"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	require.Len(t, response.Data.Items, 1)
	assert.Equal(t, 2, response.Data.Items[0].ID)
	assert.Equal(t, "catalog-model-2", response.Data.Items[0].ModelName)
	require.NotNil(t, response.Data.Items[0].BasePricing)
	assert.Equal(t, "catalog-model-2", response.Data.Items[0].BasePricing.SourceModel)
	assert.Equal(t, int64(3), response.Data.Total)
	assert.Equal(t, 1, response.Data.Offset)
	assert.Equal(t, 1, response.Data.Limit)
}

func TestGetModelSquareDetailExposesCapabilityDerivedFields(t *testing.T) {
	db := setupModelSquareControllerTest(t)
	capabilities := `{
		"context": {"max_input_tokens": 131072, "max_output_tokens": 8192},
		"modalities": {"input": {"text": true, "image": {"supported": true}}, "output": ["text"]},
		"tools": {"supported": true, "tool_choice": ["auto", "required"]},
		"structured_output": {"json_schema": true},
		"reasoning": {"supported": true, "efforts": ["low", "high"]},
		"params": {"temperature": {"min": 0, "max": 1.5}, "top_p": {"min": 0, "max": 1}, "n": {"max": 2}},
		"streaming": {"supported": true}
	}`
	seedModelSquareModel(t, db, 1, "capability-model", capabilities)
	expression := `tier("base", p * 2 + c * 8)`
	for key, value := range map[string]string{
		"billing_setting.billing_mode": `{"capability-model":"tiered_expr"}`,
		"billing_setting.billing_expr": `{"capability-model":"tier(\"base\", p * 2 + c * 8)","unrelated-model":"private-pricing"}`,
	} {
		require.NoError(t, db.Create(&model.Option{Key: key, Value: value}).Error)
	}
	model.InvalidatePricingCache()
	require.NoError(t, model.InitCapabilityCache())

	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(recorder)
	context.Params = gin.Params{{Key: "id", Value: "1"}}
	context.Request = httptest.NewRequest(http.MethodGet, "/api/model-square/1", nil)

	GetModelSquareDetail(context)

	assert.Equal(t, http.StatusOK, recorder.Code)
	var response struct {
		Success bool            `json:"success"`
		Data    modelSquareItem `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	require.True(t, response.Success)
	require.NotNil(t, response.Data.BasePricing)
	assert.Equal(t, "capability-model", response.Data.BasePricing.SourceModel)
	assert.Equal(t, expression, response.Data.BasePricing.Effective["billing_setting.billing_expr"])
	assert.NotContains(t, recorder.Body.String(), "unrelated-model")
	assert.NotContains(t, recorder.Body.String(), "private-pricing")
	assert.NotContains(t, recorder.Body.String(), `"options"`)
	require.NotNil(t, response.Data.MaxInputTokens)
	assert.Equal(t, int64(131072), *response.Data.MaxInputTokens)
	assert.True(t, response.Data.CapabilityDeclared)
	require.Len(t, response.Data.Channels, 1)
	assert.True(t, response.Data.Channels[0].CapabilityDeclared)
	assert.Contains(t, response.Data.Capabilities, "structured_output")
	assert.Contains(t, response.Data.Capabilities, "reasoning")
	assert.Contains(t, response.Data.InputModalities, "image")
	assert.Equal(t, int64(8192), *response.Data.MaxOutputTokens)
	parameters := make(map[string]struct{ Type, Range string }, len(response.Data.Parameters))
	for _, parameter := range response.Data.Parameters {
		parameters[parameter.Name] = struct{ Type, Range string }{Type: parameter.Type, Range: parameter.Range}
	}
	assert.Equal(t, "number", parameters["temperature"].Type)
	assert.Equal(t, "0 ~ 1.5", parameters["temperature"].Range)
	assert.Equal(t, "integer", parameters["n"].Type)
	assert.Equal(t, "1 ~ 2", parameters["n"].Range)
}

func TestGetModelSquareDetailRejectsUnknownModel(t *testing.T) {
	setupModelSquareControllerTest(t)

	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(recorder)
	context.Params = gin.Params{{Key: "id", Value: "404"}}
	context.Request = httptest.NewRequest(http.MethodGet, "/api/model-square/404", nil)

	GetModelSquareDetail(context)

	var response struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	assert.False(t, response.Success)
	assert.Equal(t, "model not found", response.Message)
}

func TestGetModelSquareListsExactModelsWithChannels(t *testing.T) {
	db := setupModelSquareControllerTest(t)
	require.NoError(t, db.Create(&model.Model{
		Id:           10,
		ModelName:    "family-model-1",
		Status:       1,
		NameRule:     model.NameRuleExact,
		Capabilities: `{"params":{"top_p":{"min":0,"max":1}},"tools":{"supported":true}}`,
	}).Error)
	setting := `{"cost_multiplier":{"family-model-1":1.5}}`
	require.NoError(t, db.Create(&model.Channel{
		Id: 7, Name: "seven", Group: "default", Models: "family-model-1",
		Status: common.ChannelStatusEnabled, Setting: &setting,
	}).Error)
	require.NoError(t, db.Create(&model.Ability{
		Group: "default", Model: "family-model-1", ChannelId: 7, Enabled: true,
	}).Error)
	require.NoError(t, model.InitCapabilityCache())
	require.NoError(t, model.SetChannelModelCapability(7, "family-model-1", `{"params":{"top_p":{"min":0,"max":0.5}}}`))
	model.InvalidatePricingCache()

	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(recorder)
	context.Request = httptest.NewRequest(http.MethodGet, "/api/model-square", nil)
	GetModelSquare(context)

	require.Equal(t, http.StatusOK, recorder.Code)
	var response struct {
		Data struct {
			Items []modelSquareItem `json:"items"`
			Total int64             `json:"total"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	require.Equal(t, int64(1), response.Data.Total)
	require.Len(t, response.Data.Items, 1)
	item := response.Data.Items[0]
	assert.Equal(t, "family-model-1", item.ModelName)
	assert.True(t, strings.HasPrefix(item.CatalogKey, "m_"), "详情路由键按模型名编码")
	assert.Equal(t, 10, item.ID, "元数据取该模型的精确声明行")
	require.NotNil(t, item.Pricing, "列表条目带美元单价")
	assert.Contains(t, item.Capabilities, "function_calling")
	require.Len(t, item.Channels, 1)
	assert.Equal(t, 7, item.Channels[0].ID)
	assert.Equal(t, 1.5, item.Channels[0].CostMultiplier)
	topP := ""
	for _, parameter := range item.Channels[0].Parameters {
		if parameter.Name == "top_p" {
			topP = parameter.Range
		}
	}
	assert.Equal(t, "0 ~ 0.5", topP, "渠道收窄后的生效能力")

	detail, err := getModelSquareItemByCatalogKey(item.CatalogKey, service.GetUserUsableGroups(""))
	require.NoError(t, err)
	assert.Equal(t, "family-model-1", detail.ModelName)
	assert.Equal(t, item.CatalogKey, detail.CatalogKey)
	require.Len(t, detail.Channels, 1)
	assert.Equal(t, 1.5, detail.Channels[0].CostMultiplier)

	// 带斜杠的模型名必须编码成单个路径段，否则详情路由无法匹配。
	slashed := modelSquareCatalogKey("vendor/model-x")
	assert.NotContains(t, slashed, "/")
	decodedName, ok := decodeModelSquareCatalogKey(slashed)
	require.True(t, ok)
	assert.Equal(t, "vendor/model-x", decodedName)
}

func TestModelSquarePricingFromPricing(t *testing.T) {
	cacheRatio := 0.5
	tests := []struct {
		name    string
		pricing model.Pricing
		want    string
	}{
		{
			name:    "token priced with cache",
			pricing: model.Pricing{ModelRatio: 1.5, CompletionRatio: 2, CacheRatio: &cacheRatio},
			want:    `{"input_price":3,"output_price":6,"cache_read_price":1.5}`,
		},
		{
			name:    "token priced without cache",
			pricing: model.Pricing{ModelRatio: 1.5, CompletionRatio: 2},
			want:    `{"input_price":3,"output_price":6}`,
		},
		{
			name:    "per call priced ignores ratios",
			pricing: model.Pricing{QuotaType: 1, ModelPrice: 0.04, ModelRatio: 9, CompletionRatio: 9, CacheRatio: &cacheRatio},
			want:    `{"input_price":0.04,"output_price":0.04}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := common.Marshal(modelSquarePricingFromPricing(tt.pricing))
			require.NoError(t, err)
			assert.JSONEq(t, tt.want, string(got))
		})
	}
	previousQuotaPerUnit := common.QuotaPerUnit
	t.Cleanup(func() { common.QuotaPerUnit = previousQuotaPerUnit })
	common.QuotaPerUnit = 1_000_000
	got, err := common.Marshal(modelSquarePricingFromPricing(model.Pricing{ModelRatio: 1.5, CompletionRatio: 2}))
	require.NoError(t, err)
	assert.JSONEq(t, `{"input_price":1.5,"output_price":3}`, string(got))
}

func TestGetModelSquareFiltersPrivateGroupsAndReturnsModelOrder(t *testing.T) {
	db := setupModelSquareControllerTest(t)

	previousUsable := setting.UserUsableGroups2JSONString()
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default"}`))
	savedCfg := map[string]string{}
	require.NoError(t, config.GlobalConfig.SaveToDB(func(key, value string) error {
		if strings.HasPrefix(key, "model_square_setting.") {
			savedCfg[key] = value
		}
		return nil
	}))
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
		"model_square_setting.sort_mode":   "manual",
		"model_square_setting.sort_models": `["public-beta","private-only","public-alpha"]`,
	}))
	t.Cleanup(func() {
		require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(previousUsable))
		require.NoError(t, config.GlobalConfig.LoadFromDB(savedCfg))
	})

	for idx, name := range []string{"public-alpha", "public-beta", "private-only"} {
		require.NoError(t, db.Create(&model.Model{
			Id:        idx + 1,
			ModelName: name,
			Status:    1,
			NameRule:  model.NameRuleExact,
		}).Error)
	}
	pubCh := &model.Channel{Id: 1, Name: "pub", Group: "default", Models: "public-alpha,public-beta", Status: common.ChannelStatusEnabled}
	privCh := &model.Channel{Id: 2, Name: "priv", Group: "secret", Models: "public-alpha,private-only", Status: common.ChannelStatusEnabled}
	require.NoError(t, db.Create(pubCh).Error)
	require.NoError(t, db.Create(privCh).Error)
	require.NoError(t, db.Create(&model.Ability{Group: "default", Model: "public-alpha", ChannelId: 1, Enabled: true}).Error)
	require.NoError(t, db.Create(&model.Ability{Group: "default", Model: "public-beta", ChannelId: 1, Enabled: true}).Error)
	require.NoError(t, db.Create(&model.Ability{Group: "secret", Model: "public-alpha", ChannelId: 2, Enabled: true}).Error)
	require.NoError(t, db.Create(&model.Ability{Group: "secret", Model: "private-only", ChannelId: 2, Enabled: true}).Error)
	model.InvalidatePricingCache()

	gin.SetMode(gin.TestMode)
	// 1. Default user cannot see private-only model, secret enable_group, or secret channel #2.
	recDefault := httptest.NewRecorder()
	ctxDefault, _ := gin.CreateTestContext(recDefault)
	ctxDefault.Request = httptest.NewRequest(http.MethodGet, "/api/model-square", nil)
	common.SetContextKey(ctxDefault, constant.ContextKeyUserGroup, "default")
	GetModelSquare(ctxDefault)
	require.Equal(t, http.StatusOK, recDefault.Code)
	var listResp struct {
		Data struct {
			Items      []modelSquareItem        `json:"items"`
			Total      int64                    `json:"total"`
			ModelOrder service.ModelSquareOrder `json:"model_order"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recDefault.Body.Bytes(), &listResp))
	assert.Equal(t, int64(2), listResp.Data.Total)
	require.Len(t, listResp.Data.Items, 2)
	assert.Equal(t, "public-alpha", listResp.Data.Items[0].ModelName)
	assert.Equal(t, []string{"default"}, listResp.Data.Items[0].EnableGroup)
	require.Len(t, listResp.Data.Items[0].Channels, 1, "private channel must not leak on shared model")
	assert.Equal(t, 1, listResp.Data.Items[0].Channels[0].ID)
	assert.Equal(t, []string{"public-beta", "public-alpha"}, listResp.Data.ModelOrder.Recommended, "model_order omits hidden private-only model")

	// Detail endpoint also rejects private-only model for default viewer.
	recDetailDenied := httptest.NewRecorder()
	ctxDetailDenied, _ := gin.CreateTestContext(recDetailDenied)
	ctxDetailDenied.Params = gin.Params{{Key: "id", Value: "3"}}
	ctxDetailDenied.Request = httptest.NewRequest(http.MethodGet, "/api/model-square/3", nil)
	common.SetContextKey(ctxDetailDenied, constant.ContextKeyUserGroup, "default")
	GetModelSquareDetail(ctxDetailDenied)
	var detailDenied struct {
		Success bool `json:"success"`
	}
	require.NoError(t, common.Unmarshal(recDetailDenied.Body.Bytes(), &detailDenied))
	assert.False(t, detailDenied.Success)

	// 2. Viewer in "secret" group sees private-only model as well.
	recSecret := httptest.NewRecorder()
	ctxSecret, _ := gin.CreateTestContext(recSecret)
	ctxSecret.Request = httptest.NewRequest(http.MethodGet, "/api/model-square", nil)
	common.SetContextKey(ctxSecret, constant.ContextKeyUserGroup, "secret")
	GetModelSquare(ctxSecret)
	require.NoError(t, common.Unmarshal(recSecret.Body.Bytes(), &listResp))
	assert.Equal(t, int64(3), listResp.Data.Total)
	assert.Equal(t, []string{"public-beta", "private-only", "public-alpha"}, listResp.Data.ModelOrder.Recommended)
}
