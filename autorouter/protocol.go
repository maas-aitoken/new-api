package autorouter

import (
	"encoding/json"
	"slices"
)

const (
	// RouteProtocolVersion 是网关与外部 Auto 策略交互的请求/响应契约版本。
	RouteProtocolVersion = "v2.2"

	// MaxSessionMemoBytes 限制外部策略委托网关在会话缓存中代存的自定义状态体积，
	// 防止恶意或异常响应撑爆 Redis / 内存缓存。
	MaxSessionMemoBytes = 2048

	// MaxFeedbackMetaBytes 限制策略随反馈意图附带的诊断元数据体积。
	MaxFeedbackMetaBytes = 2048
)

// EffortMode 表达策略对请求推理强度的处置意图，协议无关。
const (
	EffortModeSet        = "set"         // 写入策略指定的 Effort（网关按模型可用渠道自动收敛）
	EffortModeKeepClient = "keep_client" // 原样保留客户端传入的推理参数
	EffortModeStrip      = "strip"       // 移除推理参数
)

var validEffortModes = []string{EffortModeSet, EffortModeKeepClient, EffortModeStrip}

// ValidEffortMode 校验策略返回的推理处置模式是否合法。
func ValidEffortMode(mode string) bool {
	return slices.Contains(validEffortModes, mode)
}

// RouteRequest 是网关喂给外部 Auto 策略（POST /v1/route）的标准输入。
// 慢变目录信息（单价、渠道倍率、模型能力上限、近 1h 性能指标等）在 GET /api/autorouter/catalog，
// 此处只保留随单次请求变化的指令、过门控候选集合与会话账本。
type RouteRequest struct {
	Version string `json:"version"`
	// RequestID 与网关 auto_route_logs、relay_attempts 的 request_id 同源，选路留痕靠它和网关对上。
	RequestID      string               `json:"request_id,omitempty"`
	Experiment     ExperimentContext    `json:"experiment"`
	Caller         CallerContext        `json:"caller"`
	Instruction    InstructionPayload   `json:"instruction"`
	TurnSignals    TurnSignals          `json:"turn_signals"`
	SessionContext *SessionContext      `json:"session_context,omitempty"`
	Candidates     []CandidateRouteInfo `json:"candidates"`
}

// ExperimentContext 说明本次调用的超时预算。
type ExperimentContext struct {
	TimeoutBudgetMs int `json:"timeout_budget_ms,omitempty"`
}

// CallerContext 汇总调用方令牌、分组倍率与选路偏好。
type CallerContext struct {
	TokenID             int     `json:"token_id"`
	EffectiveGroupRatio float64 `json:"effective_group_ratio"`
	AutoPreference      string  `json:"auto_preference"`
	FeedbackEligible    bool    `json:"feedback_eligible,omitempty"`
}

// InstructionPayload 是剥离客户端系统注入标签后的干净人类指令。
type InstructionPayload struct {
	Text         string `json:"text"`
	Previous     string `json:"previous,omitempty"`
	SessionID    string `json:"session_id,omitempty"`
	IsCompaction bool   `json:"is_compaction,omitempty"`
}

// TurnSignals 是单靠消息正文难以直接获知的本轮特征。
type TurnSignals struct {
	EstimatedInputTokensByFamily map[string]int64 `json:"estimated_input_tokens_by_family,omitempty"`
}

// SessionContext 是按 strategy_id 隔离的会话账本：上一轮的路由与策略代存的 Memo。
type SessionContext struct {
	LastTurn     *LastTurnLedger `json:"last_turn,omitempty"`
	StrategyMemo json.RawMessage `json:"strategy_memo,omitempty"`
}

// LastTurnLedger 记录本会话上一轮实际落地的路由。
type LastTurnLedger struct {
	Model            string   `json:"model"`
	Effort           string   `json:"effort,omitempty"`
	EffortMode       string   `json:"effort_mode,omitempty"`
	TaskType         string   `json:"task_type,omitempty"`
	Classified       bool     `json:"classified,omitempty"`
	UserRating       int      `json:"user_rating,omitempty"`
	UserFeedbackTags []string `json:"user_feedback_tags,omitempty"`
}

