package standalone

import (
	_ "embed"
	"maps"
	"os"
	"strings"

	"autorouterd/autorouter"
	"autorouterd/internal/jsonx"
)

//go:embed task_models.json
var embeddedTaskModelsJSON []byte

// Ranking 是独立选路服务内部使用的任务画像模型榜单与基准得分。
type Ranking struct {
	TaskModels    map[string][]string           `json:"task_models"`
	DefaultModels []string                      `json:"default_models"`
	TaskScores    map[string]map[string]float64 `json:"task_scores"`
	Sources       map[string]string             `json:"rank_sources,omitempty"`
}

// DefaultPreferenceWeights 是三档偏好在独立选路服务中的默认效用权重。
var DefaultPreferenceWeights = autorouter.PreferenceWeights{
	autorouter.PreferenceCapability: {Quality: 0.6, Cost: 0, Capacity: 0.2, Success: 0.2, Temperature: 0.12},
	autorouter.PreferenceBalanced:   {Quality: 0.4, Cost: 0.2, Capacity: 0.2, Success: 0.2, Temperature: 0.12},
	autorouter.PreferenceCost:       {Quality: 0.2, Cost: 0.4, Capacity: 0.2, Success: 0.2, Temperature: 0.12},
}

var shippedRanking Ranking

func init() {
	var raw struct {
		TaskModels    map[string][]string `json:"task_models"`
		DefaultModels []string            `json:"default_models"`
		RankSources   map[string]string   `json:"rank_sources"`
		Evidence      map[string][]struct {
			Model string  `json:"model"`
			Score float64 `json:"score"`
		} `json:"evidence"`
	}
	if err := jsonx.Unmarshal(embeddedTaskModelsJSON, &raw); err != nil {
		panic("autorouter/standalone: task_models.json: " + err.Error())
	}
	scores := make(map[string]map[string]float64, len(raw.Evidence))
	for profile, entries := range raw.Evidence {
		m := make(map[string]float64, len(entries))
		for _, e := range entries {
			m[e.Model] = e.Score
		}
		scores[profile] = m
	}
	shippedRanking = Ranking{
		TaskModels:    raw.TaskModels,
		DefaultModels: raw.DefaultModels,
		TaskScores:    scores,
		Sources:       raw.RankSources,
	}
}

// ShippedRanking 返回编译内嵌的默认榜单深拷贝。
func ShippedRanking() Ranking {
	taskModels := make(map[string][]string, len(shippedRanking.TaskModels))
	for k, v := range shippedRanking.TaskModels {
		out := make([]string, len(v))
		copy(out, v)
		taskModels[k] = out
	}
	taskScores := make(map[string]map[string]float64, len(shippedRanking.TaskScores))
	for k, v := range shippedRanking.TaskScores {
		taskScores[k] = maps.Clone(v)
	}
	defaults := make([]string, len(shippedRanking.DefaultModels))
	copy(defaults, shippedRanking.DefaultModels)
	return Ranking{
		TaskModels:    taskModels,
		DefaultModels: defaults,
		TaskScores:    taskScores,
		Sources:       maps.Clone(shippedRanking.Sources),
	}
}

