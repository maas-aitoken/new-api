package service

import (
	"slices"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/pkg/autorouter"
	"github.com/QuantumNous/new-api/setting/autorouter_setting"
	"github.com/gin-gonic/gin"
)

const (
	ginKeyAutoFailedModels = "auto_failed_models"
	// ginKeyAutoFailedModelsKey is the cache key of the conversation's failed
	// models, set by ResolveAutoModel; empty when the request names no
	// conversation and carries no instruction.
	ginKeyAutoFailedModelsKey = "auto_failed_models_key"
	// autoRouterFailedModelTTL is how long the conversation's next requests
	// skip a model after a request failed on it. A request that fails again
	// renews it; a model that recovers gets its traffic back soon after.
	autoRouterFailedModelTTL = 10 * time.Minute
)

// ResolveAutoRetryModel selects another model within the current request after
// an auto-routed attempt failed, leaving out every model the request and its
// conversation failed on.
func ResolveAutoRetryModel(c *gin.Context, candidates AutoCandidates) (*autorouter.Result, bool) {
	if !common.GetContextKeyBool(c, constant.ContextKeyAutoRouted) {
		return nil, false
	}
	failed := failedAutoModels(c)
	if len(failed) == 0 {
		return nil, false
	}
	available := func(name string) bool { return candidates.Serves(name, false) }
	overridable := func(name string) bool { return candidates.Serves(name, true) }
	policy := withoutFailedModels(autorouter_setting.GetAutoRouterSetting().Policy(common.GetContextKeyString(c, constant.ContextKeyTokenAutoPreference)), failed)
	routing := autorouter.Candidates{
		Available: available, Overridable: overridable, Price: candidates.Price,
		Why: candidates.Why, Costs: candidates.Costs, Metrics: candidates.Metrics,
	}
	if routing.Metrics == nil {
		routing.Metrics = autoModelMetricsStore.Snapshot
	}
	initial := GetInitialAutoRouterResult(c)
	var decision *autorouter.Decision
	if initial != nil {
		decision = initial.Decision
	}
	retryTrace := &autorouter.Trace{}
	route, _, ok, pick := autorouter.SelectRoute(decision, nil, policy, routing, retryTrace)
	if !ok {
		return nil, false
	}
	serves := available
	effortOverride := initial != nil && initial.EffortOverride
	if effortOverride {
		serves = overridable
	}
	resolved, effortInBody, ok := AutoServingModel(route.Model, route.Effort, serves)
	if !ok {
		return nil, false
	}
	result := &autorouter.Result{Route: route, ResolvedModel: resolved, EffortInBody: effortInBody, EffortOverride: effortOverride, Pick: pick, Decision: decision}
	if initial != nil {
		result.Source = initial.Source
		result.Preference = initial.Preference
		result.Jev = initial.Jev
	}
	if effortInBody {
		result.EffortAction = autorouter.EffortKeep
		if effortOverride {
			support := CapabilityGateFromContext(c).EffortSupport(resolved, candidates.Channels(resolved))
			result.AppliedEffort, result.EffortAction = support.Clamp(route.Effort)
			CapabilityGateFromContext(c).OverrideReasoning(result.EffortAction, result.AppliedEffort)
		}
	}
	AppendAutoRouteRetryAttempt(c, result, retryTrace.Ladder)
	c.Set(ginKeyAutoRouterResult, result)
	return result, true
}

// RememberAutoRetrySuccess replaces the optimistically cached route with the
// route that actually answered. Cache failures remain best-effort after success.
func RememberAutoRetrySuccess(c *gin.Context) {
	if !common.GetContextKeyBool(c, constant.ContextKeyAutoRouted) {
		return
	}
	result := GetAutoRouterResult(c)
	if result == nil {
		return
	}
	storage, err := common.GetBodyStorage(c)
	if err != nil {
		return
	}
	body, err := storage.Bytes()
	if err != nil {
		return
	}
	rememberAutoRoute(c, autorouter.ExtractInstruction(body), result, result.Decision.Classified())
}

// ExcludeAutoModel remembers the ranked base model a request failed on, with
// all its effort variants. The rest of the request and, for
// autoRouterFailedModelTTL, the next requests of the same conversation route
// without it; other conversations are not affected.
func ExcludeAutoModel(c *gin.Context, modelName string) {
	if !common.GetContextKeyBool(c, constant.ContextKeyAutoRouted) || modelName == "" {
		return
	}
	if current := GetAutoRouterResult(c); current != nil && current.Route.Model != "" {
		modelName = current.Route.Model
	}
	failed := failedAutoModels(c)
	if slices.Contains(failed, modelName) {
		return
	}
	failed = append(slices.Clone(failed), modelName)
	c.Set(ginKeyAutoFailedModels, failed)
	key := c.GetString(ginKeyAutoFailedModelsKey)
	if key == "" {
		return
	}
	// Other requests of the conversation may have recorded failures since this
	// one routed, so merge into what is stored now instead of overwriting it.
	cache := getAutoRouterCache()
	stored := failed
	if entry, found, _ := cache.Get(key); found {
		stored = slices.Clone(entry.FailedModels)
		for _, name := range failed {
			if !slices.Contains(stored, name) {
				stored = append(stored, name)
			}
		}
	}
	_ = cache.SetWithTTL(key, autoRouterEntry{FailedModels: stored}, autoRouterFailedModelTTL)
}

// withoutFailedModels removes failed models from every ranking, including the
// default fallback, by their ranking entry. Matching the names a ranking entry
// resolves to cannot tell a model whose name ends in an effort, such as
// qwen3.7-max, from an effort variant of another model. Policy shares its
// ranking slices with the global setting, so it filters copies.
func withoutFailedModels(policy autorouter.Policy, failed []string) autorouter.Policy {
	hasFailed := func(entry string) bool { return slices.Contains(failed, entry) }
	policy.DefaultModels = slices.DeleteFunc(slices.Clone(policy.DefaultModels), hasFailed)
	taskModels := make(map[string][]string, len(policy.TaskModels))
	for task, entries := range policy.TaskModels {
		taskModels[task] = slices.DeleteFunc(slices.Clone(entries), hasFailed)
	}
	policy.TaskModels = taskModels
	return policy
}

func failedAutoModels(c *gin.Context) []string {
	failed, _ := c.Get(ginKeyAutoFailedModels)
	models, _ := failed.([]string)
	return models
}
