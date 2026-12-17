package middleware

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	appdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/autorouter"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/autorouter_setting"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type streamedBodyStorage struct {
	common.BodyStorage
}

func (streamedBodyStorage) Bytes() ([]byte, error) {
	return nil, errors.New("disk body must be read through readers")
}

func TestJSONModelRoutingUsesReadersForDiskBodies(t *testing.T) {
	previous := common.GetDiskCacheConfig()
	t.Cleanup(func() { common.SetDiskCacheConfig(previous) })
	large := strings.Repeat("image-data", 32<<10)
	prefix := `{"model":"model-a",`
	acrossRead := prefix + strings.Repeat(" ", (64<<10)-len(prefix)-3) + `"\u006d\u006f\u0064\u0065\u006c":"model-b"}`
	for _, disk := range []bool{false, true} {
		storageName := "memory"
		if disk {
			storageName = "file"
		}
		t.Run(storageName, func(t *testing.T) {
			common.SetDiskCacheConfig(common.DiskCacheConfig{Enabled: disk, ThresholdMB: 0, MaxSizeMB: 16, Path: t.TempDir()})
			for _, tt := range []struct {
				name, body, model, group, wantError string
			}{
				{"large body", `{"model":"model-a","group":"g","stream":true,"background":false,"input":"` + large + `"}`, "model-a", "g", ""},
				{"fields after payload", `{"input":"` + large + `","model":"model-a","group":"g"}`, "model-a", "g", ""},
				{"escaped model key", `{"\u006d\u006f\u0064\u0065\u006c":"model-a"}`, "model-a", "", ""},
				{"nested models", `{"model":"model-a","nested":[{"model":"x"},{"model":"y"}],"text":"\"model\":false"}`, "model-a", "", ""},
				{"long unrelated key", `{"` + large + `":"x","model":"model-a"}`, "model-a", "", ""},
				{"duplicate model", `{"model":"model-a","model":"model-b"}`, "", "", "model must be provided once"},
				{"duplicate key across reads", acrossRead, "", "", "model must be provided once"},
				{"wrong model type", `{"model":false}`, "", "", "field model must be a string"},
				{"wrong group type", `{"model":"model-a","group":[]}`, "", "", "field group must be a string"},
				{"trailing JSON", `{"model":"model-a"} {}`, "", "", "invalid JSON request body"},
				{"truncated payload", `{"model":"model-a","input":"` + large, "", "", "invalid JSON request body"},
			} {
				t.Run(tt.name, func(t *testing.T) {
					storage, err := common.CreateBodyStorage([]byte(tt.body))
					require.NoError(t, err)
					t.Cleanup(func() { require.NoError(t, storage.Close()) })
					require.Equal(t, disk, storage.IsDisk())
					c, _ := gin.CreateTestContext(httptest.NewRecorder())
					c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(tt.body))
					c.Request.Header.Set("Content-Type", "application/json")
					if disk {
						c.Set(common.KeyBodyStorage, streamedBodyStorage{storage})
					} else {
						c.Set(common.KeyBodyStorage, storage)
					}
					request, err := getModelFromJSONBody(c)
					if tt.wantError != "" {
						require.EqualError(t, err, tt.wantError)
						return
					}
					require.NoError(t, err)
					assert.Equal(t, tt.model, request.Model)
					assert.Equal(t, tt.group, request.Group)
					if tt.name == "large body" {
						stream, background := jsonBodyBoolFlags(c)
						assert.True(t, stream)
						assert.False(t, background)
					}
					var decoded ModelRequest
					require.NoError(t, common.UnmarshalBodyReusableNoCopy(c, &decoded))
					assert.Equal(t, *request, decoded)
					replayed, err := io.ReadAll(c.Request.Body)
					require.NoError(t, err)
					assert.Equal(t, tt.body, string(replayed))
				})
			}
		})
	}
}

func TestChannelMatchesExpectedTaskPluginUsesGenericChannelSetting(t *testing.T) {
	channel := &model.Channel{Type: constant.ChannelTypeTaskPlugin}
	channel.SetSetting(dto.ChannelSettings{TaskPluginKey: "generic-alpha"})

	assert.True(t, channelMatchesExpectedTaskPlugin(nil, channel, "generic-alpha"))
	assert.False(t, channelMatchesExpectedTaskPlugin(nil, channel, "generic-beta"))
	assert.False(t, channelMatchesExpectedTaskPlugin(nil, channel, ""))
}

func TestChannelMatchesExpectedTaskPluginUsesPinnedLegacyIndex(t *testing.T) {
	registry := jsplugin.NewRegistry()
	alpha, err := registry.Register(distributorTaskPluginSource("legacy-alpha", constant.ChannelTypeKling), jsplugin.Options{})
	require.NoError(t, err)
	pinnedGeneration := registry.Generation()

	require.NoError(t, registry.Unregister("legacy-alpha"))
	_, err = registry.Register(distributorTaskPluginSource("legacy-beta", constant.ChannelTypeKling), jsplugin.Options{})
	require.NoError(t, err)

	c, _ := gin.CreateTestContext(nil)
	c.Set(jsplugin.ContextKeyPinnedPlugin, jsplugin.PinnedPlugin{
		Generation: pinnedGeneration,
		Plugin:     alpha,
	})
	channel := &model.Channel{Type: constant.ChannelTypeKling}

	assert.True(t, channelMatchesExpectedTaskPlugin(c, channel, "legacy-alpha"))
	assert.False(t, channelMatchesExpectedTaskPlugin(c, channel, "legacy-beta"))
	assert.False(t, channelMatchesExpectedTaskPlugin(c, &model.Channel{Type: constant.ChannelTypeJimeng}, "legacy-alpha"))
}

// Two plugins may declare one built-in channel type, each with its own
// models: a channel of the type serves the plugin of the requested model, and
// when both declare it the first in key order runs.
func TestSharedChannelTypeServesEachDeclaringPlugin(t *testing.T) {
	registry := jsplugin.NewRegistry()
	_, err := registry.Register(distributorEndpointPluginSourceWithModels("zhipu-video", constant.ChannelTypeZhipu_v4, "glm-video", "glm-shared"), jsplugin.Options{})
	require.NoError(t, err)
	_, err = registry.Register(distributorEndpointPluginSourceWithModels("zhipu-image", constant.ChannelTypeZhipu_v4, "glm-image", "glm-shared"), jsplugin.Options{})
	require.NoError(t, err)
	generation := registry.Generation()
	require.Empty(t, registry.RoutingErrors())
	channel := &model.Channel{Id: 1, Type: constant.ChannelTypeZhipu_v4}

	for _, testCase := range []struct{ model, plugin string }{
		{model: "glm-video", plugin: "zhipu-video"},
		{model: "glm-image", plugin: "zhipu-image"},
		{model: "glm-shared", plugin: "zhipu-image"},
	} {
		t.Run(testCase.model, func(t *testing.T) {
			candidates := generation.LookupEndpointCandidates("POST", "/v1/responses", testCase.model)
			require.NotEmpty(t, candidates)
			c, _ := gin.CreateTestContext(nil)
			c.Set(jsplugin.ContextKeyPinnedPlugin, jsplugin.PinnedPlugin{Generation: generation, Plugin: candidates[len(candidates)-1].Plugin})
			c.Set(jsplugin.ContextKeyPinnedEndpoint, jsplugin.PinnedEndpoint{
				Generation: generation,
				Plugin:     candidates[len(candidates)-1].Plugin,
				Protocol:   candidates[len(candidates)-1].Protocol,
				Operation:  candidates[len(candidates)-1].Operation,
				Model:      testCase.model,
				Candidates: candidates,
			})
			expected := candidates[len(candidates)-1].Plugin.Meta.Key
			c.Set("expected_task_plugin_key", expected)

			assert.True(t, channelMatchesExpectedTaskPlugin(c, channel, expected))
			require.Nil(t, SetupContextForSelectedChannel(c, channel, testCase.model))
			value, exists := c.Get(jsplugin.ContextKeyPinnedEndpoint)
			require.True(t, exists)
			assert.Equal(t, testCase.plugin, value.(jsplugin.PinnedEndpoint).Plugin.Meta.Key)
		})
	}
}

func TestChannelMatchesExpectedTaskPluginRejectsUnindexedLegacyChannel(t *testing.T) {
	registry := jsplugin.NewRegistry()
	plugin, err := registry.Register(distributorTaskPluginSource("legacy-alpha", constant.ChannelTypeKling), jsplugin.Options{})
	require.NoError(t, err)

	c, _ := gin.CreateTestContext(nil)
	c.Set(jsplugin.ContextKeyPinnedPlugin, jsplugin.PinnedPlugin{
		Generation: registry.Generation(),
		Plugin:     plugin,
	})

	assert.False(t, channelMatchesExpectedTaskPlugin(c, &model.Channel{Type: constant.ChannelTypeJimeng}, "legacy-alpha"))
	assert.False(t, channelMatchesExpectedTaskPlugin(c, &model.Channel{Type: 0}, "legacy-alpha"))
	assert.True(t, channelMatchesExpectedTaskPlugin(c, &model.Channel{Type: constant.ChannelTypeJimeng}, ""))
	assert.False(t, channelMatchesExpectedTaskPlugin(nil, &model.Channel{Type: constant.ChannelTypeKling}, "legacy-alpha"))

	c.Set("expected_task_plugin_key", "legacy-alpha")
	setupErr := SetupContextForSelectedChannel(c, &model.Channel{Type: constant.ChannelTypeJimeng}, "task-model")
	require.NotNil(t, setupErr)
	assert.Contains(t, setupErr.Error(), "does not match")
}

func TestSharedEndpointRebindsToSelectedLegacyProvider(t *testing.T) {
	registry := jsplugin.NewRegistry()
	_, err := registry.Register(distributorEndpointPluginSource("gemini-shared", constant.ChannelTypeGemini), jsplugin.Options{})
	require.NoError(t, err)
	_, err = registry.Register(distributorEndpointPluginSource("vertex-shared", constant.ChannelTypeVertexAi), jsplugin.Options{})
	require.NoError(t, err)
	candidates := registry.Generation().LookupEndpointCandidates("POST", "/v1/responses", "task-model")
	require.Len(t, candidates, 2)

	c, _ := gin.CreateTestContext(nil)
	c.Set(jsplugin.ContextKeyPinnedPlugin, jsplugin.PinnedPlugin{Generation: registry.Generation(), Plugin: candidates[0].Plugin})
	c.Set(jsplugin.ContextKeyPinnedEndpoint, jsplugin.PinnedEndpoint{
		Generation: registry.Generation(),
		Plugin:     candidates[0].Plugin,
		Protocol:   candidates[0].Protocol,
		Operation:  candidates[0].Operation,
		Model:      "task-model",
		Candidates: candidates,
	})
	c.Set("expected_task_plugin_key", candidates[0].Plugin.Meta.Key)

	geminiChannel := &model.Channel{Id: 1, Type: constant.ChannelTypeGemini}
	vertexChannel := &model.Channel{Id: 2, Type: constant.ChannelTypeVertexAi}
	assert.True(t, channelMatchesExpectedTaskPlugin(c, geminiChannel, candidates[0].Plugin.Meta.Key))
	assert.True(t, channelMatchesExpectedTaskPlugin(c, vertexChannel, candidates[0].Plugin.Meta.Key))
	assert.False(t, channelMatchesExpectedTaskPlugin(c, &model.Channel{Type: constant.ChannelTypeKling}, candidates[0].Plugin.Meta.Key))

	require.Nil(t, SetupContextForSelectedChannel(c, vertexChannel, "task-model"))
	pinnedValue, exists := c.Get(jsplugin.ContextKeyPinnedEndpoint)
	require.True(t, exists)
	pinned, ok := pinnedValue.(jsplugin.PinnedEndpoint)
	require.True(t, ok)
	assert.Equal(t, "vertex-shared", pinned.Plugin.Meta.Key)
	assert.Equal(t, "vertex-shared", c.GetString("expected_task_plugin_key"))
	assert.Equal(t, "vertex-shared", c.GetString("task_plugin_key"))
	assert.True(t, channelMatchesExpectedTaskPlugin(c, geminiChannel, "vertex-shared"), "a retry may select another declared provider")
}

func distributorTaskPluginSource(key string, channelType int) string {
	return fmt.Sprintf(`
export const meta = {
  apiVersion: 1,
  key: %q,
  name: %q,
  version: "1.0.0",
  author: {name: "Test"},
  channelTypes: [%d],
  models: ["task-model"],
  fetchMode: "per_task",
};
export function buildSubmitRequest() { return {}; }
export function parseSubmitResponse() { return {taskId: "task"}; }
export function buildQueryRequest() { return {}; }
export function parseTaskResult() { return {status: "SUCCESS"}; }
`, key, key, channelType)
}

func distributorEndpointPluginSource(key string, channelType int) string {
	return distributorEndpointPluginSourceWithModels(key, channelType, "task-model")
}

func distributorEndpointPluginSourceWithModels(key string, channelType int, models ...string) string {
	encoded, _ := common.Marshal(models)
	return fmt.Sprintf(`
export const meta = {
  apiVersion: 1,
  key: %q,
  name: %q,
  version: "1.0.0",
  author: {name: "Test"},
  channelTypes: [%d],
  models: %s,
  fetchMode: "per_task",
  protocols: [{name: "openai_responses", supports: ["stream", "sync", "background"]}],
};
export function buildSubmitRequest() { return {}; }
export function parseSubmitResponse() { return {taskId: "task"}; }
export function buildQueryRequest() { return {}; }
export function parseTaskResult() { return {status: "SUCCESS"}; }
export const protocols = {openai_responses: {
  decodeRequest: function(ctx) { return {kind: "submit", model: ctx.model, requestBody: ctx.body.value}; },
  renderEvents: function() { return {events: [], state: null, done: false}; },
  renderFinal: function() { return {output: []}; },
}};
`, key, key, channelType, encoded)
}

