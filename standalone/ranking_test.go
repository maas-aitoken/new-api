package standalone

import (
	"maps"
	"slices"
	"testing"

	"autorouterd/autorouter"
)

// extra_models.json 里的模型在内置榜单里用固定分数，并按分数排进各画像的列表。
func TestShippedRankingUsesExtraModelScores(t *testing.T) {
	ranking := ShippedRanking()
	extra := shippedExtraModels()
	if len(extra) == 0 {
		t.Fatal("extra_models.json is empty")
	}
	profiles := append(slices.Collect(maps.Keys(ranking.TaskModels)), autorouter.DefaultProfile)
	for model, fixed := range extra {
		for _, profile := range profiles {
			if _, ok := fixed[profile]; !ok && model == "glm-5.3-office" {
				t.Errorf("glm-5.3-office has no score in %s", profile)
			}
		}
		for profile, score := range fixed {
			scores := ranking.TaskScores[profile]
			if scores[model] != score {
				t.Errorf("%s/%s score %v, want %v", profile, model, scores[model], score)
			}
			models := ranking.TaskModels[profile]
			if profile == autorouter.DefaultProfile {
				models = ranking.DefaultModels
			}
			assertPlacedByScore(t, profile, models, scores, model)
		}
	}
}

func TestApplyExtraModelsOverridesScoresAndOrdersLists(t *testing.T) {
	ranking := Ranking{
		TaskModels:    map[string][]string{"code": {"a", "b", "c"}},
		DefaultModels: []string{"a", "c"},
		TaskScores: map[string]map[string]float64{
			"code":    {"a": 0.9, "b": 0.8, "c": 0.5},
			"general": {"a": 0.9, "c": 0.5},
		},
	}
	err := applyExtraModels(&ranking, map[string]map[string]float64{
		"new": {"code": 0.85, "general": 0.4},
		"c":   {"code": 0.95},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := ranking.TaskModels["code"]; !slices.Equal(got, []string{"c", "a", "new", "b"}) {
		t.Errorf("code list = %v", got)
	}
	if got := ranking.TaskScores["code"]["c"]; got != 0.95 {
		t.Errorf("a fixed score replaces the generated one, got %v", got)
	}
	if !slices.Equal(ranking.DefaultModels, []string{"a", "c", "new"}) {
		t.Errorf("default_models = %v", ranking.DefaultModels)
	}

	if err := applyExtraModels(&ranking, map[string]map[string]float64{"new": {"code.typo": 0.5}}); err == nil {
		t.Error("a profile the ranking does not have must be rejected")
	}
}

// assertPlacedByScore 要求模型排在最后一个分数不低于它的模型后面。
func assertPlacedByScore(t *testing.T, profile string, models []string, scores map[string]float64, model string) {
	t.Helper()
	i := slices.Index(models, model)
	if i < 0 {
		t.Errorf("%s does not list %s", profile, model)
		return
	}
	for _, later := range models[i+1:] {
		if scores[later] >= scores[model] {
			t.Errorf("%s: %s (%v) is listed after %s (%v)", profile, later, scores[later], model, scores[model])
			return
		}
	}
	if i > 0 && scores[models[i-1]] < scores[model] {
		t.Errorf("%s: %s (%v) should come after %s", profile, models[i-1], scores[models[i-1]], model)
	}
}
