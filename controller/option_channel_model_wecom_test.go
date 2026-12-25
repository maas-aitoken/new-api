package controller

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetOptionsHidesChannelModelWeComWebhookKey(t *testing.T) {
	previousMap := common.OptionMap
	common.OptionMap = map[string]string{
		"monitor_setting.channel_model_wecom_bot_webhook_key":       "top-secret",
		"monitor_setting.channel_model_wecom_bot_url":               operation_setting.DefaultChannelModelWeComBotURL,
		"monitor_setting.channel_wecom_bot_webhook_key":             "health-secret",
		"monitor_setting.channel_error_alert_wecom_bot_webhook_key": "rule-secret",
	}
	t.Cleanup(func() { common.OptionMap = previousMap })

	response := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(response)
	GetOptions(ctx)

	require.Equal(t, http.StatusOK, response.Code)
	assert.NotContains(t, response.Body.String(), "top-secret")
	assert.NotContains(t, response.Body.String(), "health-secret")
	assert.NotContains(t, response.Body.String(), "rule-secret")
	var payload struct {
		Data []model.Option `json:"data"`
	}
	require.NoError(t, common.Unmarshal(response.Body.Bytes(), &payload))
	configured := map[string]string{}
	for _, option := range payload.Data {
		configured[option.Key] = option.Value
		assert.NotEqual(t, "monitor_setting.channel_model_wecom_bot_webhook_key", option.Key)
		assert.NotEqual(t, "monitor_setting.channel_wecom_bot_webhook_key", option.Key)
		assert.NotEqual(t, "monitor_setting.channel_error_alert_wecom_bot_webhook_key", option.Key)
	}
	assert.Equal(t, "true", configured["monitor_setting.channel_model_wecom_bot_webhook_key_configured"])
	assert.Equal(t, "true", configured["monitor_setting.channel_wecom_bot_webhook_key_configured"])
	assert.Equal(t, "true", configured["monitor_setting.channel_error_alert_wecom_bot_webhook_key_configured"])
}

func TestUpdateOptionRejectsEnablingWeComWithoutWebhookKey(t *testing.T) {
	setting := operation_setting.GetMonitorSetting()
	previousSetting := *setting
	t.Cleanup(func() { *operation_setting.GetMonitorSetting() = previousSetting })

	for _, test := range []struct {
		name string
		key  string
		set  func()
	}{
		{
			name: "channel model bot without key",
			key:  "monitor_setting.channel_model_wecom_bot_enabled",
			set: func() {
				setting.ChannelModelWeComBotURL = operation_setting.DefaultChannelModelWeComBotURL
				setting.ChannelModelWeComBotWebhookKey = ""
				setting.ChannelWeComBotWebhookKey = "health-secret"
			},
		},
		{
			name: "alert rule bot without key",
			key:  "monitor_setting.channel_error_alert_wecom_bot_enabled",
			set: func() {
				setting.ChannelErrorAlertWeComBotURL = operation_setting.DefaultChannelModelWeComBotURL
				setting.ChannelErrorAlertWeComBotWebhookKey = ""
				setting.ChannelModelWeComBotWebhookKey = "model-secret"
				setting.ChannelWeComBotWebhookKey = "health-secret"
			},
		},
		{
			name: "channel health bot without key",
			key:  "monitor_setting.channel_wecom_bot_enabled",
			set: func() {
				setting.ChannelWeComBotURL = operation_setting.DefaultChannelModelWeComBotURL
				setting.ChannelWeComBotWebhookKey = ""
				setting.ChannelModelWeComBotWebhookKey = "model-secret"
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			test.set()
			response := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(response)
			ctx.Request = httptest.NewRequest(
				http.MethodPut,
				"/api/option/",
				strings.NewReader(`{"key":"`+test.key+`","value":true}`),
			)
			UpdateOption(ctx)

			require.Equal(t, http.StatusOK, response.Code)
			var payload struct {
				Success bool `json:"success"`
			}
			require.NoError(t, common.Unmarshal(response.Body.Bytes(), &payload))
			assert.False(t, payload.Success, "the other notification's key does not count")
		})
	}
}