func TestTokenModelLimitAllowsLegacyAliasAndModifierVariant(t *testing.T) {
	aliasOnly := map[string]bool{"claude-3-7-sonnet-thinking": true}
	assert.True(t, TokenModelLimitAllows(aliasOnly, "claude-3-7-sonnet-thinking"))
	assert.False(t, TokenModelLimitAllows(aliasOnly, "claude-3-7-sonnet"))

	baseOnly := map[string]bool{"claude-3-7-sonnet": true}
	assert.True(t, TokenModelLimitAllows(baseOnly, "claude-3-7-sonnet@thinking:on"))
	assert.True(t, TokenModelLimitAllows(baseOnly, "claude-3-7-sonnet-thinking"))

	wildcard := map[string]bool{"gemini-2.5-flash-thinking-*": true}
	assert.True(t, TokenModelLimitAllows(wildcard, "gemini-2.5-flash-thinking-8192"))
}

// /v1/tools/search and /v1/tools/fetch always route and bill by the DeepSeek
// routing names. A model named in the body is ignored: a chat model there
// would price the call at zero tokens.
func TestGetModelRequestAssignsDeepSeekToolRoutingNames(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct{ path, body, want string }{
		{"/v1/tools/search", `{"query":"deepseek","count":3}`, constant.DeepSeekSearchModel},
		{"/v1/tools/fetch", `{"url":"https://example.com/"}`, constant.DeepSeekFetchModel},
		{"/v1/tools/search", `{"query":"deepseek","model":"deepseek-flash"}`, constant.DeepSeekSearchModel},
		{"/v1/tools/fetch", `{"url":"https://example.com/","model":"deepseek-v4-pro"}`, constant.DeepSeekFetchModel},
	} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
		c.Request.Header.Set("Content-Type", "application/json")
		modelRequest, shouldSelectChannel, err := getModelRequest(c)
		require.NoError(t, err, tc.body)
		assert.True(t, shouldSelectChannel, tc.body)
		assert.Equal(t, tc.want, modelRequest.Model, tc.body)
	}
}

func TestTokenModelLimitAllowsExemptAtNameByFullName(t *testing.T) {
	settings := model_setting.GetGlobalSettings()
	original := append([]string(nil), settings.ThinkingModelBlacklist...)
	t.Cleanup(func() { settings.ThinkingModelBlacklist = original })
	settings.ThinkingModelBlacklist = append(original, "re:.*@sha256:.*")

	fullOnly := map[string]bool{"opaque@sha256:deadbeef": true}
	assert.True(t, TokenModelLimitAllows(fullOnly, "opaque@sha256:deadbeef"))

	baseOnly := map[string]bool{"opaque": true}
	assert.False(t, TokenModelLimitAllows(baseOnly, "opaque@sha256:deadbeef"))
}

func TestDistributeModelAvailability(t *testing.T) {
	require.NoError(t, i18n.Init())
	autoGroups := setting.AutoGroups2JsonString()
	usableGroups := setting.UserUsableGroups2JSONString()
	groupRatios := ratio_setting.GroupRatio2JSONString()
	t.Cleanup(func() {
		require.NoError(t, setting.UpdateAutoGroupsByJsonString(autoGroups))
		require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(usableGroups))
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(groupRatios))
	})
	require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["default","vip"]`))
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default","vip":"VIP"}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1,"vip":1}`))

	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			db := setupChannelRoutingTestDB(t, dialect)
			for _, channel := range []*model.Channel{
				{Group: "default", Models: "online", Status: common.ChannelStatusEnabled},
				{Group: "default", Models: "auto-paused", Status: common.ChannelStatusAutoDisabled},
				{Group: "vip", Models: "deepseek-flash", Status: common.ChannelStatusManuallyDisabled},
				{Group: "private", Models: "private-only", Status: common.ChannelStatusEnabled},
			} {
				channel.Type = constant.ChannelTypeOpenAI
				channel.Key = "routing-test"
				require.NoError(t, db.Create(channel).Error)
				require.NoError(t, channel.AddAbilities(db))
			}
			for _, cache := range []bool{false, true} {
				common.MemoryCacheEnabled = cache
				model.InitChannelCache()
				for _, tc := range []struct {
					name, group, model, path string
					tokenGroups              []string
					status                   int
					lookupFailure            bool
				}{
					{name: "unknown", group: "default", model: "unknown", status: http.StatusNotFound},
					{name: "other group only", path: "/v1/messages", group: "default", model: "private-only", status: http.StatusNotFound},
					{name: "manually disabled", path: "/v1/messages", group: "vip", model: "deepseek-flash", status: http.StatusServiceUnavailable},
					{name: "automatically disabled", group: "default", model: "auto-paused", status: http.StatusServiceUnavailable},
					{name: "normalized model in later auto group", group: "auto", model: "deepseek-flash@effort:max", status: http.StatusServiceUnavailable},
					{name: "restricted auto groups", group: "auto", tokenGroups: []string{"default"}, model: "deepseek-flash", status: http.StatusNotFound},
					{name: "enabled", group: "auto", model: "online", status: http.StatusNoContent},
					{name: "lookup error", group: "auto", model: "unknown", status: http.StatusServiceUnavailable, lookupFailure: true},
					{name: "healthy group after lookup error", group: "auto", tokenGroups: []string{"vip", "default"}, model: "online", status: http.StatusNoContent, lookupFailure: true},
				} {
					t.Run(fmt.Sprintf("cache=%t/%s", cache, tc.name), func(t *testing.T) {
						if tc.lookupFailure {
							failNext := true
							queries := db.Callback().Query()
							abilityTable := db.NamingStrategy.TableName("Ability")
							const callback = "test:fail_first_route_lookup"
							// 选渠道之前，分发器先按分组查一遍可用渠道来限定范围，那次查询出错只当作
							// 没有结果。要让错误落到选渠道的查询上，预期 503 的用例里每次查询都失败。
							failEvery := tc.status == http.StatusServiceUnavailable
							require.NoError(t, queries.Before("gorm:query").Register(callback, func(tx *gorm.DB) {
								if (failNext || failEvery) && tx.Statement.Table == abilityTable {
									failNext = false
									tx.AddError(errors.New("channel lookup failed"))
								}
							}))
							t.Cleanup(func() {
								require.NoError(t, queries.Remove(callback))
								assert.Equal(t, cache && tc.status == http.StatusNoContent, failNext)
							})
						}
						path := common.GetStringIfEmpty(tc.path, "/v1/chat/completions")
						router := gin.New()
						router.POST(path, func(c *gin.Context) {
							common.SetContextKey(c, constant.ContextKeyUsingGroup, tc.group)
							common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
							if tc.tokenGroups != nil {
								common.SetContextKey(c, constant.ContextKeyTokenAutoGroups, tc.tokenGroups)
							}
						}, Distribute(), func(c *gin.Context) { c.Status(http.StatusNoContent) })
						req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(fmt.Sprintf(`{"model":%q}`, tc.model)))
						req.Header.Set("Content-Type", "application/json")
						req.Header.Set("Accept-Language", "en")
						w := httptest.NewRecorder()
						router.ServeHTTP(w, req)
						require.Equal(t, tc.status, w.Code, w.Body.String())
						if tc.status == http.StatusNotFound {
							assert.Contains(t, w.Body.String(), `"code":"model_not_found"`)
							assert.Contains(t, w.Body.String(), "Model "+tc.model+" is not configured for any group available to this request")
						}
					})
				}
			}
		})
	}
}

func TestDistributeHidesTaskPluginDetailsButLogsDiagnostics(t *testing.T) {
	require.NoError(t, i18n.Init())
	const group = "private-plugin-error-test-group"
	db := setupChannelRoutingTestDB(t, "sqlite")
	channel := &model.Channel{Type: constant.ChannelTypeKling, Group: group, Models: "task-model", Status: common.ChannelStatusManuallyDisabled}
	require.NoError(t, db.Create(channel).Error)
	require.NoError(t, channel.AddAbilities(db))
	common.MemoryCacheEnabled = true
	model.InitChannelCache()
	for _, locale := range []struct{ language, message string }{
		{"en", "No available channel for model task-model under group " + group + ": the model is claimed by a task plugin, which has no enabled channel serving it (distributor)"},
		{"zh-CN", "分组 " + group + " 下模型 task-model 无可用渠道：该模型由任务插件认领，但当前没有启用的渠道可服务此模型（distributor）"},
		{"zh-TW", "分組 " + group + " 下模型 task-model 無可用管道：該模型由任務插件認領，但目前沒有啟用的管道可服務此模型（distributor）"},
	} {
		for _, providerCount := range []int{1, 2} {
			t.Run(fmt.Sprintf("%s/%d_providers", locale.language, providerCount), func(t *testing.T) {
				registry := jsplugin.NewRegistry()
				keys := []string{"private-provider-alpha", "private-provider-beta"}[:providerCount]
				for index, key := range keys {
					_, err := registry.Register(distributorEndpointPluginSource(key, constant.ChannelTypeKling+index), jsplugin.Options{})
					require.NoError(t, err)
				}
				generation := registry.Generation()
				candidates := generation.LookupEndpointCandidates("POST", "/v1/responses", "task-model")
				require.Len(t, candidates, providerCount)

				var logs bytes.Buffer
				common.LogWriterMu.Lock()
				previousWriter := gin.DefaultErrorWriter
				gin.DefaultErrorWriter = &logs
				common.LogWriterMu.Unlock()
				t.Cleanup(func() {
					common.LogWriterMu.Lock()
					gin.DefaultErrorWriter = previousWriter
					common.LogWriterMu.Unlock()
				})

				router := gin.New()
				router.POST("/v1/responses", RequestId(), func(c *gin.Context) {
					common.SetContextKey(c, constant.ContextKeyUsingGroup, group)
					c.Set("resolved_task_model", "task-model")
					c.Set("expected_task_plugin_key", keys[0])
					c.Set(jsplugin.ContextKeyPinnedPlugin, jsplugin.PinnedPlugin{Generation: generation, Plugin: candidates[0].Plugin})
					if providerCount > 1 {
						c.Set(jsplugin.ContextKeyPinnedEndpoint, jsplugin.PinnedEndpoint{
							Generation: generation, Plugin: candidates[0].Plugin,
							Protocol: candidates[0].Protocol, Operation: candidates[0].Operation,
							Model: "task-model", Candidates: candidates,
						})
					}
				}, Distribute(), func(c *gin.Context) {
					t.Error("unavailable requests must stop before the relay handler")
					c.Status(http.StatusNoContent)
				})
				request := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
				request.Header.Set("Accept-Language", locale.language)
				recorder := httptest.NewRecorder()
				router.ServeHTTP(recorder, request)

				require.Equal(t, http.StatusServiceUnavailable, recorder.Code)
				requestID := recorder.Header().Get(common.RequestIdKey)
				require.NotEmpty(t, requestID)
				assert.JSONEq(t, fmt.Sprintf(`{"error":{"message":%q,"type":"new_api_error","code":"model_not_found"}}`,
					locale.message+" (request id: "+requestID+")"), recorder.Body.String())
				assert.NotContains(t, recorder.Body.String(), "disable or override")
				for _, key := range keys {
					assert.NotContains(t, recorder.Body.String(), key)
					assert.Contains(t, logs.String(), key)
				}
				assert.Contains(t, logs.String(), requestID)
				assert.Contains(t, logs.String(), `group="`+group+`"`)
				assert.Contains(t, logs.String(), `model="task-model"`)
				assert.Contains(t, logs.String(), "reason=no_eligible_channel")
			})
		}
	}
}

func TestNoAvailableChannelMessageWithoutPlugin(t *testing.T) {
	require.NoError(t, i18n.Init())
	plain, _ := gin.CreateTestContext(nil)
	plain.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	plain.Request.Header.Set("Accept-Language", "en")
	generic := noAvailableChannelMessage(plain, "default", "gpt-4o", i18n.MsgDistributorNoAvailableChannel)
	assert.NotContains(t, generic, "task plugin")
	assert.Contains(t, generic, "gpt-4o")
}

func TestSharedEndpointRebindsToSelectedType61Plugin(t *testing.T) {
	registry := jsplugin.NewRegistry()
	for _, key := range []string{"alpha", "beta"} {
		source := strings.Replace(distributorEndpointPluginSource(key, 0), "channelTypes: [0],", "", 1)
		_, err := registry.Register(source, jsplugin.Options{})
		require.NoError(t, err)
	}
	generation := registry.Generation()
	candidates := generation.LookupEndpointCandidates("POST", "/v1/responses", "task-model")
	require.Len(t, candidates, 2)
	c, _ := gin.CreateTestContext(nil)
	c.Set(jsplugin.ContextKeyPinnedPlugin, jsplugin.PinnedPlugin{Generation: generation, Plugin: candidates[0].Plugin})
	c.Set(jsplugin.ContextKeyPinnedEndpoint, jsplugin.PinnedEndpoint{Generation: generation, Plugin: candidates[0].Plugin, Protocol: candidates[0].Protocol, Operation: candidates[0].Operation, Model: "task-model", Candidates: candidates})
	c.Set("expected_task_plugin_key", "alpha")
	channel := &model.Channel{Id: 2, Type: constant.ChannelTypeTaskPlugin}
	channel.SetSetting(dto.ChannelSettings{TaskPluginKey: "unrelated"})
	assert.False(t, channelMatchesExpectedTaskPlugin(c, channel, "alpha"))
	channel.SetSetting(dto.ChannelSettings{TaskPluginKey: "beta"})
	require.Nil(t, SetupContextForSelectedChannel(c, channel, "task-model"))
	assert.Equal(t, "beta", c.GetString("task_plugin_key"))
	assert.Equal(t, "beta", c.GetString("expected_task_plugin_key"))
	assert.Equal(t, "beta", c.MustGet(jsplugin.ContextKeyPinnedEndpoint).(jsplugin.PinnedEndpoint).Plugin.Meta.Key)
}

