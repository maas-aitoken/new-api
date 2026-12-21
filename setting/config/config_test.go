package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type testConfigWithMap struct {
	Modes map[string]string `json:"modes"`
	Exprs map[string]string `json:"exprs"`
	Name  string            `json:"name"`
}

func TestUpdateConfigFromMap_MapReplacement(t *testing.T) {
	cfg := &testConfigWithMap{
		Modes: map[string]string{
			"model-a": "tiered_expr",
			"model-b": "tiered_expr",
		},
		Exprs: map[string]string{
			"model-a": "p * 5 + c * 25",
			"model-b": "p * 10 + c * 50",
		},
		Name: "billing",
	}

	// Simulate removing model-a: new value only has model-b
	err := UpdateConfigFromMap(cfg, map[string]string{
		"modes": `{"model-b": "tiered_expr"}`,
		"exprs": `{"model-b": "p * 10 + c * 50"}`,
	})
	if err != nil {
		t.Fatalf("UpdateConfigFromMap failed: %v", err)
	}

	if _, ok := cfg.Modes["model-a"]; ok {
		t.Errorf("Modes still contains model-a after it was removed from the update; got %v", cfg.Modes)
	}
	if _, ok := cfg.Exprs["model-a"]; ok {
		t.Errorf("Exprs still contains model-a after it was removed from the update; got %v", cfg.Exprs)
	}

	if cfg.Modes["model-b"] != "tiered_expr" {
		t.Errorf("Modes[model-b] = %q, want %q", cfg.Modes["model-b"], "tiered_expr")
	}
	if cfg.Exprs["model-b"] != "p * 10 + c * 50" {
		t.Errorf("Exprs[model-b] = %q, want %q", cfg.Exprs["model-b"], "p * 10 + c * 50")
	}
}

func TestUpdateConfigFromMap_EmptyMapClearsAll(t *testing.T) {
	cfg := &testConfigWithMap{
		Modes: map[string]string{
			"model-a": "tiered_expr",
		},
		Exprs: map[string]string{
			"model-a": "p * 5 + c * 25",
		},
	}

	err := UpdateConfigFromMap(cfg, map[string]string{
		"modes": `{}`,
		"exprs": `{}`,
	})
	if err != nil {
		t.Fatalf("UpdateConfigFromMap failed: %v", err)
	}

	if len(cfg.Modes) != 0 {
		t.Errorf("Modes should be empty after updating with {}, got %v", cfg.Modes)
	}
	if len(cfg.Exprs) != 0 {
		t.Errorf("Exprs should be empty after updating with {}, got %v", cfg.Exprs)
	}
}

func TestUpdateConfigFromMap_ScalarFieldsUnchanged(t *testing.T) {
	cfg := &testConfigWithMap{
		Modes: map[string]string{"m": "v"},
		Name:  "old",
	}

	err := UpdateConfigFromMap(cfg, map[string]string{
		"name": "new",
	})
	if err != nil {
		t.Fatalf("UpdateConfigFromMap failed: %v", err)
	}

	if cfg.Name != "new" {
		t.Errorf("Name = %q, want %q", cfg.Name, "new")
	}
	// modes was not in configMap, should remain unchanged
	if cfg.Modes["m"] != "v" {
		t.Errorf("Modes should be unchanged, got %v", cfg.Modes)
	}
}

type testExperiment struct {
	ID string `json:"id"`
}

type testTrafficPolicy struct {
	ActiveStrategy string          `json:"active_strategy,omitempty"`
	Experiment     *testExperiment `json:"experiment,omitempty"`
	Allowlist      []string        `json:"allowlist,omitempty"`
}

type testConfigWithPolicy struct {
	TrafficPolicy testTrafficPolicy `json:"traffic_policy"`
}

func TestUpdateConfigFromMap_ObjectReplacement(t *testing.T) {
	cfg := &testConfigWithPolicy{}
	require.NoError(t, UpdateConfigFromMap(cfg, map[string]string{
		"traffic_policy": `{"active_strategy":"s1","experiment":{"id":"exp1"},"allowlist":["token:1"]}`,
	}))
	require.NotNil(t, cfg.TrafficPolicy.Experiment)
	require.Equal(t, []string{"token:1"}, cfg.TrafficPolicy.Allowlist)

	// 关闭实验后下发的策略不再带 experiment / allowlist，内存里的旧值也必须清掉。
	require.NoError(t, UpdateConfigFromMap(cfg, map[string]string{
		"traffic_policy": `{"active_strategy":"s1"}`,
	}))
	assert.Nil(t, cfg.TrafficPolicy.Experiment)
	assert.Empty(t, cfg.TrafficPolicy.Allowlist)
	assert.Equal(t, "s1", cfg.TrafficPolicy.ActiveStrategy)
}

type testPointerTarget struct {
	A string `json:"a"`
	B string `json:"b"`
}

type testConfigWithPointer struct {
	Target *testPointerTarget `json:"target"`
}

func TestUpdateConfigFromMap_PointerIdentityAndReplacement(t *testing.T) {
	target := &testPointerTarget{A: "a", B: "b"}
	cfg := &testConfigWithPointer{Target: target}
	require.NoError(t, UpdateConfigFromMap(cfg, map[string]string{
		"target": `{"a":"next"}`,
	}))
	assert.Same(t, target, cfg.Target, "已有指针身份必须保留，包级别名才能读到新值")
	assert.Equal(t, "next", target.A)
	assert.Empty(t, target.B, "新 JSON 省略的字段不能残留旧值")
}