// FileConfig 支持通过独立 JSON 配置文件管理 autorouterd 的 JEV、效用权重、思考档位与自定义榜单。
type FileConfig struct {
	Listen                 string                        `json:"listen,omitempty"`
	GatewayBaseURL         string                        `json:"gateway_base_url,omitempty"`
	CatalogToken           string                        `json:"catalog_token,omitempty"`
	CatalogIntervalSeconds int                           `json:"catalog_interval_seconds,omitempty"`
	ServerAPIKey           string                        `json:"server_api_key,omitempty"`
	JevEndpoint            string                        `json:"jev_endpoint,omitempty"`
	JevModel               string                        `json:"jev_model,omitempty"`
	JevAPIKey              string                        `json:"jev_api_key,omitempty"`
	JevTimeoutMs           int                           `json:"jev_timeout_ms,omitempty"`
	MaxRunes               int                           `json:"max_runes,omitempty"`
	PreviousMaxRunes       int                           `json:"previous_max_runes,omitempty"`
	CacheTTLSeconds        int                           `json:"cache_ttl_seconds,omitempty"`
	DifficultyEfforts      []string                      `json:"difficulty_efforts,omitempty"`
	DefaultEffort          string                        `json:"default_effort,omitempty"`
	UpgradeBenefit         *float64                      `json:"upgrade_benefit,omitempty"`
	ContinuationTaskChange *float64                      `json:"continuation_task_change,omitempty"`
	PreferenceWeights      autorouter.PreferenceWeights  `json:"preference_weights,omitempty"`
	TopK                   int                           `json:"top_k,omitempty"`
	TaskModels             map[string][]string           `json:"task_models,omitempty"`
	DefaultModels          []string                      `json:"default_models,omitempty"`
	TaskScores             map[string]map[string]float64 `json:"task_scores,omitempty"`
}

// LoadConfigFile 读取独立配置文件并合并进 Config（命令行显式传入的非零项可在此后覆盖）。
func LoadConfigFile(path string, cfg *Config) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var fc FileConfig
	if err := jsonx.Unmarshal(raw, &fc); err != nil {
		return err
	}
	if strings.TrimSpace(fc.Listen) != "" {
		cfg.ListenAddr = strings.TrimSpace(fc.Listen)
	}
	if fc.GatewayBaseURL != "" {
		cfg.GatewayBaseURL = fc.GatewayBaseURL
	}
	if fc.CatalogToken != "" {
		cfg.CatalogToken = fc.CatalogToken
	}
	if fc.CatalogIntervalSeconds > 0 {
		cfg.CatalogInterval = secondsDuration(fc.CatalogIntervalSeconds)
	}
	if fc.ServerAPIKey != "" {
		cfg.ServerAPIKey = fc.ServerAPIKey
	}
	if fc.JevEndpoint != "" {
		cfg.JevEndpoint = fc.JevEndpoint
	}
	if fc.JevModel != "" {
		cfg.JevModel = fc.JevModel
	}
	if fc.JevAPIKey != "" {
		cfg.JevAPIKey = fc.JevAPIKey
	}
	if fc.JevTimeoutMs > 0 {
		cfg.JevTimeout = millisDuration(fc.JevTimeoutMs)
	}
	if fc.MaxRunes > 0 {
		cfg.MaxRunes = fc.MaxRunes
	}
	if fc.PreviousMaxRunes > 0 {
		cfg.PreviousMaxRunes = fc.PreviousMaxRunes
	}
	if fc.CacheTTLSeconds > 0 {
		cfg.DecisionCacheTTL = secondsDuration(fc.CacheTTLSeconds)
	}
	if len(fc.DifficultyEfforts) > 0 {
		cfg.DifficultyEfforts = fc.DifficultyEfforts
	}
	if fc.DefaultEffort != "" {
		cfg.DefaultEffort = fc.DefaultEffort
	}
	if fc.UpgradeBenefit != nil {
		cfg.UpgradeBenefit = *fc.UpgradeBenefit
	}
	if fc.ContinuationTaskChange != nil {
		cfg.ContinuationTaskChange = *fc.ContinuationTaskChange
	}
	if len(fc.PreferenceWeights) > 0 {
		cfg.PreferenceWeights = fc.PreferenceWeights
	}
	if fc.TopK > 0 {
		cfg.TopK = fc.TopK
	}
	if len(fc.TaskModels) > 0 || len(fc.DefaultModels) > 0 || len(fc.TaskScores) > 0 {
		ranking := ShippedRanking()
		if len(fc.TaskModels) > 0 {
			ranking.TaskModels = fc.TaskModels
		}
		if len(fc.DefaultModels) > 0 {
			ranking.DefaultModels = fc.DefaultModels
		}
		if len(fc.TaskScores) > 0 {
			ranking.TaskScores = fc.TaskScores
		}
		cfg.Ranking = &ranking
	}
	return nil
}