// On a native path two plugins declare, the selected channel names the
// executing plugin, which takes over the route and the task identity.
func TestSharedNativeRouteRebindsToSelectedPlugin(t *testing.T) {
	registry := jsplugin.NewRegistry()
	for _, key := range []string{"route-alpha", "route-beta"} {
		_, err := registry.Register(fmt.Sprintf(`
export const meta = {apiVersion: 1, key: %q, name: %q, version: "1.0.0", author: {name: "Test"}, models: ["task-model"], fetchMode: "per_task",
	routes: [{method: "POST", path: "/probe/v1/jobs", type: "submit", decode: "decode", render: "render"}]};
export const native = {decode() { return {}; }, render() { return {}; }};
export function buildSubmitRequest() { return {}; }
export function parseSubmitResponse() { return {}; }
export function buildQueryRequest() { return {}; }
export function parseTaskResult() { return {}; }
`, key, key), jsplugin.Options{})
		require.NoError(t, err)
	}
	generation := registry.Generation()
	candidates := generation.LookupDeclaredRoutes("POST", "/probe/v1/jobs")
	require.Len(t, candidates, 2)
	c, _ := gin.CreateTestContext(nil)
	c.Set(jsplugin.ContextKeyPinnedPlugin, jsplugin.PinnedPlugin{Generation: generation, Plugin: candidates[0].Plugin})
	c.Set(jsplugin.ContextKeyPinnedRoute, jsplugin.PinnedRoute{Generation: generation, Plugin: candidates[0].Plugin, Route: candidates[0].Route, Candidates: candidates})
	c.Set("expected_task_plugin_key", "route-alpha")
	channel := &model.Channel{Id: 3, Type: constant.ChannelTypeTaskPlugin}
	channel.SetSetting(dto.ChannelSettings{TaskPluginKey: "unrelated"})
	assert.False(t, channelMatchesExpectedTaskPlugin(c, channel, "route-alpha"))
	channel.SetSetting(dto.ChannelSettings{TaskPluginKey: "route-beta"})

	require.Nil(t, SetupContextForSelectedChannel(c, channel, "task-model"))
	pinned := c.MustGet(jsplugin.ContextKeyPinnedRoute).(jsplugin.PinnedRoute)
	assert.Same(t, candidates[1].Plugin, pinned.Plugin)
	assert.Equal(t, candidates[1].Route, pinned.Route)
	assert.Same(t, candidates[1].Plugin, c.MustGet(jsplugin.ContextKeyPinnedPlugin).(jsplugin.PinnedPlugin).Plugin)
	for _, key := range []string{"expected_task_plugin_key", "task_plugin_key", "platform"} {
		assert.Equal(t, "route-beta", c.GetString(key), key)
	}
}

func TestChannelMatchesExpectedTaskPluginUsesNewAPIExtensions(t *testing.T) {
	channel := &model.Channel{Type: constant.ChannelTypeNewAPI}
	channel.SetSetting(dto.ChannelSettings{TaskPluginKey: "single", TaskExtendPluginKeys: []string{"ext-alpha", "ext-beta"}})

	assert.True(t, channelMatchesExpectedTaskPlugin(nil, channel, "ext-alpha"))
	assert.True(t, channelMatchesExpectedTaskPlugin(nil, channel, "single"), "the single key stays valid on a New API channel")
	assert.False(t, channelMatchesExpectedTaskPlugin(nil, channel, "ext-gamma"))
	assert.True(t, channelMatchesExpectedTaskPlugin(nil, channel, ""), "requests without a pinned plugin still use the gateway")
	assert.False(t, channelMatchesExpectedTaskPlugin(nil, &model.Channel{Type: constant.ChannelTypeNewAPI}, "ext-alpha"))
}

func TestSharedEndpointRebindsToBoundNewAPIExtension(t *testing.T) {
	registry := jsplugin.NewRegistry()
	for _, key := range []string{"alpha", "beta"} {
		source := strings.Replace(distributorEndpointPluginSource(key, 0), "channelTypes: [0],", "", 1)
		_, err := registry.Register(source, jsplugin.Options{})
		require.NoError(t, err)
	}
	generation := registry.Generation()
	candidates := generation.LookupEndpointCandidates("POST", "/v1/responses", "task-model")
	require.Len(t, candidates, 2)
	pin := func(expected string) *gin.Context {
		pinned := candidates[0]
		if candidates[1].Plugin.Meta.Key == expected {
			pinned = candidates[1]
		}
		c, _ := gin.CreateTestContext(nil)
		c.Set(jsplugin.ContextKeyPinnedPlugin, jsplugin.PinnedPlugin{Generation: generation, Plugin: pinned.Plugin})
		c.Set(jsplugin.ContextKeyPinnedEndpoint, jsplugin.PinnedEndpoint{Generation: generation, Plugin: pinned.Plugin, Protocol: pinned.Protocol, Operation: pinned.Operation, Model: "task-model", Candidates: candidates})
		c.Set("expected_task_plugin_key", expected)
		return c
	}

	channel := &model.Channel{Id: 3, Type: constant.ChannelTypeNewAPI}
	channel.SetSetting(dto.ChannelSettings{TaskExtendPluginKeys: []string{"unrelated"}})
	assert.False(t, channelMatchesExpectedTaskPlugin(pin("alpha"), channel, "alpha"))

	channel.SetSetting(dto.ChannelSettings{TaskExtendPluginKeys: []string{"beta"}})
	c := pin("alpha")
	require.Nil(t, SetupContextForSelectedChannel(c, channel, "task-model"))
	assert.Equal(t, "beta", c.GetString("task_plugin_key"), "the only bound candidate executes")
	assert.Equal(t, "beta", c.GetString("expected_task_plugin_key"))
	assert.Equal(t, "beta", c.MustGet(jsplugin.ContextKeyPinnedEndpoint).(jsplugin.PinnedEndpoint).Plugin.Meta.Key)

	channel.SetSetting(dto.ChannelSettings{TaskExtendPluginKeys: []string{"alpha", "beta"}})
	c = pin("beta")
	require.Nil(t, SetupContextForSelectedChannel(c, channel, "task-model"))
	assert.Equal(t, "alpha", c.GetString("task_plugin_key"), "the first bound candidate executes regardless of the earlier pin")
	assert.Equal(t, "alpha", c.MustGet(jsplugin.ContextKeyPinnedEndpoint).(jsplugin.PinnedEndpoint).Plugin.Meta.Key)
}

type autoDistributeBench struct {
	DefaultModels    []string
	FixedDecision    *autorouter.DecisionItem
	PreferCheapest   bool
	LastRouteRequest *autorouter.RouteRequest
}

var activeAutoBench *autoDistributeBench

// setupAutoRoutingDistribute 建一个内存库并挂载轻量级外部策略桩端点，
// 验证 Distribute 整流后的 RouteRequest（候选过滤、渠道倍率、阶梯估算）及响应写回。
func setupAutoRoutingDistribute(t *testing.T, defaultModels []string, channels map[int][]string) *gorm.DB {
	t.Helper()
	require.NoError(t, i18n.Init())

	previousDB := model.DB
	previousCache := common.MemoryCacheEnabled
	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.Model{}, &model.Channel{}, &model.Ability{}, &model.ChannelModelStatus{}, &model.ChannelModelCapability{}))
	model.DB = db
	common.MemoryCacheEnabled = true

	priority := int64(0)
	weight := uint(100)
	for channelID, models := range channels {
		require.NoError(t, db.Create(&model.Channel{
			Id: channelID, Type: constant.ChannelTypeOpenAI, Key: fmt.Sprintf("key-%d", channelID),
			Status: common.ChannelStatusEnabled, Name: fmt.Sprintf("channel-%d", channelID),
			Weight: &weight, Priority: &priority, Group: "default", Models: strings.Join(models, ","),
		}).Error)
		for _, modelName := range models {
			require.NoError(t, db.Create(&model.Ability{
				Group: "default", Model: modelName, ChannelId: channelID, Enabled: true, Priority: &priority, Weight: weight,
			}).Error)
		}
	}
	model.InitChannelCache()

	bench := &autoDistributeBench{DefaultModels: defaultModels}
	prevBench := activeAutoBench
	activeAutoBench = bench

	strategySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req autorouter.RouteRequest
		require.NoError(t, common.DecodeJson(r.Body, &req))
		bench.LastRouteRequest = &req

		resp := stubStrategyResponse(t, bench, &req)
		raw, _ := common.Marshal(resp)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(raw)
	}))

	setting := autorouter_setting.GetAutoRouterSetting()
	saved := *setting
	setting.Enabled = true
	setting.Strategies = []autorouter_setting.StrategyConfig{{
		ID:       "standalone_bench",
		Type:     autorouter_setting.StrategyTypeRemoteHTTP,
		Endpoint: strategySrv.URL,
	}}
	setting.TrafficPolicy = autorouter_setting.TrafficPolicy{
		ActiveStrategy:   "standalone_bench",
		FallbackStrategy: autorouter_setting.FallbackDisabled,
	}

	t.Cleanup(func() {
		strategySrv.Close()
		activeAutoBench = prevBench
		*setting = saved
		model.DB = previousDB
		common.MemoryCacheEnabled = previousCache
		model.InvalidateCapabilityCache()
		if sqlDB, dbErr := db.DB(); dbErr == nil {
			require.NoError(t, sqlDB.Close())
		}
	})
	return db
}

func stubStrategyResponse(t *testing.T, bench *autoDistributeBench, req *autorouter.RouteRequest) autorouter.RouteResponse {
	t.Helper()
	if len(req.Candidates) == 0 {
		return autorouter.RouteResponse{}
	}
	if bench.FixedDecision != nil {
		return autorouter.RouteResponse{Decisions: []autorouter.DecisionItem{*bench.FixedDecision}}
	}
	if bench.PreferCheapest {
		var dbChannels []*model.Channel
		require.NoError(t, model.DB.Find(&dbChannels).Error)
		snap, err := service.BuildAutoRouterCatalogFromChannels(dbChannels)
		require.NoError(t, err)
		bestModel := req.Candidates[0].Model
		bestCost := math.MaxFloat64
		for _, cand := range req.Candidates {
			cost := stubEffectiveCatalogCost(snap, req, cand)
			if cost < bestCost {
				bestCost = cost
				bestModel = cand.Model
			}
		}
		return autorouter.RouteResponse{
			TaskType:  "code.build",
			Decisions: []autorouter.DecisionItem{{Model: bestModel, EffortMode: autorouter.EffortModeSet, Effort: "xhigh"}},
		}
	}
	byModel := make(map[string]autorouter.CandidateRouteInfo, len(req.Candidates))
	for _, cand := range req.Candidates {
		byModel[cand.Model] = cand
	}
	for _, name := range bench.DefaultModels {
		if cand, ok := byModel[name]; ok && cand.AllowsClientReasoning {
			return autorouter.RouteResponse{Decisions: []autorouter.DecisionItem{{Model: name, EffortMode: autorouter.EffortModeKeepClient}}}
		}
	}
	return autorouter.RouteResponse{Decisions: []autorouter.DecisionItem{{Model: req.Candidates[0].Model, EffortMode: autorouter.EffortModeKeepClient}}}
}

func stubEffectiveCatalogCost(snap *autorouter.CatalogSnapshot, req *autorouter.RouteRequest, cand autorouter.CandidateRouteInfo) float64 {
	cm, ok := snap.Models[cand.Model]
	if !ok {
		return math.MaxFloat64
	}
	inPrice, outPrice := cm.Pricing.InputPricePerM, cm.Pricing.OutputPricePerM
	if cm.Pricing.Kind == autorouter.CatalogPriceTiered && len(cm.Pricing.Tiers) > 0 {
		est := max(req.TurnSignals.EstimatedInputTokensByFamily[cm.TokenizerFamily], 1)
		picked := cm.Pricing.Tiers[len(cm.Pricing.Tiers)-1]
		for _, tier := range cm.Pricing.Tiers {
			if tier.MaxInputTokens == 0 || est <= tier.MaxInputTokens {
				picked = tier
				break
			}
		}
		inPrice, outPrice = picked.InputPricePerM, picked.OutputPricePerM
	}
	groupRatio := max(req.Caller.EffectiveGroupRatio, 1)
	if cand.GroupRatioOverride != nil && *cand.GroupRatioOverride > 0 {
		groupRatio = *cand.GroupRatioOverride
	}
	mult := 1.0
	if cand.PreselectedChannelID > 0 {
		for _, ch := range cm.Channels {
			if ch.ChannelID == cand.PreselectedChannelID && ch.CostMultiplier > 0 {
				mult = ch.CostMultiplier
				break
			}
		}
	} else if len(cm.Channels) > 0 {
		var sum, totalW float64
		for _, ch := range cm.Channels {
			if len(cand.AllowedChannelIDs) > 0 && !slices.Contains(cand.AllowedChannelIDs, ch.ChannelID) {
				continue
			}
			w := float64(max(ch.Weight, 1))
			m := ch.CostMultiplier
			if m <= 0 {
				m = 1
			}
			sum += w * m
			totalW += w
		}
		if totalW > 0 {
			mult = sum / totalW
		}
	}
	return (3*inPrice + outPrice) / 4 * groupRatio * mult
}

