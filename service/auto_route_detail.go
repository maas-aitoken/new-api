package service

import (
	"encoding/json"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/autorouter"
)

const autoRouteBandPath = "result.pick.band"

// autoRouteTruncation 说明日志为了控制体积省略了什么。数值始终针对完整选路过程，
// 保留的候选和概率只是诊断摘录，不能在子集上重新归一化。
type autoRouteTruncation struct {
	Collections map[string]autoRouteCollectionTruncation `json:"collections,omitempty"`
	Fields      []string                                 `json:"fields,omitempty"`
	Strings     []string                                 `json:"strings,omitempty"`
	Reason      string                                   `json:"reason,omitempty"`
}

type autoRouteCollectionTruncation struct {
	Total              int      `json:"total"`
	Kept               int      `json:"kept"`
	OmittedProbability *float64 `json:"omitted_probability,omitempty"`
}

func (t *autoRouteTruncation) recordCollection(path string, total, kept int) autoRouteCollectionTruncation {
	if t.Collections == nil {
		t.Collections = make(map[string]autoRouteCollectionTruncation)
	}
	if previous, found := t.Collections[path]; found {
		total = previous.Total
	}
	total = max(total, kept)
	entry := autoRouteCollectionTruncation{Total: total, Kept: kept}
	if total == kept {
		delete(t.Collections, path)
	} else {
		t.Collections[path] = entry
	}
	return entry
}

func (t *autoRouteTruncation) markField(path string) {
	if !slices.Contains(t.Fields, path) {
		t.Fields = append(t.Fields, path)
	}
}

func (t *autoRouteTruncation) markString(path string) {
	if !slices.Contains(t.Strings, path) {
		t.Strings = append(t.Strings, path)
	}
}

func marshalAutoRouteDetailWithinLimit(detail autoRouteDetail) (string, bool, error) {
	encoded, err := common.Marshal(detail)
	if err != nil {
		return "", false, err
	}
	if len(encoded) > model.AutoRouteLogDetailMax {
		return "", false, nil
	}
	return string(encoded), true, nil
}

// encodeAutoRouteDetail 保留完整选路结果；确需压缩时只修改日志副本，并明确记录省略内容。
func encodeAutoRouteDetail(result *autorouter.Result, resolveErr error, langfuseTraceURL string) string {
	var trace *autorouter.Trace
	if result != nil {
		trace = result.Trace
	}
	return encodeAutoRouteDetailWithAttempts(result, trace, nil, resolveErr, langfuseTraceURL)
}

func encodeAutoRouteDetailWithAttempts(result *autorouter.Result, trace *autorouter.Trace, attempts []AutoRouteAttempt, resolveErr error, langfuseTraceURL string) string {
	return encodeAutoRouteDetailFull(result, trace, nil, attempts, resolveErr, langfuseTraceURL, nil, nil)
}

