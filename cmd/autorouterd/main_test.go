package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveStartupConfigPrecedence(t *testing.T) {
	cfgFile := filepath.Join(t.TempDir(), "config.json")
	require.NoError(t, os.WriteFile(cfgFile, []byte(`{
		"listen": ":9100",
		"gateway_base_url": "http://from-file:3000",
		"catalog_token": "tok-from-file",
		"catalog_interval_seconds": 30,
		"jev_endpoint": "http://jev-from-file/v1/systemone",
		"jev_model": "model-from-file",
		"top_k": 4
	}`), 0o600))

	envMap := map[string]string{
		"AUTOROUTER_CONFIG":        cfgFile,
		"AUTOROUTER_GATEWAY_URL":   "http://from-env:3000",
		"AUTOROUTER_CATALOG_TOKEN": "tok-from-env",
		"JEV_MODEL":                "model-from-env",
		"JEV_TIMEOUT":              "2500ms",
	}
	lookup := func(k string) (string, bool) {
		v, ok := envMap[k]
		return v, ok
	}

	cfg, err := resolveStartupConfig([]string{
		"-gateway-url", "http://from-cli:3000",
	}, lookup)
	require.NoError(t, err)

	assert.Equal(t, "http://from-cli:3000", cfg.GatewayBaseURL, "CLI 显式参数优先于 Env 与配置文件")
	assert.Equal(t, "tok-from-env", cfg.CatalogToken, "环境变量优先于配置文件")
	assert.Equal(t, "model-from-env", cfg.JevModel, "环境变量优先于配置文件")
	assert.Equal(t, 2500*time.Millisecond, cfg.JevTimeout, "环境变量时长生效")
	assert.Equal(t, ":9100", cfg.ListenAddr, "未设 CLI/Env 的字段保留配置文件值")
	assert.Equal(t, "http://jev-from-file/v1/systemone", cfg.JevEndpoint, "未设 CLI/Env 的字段保留配置文件值")
	assert.Equal(t, 30*time.Second, cfg.CatalogInterval, "配置文件秒数正确保留且未被默认 flag 冲掉")
	assert.Equal(t, 4, cfg.TopK, "仅配置文件支持的算法参数正常保留")
}