// serveAutoRoutingRequest 让请求经过真实的 Distribute，返回处理器看到的存储请求体。
func serveAutoRoutingRequest(t *testing.T, path string, tokenID int, body string) (stored string, originalModel string, recorder *httptest.ResponseRecorder) {
	t.Helper()
	return serveAutoRoutingRequestIn(t, path, "default", tokenID, body)
}

// serveAutoRoutingRequestIn 同 serveAutoRoutingRequest，但令牌分组可指定（例如 "auto"）。
func serveAutoRoutingRequestIn(t *testing.T, path, usingGroup string, tokenID int, body string, setup ...func(*gin.Context)) (stored string, originalModel string, recorder *httptest.ResponseRecorder) {
	t.Helper()
	router := gin.New()
	// 用通配路由：Gemini 原生路径（/v1beta/models/x:generateContent）不能直接注册成路由模式。
	router.POST("/*any", RequestId(), func(c *gin.Context) {
		common.SetContextKey(c, constant.ContextKeyUsingGroup, usingGroup)
		common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
		common.SetContextKey(c, constant.ContextKeyTokenId, tokenID)
		for _, apply := range setup {
			apply(c)
		}
	}, Distribute(), func(c *gin.Context) {
		storage, err := common.GetBodyStorage(c)
		require.NoError(t, err)
		raw, err := storage.Bytes()
		require.NoError(t, err)
		stored = string(raw)
		originalModel = c.GetString("original_model")
		c.Status(http.StatusNoContent)
	})
	request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	recorder = httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	return stored, originalModel, recorder
}

// serveAutoRoutingResult 同 serveAutoRoutingRequestIn（聊天补全入口、default 分组），
// 另外返回 Distribute 存下的选路结果。
func serveAutoRoutingResult(t *testing.T, tokenID int, body string, setup ...func(*gin.Context)) (*autorouter.Result, string, *httptest.ResponseRecorder) {
	t.Helper()
	var result *autorouter.Result
	setup = append(setup, func(c *gin.Context) {
		// 结果是 Distribute 存的，要等整条链跑完才能读。
		c.Next()
		result = service.GetAutoRouterResult(c)
	})
	_, originalModel, recorder := serveAutoRoutingRequestIn(t, "/v1/chat/completions", "default", tokenID, body, setup...)
	return result, originalModel, recorder
}

func TestDistributeAutoRewritesStoredBodyModel(t *testing.T) {
	setupAutoRoutingDistribute(t, []string{"general"}, map[int][]string{1: {"general"}})
	useModelPrices(t, map[string]float64{"general": 1})

	stored, originalModel, recorder := serveAutoRoutingRequest(t, "/v1/chat/completions", 9601,
		`{"model":"auto","messages":[{"role":"user","content":"hello"}],"temperature":0.2}`)

	require.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())
	assert.Equal(t, "general", originalModel)
	assert.JSONEq(t, `{"model":"general","messages":[{"role":"user","content":"hello"}],"temperature":0.2}`, stored,
		"透传渠道原样转发存储的请求体，里面的 model 必须是解析后的模型而不是 auto")
}

// 额度档位用完不影响选路：指定模型的请求照常用这个模型，锁定模型 key 照常拒绝 auto。
func TestDistributeKeepsModelPastQuotaTier(t *testing.T) {
	db := setupAutoRoutingDistribute(t, []string{"general"}, map[int][]string{1: {"general", "fixed"}})
	useModelPrices(t, map[string]float64{"general": 1, "fixed": 1})
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.SubscriptionPlan{}, &model.UserSubscription{}, &model.QuotaData{}))
	operation_setting.SetQuotaTierEnabled(true)
	t.Cleanup(func() { operation_setting.SetQuotaTierEnabled(false) })
	user := model.User{Username: "tier-user", Password: "unused-password-hash", Status: common.UserStatusEnabled, Group: "default"}
	require.NoError(t, db.Create(&user).Error)
	plan := model.SubscriptionPlan{Title: "v1", TotalAmount: 100, DurationUnit: model.SubscriptionDurationYear, DurationValue: 1, Enabled: true}
	require.NoError(t, db.Create(&plan).Error)
	sub := model.UserSubscription{UserId: user.Id, PlanId: plan.Id, AmountTotal: 100, AmountUsed: 130, StartTime: 1, EndTime: 1 << 40, Status: "active", Source: model.SubscriptionSourceQuotaTier}
	require.NoError(t, db.Create(&sub).Error)
	asTierUser := func(c *gin.Context) {
		c.Set("id", user.Id)
		common.SetContextKey(c, constant.ContextKeyTokenModelLimitEnabled, true)
		common.SetContextKey(c, constant.ContextKeyTokenModelLimit, map[string]bool{"fixed": true})
		common.SetContextKey(c, constant.ContextKeyTokenRoutingMode, common.TokenRoutingModeFixed)
	}
	body := `{"model":"fixed","messages":[{"role":"user","content":"hello"}]}`

	stored, originalModel, recorder := serveAutoRoutingRequestIn(t, "/v1/chat/completions", "default", 9611, body, asTierUser)
	require.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())
	assert.Equal(t, "fixed", originalModel)
	assert.Equal(t, body, stored)

	_, _, recorder = serveAutoRoutingRequestIn(t, "/v1/chat/completions", "default", 9611,
		`{"model":"auto","messages":[{"role":"user","content":"hello"}]}`, asTierUser)
	assert.Equal(t, http.StatusForbidden, recorder.Code)
}

// 智能路由 key 的对话请求不管传什么模型都改走 auto，模型池是 auto 的候选范围；
// embedding 这类 auto 不支持的接口按模型池直接调。
func TestDistributeSmartKeyRoutesChatThroughAuto(t *testing.T) {
	setupAutoRoutingDistribute(t, []string{"general", "pool-model"}, map[int][]string{1: {"general", "pool-model", "embed-model"}})
	useModelPrices(t, map[string]float64{"general": 1, "pool-model": 1, "embed-model": 1})
	smartKey := func(c *gin.Context) {
		common.SetContextKey(c, constant.ContextKeyTokenRoutingMode, common.TokenRoutingModeSmart)
	}
	smartKeyWithPool := func(c *gin.Context) {
		smartKey(c)
		common.SetContextKey(c, constant.ContextKeyTokenModelLimitEnabled, true)
		common.SetContextKey(c, constant.ContextKeyTokenModelLimit, map[string]bool{"pool-model": true, "embed-model": true})
	}

	stored, originalModel, recorder := serveAutoRoutingRequestIn(t, "/v1/chat/completions", "default", 9621,
		`{"model":"embed-model","messages":[{"role":"user","content":"hello"}]}`, smartKey)
	require.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())
	assert.Equal(t, "general", originalModel, "the model the client names is replaced by auto's choice")
	assert.JSONEq(t, `{"model":"general","messages":[{"role":"user","content":"hello"}]}`, stored)

	_, originalModel, recorder = serveAutoRoutingRequestIn(t, "/v1/chat/completions", "default", 9622,
		`{"model":"general","messages":[{"role":"user","content":"hello"}]}`, smartKeyWithPool)
	require.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())
	assert.Equal(t, "pool-model", originalModel, "a model outside the pool may be named, auto still chooses inside the pool")

	embedBody := `{"model":"embed-model","input":"hello"}`
	stored, originalModel, recorder = serveAutoRoutingRequestIn(t, "/v1/embeddings", "default", 9623, embedBody, smartKeyWithPool)
	require.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())
	assert.Equal(t, "embed-model", originalModel)
	assert.Equal(t, embedBody, stored, "auto does not serve embeddings, the pool model is called as named")

	_, _, recorder = serveAutoRoutingRequestIn(t, "/v1/embeddings", "default", 9624, `{"model":"general","input":"hello"}`, smartKeyWithPool)
	assert.Equal(t, http.StatusForbidden, recorder.Code, "outside auto the pool is still the key's whitelist")
}

// 锁定模型 key（含旧令牌的空值，上下文里都是 fixed）拒绝客户端传的 auto；平台关了 auto 时
// "auto" 只是普通模型名，不按这条规则拒绝。
func TestDistributeLockedKeyRejectsAuto(t *testing.T) {
	lockedKey := func(c *gin.Context) {
		common.SetContextKey(c, constant.ContextKeyTokenRoutingMode, common.TokenRoutingModeFixed)
	}

	t.Run("auto is refused, a named model is served", func(t *testing.T) {
		setupAutoRoutingDistribute(t, []string{"general"}, map[int][]string{1: {"general"}})
		useModelPrices(t, map[string]float64{"general": 1})

		_, _, recorder := serveAutoRoutingRequestIn(t, "/v1/chat/completions", "default", 9631,
			`{"model":"auto","messages":[{"role":"user","content":"hello"}]}`, lockedKey)
		assert.Equal(t, http.StatusForbidden, recorder.Code)
		assert.Contains(t, recorder.Body.String(), "model: auto")

		body := `{"model":"general","messages":[{"role":"user","content":"hello"}]}`
		stored, originalModel, recorder := serveAutoRoutingRequestIn(t, "/v1/chat/completions", "default", 9632, body, lockedKey)
		require.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())
		assert.Equal(t, "general", originalModel)
		assert.Equal(t, body, stored)
	})

	t.Run("with auto turned off auto is an ordinary model name", func(t *testing.T) {
		setupAutoRoutingDistribute(t, []string{"general"}, map[int][]string{1: {"general", "auto"}})
		useModelPrices(t, map[string]float64{"general": 1, "auto": 1})
		autorouter_setting.GetAutoRouterSetting().Enabled = false

		body := `{"model":"auto","messages":[{"role":"user","content":"hello"}]}`
		stored, originalModel, recorder := serveAutoRoutingRequestIn(t, "/v1/chat/completions", "default", 9633, body, lockedKey)
		require.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())
		assert.Equal(t, "auto", originalModel)
		assert.Equal(t, body, stored)
	})
}

func TestDistributeHybridKeyAllowsAutoAndNamedModels(t *testing.T) {
	setupAutoRoutingDistribute(t, []string{"general"}, map[int][]string{1: {"general", "private-model"}})
	useModelPrices(t, map[string]float64{"general": 1, "private-model": 1})
	hybridKey := func(c *gin.Context) {
		common.SetContextKey(c, constant.ContextKeyTokenRoutingMode, common.TokenRoutingModeHybrid)
	}

	autoBody := `{"model":"auto","messages":[{"role":"user","content":"hello"}]}`
	stored, originalModel, recorder := serveAutoRoutingRequestIn(t, "/v1/chat/completions", "default", 9641, autoBody, hybridKey)
	require.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())
	assert.Equal(t, "general", originalModel)
	assert.JSONEq(t, `{"model":"general","messages":[{"role":"user","content":"hello"}]}`, stored)

	namedBody := `{"model":"private-model","messages":[{"role":"user","content":"hello"}]}`
	stored, originalModel, recorder = serveAutoRoutingRequestIn(t, "/v1/chat/completions", "default", 9642, namedBody, hybridKey)
	require.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())
	assert.Equal(t, "private-model", originalModel)
	assert.Equal(t, namedBody, stored)

	poolKey := func(c *gin.Context) {
		hybridKey(c)
		common.SetContextKey(c, constant.ContextKeyTokenModelLimitEnabled, true)
		common.SetContextKey(c, constant.ContextKeyTokenModelLimit, map[string]bool{"private-model": true})
	}
	_, _, recorder = serveAutoRoutingRequestIn(t, "/v1/chat/completions", "default", 9643,
		`{"model":"general","messages":[{"role":"user","content":"hello"}]}`, poolKey)
	assert.Equal(t, http.StatusForbidden, recorder.Code, "a hybrid key still enforcing its model pool on named models")

	_, _, recorder = serveAutoRoutingRequestIn(t, "/v1/completions", "default", 9644,
		`{"model":"auto","prompt":"hello"}`, hybridKey)
	assert.Equal(t, http.StatusForbidden, recorder.Code, "auto is not available on formats the auto router cannot serve")

	geminiBody := `{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`
	_, _, recorder = serveAutoRoutingRequestIn(t, "/v1beta/models/auto:generateContent", "default", 9645, geminiBody, hybridKey)
	assert.Equal(t, http.StatusForbidden, recorder.Code)

	stored, originalModel, recorder = serveAutoRoutingRequestIn(t, "/v1beta/models/private-model:generateContent", "default", 9646, geminiBody, hybridKey)
	require.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())
	assert.Equal(t, "private-model", originalModel)
	assert.Equal(t, geminiBody, stored)
}