func encodeAutoRouteDetailFull(result *autorouter.Result, trace *autorouter.Trace, decisions []autorouter.DecisionItem, attempts []AutoRouteAttempt, resolveErr error, langfuseTraceURL string, strategyTrace json.RawMessage, shadows []AutoShadowSummary) string {
	detail := autoRouteDetail{
		Result:           result,
		Trace:            trace,
		Decisions:        decisions,
		Attempts:         attempts,
		StrategyTrace:    strategyTrace,
		Shadows:          shadows,
		LangfuseTraceURL: langfuseTraceURL,
	}
	if resolveErr != nil {
		detail.Error = resolveErr.Error()
	}
	encoded, fits, err := marshalAutoRouteDetailWithinLimit(detail)
	if err != nil {
		return encodeAutoRouteDetailEncodingError(detail)
	}
	if fits {
		return encoded
	}

	working := cloneAutoRouteDetail(detail)
	working.Truncated = &autoRouteTruncation{}
	// 超出 32KB 时优先去掉外部策略附带的自由诊断 JSON，尽量保留标准候选与重试轨迹。
	if len(working.StrategyTrace) > 0 {
		working.StrategyTrace = nil
		working.Truncated.markField("strategy_trace")
	}
	if working.Shadow != nil && len(working.Shadow.StrategyTrace) > 0 {
		working.Shadow.StrategyTrace = nil
		working.Truncated.markField("shadow.strategy_trace")
	}
	strippedShadowTrace := false
	for i := range working.Shadows {
		if len(working.Shadows[i].StrategyTrace) > 0 {
			working.Shadows[i].StrategyTrace = nil
			strippedShadowTrace = true
		}
	}
	if strippedShadowTrace {
		working.Truncated.markField("shadows.strategy_trace")
	}
	var fullBand []autorouter.Candidate
	if working.Result != nil && working.Result.Pick != nil {
		fullBand = slices.Clone(working.Result.Pick.Band)
	}
	encoded, fits, err = fitAutoRouteBand(working, fullBand)
	if err != nil {
		return encodeAutoRouteDetailEncodingError(detail)
	}
	if fits {
		return encoded
	}

	for level := range autoRouteCollectionLimits {
		compactAutoRouteCollections(&working, level)
		encoded, fits, err = fitAutoRouteBand(working, fullBand)
		if err != nil {
			return encodeAutoRouteDetailEncodingError(detail)
		}
		if fits {
			return encoded
		}
	}

	truncateAutoRouteDetailStrings(&working)
	encoded, fits, err = marshalAutoRouteDetailWithinLimit(working)
	if err != nil {
		return encodeAutoRouteDetailEncodingError(detail)
	}
	if fits {
		return encoded
	}

	minimal := minimalAutoRouteDetail(working)
	encoded, fits, err = marshalAutoRouteDetailWithinLimit(minimal)
	if err != nil {
		return encodeAutoRouteDetailEncodingError(detail)
	}
	if fits {
		return encoded
	}
	return `{"truncated":{"reason":"size_limit","fields":["result","trace"]}}`
}

// cloneAutoRouteDetail 复制所有会被压缩的集合，避免日志编码改写请求后续使用的 Result。
func cloneAutoRouteDetail(detail autoRouteDetail) autoRouteDetail {
	clone := detail
	if detail.Result != nil {
		result := *detail.Result
		if detail.Result.Pick != nil {
			pick := *detail.Result.Pick
			pick.Band = slices.Clone(detail.Result.Pick.Band)
			if detail.Result.Pick.Preview != nil {
				preview := *detail.Result.Pick.Preview
				pick.Preview = &preview
			}
			result.Pick = &pick
		}
		if detail.Result.Decision != nil {
			decision := *detail.Result.Decision
			decision.TaskTypeProbabilities = maps.Clone(decision.TaskTypeProbabilities)
			result.Decision = &decision
		}
		if detail.Result.Jev != nil {
			jev := *detail.Result.Jev
			result.Jev = &jev
		}
		result.Trace = nil
		clone.Result = &result
	}
	if detail.Trace != nil {
		trace := *detail.Trace
		if detail.Trace.Validity != nil {
			validity := *detail.Trace.Validity
			validity.Profiles = slices.Clone(validity.Profiles)
			trace.Validity = &validity
		}
		if detail.Trace.Continuation != nil {
			continuation := *detail.Trace.Continuation
			trace.Continuation = &continuation
		}
		if detail.Trace.Effort != nil {
			effort := *detail.Trace.Effort
			trace.Effort = &effort
		}
		if detail.Trace.Unroutable != nil {
			unroutable := *detail.Trace.Unroutable
			unroutable.Reasons = slices.Clone(unroutable.Reasons)
			for i := range unroutable.Reasons {
				unroutable.Reasons[i].Examples = slices.Clone(unroutable.Reasons[i].Examples)
			}
			trace.Unroutable = &unroutable
		}
		trace.Ladder = slices.Clone(detail.Trace.Ladder)
		for i := range trace.Ladder {
			trace.Ladder[i].Skipped = slices.Clone(trace.Ladder[i].Skipped)
		}
		clone.Trace = &trace
	}
	if len(detail.Decisions) > 0 {
		clone.Decisions = slices.Clone(detail.Decisions)
	}
	if len(detail.Attempts) > 0 {
		attempts := slices.Clone(detail.Attempts)
		for i := range attempts {
			if len(attempts[i].Ladder) > 0 {
				attempts[i].Ladder = slices.Clone(attempts[i].Ladder)
				for j := range attempts[i].Ladder {
					attempts[i].Ladder[j].Skipped = slices.Clone(attempts[i].Ladder[j].Skipped)
				}
			}
			attempts[i].Failures = slices.Clone(attempts[i].Failures)
		}
		clone.Attempts = attempts
	}
	if len(detail.StrategyTrace) > 0 {
		clone.StrategyTrace = append(json.RawMessage(nil), detail.StrategyTrace...)
	}
	if detail.Shadow != nil {
		sh := *detail.Shadow
		if len(detail.Shadow.StrategyTrace) > 0 {
			sh.StrategyTrace = append(json.RawMessage(nil), detail.Shadow.StrategyTrace...)
		}
		clone.Shadow = &sh
	}
	if len(detail.Shadows) > 0 {
		clonedShadows := make([]AutoShadowSummary, len(detail.Shadows))
		for i, item := range detail.Shadows {
			clonedShadows[i] = item
			if len(item.StrategyTrace) > 0 {
				clonedShadows[i].StrategyTrace = append(json.RawMessage(nil), item.StrategyTrace...)
			}
		}
		clone.Shadows = clonedShadows
	}
	return clone
}