// CandidateRouteInfo 是单个通过令牌白名单、分组、定价与能力门控硬约束后的可行候选模型。
type CandidateRouteInfo struct {
	Model                 string   `json:"model"`
	AllowsClientReasoning bool     `json:"allows_client_reasoning"`
	AllowedChannelIDs     []int    `json:"allowed_channel_ids"`
	PreselectedChannelID  int      `json:"preselected_channel_id,omitempty"`
	ChannelSource         string   `json:"channel_source,omitempty"`
	GroupRatioOverride    *float64 `json:"group_ratio_override,omitempty"`
}

// RouteResponse 是任意 Auto 策略返回给网关宿主的决策结果。
type RouteResponse struct {
	Abstain       bool           `json:"abstain,omitempty"`
	AbstainReason string         `json:"abstain_reason,omitempty"`
	Decisions     []DecisionItem `json:"decisions,omitempty"`
	TaskType      string         `json:"task_type,omitempty"`
	// Reusable 表示这组决策可在同一条人类指令的后续请求里复用：网关记下它，
	// 指令与上一条指令都不变时直接落地，不再调用策略。
	Reusable    bool                    `json:"reusable,omitempty"`
	SessionMemo json.RawMessage         `json:"session_memo,omitempty"`
	Trace       json.RawMessage         `json:"trace,omitempty"`
	Feedback    *RouteFeedbackDirective `json:"feedback,omitempty"`
}

// RouteFeedbackDirective 是策略提出的反馈链接注入意图；网关按 Key 开关与终态护栏把关后执行。
type RouteFeedbackDirective struct {
	Request bool            `json:"request"`
	Meta    json.RawMessage `json:"meta,omitempty"`
}

// FeedbackWebhookPayload 是用户确认提交评价后网关异步推往 POST /v1/feedback 的回流载荷。
type FeedbackWebhookPayload struct {
	Version         string          `json:"version"`
	RouteRequestID  string          `json:"route_request_id"`
	AnswerRequestID string          `json:"answer_request_id"`
	StrategyID      string          `json:"strategy_id"`
	ExperimentID    string          `json:"experiment_id,omitempty"`
	Variant         string          `json:"variant,omitempty"`
	TokenID         int             `json:"token_id"`
	SessionID       string          `json:"session_id,omitempty"`
	Model           string          `json:"model"`
	Effort          string          `json:"effort,omitempty"`
	TaskType        string          `json:"task_type,omitempty"`
	Preference      string          `json:"preference,omitempty"`
	Rating          int             `json:"rating"`
	Tags            []string        `json:"tags,omitempty"`
	Comment         string          `json:"comment,omitempty"`
	Meta            json.RawMessage `json:"meta,omitempty"`
	SubmittedAt     int64           `json:"submitted_at"`
}

// DecisionItem 是有序备选队列中的单个 (模型, 思考强度) 决策。
type DecisionItem struct {
	Model      string   `json:"model"`
	EffortMode string   `json:"effort_mode"`
	Effort     string   `json:"effort,omitempty"`
	Score      *float64 `json:"score,omitempty"`
	Reason     string   `json:"reason,omitempty"`
}

// CatalogSnapshot 是 GET /api/autorouter/catalog 导出的慢变与准实时聚合目录。
// 绝不包含任何渠道密钥、BaseURL 或内部敏感配置。
type CatalogSnapshot struct {
	Version     string                  `json:"version"`
	GeneratedAt int64                   `json:"generated_at"`
	GroupRatios map[string]float64      `json:"group_ratios"`
	Models      map[string]CatalogModel `json:"models"`
}

// CatalogPriceKind 表示模型在目录中的计费形态。
const (
	CatalogPricePerToken   = "per_token"
	CatalogPricePerRequest = "per_request"
	CatalogPriceTiered     = "tiered"
)