// Gemini 原生格式（模型名在 URL 里）和 /v1/completions 都是对话，但 auto 改写不了：智能路由 key 在里面
// 写具体模型就能绕开 auto，所以平台开着 auto 时整种格式都拒绝（Gemini 的 embedContent 也拒，embedding
// 走 /v1/embeddings）。锁定模型 key 不受影响；平台关了 auto 时智能路由 key 照常按模型池直接调。
func TestDistributeSmartKeyCannotBypassAutoThroughFormatsAutoCannotRewrite(t *testing.T) {
	setupAutoRoutingDistribute(t, []string{"general"}, map[int][]string{1: {"general", "private-model"}})
	useModelPrices(t, map[string]float64{"general": 1, "private-model": 1})
	keyOf := func(mode common.TokenRoutingMode) func(*gin.Context) {
		return func(c *gin.Context) {
			common.SetContextKey(c, constant.ContextKeyTokenRoutingMode, mode)
		}
	}
	geminiBody := `{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`
	completionsBody := `{"model":"private-model","prompt":"hello"}`

	for _, tc := range []struct{ path, body, message string }{
		{"/v1beta/models/private-model:generateContent", geminiBody, "Gemini"},
		{"/v1beta/models/private-model:streamGenerateContent", geminiBody, "Gemini"},
		{"/v1beta/models/private-model:embedContent", geminiBody, "Gemini"},
		{"/v1/models/private-model:generateContent", geminiBody, "Gemini"},
		{"/v1/completions", completionsBody, "/v1/completions"},
	} {
		_, _, recorder := serveAutoRoutingRequestIn(t, tc.path, "default", 9651, tc.body, keyOf(common.TokenRoutingModeSmart))
		assert.Equal(t, http.StatusForbidden, recorder.Code, tc.path)
		assert.Contains(t, recorder.Body.String(), tc.message, tc.path)
	}

	for _, tc := range []struct{ path, body string }{
		{"/v1beta/models/private-model:generateContent", geminiBody},
		{"/v1/completions", completionsBody},
	} {
		stored, originalModel, recorder := serveAutoRoutingRequestIn(t, tc.path, "default", 9652, tc.body, keyOf(common.TokenRoutingModeFixed))
		require.Equal(t, http.StatusNoContent, recorder.Code, "%s: %s", tc.path, recorder.Body.String())
		assert.Equal(t, "private-model", originalModel, "a locked key calls the model it names: %s", tc.path)
		assert.Equal(t, tc.body, stored, tc.path)
	}

	autorouter_setting.GetAutoRouterSetting().Enabled = false
	for _, tc := range []struct{ path, body string }{
		{"/v1beta/models/private-model:generateContent", geminiBody},
		{"/v1/completions", completionsBody},
	} {
		_, originalModel, recorder := serveAutoRoutingRequestIn(t, tc.path, "default", 9653, tc.body, keyOf(common.TokenRoutingModeSmart))
		require.Equal(t, http.StatusNoContent, recorder.Code, "%s: %s", tc.path, recorder.Body.String())
		assert.Equal(t, "private-model", originalModel, "with auto turned off a smart key calls the model it names: %s", tc.path)
	}
}

func TestDistributeNonAutoRequestKeepsStoredBody(t *testing.T) {
	setupAutoRoutingDistribute(t, []string{"general"}, map[int][]string{1: {"general"}})
	body := `{"model":"general","messages":[{"role":"user","content":"hello"}]}`

	stored, originalModel, recorder := serveAutoRoutingRequest(t, "/v1/chat/completions", 9602, body)

	require.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())
	assert.Equal(t, "general", originalModel)
	assert.Equal(t, body, stored)
}

// 调度器决定渠道时，客户端发带推理后缀的名字、渠道只列了基础名，allowed_channel_ids
// 也要有这个渠道（原生选路能选到它）；以前这里是空的，调度器只能回"无候选"，请求 503。
func TestDistributeEnforcedSchedulerScopesSuffixedModelsLikeNativeRouting(t *testing.T) {
	setupAutoRoutingDistribute(t, []string{"gpt-5"}, map[int][]string{1: {"gpt-5"}, 2: {"other"}})
	var allowed []int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Model             string `json:"model"`
			AllowedChannelIDs []int  `json:"allowed_channel_ids"`
		}
		assert.NoError(t, common.DecodeJson(r.Body, &request))
		allowed = request.AllowedChannelIDs
		if len(allowed) == 0 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"no candidate endpoint"}`))
			return
		}
		_, _ = fmt.Fprintf(w, `{"decision_id":"d","catalog_version":"v","candidates":[{"endpoint_id":"new-api-ch-%d","channel_id":%d,"model":%q,"reason":["available"]}]}`,
			allowed[0], allowed[0], request.Model)
	}))
	defer server.Close()
	service.ConfigureSchedulerClientForTest(service.SchedulerClientConfig{Enabled: true, Mode: "enforced", BaseURL: server.URL, Token: "scheduler-test", Timeout: time.Second})
	t.Cleanup(func() { service.ConfigureSchedulerClientForTest(service.SchedulerClientConfig{}) })

	for index, requested := range []string{"gpt-5-low", "gpt-5@effort:high", "gpt-5"} {
		allowed = nil
		capacityModel := ""
		_, originalModel, recorder := serveAutoRoutingRequestIn(t, "/v1/chat/completions", "default", 9650+index,
			fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hello"}]}`, requested), func(c *gin.Context) {
				c.Next()
				capacityModel = common.GetContextKeyString(c, constant.ContextKeyChannelCapacityModel)
			})

		require.Equal(t, http.StatusNoContent, recorder.Code, "%s: %s", requested, recorder.Body.String())
		assert.Equal(t, requested, originalModel)
		assert.Equal(t, []int{1}, allowed, requested)
		// 中继按它算 <渠道, 上游模型> 计数池，与 Catalog 里这个渠道的池一致。
		assert.Equal(t, "gpt-5", capacityModel, requested)
	}
}

// auto 判断候选时强度变体只有渠道真的列了才算可用：渠道只列了 gpt-5 时选 gpt-5，
// 不会选 gpt-5-medium 再借后缀往上游加推理强度（模型不一定支持）。
func TestDistributeAutoOnlyResolvesListedEffortVariants(t *testing.T) {
	setupAutoRoutingDistribute(t, []string{"gpt-5"}, map[int][]string{1: {"gpt-5"}})
	useModelPrices(t, map[string]float64{"gpt-5": 1, "gpt-5-medium": 1})

	_, originalModel, recorder := serveAutoRoutingRequest(t, "/v1/chat/completions", 9660,
		`{"model":"auto","messages":[{"role":"user","content":"hello"}]}`)

	require.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())
	assert.Equal(t, "gpt-5", originalModel)
}

// 没注册任何外部策略时内置兜底策略选路：能力声明为空（{}）的非对话模型再便宜也不选，
// 选中的模型锁定它声明的最高推理档位。
func TestDistributeBuiltinStrategySkipsNonChatModelsAndLocksTheHighestEffort(t *testing.T) {
	db := setupAutoRoutingDistribute(t, nil, map[int][]string{1: {"embed-cheap", "chat-mid"}})
	useModelPrices(t, map[string]float64{"embed-cheap": 0.01, "chat-mid": 1})
	require.NoError(t, db.Create(&[]model.Model{
		{ModelName: "embed-cheap", NameRule: model.NameRuleExact, Status: 1, Capabilities: `{}`},
		{ModelName: "chat-mid", NameRule: model.NameRuleExact, Status: 1, Capabilities: `{"reasoning":{"supported":true,"efforts":["low","medium","high"]}}`},
	}).Error)
	require.NoError(t, model.InitCapabilityCache())
	setting := autorouter_setting.GetAutoRouterSetting()
	setting.Strategies, setting.TrafficPolicy = nil, autorouter_setting.TrafficPolicy{}

	stored, originalModel, recorder := serveAutoRoutingRequest(t, "/v1/chat/completions", 9661,
		`{"model":"auto","messages":[{"role":"user","content":"hello"}]}`)

	require.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())
	assert.Equal(t, "chat-mid", originalModel)
	assert.JSONEq(t, `{"model":"chat-mid","messages":[{"role":"user","content":"hello"}],"reasoning_effort":"high"}`, stored)
}

// useEnforcedToolCapabilities 给 models 里每个模型声明"支持 tools"，并把门控切到 enforce。
// narrowed 里的 (渠道, 模型) 再被渠道收窄成不支持 tools。
func useEnforcedToolCapabilities(t *testing.T, db *gorm.DB, models []string, narrowed map[int]string) {
	t.Helper()
	for _, modelName := range models {
		require.NoError(t, db.Create(&model.Model{
			ModelName: modelName, NameRule: model.NameRuleExact, Status: 1,
			Capabilities: `{"tools":{"supported":true},"streaming":{"supported":true}}`,
		}).Error)
	}
	require.NoError(t, model.InitCapabilityCache())
	for channelID, modelName := range narrowed {
		require.NoError(t, model.SetChannelModelCapability(channelID, modelName, `{"tools":{"supported":false}}`))
	}

	gate := operation_setting.GetCapabilityGateSetting()
	previous := gate.Mode
	gate.Mode = operation_setting.CapabilityGateModeEnforce
	t.Cleanup(func() { gate.Mode = previous })
}

const autoRoutingToolsBody = `{"model":"auto","messages":[{"role":"user","content":"hello"}],` +
	`"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}]}`

func TestDistributeAutoSkipsModelWhoseChannelsAreAllNarrowed(t *testing.T) {
	db := setupAutoRoutingDistribute(t, []string{"m-a", "m-b"}, map[int][]string{1: {"m-a"}, 2: {"m-b"}})
	useModelPrices(t, map[string]float64{"m-a": 1, "m-b": 1})
	useEnforcedToolCapabilities(t, db, []string{"m-a", "m-b"}, map[int]string{1: "m-a"})

	_, originalModel, recorder := serveAutoRoutingRequest(t, "/v1/chat/completions", 9603, autoRoutingToolsBody)

	require.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())
	assert.Equal(t, "m-b", originalModel, "m-a 唯一的渠道把 tools 收窄掉了，auto 应该改选 m-b 而不是选中 m-a 再 503")
}

func TestDistributeAutoRejectsWhenEveryCandidateIsNarrowed(t *testing.T) {
	db := setupAutoRoutingDistribute(t, []string{"m-a", "m-b"}, map[int][]string{1: {"m-a"}, 2: {"m-b"}})
	useModelPrices(t, map[string]float64{"m-a": 1, "m-b": 1})
	useEnforcedToolCapabilities(t, db, []string{"m-a", "m-b"}, map[int]string{1: "m-a", 2: "m-b"})

	_, _, recorder := serveAutoRoutingRequest(t, "/v1/chat/completions", 9604, autoRoutingToolsBody)

	require.Equal(t, http.StatusServiceUnavailable, recorder.Code)
	assert.Contains(t, recorder.Body.String(), "no auto candidate model satisfies the request")
	assert.Contains(t, recorder.Body.String(), "tools.supported")
}

// useReasoningModels 声明两个模型并把门控切到 enforce：
//   - reasoner：支持 tools 和推理，档位 none..xhigh。渠道 1 收窄到 low/medium，渠道 2 收窄到
//     low/medium/high，渠道 3 收窄成不支持 tools 且只留 xhigh。
//   - no-think：明确不支持推理，由渠道 4 服务。
func useReasoningModels(t *testing.T, db *gorm.DB) {
	t.Helper()
	require.NoError(t, db.Create(&[]model.Model{
		{ModelName: "reasoner", NameRule: model.NameRuleExact, Status: 1,
			Capabilities: `{"tools":{"supported":true},"reasoning":{"supported":true,"efforts":["none","low","medium","high","xhigh"]}}`},
		{ModelName: "no-think", NameRule: model.NameRuleExact, Status: 1, Capabilities: `{"reasoning":{"supported":false}}`},
	}).Error)
	require.NoError(t, model.InitCapabilityCache())
	for channelID, narrowing := range map[int]string{
		1: `{"reasoning":{"efforts":["low","medium"]}}`,
		2: `{"reasoning":{"efforts":["low","medium","high"]}}`,
		3: `{"tools":{"supported":false},"reasoning":{"efforts":["xhigh"]}}`,
	} {
		require.NoError(t, model.SetChannelModelCapability(channelID, "reasoner", narrowing))
	}
	gate := operation_setting.GetCapabilityGateSetting()
	previous := gate.Mode
	gate.Mode = operation_setting.CapabilityGateModeEnforce
	t.Cleanup(func() { gate.Mode = previous })
}

func TestDistributeAutoTraceExplainsWhySkippedModelsCouldNotServe(t *testing.T) {
	db := setupAutoRoutingDistribute(t, []string{"m-token", "m-nochannel", "m-unpriced", "m-capability", "m-ok"},
		map[int][]string{1: {"m-token", "m-unpriced", "m-capability", "m-ok"}})
	useModelPrices(t, map[string]float64{"m-token": 1, "m-nochannel": 1, "m-capability": 1, "m-ok": 1})
	useEnforcedToolCapabilities(t, db, []string{"m-token", "m-unpriced", "m-capability", "m-ok"}, map[int]string{1: "m-capability"})

	_, originalModel, recorder := serveAutoRoutingResult(t, 9605, autoRoutingToolsBody, func(c *gin.Context) {
		common.SetContextKey(c, constant.ContextKeyTokenModelLimitEnabled, true)
		common.SetContextKey(c, constant.ContextKeyTokenModelLimit, map[string]bool{"m-nochannel": true, "m-unpriced": true, "m-capability": true, "m-ok": true})
	})

	require.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())
	assert.Equal(t, "m-ok", originalModel)
	require.NotNil(t, activeAutoBench.LastRouteRequest)
	require.Len(t, activeAutoBench.LastRouteRequest.Candidates, 1, "能力门控、白名单、渠道与定价在整流层提前筛掉不合格模型，仅把可行模型推给策略")
	assert.Equal(t, "m-ok", activeAutoBench.LastRouteRequest.Candidates[0].Model)
}

func TestDistributeAutoTraceBlamesTheClientReasoningFields(t *testing.T) {
	db := setupAutoRoutingDistribute(t, []string{"reasoner", "plain"}, map[int][]string{1: {"reasoner"}, 2: {"reasoner"}, 3: {"reasoner"}, 5: {"plain"}})
	require.NoError(t, db.Create(&model.Model{
		ModelName: "plain", NameRule: model.NameRuleExact, Status: 1,
		Capabilities: `{"tools":{"supported":true},"reasoning":{"supported":true,"efforts":["none","low","medium","high","xhigh"]}}`,
	}).Error)
	useReasoningModels(t, db)
	useModelPrices(t, map[string]float64{"reasoner": 1, "plain": 1})
	body := `{"model":"auto","messages":[{"role":"user","content":"hello"}],"reasoning_effort":"xhigh",` +
		`"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}]}`

	_, originalModel, recorder := serveAutoRoutingResult(t, 9606, body)

	require.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())
	assert.Equal(t, "plain", originalModel)
	require.NotNil(t, activeAutoBench.LastRouteRequest)
	byModel := map[string]autorouter.CandidateRouteInfo{}
	for _, c := range activeAutoBench.LastRouteRequest.Candidates {
		byModel[c.Model] = c
	}
	assert.False(t, byModel["reasoner"].AllowsClientReasoning, "reasoner 可被改写推理档位但无法按客户端原样 xhigh+tools 服务")
	assert.True(t, byModel["plain"].AllowsClientReasoning)
}