// fitAutoRouteBand 用二分找当前其余详情下能保留的最大候选数。每次编码都包含截断元数据。
func fitAutoRouteBand(detail autoRouteDetail, fullBand []autorouter.Candidate) (string, bool, error) {
	if detail.Result == nil || detail.Result.Pick == nil {
		return marshalAutoRouteDetailWithinLimit(detail)
	}
	if len(fullBand) == 0 {
		detail.Result.Pick.Band = make([]autorouter.Candidate, 0)
		return marshalAutoRouteDetailWithinLimit(detail)
	}

	setKeep := func(keep int) {
		detail.Result.Pick.Band = compactAutoRouteBand(fullBand, detail.Result.Pick.Chosen, keep)
		entry := detail.Truncated.recordCollection(autoRouteBandPath, len(fullBand), keep)
		totalProbability := 0.0
		for _, candidate := range fullBand {
			totalProbability += candidate.Probability
		}
		if totalProbability > 0 {
			keptProbability := 0.0
			for _, candidate := range detail.Result.Pick.Band {
				keptProbability += candidate.Probability
			}
			omitted := min(max(totalProbability-keptProbability, 0), 1)
			entry.OmittedProbability = &omitted
			if entry.Total != entry.Kept {
				detail.Truncated.Collections[autoRouteBandPath] = entry
			}
		}
	}

	low, high := 1, len(fullBand)
	bestKeep := 0
	bestEncoded := ""
	for low <= high {
		keep := low + (high-low)/2
		setKeep(keep)
		encoded, fits, err := marshalAutoRouteDetailWithinLimit(detail)
		if err != nil {
			return "", false, err
		}
		if fits {
			bestKeep, bestEncoded = keep, encoded
			low = keep + 1
		} else {
			high = keep - 1
		}
	}
	if bestKeep > 0 {
		setKeep(bestKeep)
		return bestEncoded, true, nil
	}
	setKeep(1)
	return "", false, nil
}

// compactAutoRouteBand 先保核心证据，再按 utility 补足；输出仍保持原榜单相对顺序。
func compactAutoRouteBand(band []autorouter.Candidate, chosen string, keep int) []autorouter.Candidate {
	if keep >= len(band) {
		return slices.Clone(band)
	}
	if keep <= 0 {
		return make([]autorouter.Candidate, 0)
	}
	selected := make([]bool, len(band))
	remaining := keep
	add := func(index int) {
		if index < 0 || index >= len(band) || selected[index] || remaining == 0 {
			return
		}
		selected[index] = true
		remaining--
	}

	chosenIndex, highestUtility, lowestCost, firstCostMetadata := -1, 0, -1, -1
	for i, candidate := range band {
		if candidate.Model == chosen && chosenIndex < 0 {
			chosenIndex = i
		}
		if candidate.Utility > band[highestUtility].Utility {
			highestUtility = i
		}
		cost := candidate.Price
		if candidate.CostMultiplier > 0 {
			cost = candidate.Cost
			if firstCostMetadata < 0 {
				firstCostMetadata = i
			}
		}
		if cost > 0 {
			lowest := math.Inf(1)
			if lowestCost >= 0 {
				lowest = band[lowestCost].Price
				if band[lowestCost].CostMultiplier > 0 {
					lowest = band[lowestCost].Cost
				}
			}
			if cost < lowest {
				lowestCost = i
			}
		}
	}
	for _, index := range []int{chosenIndex, highestUtility, 0, lowestCost, firstCostMetadata} {
		add(index)
	}

	order := make([]int, len(band))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int {
		switch {
		case band[a].Utility > band[b].Utility:
			return -1
		case band[a].Utility < band[b].Utility:
			return 1
		default:
			return 0
		}
	})
	for _, index := range order {
		add(index)
	}
	compacted := make([]autorouter.Candidate, 0, keep)
	for i, candidate := range band {
		if selected[i] {
			compacted = append(compacted, candidate)
		}
	}
	return compacted
}