// CatalogPriceTier 是阶梯计费模型在代表性输入长度切点上的单价采样（美元/百万 token）。
type CatalogPriceTier struct {
	MaxInputTokens     int64   `json:"max_input_tokens,omitempty"` // 0 表示无上限封顶档
	InputPricePerM     float64 `json:"input_price_per_mtok"`
	OutputPricePerM    float64 `json:"output_price_per_mtok"`
	CacheReadPricePerM float64 `json:"cache_read_price_per_mtok"`
}

// CatalogModelPricing 描述不含分组倍率与渠道倍率的基础美元价格。
type CatalogModelPricing struct {
	Kind                string             `json:"kind"`
	InputPricePerM      float64            `json:"input_price_per_mtok,omitempty"`
	OutputPricePerM     float64            `json:"output_price_per_mtok,omitempty"`
	CacheReadPricePerM  float64            `json:"cache_read_price_per_mtok,omitempty"`
	CacheWritePricePerM float64            `json:"cache_write_price_per_mtok,omitempty"`
	PerRequestPriceUSD  float64            `json:"per_request_price_usd,omitempty"`
	Tiers               []CatalogPriceTier `json:"tiers,omitempty"`
}

// CatalogChannel 描述服务该模型的一个启用渠道的非敏感路由与容量元数据。
type CatalogChannel struct {
	ChannelID      int      `json:"channel_id"`
	Groups         []string `json:"groups,omitempty"`
	Priority       int64    `json:"priority"`
	Weight         int      `json:"weight"`
	CostMultiplier float64  `json:"cost_multiplier"`
	Efforts        []string `json:"efforts,omitempty"`
	CapacityScore  float64  `json:"capacity_score"`
	CapacityKnown  bool     `json:"capacity_known,omitempty"`
}

// CatalogPerfSummary 是近 1 小时实时性能聚合指标。
type CatalogPerfSummary struct {
	AvgTtftMs    int64   `json:"avg_ttft_ms"`
	AvgLatencyMs int64   `json:"avg_latency_ms"`
	AvgTps       float64 `json:"avg_tps"`
	SuccessRate  float64 `json:"success_rate"`
}

// CatalogModel 汇总一个基础模型的分词家族、定价、容量上限、渠道分布与运行时指标。
type CatalogModel struct {
	TokenizerFamily string               `json:"tokenizer_family"`
	MaxInputTokens  *int64               `json:"max_input_tokens,omitempty"`
	MaxOutputTokens *int64               `json:"max_output_tokens,omitempty"`
	DeclaredEfforts []string             `json:"declared_efforts,omitempty"`
	Pricing         CatalogModelPricing  `json:"pricing"`
	Channels        []CatalogChannel     `json:"channels,omitempty"`
	Perf1h          *CatalogPerfSummary  `json:"perf_1h,omitempty"`
	Metrics10m      *CatalogModelMetrics `json:"metrics_10m,omitempty"`
	Metrics30m      *CatalogModelMetrics `json:"metrics_30m,omitempty"`
}

// Protocol 是入站请求的对话协议标识。
type Protocol string

const (
	ProtocolChat      Protocol = "chat"
	ProtocolResponses Protocol = "responses"
	ProtocolAnthropic Protocol = "anthropic"
)

// CatalogModelMetrics 是模型在一个可用性窗口内的成功率与平均首 token 延迟，与网关数据看板的
// 模型可用性表同源。SuccessRate 是百分比（0–100），Samples 是计入成功率的模型侧尝试数；
// AvgTtftMs 是记到 TTFT 的尝试的平均值，TtftSamples 是这类尝试数。
type CatalogModelMetrics struct {
	SuccessRate float64 `json:"success_rate"`
	Samples     int64   `json:"samples"`
	AvgTtftMs   int64   `json:"avg_ttft_ms,omitempty"`
	TtftSamples int64   `json:"ttft_samples,omitempty"`
}