func TestDistributeAutoWritesConvergedEffortIntoStoredBody(t *testing.T) {
	const (
		chatTool      = `{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}`
		anthropicTool = `{"name":"lookup","description":"d","input_schema":{"type":"object"}}`
		responsesTool = `{"type":"function","name":"lookup","parameters":{"type":"object"}}`
	)
	chatMessages := `[{"role":"user","content":"fix the bug"}]`
	tests := []struct {
		name      string
		path      string
		decision  *autorouter.DecisionItem
		body      string
		wantModel string
		wantBody  string
	}{
		{
			// 请求带 tools，渠道 3 不支持 tools，剩下的渠道最高声明到 high；策略要 xhigh，收敛到 high。
			name:      "chat: strategy set effort overrides the client's effort with the converged one",
			path:      "/v1/chat/completions",
			decision:  &autorouter.DecisionItem{Model: "reasoner", EffortMode: autorouter.EffortModeSet, Effort: "xhigh"},
			wantModel: "reasoner",
			body:      `{"model":"auto","messages":` + chatMessages + `,"reasoning_effort":"low","tools":[` + chatTool + `]}`,
			wantBody:  `{"model":"reasoner","messages":` + chatMessages + `,"reasoning_effort":"high","tools":[` + chatTool + `]}`,
		},
		{
			name:      "chat: a model that does not support reasoning has the client's fields stripped",
			path:      "/v1/chat/completions",
			decision:  &autorouter.DecisionItem{Model: "no-think", EffortMode: autorouter.EffortModeSet, Effort: "xhigh"},
			wantModel: "no-think",
			body:      `{"model":"auto","messages":` + chatMessages + `,"reasoning_effort":"high"}`,
			wantBody:  `{"model":"no-think","messages":` + chatMessages + `}`,
		},
		{
			name:      "chat: keep_client leaves the client's effort intact",
			path:      "/v1/chat/completions",
			decision:  &autorouter.DecisionItem{Model: "reasoner", EffortMode: autorouter.EffortModeKeepClient},
			wantModel: "reasoner",
			body:      `{"model":"auto","messages":` + chatMessages + `,"reasoning_effort":"low"}`,
			wantBody:  `{"model":"reasoner","messages":` + chatMessages + `,"reasoning_effort":"low"}`,
		},
		{
			name:      "anthropic: the thinking budget is replaced by output_config.effort",
			path:      "/v1/messages",
			decision:  &autorouter.DecisionItem{Model: "reasoner", EffortMode: autorouter.EffortModeSet, Effort: "xhigh"},
			wantModel: "reasoner",
			body: `{"model":"auto","max_tokens":4096,"messages":` + chatMessages +
				`,"thinking":{"type":"enabled","budget_tokens":2048},"tools":[` + anthropicTool + `]}`,
			wantBody: `{"model":"reasoner","max_tokens":4096,"messages":` + chatMessages +
				`,"output_config":{"effort":"high"},"tools":[` + anthropicTool + `]}`,
		},
		{
			name:      "responses: reasoning.effort is converged and the summary is kept",
			path:      "/v1/responses",
			decision:  &autorouter.DecisionItem{Model: "reasoner", EffortMode: autorouter.EffortModeSet, Effort: "xhigh"},
			wantModel: "reasoner",
			body: `{"model":"auto","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"fix the bug"}]}],` +
				`"reasoning":{"effort":"low","summary":"auto"},"tools":[` + responsesTool + `]}`,
			wantBody: `{"model":"reasoner","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"fix the bug"}]}],` +
				`"reasoning":{"effort":"high","summary":"auto"},"tools":[` + responsesTool + `]}`,
		},
	}
	for index, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := setupAutoRoutingDistribute(t, []string{"reasoner"},
				map[int][]string{1: {"reasoner"}, 2: {"reasoner"}, 3: {"reasoner"}, 4: {"no-think"}})
			useReasoningModels(t, db)
			useModelPrices(t, map[string]float64{"reasoner": 1, "no-think": 1})
			activeAutoBench.FixedDecision = tt.decision

			stored, originalModel, recorder := serveAutoRoutingRequest(t, tt.path, 9700+index, tt.body)

			require.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())
			assert.Equal(t, tt.wantModel, originalModel)
			assert.JSONEq(t, tt.wantBody, stored)
		})
	}
}

// useModelPrices 把模型倍率换成测试值：补全倍率统一为 1，混合价就等于输入价
// （倍率 1 是每百万 token 2 美元）。同时关掉自用模式，没配倍率的模型才是真的没价格。
func useModelPrices(t *testing.T, ratios map[string]float64) {
	t.Helper()
	savedRatios, savedCompletions := ratio_setting.ModelRatio2JSONString(), ratio_setting.CompletionRatio2JSONString()
	savedSelfUse := operation_setting.SelfUseModeEnabled
	operation_setting.SelfUseModeEnabled = false
	t.Cleanup(func() {
		operation_setting.SelfUseModeEnabled = savedSelfUse
		require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(savedRatios))
		require.NoError(t, ratio_setting.UpdateCompletionRatioByJSONString(savedCompletions))
	})
	currentRatios, currentCompletions := map[string]float64{}, map[string]float64{}
	require.NoError(t, common.UnmarshalJsonStr(savedRatios, &currentRatios))
	require.NoError(t, common.UnmarshalJsonStr(savedCompletions, &currentCompletions))
	for modelName, ratio := range ratios {
		currentRatios[modelName], currentCompletions[modelName] = ratio, 1
	}
	encodedRatios, err := common.Marshal(currentRatios)
	require.NoError(t, err)
	encodedCompletions, err := common.Marshal(currentCompletions)
	require.NoError(t, err)
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(string(encodedRatios)))
	require.NoError(t, ratio_setting.UpdateCompletionRatioByJSONString(string(encodedCompletions)))
}

func TestDistributeAutoPicksByQualityAndUserPrice(t *testing.T) {
	prepare := func(t *testing.T, channels map[int][]string, defaults []string) {
		setupAutoRoutingDistribute(t, defaults, channels)
		// opus-x 每百万 token 8 美元，sonnet-x 4 美元；ghost-x 没有配价格。
		useModelPrices(t, map[string]float64{"opus-x": 4, "sonnet-x": 2})
	}
	pool := map[int][]string{1: {"opus-x"}, 2: {"sonnet-x"}, 3: {"ghost-x"}}
	body := `{"model":"auto","messages":[{"role":"user","content":"fix the bug"}]}`

	t.Run("priced models are forwarded while the unpriced one is filtered out", func(t *testing.T) {
		prepare(t, pool, []string{"opus-x"})
		activeAutoBench.PreferCheapest = true
		result, originalModel, recorder := serveAutoRoutingResult(t, 9801, body)
		require.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())
		assert.Equal(t, "sonnet-x", originalModel)
		require.NotNil(t, result)
		require.NotNil(t, activeAutoBench.LastRouteRequest)
		forwarded := make([]string, 0, len(activeAutoBench.LastRouteRequest.Candidates))
		for _, c := range activeAutoBench.LastRouteRequest.Candidates {
			forwarded = append(forwarded, c.Model)
		}
		assert.NotContains(t, forwarded, "ghost-x")
		assert.ElementsMatch(t, []string{"opus-x", "sonnet-x"}, forwarded)
	})

	t.Run("a key's auto_preference is forwarded in caller context", func(t *testing.T) {
		prepare(t, pool, []string{"opus-x"})
		activeAutoBench.PreferCheapest = true
		_, originalModel, recorder := serveAutoRoutingRequestIn(t, "/v1/chat/completions", "default", 9806, body,
			func(c *gin.Context) {
				common.SetContextKey(c, constant.ContextKeyTokenAutoPreference, autorouter.PreferenceCapability)
			})
		require.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())
		assert.Equal(t, "sonnet-x", originalModel)
		require.NotNil(t, activeAutoBench.LastRouteRequest)
		assert.Equal(t, autorouter.PreferenceCapability, activeAutoBench.LastRouteRequest.Caller.AutoPreference)
	})

	t.Run("default list never resolves an unpriced model either", func(t *testing.T) {
		prepare(t, pool, []string{"ghost-x", "opus-x"})
		_, originalModel, recorder := serveAutoRoutingRequest(t, "/v1/chat/completions", 9802, body)
		require.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())
		assert.Equal(t, "opus-x", originalModel)
	})

	t.Run("a pool of unpriced models is rejected up front", func(t *testing.T) {
		prepare(t, map[int][]string{3: {"ghost-x"}}, []string{"ghost-x"})
		_, _, recorder := serveAutoRoutingRequest(t, "/v1/chat/completions", 9803, body)
		require.Equal(t, http.StatusServiceUnavailable, recorder.Code)
		assert.Contains(t, recorder.Body.String(), "no available model")
	})
}

// 令牌分组是 auto 时，计费分组是第一个对该模型有可用渠道的自动分组，倍率因模型而异。
// 两个模型基础价格相同、榜单分接近：服务在高倍率分组里的那个实际更贵，应该选另一个。
func TestDistributeAutoPricesCandidatesInTheirOwnBillingGroup(t *testing.T) {
	setupAutoRoutingDistribute(t, []string{"exp-x"}, nil)
	useModelPrices(t, map[string]float64{"exp-x": 2, "cheap-y": 2})

	savedAutoGroups, savedUsable, savedGroupRatios := setting.AutoGroups2JsonString(), setting.UserUsableGroups2JSONString(), ratio_setting.GroupRatio2JSONString()
	savedMaxAutoGroups, savedRetry := setting.GetMaxTokenAutoGroups(), common.RetryTimes
	t.Cleanup(func() {
		require.NoError(t, setting.UpdateAutoGroupsByJsonString(savedAutoGroups))
		require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(savedUsable))
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(savedGroupRatios))
		require.NoError(t, setting.UpdateMaxTokenAutoGroups(fmt.Sprintf("%d", savedMaxAutoGroups)))
		common.RetryTimes = savedRetry
	})
	require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["cheap","pricey"]`))
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default","cheap":"Cheap","pricey":"Pricey"}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1,"cheap":1,"pricey":4}`))
	require.NoError(t, setting.UpdateMaxTokenAutoGroups("2"))
	common.RetryTimes = 0

	// exp-x 只有 pricey 分组有渠道（实际价格 4 倍），cheap-y 在 cheap 分组。
	priority, weight := int64(0), uint(100)
	for id, group := range map[int]string{1: "pricey", 2: "cheap"} {
		modelName := map[int]string{1: "exp-x", 2: "cheap-y"}[id]
		require.NoError(t, model.DB.Create(&model.Channel{
			Id: id, Type: constant.ChannelTypeOpenAI, Key: fmt.Sprintf("key-%d", id), Status: common.ChannelStatusEnabled,
			Name: fmt.Sprintf("channel-%d", id), Weight: &weight, Priority: &priority, Group: group, Models: modelName,
		}).Error)
		require.NoError(t, model.DB.Create(&model.Ability{
			Group: group, Model: modelName, ChannelId: id, Enabled: true, Priority: &priority, Weight: weight,
		}).Error)
	}
	model.InitChannelCache()

	activeAutoBench.PreferCheapest = true

	_, originalModel, recorder := serveAutoRoutingRequestIn(t, "/v1/chat/completions", "auto", 9804,
		`{"model":"auto","messages":[{"role":"user","content":"fix the bug"}]}`)

	require.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())
	assert.Equal(t, "cheap-y", originalModel, "exp-x 的计费分组倍率是 4，实际价格是 cheap-y 的 4 倍")
}