var autoRouteCollectionLimits = []struct {
	probabilities int
	ladder        int
	skipped       int
	reasons       int
	examples      int
	failures      int
}{
	{probabilities: 16, ladder: 8, skipped: 8, reasons: 8, examples: 5, failures: 8},
	{probabilities: 8, ladder: 3, skipped: 3, reasons: 3, examples: 2, failures: 3},
	{probabilities: 3, ladder: 3, skipped: 1, reasons: 3, examples: 1, failures: 1},
	{probabilities: 1, ladder: 1, skipped: 0, reasons: 1, examples: 0, failures: 1},
}

func compactAutoRouteCollections(detail *autoRouteDetail, level int) {
	limits := autoRouteCollectionLimits[level]
	if detail.Result != nil && detail.Result.Decision != nil {
		decision := detail.Result.Decision
		priority := []string{decision.TaskType}
		if detail.Trace != nil && detail.Trace.Validity != nil {
			priority = append(priority, detail.Trace.Validity.Profiles...)
		}
		decision.TaskTypeProbabilities = compactAutoRouteProbabilityMap(decision.TaskTypeProbabilities, limits.probabilities, priority, "result.decision.task_type_probabilities", detail.Truncated)
	}
	for i := range detail.Attempts {
		attempt := &detail.Attempts[i]
		if len(attempt.Ladder) > 0 {
			prefix := "attempts." + strconv.Itoa(i) + ".ladder"
			attempt.Ladder = compactAutoRouteLadderSteps(attempt.Ladder, "", limits.ladder, limits.skipped, prefix, detail.Truncated)
		}
		if len(attempt.Failures) > limits.failures {
			// 留下最先发生的失败，它通常是根因；其余并入计数。
			detail.Truncated.recordCollection("attempts."+strconv.Itoa(i)+".failures", len(attempt.Failures)+attempt.FailuresMore, limits.failures)
			attempt.FailuresMore += len(attempt.Failures) - limits.failures
			attempt.Failures = slices.Clone(attempt.Failures[:limits.failures])
		}
	}
	if detail.Trace == nil {
		return
	}
	chosen := ""
	if detail.Result != nil && detail.Result.Pick != nil {
		chosen = detail.Result.Pick.Chosen
	}
	detail.Trace.Ladder = compactAutoRouteLadderSteps(detail.Trace.Ladder, chosen, limits.ladder, limits.skipped, "trace.ladder", detail.Truncated)
	if detail.Trace.Unroutable != nil {
		unroutable := detail.Trace.Unroutable
		totalExamples := 0
		for _, reason := range unroutable.Reasons {
			totalExamples += len(reason.Examples)
		}
		totalReasons := len(unroutable.Reasons)
		keptReasons := min(limits.reasons, totalReasons)
		unroutable.Reasons = slices.Clone(unroutable.Reasons[:keptReasons])
		detail.Truncated.recordCollection("trace.unroutable.reasons", totalReasons, keptReasons)
		keptExamples := 0
		for i := range unroutable.Reasons {
			unroutable.Reasons[i].Examples = slices.Clone(unroutable.Reasons[i].Examples[:min(limits.examples, len(unroutable.Reasons[i].Examples))])
			keptExamples += len(unroutable.Reasons[i].Examples)
		}
		detail.Truncated.recordCollection("trace.unroutable.examples", totalExamples, keptExamples)
	}
}

