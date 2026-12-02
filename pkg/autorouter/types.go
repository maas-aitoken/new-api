package autorouter

import "slices"

// AutoModel 是客户端声明交由网关智能选路的模型名。
const AutoModel = "auto"

// 偏好档位常量，令牌与平台默认偏好仅接受这三档。
const (
	PreferenceCapability = "capability"
	PreferenceBalanced   = "balanced"
	PreferenceCost       = "cost"
)

var Preferences = []string{PreferenceCapability, PreferenceBalanced, PreferenceCost}

// effortLadder 按思考强度由低到高排列。
var effortLadder = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}

// Efforts 返回推理档位阶梯副本。
func Efforts() []string { return slices.Clone(effortLadder) }

// ModelAvailable 判断基础模型名本身或其任一推理后缀变体是否可用。
func ModelAvailable(model string, available func(model string) bool) bool {
	_, ok := ResolveVariant(model, "", available)
	return ok
}

// ResolveVariant 解析基础模型在期望推理档位下实际可用的渠道模型名：
// 优先精确后缀变体，其次裸模型名，最后取最近的可用档位（等距时偏向更高档位）。
func ResolveVariant(model, effort string, available func(model string) bool) (string, bool) {
	if model == "" {
		return "", false
	}
	if effort != "" && available(model+"-"+effort) {
		return model + "-" + effort, true
	}
	if available(model) {
		return model, true
	}
	start := slices.Index(effortLadder, effort)
	if start < 0 {
		start = slices.Index(effortLadder, "medium")
		if available(model + "-medium") {
			return model + "-medium", true
		}
	}
	for distance := 1; distance < len(effortLadder); distance++ {
		for _, rank := range []int{start + distance, start - distance} {
			if rank >= 0 && rank < len(effortLadder) && available(model+"-"+effortLadder[rank]) {
				return model + "-" + effortLadder[rank], true
			}
		}
	}
	return "", false
}

// 路由来源标识（用于选路日志列与历史记录兼容）。
const (
	SourceJev     = "jev"
	SourceCache   = "cache"
	SourceInherit = "inherit"
	SourceDefault = "default"
	SourceRemote  = "remote"
)

// 渠道倍率与落点来源标识。
const (
	CostSourceScheduler = "scheduler"
	CostSourceAffinity  = "affinity"
	CostSourceExpected  = "expected"
)

// Cost 表示候选模型在网关侧（含调度器只读预览）估算出的渠道落点与比较成本。
type Cost struct {
	Price         float64
	Multiplier    float64
	ChannelID     int
	Channels      int
	Source        string
	Excluded      bool
	Reason        string
	Preview       string
	Capacity      float64
	CapacityKnown bool
}

// PreviewOutcome 记录一次向调度器请求只读预览的结果状态。
type PreviewOutcome struct {
	Status     string `json:"status"`
	HTTPStatus int    `json:"http_status,omitempty"`
}

// Route 记录选中的基础模型、画像与期望思考档位。
type Route struct {
	Profile string `json:"profile,omitempty"`
	Model   string `json:"model"`
	Effort  string `json:"effort"`
}

// Decision 保留任务分类摘要字段以兼容选路日志序列化与历史日志展示。
type Decision struct {
	TaskType              string             `json:"task_type"`
	TaskTypeConfidence    *float64           `json:"task_type_confidence,omitempty"`
	TaskTypeProbability   float64            `json:"task_type_probability"`
	TaskTypeProbabilities map[string]float64 `json:"task_type_probabilities,omitempty"`
	Difficulty            int                `json:"difficulty"`
	DifficultyScore       *float64           `json:"difficulty_score,omitempty"`
	TaskChange            *float64           `json:"task_change"`
	LargerModelBenefit    *float64           `json:"larger_model_benefit"`
}

// Classified 判断该决策是否携带明确的任务类型画像。
func (d *Decision) Classified() bool {
	return d != nil && d.TaskType != "" && d.TaskType != "unknown"
}

// DimensionWeights 保留选路日志 detail.result.pick.dimensions 的序列化结构。
type DimensionWeights struct {
	Quality     float64 `json:"quality"`
	Cost        float64 `json:"cost"`
	Capacity    float64 `json:"capacity"`
	Success     float64 `json:"success"`
	Temperature float64 `json:"temperature"`
}

// Candidate 保留选路日志比较表行结构。
type Candidate struct {
	Model           string  `json:"model"`
	Score           float64 `json:"score"`
	Price           float64 `json:"price"`
	CostMultiplier  float64 `json:"cost_multiplier,omitempty"`
	Cost            float64 `json:"cost,omitempty"`
	ChannelID       int     `json:"channel_id,omitempty"`
	Channels        int     `json:"channels,omitempty"`
	CostSource      string  `json:"cost_source,omitempty"`
	Preview         string  `json:"preview,omitempty"`
	CostPenalty     float64 `json:"cost_penalty"`
	CapacityPenalty float64 `json:"capacity_penalty,omitempty"`
	SuccessPenalty  float64 `json:"success_penalty,omitempty"`
	Capacity        float64 `json:"capacity"`
	Success         float64 `json:"success"`
	Samples         int64   `json:"samples"`
	Utility         float64 `json:"utility"`
	Probability     float64 `json:"probability,omitempty"`
}

// Pick 保留选路日志候选对比摘要结构。
type Pick struct {
	Chosen             string           `json:"chosen"`
	Band               []Candidate      `json:"band"`
	Dimensions         DimensionWeights `json:"dimensions"`
	QualityScale       float64          `json:"quality_scale"`
	CostScale          float64          `json:"cost_scale"`
	CapacityPenalty    float64          `json:"capacity_penalty"`
	SuccessPenalty     float64          `json:"success_penalty"`
	Preview            *PreviewOutcome  `json:"preview,omitempty"`
	Need               *float64         `json:"need,omitempty"`
	NeedFromDifficulty bool             `json:"need_from_difficulty,omitempty"`
}

// JevCall 保留历史选路日志中的 jev 耗时字段结构。
type JevCall struct {
	Endpoint  string `json:"endpoint"`
	LatencyMs int64  `json:"latency_ms"`
	Error     string `json:"error,omitempty"`
	Response  []byte `json:"-"`
}

// Result 是网关单次 Auto 选路的最终落地结果与日志摘要。
type Result struct {
	ResolvedModel string `json:"resolved_model"`
	Route
	Source            string       `json:"source"`
	Decision          *Decision    `json:"decision,omitempty"`
	Preference        string       `json:"preference,omitempty"`
	StrategyID        string       `json:"strategy_id,omitempty"`
	ExperimentID      string       `json:"experiment_id,omitempty"`
	Variant           string       `json:"variant,omitempty"`
	FallbackFrom      string       `json:"fallback_from,omitempty"`
	FallbackReason    string       `json:"fallback_reason,omitempty"`
	StrategyLatencyMs int64        `json:"strategy_latency_ms,omitempty"`
	EffortInBody      bool         `json:"effort_in_body,omitempty"`
	EffortOverride    bool         `json:"effort_override,omitempty"`
	Pick              *Pick        `json:"pick,omitempty"`
	AppliedEffort     string       `json:"applied_effort,omitempty"`
	EffortAction      EffortAction `json:"effort_action,omitempty"`
	Jev               *JevCall     `json:"jev,omitempty"`
	Trace             *Trace       `json:"-"`
}