// 比价的价格是"用户价 × 首次会落到的渠道的费用倍率"：倍率能翻转选择；几个渠道时按权重取期望；
// 会话亲和绑定了渠道时就用那个渠道的倍率。
func TestDistributeAutoComparesThePlatformCost(t *testing.T) {
	prepare := func(t *testing.T, channels map[int][]string) *gorm.DB {
		db := setupAutoRoutingDistribute(t, []string{"alt-y"}, channels)
		useModelPrices(t, map[string]float64{"pick-x": 4, "alt-y": 2})
		activeAutoBench.PreferCheapest = true
		return db
	}
	body := `{"model":"auto","messages":[{"role":"user","content":"fix the bug"}]}`
	candOf := func(modelName string) autorouter.CandidateRouteInfo {
		require.NotNil(t, activeAutoBench.LastRouteRequest)
		for _, c := range activeAutoBench.LastRouteRequest.Candidates {
			if c.Model == modelName {
				return c
			}
		}
		return autorouter.CandidateRouteInfo{}
	}

	t.Run("a cheap channel makes the dearer model cheaper for the platform", func(t *testing.T) {
		prepare(t, map[int][]string{1: {"pick-x"}, 2: {"alt-y"}})
		_, originalModel, recorder := serveAutoRoutingResult(t, 9821, body)
		require.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())
		assert.Equal(t, "alt-y", originalModel)

		require.NoError(t, model.SetChannelModelCostMultiplier(1, "pick-x", 0.25))
		_, originalModel, recorder = serveAutoRoutingResult(t, 9822, body)
		require.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())
		assert.Equal(t, "pick-x", originalModel, "8 × 0.25 = 2 is below alt-y's 4")
	})

	t.Run("several channels give the expected multiplier by weight", func(t *testing.T) {
		prepare(t, map[int][]string{1: {"pick-x"}, 2: {"pick-x"}, 3: {"alt-y"}})
		require.NoError(t, model.SetChannelModelCostMultiplier(1, "pick-x", 0.25))
		_, _, recorder := serveAutoRoutingResult(t, 9823, body)
		require.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())
		c := candOf("pick-x")
		assert.Equal(t, []int{1, 2}, c.AllowedChannelIDs)
		assert.Zero(t, c.PreselectedChannelID)
		assert.Equal(t, autorouter.CostSourceExpected, c.ChannelSource)
	})

	t.Run("a session bound to a channel is priced at that channel", func(t *testing.T) {
		prepare(t, map[int][]string{1: {"pick-x"}, 2: {"pick-x"}, 3: {"alt-y"}})
		require.NoError(t, model.SetChannelModelCostMultiplier(1, "pick-x", 0.25))
		affinity := operation_setting.GetChannelAffinitySetting()
		saved := *affinity
		t.Cleanup(func() { *affinity = saved })
		affinity.Enabled, affinity.SwitchOnSuccess = true, false
		affinity.Rules = []operation_setting.ChannelAffinityRule{{
			Name: "auto-cost-session", ModelRegex: []string{"^pick-x$"},
			KeySources:      []operation_setting.ChannelAffinityKeySource{{Type: "request_header", Key: "X-Session"}},
			IncludeRuleName: true, IncludeModelName: true, SessionMode: "prefer",
		}}
		session := fmt.Sprintf("session-%s", t.Name())
		bind, _ := gin.CreateTestContext(httptest.NewRecorder())
		bind.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		bind.Request.Header.Set("X-Session", session)
		service.GetPreferredChannelByAffinity(bind, "pick-x", "default")
		service.RecordChannelAffinity(bind, 1)

		_, originalModel, recorder := serveAutoRoutingResult(t, 9824, body, func(c *gin.Context) {
			c.Request.Header.Set("X-Session", session)
		})
		require.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())
		c := candOf("pick-x")
		assert.Equal(t, 1, c.PreselectedChannelID)
		assert.Equal(t, 1, c.AffinityChannelID)
		assert.Equal(t, autorouter.CostSourceAffinity, c.ChannelSource)
		assert.Equal(t, "pick-x", originalModel)
	})

	t.Run("a channel the capability gate will drop does not count", func(t *testing.T) {
		db := prepare(t, map[int][]string{1: {"pick-x"}, 2: {"pick-x"}, 3: {"alt-y"}})
		require.NoError(t, model.SetChannelModelCostMultiplier(1, "pick-x", 0.25))
		useEnforcedToolCapabilities(t, db, []string{"pick-x", "alt-y"}, map[int]string{1: "pick-x"})
		_, originalModel, recorder := serveAutoRoutingResult(t, 9825, autoRoutingToolsBody)
		require.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())
		c := candOf("pick-x")
		assert.Equal(t, []int{2}, c.AllowedChannelIDs)
		assert.Equal(t, 2, c.PreselectedChannelID)
		assert.Equal(t, "alt-y", originalModel)
	})
}

func TestDistributeAutoAsksTheSchedulerPreviewWhenItDecides(t *testing.T) {
	previewChannel := map[string]int{}
	previewStatus := map[string]string{}
	var allowed map[string][]int
	previewSupported := true
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/preview":
			if !previewSupported {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			var request struct {
				Models []struct {
					Model             string `json:"model"`
					AllowedChannelIDs []int  `json:"allowed_channel_ids"`
				} `json:"models"`
			}
			require.NoError(t, common.DecodeJson(r.Body, &request))
			allowed = map[string][]int{}
			results := make([]map[string]any, len(request.Models))
			for i, item := range request.Models {
				allowed[item.Model] = item.AllowedChannelIDs
				status := previewStatus[item.Model]
				if status == "" {
					status = "ok"
				}
				results[i] = map[string]any{"model": item.Model, "status": status, "channel_id": previewChannel[item.Model]}
			}
			encoded, _ := common.Marshal(map[string]any{"results": results})
			_, _ = w.Write(encoded)
		case "/v1/schedule":
			var request schedulerScheduleProbe
			require.NoError(t, common.DecodeJson(r.Body, &request))
			channel := previewChannel[request.Model]
			if channel == 0 {
				channel = request.AllowedChannelIDs[0]
			}
			_, _ = fmt.Fprintf(w, `{"decision_id":"d","catalog_version":"v","candidates":[{"endpoint_id":"new-api-ch-%d","channel_id":%d,"model":%q,"reason":["available"]}]}`, channel, channel, request.Model)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	prepare := func(t *testing.T) {
		setupAutoRoutingDistribute(t, []string{"alt-y"}, map[int][]string{1: {"pick-x"}, 2: {"pick-x"}, 3: {"alt-y"}})
		useModelPrices(t, map[string]float64{"pick-x": 4, "alt-y": 2})
		s := autorouter_setting.GetAutoRouterSetting()
		s.Strategies[0].NeedSchedulerPreview = true
		activeAutoBench.PreferCheapest = true
		require.NoError(t, model.SetChannelModelCostMultiplier(1, "pick-x", 0.25))
		service.ConfigureSchedulerClientForTest(service.SchedulerClientConfig{Enabled: true, Mode: "enforced", BaseURL: server.URL, Token: "scheduler-test", Timeout: time.Second})
		t.Cleanup(func() { service.ConfigureSchedulerClientForTest(service.SchedulerClientConfig{}) })
		clear(previewChannel)
		clear(previewStatus)
		previewSupported = true
	}
	body := `{"model":"auto","messages":[{"role":"user","content":"fix the bug"}]}`
	candOf := func(modelName string) (autorouter.CandidateRouteInfo, bool) {
		require.NotNil(t, activeAutoBench.LastRouteRequest)
		for _, c := range activeAutoBench.LastRouteRequest.Candidates {
			if c.Model == modelName {
				return c, true
			}
		}
		return autorouter.CandidateRouteInfo{}, false
	}

	t.Run("the previewed channel's multiplier is passed as preselected_channel_id", func(t *testing.T) {
		prepare(t)
		previewChannel["pick-x"] = 1
		_, originalModel, recorder := serveAutoRoutingResult(t, 9831, body)
		require.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())
		c, ok := candOf("pick-x")
		require.True(t, ok)
		assert.Equal(t, 1, c.PreselectedChannelID)
		assert.Equal(t, autorouter.CostSourceScheduler, c.ChannelSource)
		assert.Equal(t, "pick-x", originalModel)
		assert.Equal(t, []int{1, 2}, allowed["pick-x"])

		previewChannel["pick-x"] = 2
		_, originalModel, recorder = serveAutoRoutingResult(t, 9832, body)
		require.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())
		c, ok = candOf("pick-x")
		require.True(t, ok)
		assert.Equal(t, 2, c.PreselectedChannelID)
		assert.Equal(t, "alt-y", originalModel)
	})

	t.Run("a model the scheduler cannot place is filtered out before reaching strategy", func(t *testing.T) {
		prepare(t)
		previewStatus["pick-x"] = "no_candidate"
		_, originalModel, recorder := serveAutoRoutingResult(t, 9833, body)
		require.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())
		_, exists := candOf("pick-x")
		assert.False(t, exists, "no_candidate 模型在整流层已被剔除")
		assert.Equal(t, "alt-y", originalModel)
	})

	t.Run("an old scheduler without preview falls back to expected channel weighting", func(t *testing.T) {
		prepare(t)
		previewSupported = false
		_, _, recorder := serveAutoRoutingResult(t, 9835, body)
		require.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())
		c, ok := candOf("pick-x")
		require.True(t, ok)
		assert.Equal(t, autorouter.CostSourceExpected, c.ChannelSource)
	})
}

// schedulerScheduleProbe 是测试桩读的正式调度请求字段。
type schedulerScheduleProbe struct {
	Model             string `json:"model"`
	Workload          string `json:"workload"`
	AllowedChannelIDs []int  `json:"allowed_channel_ids"`
}

func TestDistributeTokenPinChecksChannelModels(t *testing.T) {
	require.NoError(t, i18n.Init())
	setupOriginTaskDB(t)
	channel := &model.Channel{
		Name:   "pinned-openai",
		Key:    "sk-upstream",
		Status: common.ChannelStatusEnabled,
		Type:   constant.ChannelTypeOpenAI,
		Group:  "default",
		Models: "gpt-5",
	}
	require.NoError(t, model.DB.Create(channel).Error)
	require.NoError(t, model.DB.Create(&model.Task{
		TaskID:    "vid-retired-model",
		UserId:    7,
		ChannelId: channel.Id,
		Properties: model.Properties{
			OriginModelName: "sora-retired",
		},
	}).Error)
	model.InitChannelCache()

	for _, tc := range []struct {
		name           string
		method         string
		path           string
		body           string
		limitEnabled   bool
		limitModels    map[string]bool
		wantStatus     int
		wantErrorCode  string
		wantSelectedID int
	}{
		{
			name:           "exact configured model passes",
			method:         http.MethodPost,
			path:           "/v1/chat/completions",
			body:           `{"model":"gpt-5","messages":[{"role":"user","content":"hi"}]}`,
			wantStatus:     http.StatusNoContent,
			wantSelectedID: channel.Id,
		},
		{
			name:           "reasoning effort suffix matches configured base model",
			method:         http.MethodPost,
			path:           "/v1/chat/completions",
			body:           `{"model":"gpt-5-high","messages":[{"role":"user","content":"hi"}]}`,
			wantStatus:     http.StatusNoContent,
			wantSelectedID: channel.Id,
		},
		{
			name:          "deleted or unconfigured model is rejected",
			method:        http.MethodPost,
			path:          "/v1/chat/completions",
			body:          `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`,
			wantStatus:    http.StatusBadRequest,
			wantErrorCode: string(types.ErrorCodeModelNotFound),
		},
		{
			name:       "missing model on chat endpoint is rejected",
			method:     http.MethodPost,
			path:       "/v1/chat/completions",
			body:       `{"messages":[{"role":"user","content":"hi"}]}`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:           "video status fetch does not require retired origin model on channel",
			method:         http.MethodGet,
			path:           "/v1/videos/vid-retired-model",
			limitEnabled:   true,
			limitModels:    map[string]bool{"sora-retired": true},
			wantStatus:     http.StatusNoContent,
			wantSelectedID: channel.Id,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			var selectedID int
			handle := func(c *gin.Context) {
				common.SetContextKey(c, constant.ContextKeyUserId, 7)
				common.SetContextKey(c, constant.ContextKeyUsingGroup, "default")
				if tc.limitEnabled {
					common.SetContextKey(c, constant.ContextKeyTokenModelLimitEnabled, true)
					common.SetContextKey(c, constant.ContextKeyTokenModelLimit, tc.limitModels)
				}
				service.GetChannelConstraints(c).AddPin(appdto.ChannelPin{
					ChannelId: channel.Id,
					Source:    appdto.PinSourceToken,
					Rank:      appdto.PinRankToken,
					RetryMode: appdto.PinRetrySingleAttempt,
				})
				c.Next()
			}
			final := func(c *gin.Context) {
				selectedID = common.GetContextKeyInt(c, constant.ContextKeyChannelId)
				c.Status(http.StatusNoContent)
			}
			engine := gin.New()
			engine.POST("/v1/chat/completions", handle, Distribute(), final)
			engine.GET("/v1/videos/:task_id", handle, Distribute(), final)

			recorder := httptest.NewRecorder()
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			if tc.body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			engine.ServeHTTP(recorder, req)

			require.Equal(t, tc.wantStatus, recorder.Code, recorder.Body.String())
			if tc.wantSelectedID != 0 {
				assert.Equal(t, tc.wantSelectedID, selectedID)
			}
			if tc.wantErrorCode != "" {
				var resp struct {
					Error struct {
						Code string `json:"code"`
					} `json:"error"`
				}
				require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &resp))
				assert.Equal(t, tc.wantErrorCode, resp.Error.Code)
			}
		})
	}
}