func compactAutoRouteProbabilityMap(values map[string]float64, limit int, priority []string, path string, truncated *autoRouteTruncation) map[string]float64 {
	if values == nil {
		return nil
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b string) int {
		switch {
		case values[a] > values[b]:
			return -1
		case values[a] < values[b]:
			return 1
		default:
			return strings.Compare(a, b)
		}
	})
	selected := make(map[string]bool, min(limit, len(values)))
	for _, key := range priority {
		if _, found := values[key]; found && len(selected) < limit {
			selected[key] = true
		}
	}
	for _, key := range keys {
		if len(selected) >= limit {
			break
		}
		selected[key] = true
	}
	compacted := make(map[string]float64, len(selected))
	for key, value := range values {
		if selected[key] {
			compacted[key] = value
		}
	}
	truncated.recordCollection(path, len(values), len(compacted))
	return compacted
}

func compactAutoRouteLadderSteps(source []autorouter.LadderStep, chosen string, ladderLimit, skippedLimit int, path string, truncated *autoRouteTruncation) []autorouter.LadderStep {
	totalSkipped := 0
	for _, step := range source {
		totalSkipped += len(step.Skipped)
	}
	keep := min(ladderLimit, len(source))
	selected := make([]bool, len(source))
	remaining := keep
	add := func(index int) {
		if index < 0 || index >= len(source) || selected[index] || remaining == 0 {
			return
		}
		selected[index] = true
		remaining--
	}
	compared := -1
	for i, step := range source {
		if step.Outcome == autorouter.OutcomeCompared && (chosen == "" || step.Model == chosen) {
			compared = i
			break
		}
	}
	add(compared)
	add(0)
	add(len(source) - 1)
	for i := range source {
		add(i)
	}
	ladder := make([]autorouter.LadderStep, 0, keep)
	keptSkipped := 0
	for i, step := range source {
		if !selected[i] {
			continue
		}
		kept := min(skippedLimit, len(step.Skipped))
		step.SkippedMore += len(step.Skipped) - kept
		step.Skipped = slices.Clone(step.Skipped[:kept])
		keptSkipped += len(step.Skipped)
		ladder = append(ladder, step)
	}
	truncated.recordCollection(path, len(source), len(ladder))
	truncated.recordCollection(path+".skipped", totalSkipped, keptSkipped)
	return ladder
}

func truncateAutoRouteField(value *string, path string, limit int, truncated *autoRouteTruncation) {
	cleaned := strings.ToValidUTF8(*value, "")
	if cleaned == *value && len(cleaned) <= limit {
		return
	}
	*value = autoRouteUTF8Prefix(cleaned, limit)
	truncated.markString(path)
}

