package service

import (
	"cmp"
	"slices"
	"strings"

	"github.com/QuantumNous/new-api/pkg/autorouter"
)

// 内置兜底策略在决策的 Reason 里标明这一项从哪来，选路日志据此区分"沿用上一轮"和"按价格排序"。
const (
	builtinReasonPreviousTurn = "previous_turn"
	builtinReasonPriceOrder   = "price_order"
)

// routeBuiltinStrategy 是网关内置的兜底策略，规则刻意保持最小干预：
//   - 会话上一轮的模型仍在候选里，就原样沿用上一轮的模型和推理处置（上一轮的档位已不可用时改用最高档）；
//   - 其余候选按混合单价排序：能力优先从贵到便宜，其它偏好从便宜到贵，按次计价的排在最后，
//     每个模型锁定它允许的最高推理档位。
//
// 决策条数不超过 maxDecisions（首选加最多可用的重试次数），超出部分重试也用不到。
func routeBuiltinStrategy(req *autorouter.RouteRequest, price func(string) (float64, bool), maxDecisions int) autorouter.RouteResponse {
	rest := slices.Clone(req.Candidates)
	decisions := make([]autorouter.DecisionItem, 0, min(len(rest), max(maxDecisions, 1)))

	if req.SessionContext != nil && req.SessionContext.LastTurn != nil {
		previous := req.SessionContext.LastTurn
		if i := slices.IndexFunc(rest, func(cand autorouter.CandidateRouteInfo) bool { return cand.Model == previous.Model }); i >= 0 {
			cand := rest[i]
			rest = slices.Delete(rest, i, i+1)
			keepsPrevious := false
			switch previous.EffortMode {
			case autorouter.EffortModeSet:
				keepsPrevious = previous.Effort != "" && slices.Contains(cand.AllowedEfforts, previous.Effort)
			case autorouter.EffortModeKeepClient:
				keepsPrevious = cand.AllowsClientReasoning
			case autorouter.EffortModeStrip:
				keepsPrevious = true
			}
			if keepsPrevious {
				decisions = append(decisions, autorouter.DecisionItem{
					Model:      cand.Model,
					EffortMode: previous.EffortMode,
					Effort:     previous.Effort,
					Reason:     builtinReasonPreviousTurn,
				})
			} else {
				decisions = append(decisions, builtinMaxEffortDecision(cand, builtinReasonPreviousTurn))
			}
		}
	}

	type pricedCandidate struct {
		info   autorouter.CandidateRouteInfo
		price  float64
		priced bool
	}
	ranked := make([]pricedCandidate, 0, len(rest))
	for _, cand := range rest {
		item := pricedCandidate{info: cand}
		if price != nil {
			item.price, item.priced = price(cand.Model)
		}
		ranked = append(ranked, item)
	}
	capabilityFirst := req.Caller.AutoPreference == autorouter.PreferenceCapability
	slices.SortStableFunc(ranked, func(a, b pricedCandidate) int {
		if a.priced != b.priced {
			if a.priced {
				return -1
			}
			return 1
		}
		if order := cmp.Compare(a.price, b.price); order != 0 {
			if capabilityFirst {
				return -order
			}
			return order
		}
		return strings.Compare(a.info.Model, b.info.Model)
	})
	for _, item := range ranked {
		if len(decisions) >= max(maxDecisions, 1) {
			break
		}
		decisions = append(decisions, builtinMaxEffortDecision(item.info, builtinReasonPriceOrder))
	}
	return autorouter.RouteResponse{Decisions: decisions}
}

// builtinMaxEffortDecision 给候选模型锁定它允许的最高推理档位；模型没有可写的档位时，
// 客户端的推理字段能用就原样保留，不能用就去掉。
func builtinMaxEffortDecision(cand autorouter.CandidateRouteInfo, reason string) autorouter.DecisionItem {
	decision := autorouter.DecisionItem{Model: cand.Model, Reason: reason}
	switch {
	case len(cand.AllowedEfforts) > 0:
		// 网关按档位阶梯顺序生成 allowed_efforts，最后一档就是最高档。
		decision.EffortMode = autorouter.EffortModeSet
		decision.Effort = cand.AllowedEfforts[len(cand.AllowedEfforts)-1]
	case cand.AllowsClientReasoning:
		decision.EffortMode = autorouter.EffortModeKeepClient
	default:
		decision.EffortMode = autorouter.EffortModeStrip
	}
	return decision
}