func TestDistributeTokenModelChannelsHonorsReasoningSuffixAndRemoval(t *testing.T) {
	require.NoError(t, i18n.Init())
	setupOriginTaskDB(t)
	require.NoError(t, model.DB.AutoMigrate(&model.Ability{}, &model.ChannelModelCapability{}, &model.Model{}))
	preferred := &model.Channel{
		Name:     "high-priority-unlocked",
		Key:      "sk-1",
		Status:   common.ChannelStatusEnabled,
		Type:     constant.ChannelTypeOpenAI,
		Group:    "default",
		Models:   "gpt-5",
		Priority: common.GetPointer(int64(20)),
	}
	locked := &model.Channel{
		Name:     "locked-target",
		Key:      "sk-2",
		Status:   common.ChannelStatusEnabled,
		Type:     constant.ChannelTypeOpenAI,
		Group:    "default",
		Models:   "gpt-5",
		Priority: common.GetPointer(int64(1)),
	}
	for _, ch := range []*model.Channel{preferred, locked} {
		require.NoError(t, ch.Insert())
	}
	previousCache := common.MemoryCacheEnabled
	common.MemoryCacheEnabled = true
	t.Cleanup(func() { common.MemoryCacheEnabled = previousCache })
	model.InitChannelCache()

	run := func(modelName string) (int, int) {
		gin.SetMode(gin.TestMode)
		var selectedID int
		engine := gin.New()
		engine.POST("/v1/chat/completions", func(c *gin.Context) {
			common.SetContextKey(c, constant.ContextKeyUserId, 7)
			common.SetContextKey(c, constant.ContextKeyUsingGroup, "default")
			common.SetContextKey(c, constant.ContextKeyTokenRoutingMode, common.TokenRoutingModeFixed)
			common.SetContextKey(c, constant.ContextKeyTokenModelChannels, map[string][]int{"gpt-5": {locked.Id}})
			c.Next()
		}, Distribute(), func(c *gin.Context) {
			selectedID = common.GetContextKeyInt(c, constant.ContextKeyChannelId)
			c.Status(http.StatusNoContent)
		})
		recorder := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}]}`, modelName)))
		req.Header.Set("Content-Type", "application/json")
		engine.ServeHTTP(recorder, req)
		return recorder.Code, selectedID
	}

	status, selectedID := run("gpt-5")
	require.Equal(t, http.StatusNoContent, status)
	assert.Equal(t, locked.Id, selectedID)

	status, selectedID = run("gpt-5-high")
	require.Equal(t, http.StatusNoContent, status)
	assert.Equal(t, locked.Id, selectedID, "reasoning suffix must not escape the base model lock")

	// Removing gpt-5 from the locked channel rejects both exact and suffixed requests instead of falling back to preferred.
	locked.Models = "gpt-4o"
	require.NoError(t, locked.Update())
	require.NoError(t, locked.UpdateAbilities(nil))
	model.InitChannelCache()

	status, _ = run("gpt-5")
	assert.Equal(t, http.StatusServiceUnavailable, status)
	status, _ = run("gpt-5-high")
	assert.Equal(t, http.StatusServiceUnavailable, status)
}

// useTieredExpressions 给 expressions 里的模型配上分档计费表达式。
func useTieredExpressions(t *testing.T, expressions map[string]string) {
	t.Helper()
	saved := map[string]string{}
	require.NoError(t, config.GlobalConfig.SaveToDB(func(key, value string) error {
		saved[key] = value
		return nil
	}))
	t.Cleanup(func() { require.NoError(t, config.GlobalConfig.LoadFromDB(saved)) })
	modes := map[string]string{}
	for name := range expressions {
		modes[name] = billing_setting.BillingModeTieredExpr
	}
	encodedModes, err := common.Marshal(modes)
	require.NoError(t, err)
	encodedExpressions, err := common.Marshal(expressions)
	require.NoError(t, err)
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
		"billing_setting.billing_mode": string(encodedModes),
		"billing_setting.billing_expr": string(encodedExpressions),
	}))
}

// 门控关闭（没有任何能力声明）时价格探测也要按候选自己的家族估算输入长度：
// 同一段文本在 claude 4.7 的 tokenizer 下更长，会落进另一个价格档。
// 原先价格探测的估算来自门控，门控为 nil 时恒为 0，所有候选都按最小档估价。
func TestDistributeAutoPricesTieredModelsAtTheirOwnEstimatedLength(t *testing.T) {
	setupAutoRoutingDistribute(t, []string{"claude-opus-4-7-tier"}, map[int][]string{
		1: {"claude-opus-4-7-tier"}, 2: {"claude-sonnet-4-5-tier"}})
	content := strings.Repeat("Please review the scheduler design and the retry policy. 请审查调度器的设计和重试策略。", 60)
	encoded, err := common.Marshal(map[string]any{"model": "auto", "messages": []any{map[string]any{"role": "user", "content": content}}})
	require.NoError(t, err)
	body := string(encoded)

	probe, _ := gin.CreateTestContext(httptest.NewRecorder())
	probe.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	sonnetLength := service.RoutingInputTokens(probe, "claude-sonnet-4-5-tier")
	opusLength := service.RoutingInputTokens(probe, "claude-opus-4-7-tier")
	require.Less(t, sonnetLength, opusLength)

	// 长度阈值落在两个估算之间：sonnet 在短档（混合价 1），opus 在长档（混合价 10）。
	expression := fmt.Sprintf(`len <= %d ? tier("short", p * 1 + c * 1) : tier("long", p * 10 + c * 10)`, (sonnetLength+opusLength)/2)
	useTieredExpressions(t, map[string]string{"claude-opus-4-7-tier": expression, "claude-sonnet-4-5-tier": expression})

	activeAutoBench.PreferCheapest = true

	_, originalModel, recorder := serveAutoRoutingRequest(t, "/v1/chat/completions", 9805, body)

	require.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())
	assert.Equal(t, "claude-sonnet-4-5-tier", originalModel,
		"opus 的 tokenizer 把同一段文本切得更长，落进 10 倍价格的长档；两者分数只差 0.01，所以选便宜的 sonnet")
}

func TestDistributeRejectsEmptyChannelsBeforeScheduler(t *testing.T) {
	setupAutoRoutingDistribute(t, []string{"gpt-5"}, map[int][]string{1: {"other"}})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("empty channel scope must not reach Scheduler")
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	service.ConfigureSchedulerClientForTest(service.SchedulerClientConfig{Enabled: true, Mode: "enforced", BaseURL: server.URL, Token: "test", Timeout: time.Second})
	t.Cleanup(func() { service.ConfigureSchedulerClientForTest(service.SchedulerClientConfig{}) })
	_, _, recorder := serveAutoRoutingRequest(t, "/v1/chat/completions", 9670,
		`{"model":"gpt-5","messages":[{"role":"user","content":"hello"}]}`)
	require.Equal(t, http.StatusServiceUnavailable, recorder.Code)
	require.Contains(t, recorder.Body.String(), "no candidate endpoint")
}

// 渠道模型费用倍率在选定渠道时按请求侧模型名写入上下文供计费结算读取，不随模型映射或上游流式回报快照名变化。
func TestSetupContextCostMultiplierKeysByRequestModel(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tests := []struct {
		name           string
		channelModels  string
		costMultiplier map[string]float64
		requestModel   string
		upstreamModel  string
		want           float64
	}{
		{
			name:           "aliases mapped to one upstream keep their own multiplier",
			channelModels:  "gpt-4o,gpt-4o-latest",
			costMultiplier: map[string]float64{"gpt-4o": 0.8, "gpt-4o-latest": 0.5, "gpt-4o-2024-08-06": 9},
			requestModel:   "gpt-4o-latest",
			upstreamModel:  "gpt-4o-2024-08-06",
			want:           0.5,
		},
		{
			name:           "upstream name reported by a streaming response does not matter",
			channelModels:  "claude-sonnet-4-5",
			costMultiplier: map[string]float64{"claude-sonnet-4-5": 0.6},
			requestModel:   "claude-sonnet-4-5",
			upstreamModel:  "claude-sonnet-4-5-20250929",
			want:           0.6,
		},
		{
			name:           "effort variant falls back to the channel model it matched",
			channelModels:  "gpt-5",
			costMultiplier: map[string]float64{"gpt-5": 0.7},
			requestModel:   "gpt-5-high",
			upstreamModel:  "gpt-5",
			want:           0.7,
		},
		{
			name:          "unconfigured multiplier defaults to 1",
			channelModels: "gpt-4o",
			requestModel:  "gpt-4o",
			upstreamModel: "gpt-4o",
			want:          1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			channel := &model.Channel{Id: 7, Models: tt.channelModels}
			channel.SetSetting(dto.ChannelSettings{CostMultiplierMap: tt.costMultiplier})
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			require.Nil(t, SetupContextForSelectedChannel(c, channel, tt.requestModel))
			info := &relaycommon.RelayInfo{
				OriginModelName: tt.requestModel,
				ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: tt.upstreamModel},
			}

			assert.InDelta(t, tt.want, service.ChannelBillingMultiplier(c, info), 0.000001)
		})
	}
}

func TestDistributeFiltersProviderPluginRoutesAndNormalizesPlaygroundForScheduler(t *testing.T) {
	require.NoError(t, i18n.Init())
	setupOriginTaskDB(t)
	require.NoError(t, model.DB.AutoMigrate(&model.Ability{}, &model.ChannelModelCapability{}, &model.Model{}))

	const (
		taskOnlyKey = "sched-task-only"
		providerKey = "sched-provider-relay"
	)
	taskOnlySrc := `
export const meta = {
  apiVersion: 1,
  key: "` + taskOnlyKey + `",
  name: "Task Only",
  version: "1.0.0",
  author: {name: "Test"},
  models: ["gpt-5"],
  fetchMode: "per_task",
};
export function buildSubmitRequest() { return {}; }
export function parseSubmitResponse() { return {taskId: "t"}; }
export function buildQueryRequest() { return {}; }
export function parseTaskResult() { return {status: "SUCCESS"}; }
`
	providerSrc := `
export const meta = {
  apiVersion: 1,
  key: "` + providerKey + `",
  name: "Provider Relay",
  version: "1.0.0",
  author: {name: "Test"},
  relay: [{incoming_path: "/v1/chat/completions", upstream_path: "/v1/chat/completions"}],
};
`
	_, err := jsplugin.DefaultRegistry.Register(taskOnlySrc, jsplugin.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = jsplugin.DefaultRegistry.Unregister(taskOnlyKey) })
	_, err = jsplugin.DefaultRegistry.Register(providerSrc, jsplugin.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = jsplugin.DefaultRegistry.Unregister(providerKey) })

	taskCh := &model.Channel{Name: "task-only", Key: "sk-t", Type: constant.ChannelTypeTaskPlugin, Status: common.ChannelStatusEnabled, Group: "default", Models: "gpt-5"}
	taskCh.SetSetting(dto.ChannelSettings{TaskPluginKey: taskOnlyKey})

	routeOffCh := &model.Channel{Name: "provider-route-off", Key: "sk-off", Type: constant.ChannelTypeTaskPlugin, Status: common.ChannelStatusEnabled, Group: "default", Models: "gpt-5"}
	routeOffCh.SetSetting(dto.ChannelSettings{TaskPluginKey: providerKey})
	routeOffCh.SetOtherSettings(dto.ChannelOtherSettings{PluginRoutes: map[string]bool{"/v1/chat/completions": false}})

	routeOnCh := &model.Channel{Name: "provider-route-on", Key: "sk-on", Type: constant.ChannelTypeTaskPlugin, Status: common.ChannelStatusEnabled, Group: "default", Models: "gpt-5"}
	routeOnCh.SetSetting(dto.ChannelSettings{TaskPluginKey: providerKey})

	advCh := &model.Channel{Name: "adv-chat", Key: "sk-adv", Type: constant.ChannelTypeAdvancedCustom, Status: common.ChannelStatusEnabled, Group: "default", Models: "gpt-5"}
	advCh.SetOtherSettings(dto.ChannelOtherSettings{AdvancedCustom: &dto.AdvancedCustomConfig{
		Routes: []dto.AdvancedCustomRoute{{IncomingPath: "/v1/chat/completions", UpstreamPath: "/v1/chat/completions"}},
	}})

	for _, ch := range []*model.Channel{taskCh, routeOffCh, routeOnCh, advCh} {
		require.NoError(t, ch.Insert())
	}
	previousCache := common.MemoryCacheEnabled
	common.MemoryCacheEnabled = true
	t.Cleanup(func() { common.MemoryCacheEnabled = previousCache })
	model.InitChannelCache()

	var seenAllowed []int
	pickIndex := 0
	schedServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req schedulerScheduleProbe
		require.NoError(t, common.DecodeJson(r.Body, &req))
		seenAllowed = req.AllowedChannelIDs
		chosen := req.AllowedChannelIDs[pickIndex]
		_, _ = fmt.Fprintf(w, `{"decision_id":"d","catalog_version":"v","candidates":[{"endpoint_id":"new-api-ch-%d","channel_id":%d,"model":%q,"reason":["available"]}]}`, chosen, chosen, req.Model)
	}))
	defer schedServer.Close()
	service.ConfigureSchedulerClientForTest(service.SchedulerClientConfig{Enabled: true, Mode: "enforced", BaseURL: schedServer.URL, Token: "test", Timeout: time.Second})
	t.Cleanup(func() { service.ConfigureSchedulerClientForTest(service.SchedulerClientConfig{}) })

	gin.SetMode(gin.TestMode)
	var selectedID int
	engine := gin.New()
	setupCtx := func(c *gin.Context) {
		common.SetContextKey(c, constant.ContextKeyUserId, 7)
		common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
		common.SetContextKey(c, constant.ContextKeyUsingGroup, "default")
		c.Next()
	}
	final := func(c *gin.Context) {
		selectedID = common.GetContextKeyInt(c, constant.ContextKeyChannelId)
		c.Status(http.StatusNoContent)
	}
	engine.POST("/v1/chat/completions", setupCtx, Distribute(), final)
	engine.POST("/pg/chat/completions", setupCtx, Distribute(), final)

	// 1. /v1/chat/completions sends only routeOnCh and advCh to Scheduler (excluding taskOnlyCh and routeOffCh).
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-5","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	engine.ServeHTTP(rec, req)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	assert.Equal(t, []int{routeOnCh.Id, advCh.Id}, seenAllowed)
	assert.Equal(t, routeOnCh.Id, selectedID)

	// 2. /pg/chat/completions normalizes to /v1/chat/completions so advCh and routeOnCh remain eligible under Scheduler.
	pickIndex = 1
	recPg := httptest.NewRecorder()
	reqPg := httptest.NewRequest(http.MethodPost, "/pg/chat/completions", strings.NewReader(`{"model":"gpt-5","group":"default","messages":[{"role":"user","content":"hi"}]}`))
	reqPg.Header.Set("Content-Type", "application/json")
	engine.ServeHTTP(recPg, reqPg)
	require.Equal(t, http.StatusNoContent, recPg.Code, recPg.Body.String())
	assert.Equal(t, []int{routeOnCh.Id, advCh.Id}, seenAllowed)
	assert.Equal(t, advCh.Id, selectedID)
}