func truncateAutoRouteDetailStrings(detail *autoRouteDetail) {
	truncate := func(value *string, path string, limit int) {
		truncateAutoRouteField(value, path, limit, detail.Truncated)
	}
	detail.Truncated.Reason = "size_limit"
	truncate(&detail.Error, "error", 1024)
	if detail.Result != nil {
		result := detail.Result
		truncate(&result.ResolvedModel, "result.resolved_model", 256)
		truncate(&result.Route.Profile, "result.profile", 256)
		truncate(&result.Route.Model, "result.model", 256)
		truncate(&result.Route.Effort, "result.effort", 64)
		truncate(&result.AppliedEffort, "result.applied_effort", 64)
		if result.Decision != nil {
			truncate(&result.Decision.TaskType, "result.decision.task_type", 256)
		}
		if result.Pick != nil {
			truncate(&result.Pick.Chosen, "result.pick.chosen", 256)
			for i := range result.Pick.Band {
				candidate := &result.Pick.Band[i]
				truncate(&candidate.Model, "result.pick.band.model", 256)
				truncate(&candidate.CostSource, "result.pick.band.cost_source", 64)
				truncate(&candidate.Preview, "result.pick.band.preview", 128)
			}
		}
		if result.Jev != nil {
			truncate(&result.Jev.Endpoint, "result.jev.endpoint", 512)
			truncate(&result.Jev.Error, "result.jev.error", 1024)
		}
	}
	for i := range detail.Attempts {
		attempt := &detail.Attempts[i]
		truncate(&attempt.ResolvedModel, "attempts.resolved_model", 256)
		truncate(&attempt.Route.Profile, "attempts.profile", 256)
		truncate(&attempt.Route.Model, "attempts.model", 256)
		truncate(&attempt.Route.Effort, "attempts.effort", 64)
		for j := range attempt.Failures {
			truncate(&attempt.Failures[j].Error, "attempts.failures.error", 256)
			truncate(&attempt.Failures[j].Code, "attempts.failures.code", 64)
		}
		for j := range attempt.Ladder {
			step := &attempt.Ladder[j]
			truncate(&step.Profile, "attempts.ladder.profile", 256)
			truncate(&step.Model, "attempts.ladder.model", 256)
			for k := range step.Skipped {
				truncate(&step.Skipped[k].Model, "attempts.ladder.skipped.model", 256)
				truncate(&step.Skipped[k].Reason, "attempts.ladder.skipped.reason", 128)
			}
		}
	}
	if detail.Trace != nil {
		trace := detail.Trace
		truncate(&trace.Judgment, "trace.judgment", 128)
		if trace.Validity != nil {
			truncate(&trace.Validity.Error, "trace.validity.error", 128)
			for i := range trace.Validity.Profiles {
				truncate(&trace.Validity.Profiles[i], "trace.validity.profiles", 256)
			}
		}
		if trace.Continuation != nil {
			truncate(&trace.Continuation.Previous, "trace.continuation.previous", 256)
		}
		if trace.Effort != nil {
			truncate(&trace.Effort.Base, "trace.effort.base", 64)
		}
		if trace.Unroutable != nil {
			for i := range trace.Unroutable.Reasons {
				reason := &trace.Unroutable.Reasons[i]
				truncate(&reason.Reason, "trace.unroutable.reasons.reason", 128)
				for j := range reason.Examples {
					truncate(&reason.Examples[j], "trace.unroutable.reasons.examples", 256)
				}
			}
		}
		for i := range trace.Ladder {
			step := &trace.Ladder[i]
			truncate(&step.Profile, "trace.ladder.profile", 256)
			truncate(&step.Model, "trace.ladder.model", 256)
			for j := range step.Skipped {
				truncate(&step.Skipped[j].Model, "trace.ladder.skipped.model", 256)
				truncate(&step.Skipped[j].Reason, "trace.ladder.skipped.reason", 128)
			}
		}
	}
}

func autoRouteUTF8Prefix(value string, limit int) string {
	value = strings.ToValidUTF8(value, "")
	if len(value) <= limit {
		return value
	}
	end := 0
	for index := range value {
		if index > limit {
			break
		}
		end = index
	}
	return value[:end]
}

// minimalAutoRouteDetail 是极端输入下的最后降级，仍保留核心路由、每次尝试状态与真实错误。
func minimalAutoRouteDetail(detail autoRouteDetail) autoRouteDetail {
	minimal := autoRouteDetail{Error: detail.Error, Truncated: detail.Truncated, LangfuseTraceURL: detail.LangfuseTraceURL}
	if minimal.Truncated == nil {
		minimal.Truncated = &autoRouteTruncation{}
	}
	minimal.Truncated.Reason = "size_limit"
	truncateAutoRouteField(&minimal.Error, "error", 512, minimal.Truncated)
	if detail.Result != nil {
		result := detail.Result
		if result.Pick != nil {
			minimal.Truncated.markField("result.pick")
		}
		if result.Decision != nil {
			minimal.Truncated.markField("result.decision")
		}
		if result.Jev != nil {
			minimal.Truncated.markField("result.jev")
		}
		minimal.Result = &autorouter.Result{
			Route: autorouter.Route{
				Profile: result.Profile,
				Model:   result.Model,
				Effort:  result.Effort,
			},
			ResolvedModel:  result.ResolvedModel,
			Source:         result.Source,
			Preference:     result.Preference,
			EffortInBody:   result.EffortInBody,
			EffortOverride: result.EffortOverride,
			AppliedEffort:  result.AppliedEffort,
			EffortAction:   result.EffortAction,
		}
		truncateAutoRouteField(&minimal.Result.Profile, "result.profile", 128, minimal.Truncated)
		truncateAutoRouteField(&minimal.Result.Model, "result.model", 128, minimal.Truncated)
		truncateAutoRouteField(&minimal.Result.Effort, "result.effort", 32, minimal.Truncated)
		truncateAutoRouteField(&minimal.Result.ResolvedModel, "result.resolved_model", 128, minimal.Truncated)
		truncateAutoRouteField(&minimal.Result.AppliedEffort, "result.applied_effort", 32, minimal.Truncated)
	}
	if len(detail.Decisions) > 0 {
		minimal.Truncated.markField("decisions")
	}
	if len(detail.Attempts) > 0 {
		keep := min(16, len(detail.Attempts))
		minimal.Truncated.recordCollection("attempts", len(detail.Attempts), keep)
		minimal.Attempts = make([]AutoRouteAttempt, 0, keep)
		for i := range keep {
			index := i
			if i == keep-1 && len(detail.Attempts) > keep {
				index = len(detail.Attempts) - 1
			}
			src := detail.Attempts[index]
			if len(src.Ladder) > 0 {
				minimal.Truncated.markField("attempts.ladder")
			}
			item := AutoRouteAttempt{
				RetryIndex:    src.RetryIndex,
				Route:         src.Route,
				ResolvedModel: src.ResolvedModel,
				Status:        src.Status,
				FailuresMore:  len(src.Failures) + src.FailuresMore,
			}
			if len(src.Failures) > 0 {
				minimal.Truncated.markField("attempts.failures")
			}
			truncateAutoRouteField(&item.Route.Profile, "attempts.profile", 128, minimal.Truncated)
			truncateAutoRouteField(&item.Route.Model, "attempts.model", 128, minimal.Truncated)
			truncateAutoRouteField(&item.Route.Effort, "attempts.effort", 32, minimal.Truncated)
			truncateAutoRouteField(&item.ResolvedModel, "attempts.resolved_model", 128, minimal.Truncated)
			minimal.Attempts = append(minimal.Attempts, item)
		}
	}
	if detail.Trace != nil {
		trace := detail.Trace
		for _, omitted := range []struct {
			path    string
			present bool
		}{
			{"trace.unroutable", trace.Unroutable != nil},
			{"trace.validity", trace.Validity != nil},
			{"trace.continuation", trace.Continuation != nil},
			{"trace.effort", trace.Effort != nil},
			{"trace.ladder", len(trace.Ladder) > 0},
		} {
			if omitted.present {
				minimal.Truncated.markField(omitted.path)
			}
		}
		minimal.Trace = &autorouter.Trace{Request: trace.Request, Judgment: trace.Judgment}
		truncateAutoRouteField(&minimal.Trace.Judgment, "trace.judgment", 64, minimal.Truncated)
	}
	return minimal
}

// encodeAutoRouteDetailEncodingError 去掉可能含非有限浮点数的部分，明确说明编码失败。
func encodeAutoRouteDetailEncodingError(detail autoRouteDetail) string {
	working := cloneAutoRouteDetail(detail)
	working.Truncated = &autoRouteTruncation{Reason: "encoding_error"}
	if working.Result != nil {
		if working.Result.Pick != nil {
			working.Truncated.markField("result.pick")
			working.Result.Pick = nil
		}
		if working.Result.Decision != nil {
			working.Truncated.markField("result.decision")
			working.Result.Decision = nil
		}
	}
	for i := range working.Attempts {
		if len(working.Attempts[i].Ladder) > 0 {
			working.Truncated.markField("attempts.ladder")
			working.Attempts[i].Ladder = nil
		}
	}
	if working.Trace != nil {
		if working.Trace.Continuation != nil {
			working.Truncated.markField("trace.continuation")
			working.Trace.Continuation = nil
		}
		if working.Trace.Effort != nil {
			working.Truncated.markField("trace.effort")
			working.Trace.Effort = nil
		}
		if len(working.Trace.Ladder) > 0 {
			working.Truncated.markField("trace.ladder")
			working.Trace.Ladder = nil
		}
	}
	truncateAutoRouteDetailStrings(&working)
	working.Truncated.Reason = "encoding_error"
	if encoded, fits, err := marshalAutoRouteDetailWithinLimit(working); err == nil && fits {
		return encoded
	}
	minimal := minimalAutoRouteDetail(working)
	minimal.Truncated.Reason = "encoding_error"
	if encoded, fits, err := marshalAutoRouteDetailWithinLimit(minimal); err == nil && fits {
		return encoded
	}
	return `{"truncated":{"reason":"encoding_error","fields":["result","trace"]}}`
}
