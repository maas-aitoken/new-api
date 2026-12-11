package autorouter

import (
	"encoding/json"
	"slices"
)

const (
	// RouteProtocolVersion 是网关与外部 Auto 策略交互的请求/响应契约版本。
	RouteProtocolVersion = "v2.1"

	// MaxSessionMemoBytes 限制外部策略委托网关在会话缓存中代存的自定义状态体积，
	// 防止恶意或异常响应撑爆 Redis / 内存缓存。
	MaxSessionMemoBytes = 2048
)

// 运行态：正式选路或旁路影子对比。
const (
	RunModeLive   = "live"
	RunModeShadow = "shadow"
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

// 消息透传裁剪模式。
const (
	MessagesModeNone          = "none"
	MessagesModeWindow        = "window"
	MessagesModeFullSanitized = "full_sanitized"
)

// 会话串联键来源。
const (
	SessionSourceClientMetadata = "client_metadata"
	SessionSourcePromptCacheKey = "prompt_cache_key"
	SessionSourceAffinityHeader = "affinity_header"
	SessionSourcePrefixChain    = "prefix_chain"
	SessionSourceInstruction    = "instruction_chain"
)

// RouteRequest 是宿主整流层喂给任意 Auto 策略（进程内或远程 HTTP POST /v1/route）的标准输入。
// 慢变目录信息（单价、渠道倍率、模型能力上限、近 1h 性能指标等）已剥离到 GET /api/autorouter/catalog，
// 此处只保留随单次请求实时变化的特征、过门控候选集合与会话账本。
type RouteRequest struct {
	Version        string               `json:"version"`
	RequestID      string               `json:"request_id"`
	Experiment     ExperimentContext    `json:"experiment"`
	Caller         CallerContext        `json:"caller"`
	Instruction    InstructionPayload   `json:"instruction"`
	TurnSignals    TurnSignals          `json:"turn_signals"`
	Needs          NeedsSummary         `json:"needs"`
	SessionContext *SessionContext      `json:"session_context,omitempty"`
	Messages       []SanitizedMessage   `json:"messages,omitempty"`
	Candidates     []CandidateRouteInfo `json:"candidates"`
	RetryState     *RetryState          `json:"retry_state,omitempty"`
}

// ExperimentContext 说明本次调用所处的实验分桶与超时预算。
type ExperimentContext struct {
	RunMode         string `json:"run_mode"`
	StrategyID      string `json:"strategy_id"`
	ExperimentID    string `json:"experiment_id,omitempty"`
	Variant         string `json:"variant,omitempty"`
	TimeoutBudgetMs int    `json:"timeout_budget_ms,omitempty"`
}

// CallerContext 汇总调用方令牌、分组倍率与入站请求级采样约束。
type CallerContext struct {
	Protocol              Protocol `json:"protocol"`
	UserID                int      `json:"user_id"`
	TokenID               int      `json:"token_id"`
	UsingGroup            string   `json:"using_group"`
	EffectiveGroupRatio   float64  `json:"effective_group_ratio"`
	AutoPreference        string   `json:"auto_preference"`
	ChannelRoutingMode    string   `json:"channel_routing_mode,omitempty"`
	IsStream              bool     `json:"is_stream"`
	ClientMaxOutputTokens *int64   `json:"client_max_output_tokens,omitempty"`
	ClientTemperature     *float64 `json:"client_temperature,omitempty"`
}

// InstructionPayload 是剥离客户端系统注入标签后的干净人类指令。
type InstructionPayload struct {
	Text             string `json:"text"`
	Previous         string `json:"previous,omitempty"`
	SessionID        string `json:"session_id,omitempty"`
	SessionKeySource string `json:"session_key_source,omitempty"`
	HumanTurns       int    `json:"human_turns"`
	IsAgent          bool   `json:"is_agent,omitempty"`
	IsCompaction     bool   `json:"is_compaction,omitempty"`
}

// TurnSignals 表达单靠消息正文难以直接获知的跨轮前缀重合度与当前步态。
type TurnSignals struct {
	IsToolResultTurn             bool             `json:"is_tool_result_turn"`
	HasSignedThinkingBlocks      bool             `json:"has_signed_thinking_blocks,omitempty"`
	ClientCacheControl           bool             `json:"client_cache_control,omitempty"`
	SystemUnchanged              *bool            `json:"system_unchanged,omitempty"`
	ToolsUnchanged               *bool            `json:"tools_unchanged,omitempty"`
	MatchedPrefixBytes           int              `json:"matched_prefix_bytes,omitempty"`
	TotalPromptBytes             int              `json:"total_prompt_bytes"`
	EstimatedInputTokensByFamily map[string]int64 `json:"estimated_input_tokens_by_family,omitempty"`
}

// NeedsSummary 汇总能力门控从请求体解析出的模态与工具诉求。
type NeedsSummary struct {
	InputModalities       []string       `json:"input_modalities,omitempty"`
	MediaCounts           map[string]int `json:"media_counts,omitempty"`
	HasTools              bool           `json:"has_tools"`
	ToolsCount            int            `json:"tools_count,omitempty"`
	ToolChoiceMode        string         `json:"tool_choice_mode,omitempty"`
	JSONMode              bool           `json:"json_mode,omitempty"`
	JSONSchema            bool           `json:"json_schema,omitempty"`
	ClientReasoningEffort string         `json:"client_reasoning_effort,omitempty"`
}

// SessionContext 保存按 strategy_id 隔离的多轮会话执行轨迹与上一轮真实结算账本。
type SessionContext struct {
	TurnCount               int             `json:"turn_count"`
	SameInstructionStep     int             `json:"same_instruction_step"`
	ConsecutiveTurnsOnModel int             `json:"consecutive_turns_on_model"`
	ModelSwitchCount        int             `json:"model_switch_count"`
	CumulativeCostUSD       float64         `json:"cumulative_cost_usd"`
	LastTurn                *LastTurnLedger `json:"last_turn,omitempty"`
	StrategyMemo            json.RawMessage `json:"strategy_memo,omitempty"`
}

// LastTurnLedger 记录本会话上一轮在网关结算完成后的真实用量、KV-Cache 命中与延迟表现。
type LastTurnLedger struct {
	RequestID           string  `json:"request_id"`
	CompletedAtMs       int64   `json:"completed_at_ms"`
	ElapsedMs           int64   `json:"elapsed_ms"`
	Model               string  `json:"model"`
	ResolvedModel       string  `json:"resolved_model,omitempty"`
	Effort              string  `json:"effort,omitempty"`
	EffortMode          string  `json:"effort_mode,omitempty"`
	ChannelID           int     `json:"channel_id,omitempty"`
	TaskType            string  `json:"task_type,omitempty"`
	Classified          bool    `json:"classified,omitempty"`
	InputTokens         int     `json:"input_tokens"`
	CachedTokens        int     `json:"cached_tokens"`
	CacheCreationTokens int     `json:"cache_creation_tokens,omitempty"`
	OutputTokens        int     `json:"output_tokens"`
	ReasoningTokens     int     `json:"reasoning_tokens,omitempty"`
	ActualCostUSD       float64 `json:"actual_cost_usd"`
	TtftMs              int64   `json:"ttft_ms,omitempty"`
	TotalLatencyMs      int64   `json:"total_latency_ms,omitempty"`
	Tps                 float64 `json:"tps,omitempty"`
	FinishReason        string  `json:"finish_reason,omitempty"`
	RetryCount          int     `json:"retry_count,omitempty"`
}

// CandidateRouteInfo 是单个通过令牌白名单、分组、定价与能力门控硬约束后的可行候选模型。
type CandidateRouteInfo struct {
	Model                 string   `json:"model"`
	AllowedEfforts        []string `json:"allowed_efforts,omitempty"`
	AllowsClientReasoning bool     `json:"allows_client_reasoning"`
	AllowedChannelIDs     []int    `json:"allowed_channel_ids"`
	PreselectedChannelID  int      `json:"preselected_channel_id,omitempty"`
	AffinityChannelID     int      `json:"affinity_channel_id,omitempty"`
	ChannelSource         string   `json:"channel_source,omitempty"`
	HotCacheReachable     bool     `json:"hot_cache_reachable,omitempty"`
	GroupRatioOverride    *float64 `json:"group_ratio_override,omitempty"`
}

// RetryState 在开启重试重算（reroute_on_retry=true）且上游尝试失败后传给策略。
// 已失败的模型宿主已从本次 Candidates 列表中剔除。
type RetryState struct {
	AttemptIndex   int             `json:"attempt_index"`
	FailedAttempts []FailedAttempt `json:"failed_attempts"`
}

// FailedAttempt 描述本请求内前序失败尝试的真实原因与耗时。
type FailedAttempt struct {
	Model          string `json:"model"`
	ResolvedModel  string `json:"resolved_model,omitempty"`
	Effort         string `json:"effort,omitempty"`
	ChannelID      int    `json:"channel_id,omitempty"`
	HTTPStatus     int    `json:"http_status,omitempty"`
	ErrorCode      string `json:"error_code,omitempty"`
	IsRefusal      bool   `json:"is_refusal,omitempty"`
	SentFirstToken bool   `json:"sent_first_token,omitempty"`
	LatencyMs      int64  `json:"latency_ms,omitempty"`
}

// RouteResponse 是任意 Auto 策略返回给网关宿主的决策结果。
type RouteResponse struct {
	Abstain       bool            `json:"abstain,omitempty"`
	AbstainReason string          `json:"abstain_reason,omitempty"`
	Decisions     []DecisionItem  `json:"decisions,omitempty"`
	TaskType      string          `json:"task_type,omitempty"`
	SessionMemo   json.RawMessage `json:"session_memo,omitempty"`
	Trace         json.RawMessage `json:"trace,omitempty"`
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

// Protocol 是入站请求的对话协议标识。
type Protocol string

const (
	ProtocolChat      Protocol = "chat"
	ProtocolResponses Protocol = "responses"
	ProtocolAnthropic Protocol = "anthropic"
)

// SanitizedMessage 是剥离内联大体积媒体（base64 图片/音频/文件）后的轻量对话消息。
// Role 取值包括 system / developer / user / assistant / tool / omitted（窗口裁剪占位）。
type SanitizedMessage struct {
	Role         string          `json:"role"`
	Parts        []SanitizedPart `json:"parts,omitempty"`
	OmittedCount int             `json:"omitted_count,omitempty"`
}

// SanitizedPart 表示消息中的一个轻量内容块。
type SanitizedPart struct {
	Type        string `json:"type"` // "text" | "tool_use" | "tool_result" | "thinking" | "media_ref"
	Text        string `json:"text,omitempty"`
	ToolName    string `json:"tool_name,omitempty"`
	MediaKind   string `json:"media_kind,omitempty"` // "image" | "audio" | "video" | "file"
	Mime        string `json:"mime,omitempty"`
	ApproxBytes int    `json:"approx_bytes,omitempty"`
	Signed      bool   `json:"signed,omitempty"`
}

// MetricSample 是模型近 5 分钟的成败与 TTFT 聚合快照。
type MetricSample struct {
	Successes int64 `json:"successes"`
	Failures  int64 `json:"failures"`
	TtftSumMs int64 `json:"ttft_sum_ms,omitempty"`
	TtftCount int64 `json:"ttft_count,omitempty"`
}

// CatalogModel 汇总一个基础模型的分词家族、定价、容量上限、渠道分布与运行时指标。
type CatalogModel struct {
	TokenizerFamily string              `json:"tokenizer_family"`
	MaxInputTokens  *int64              `json:"max_input_tokens,omitempty"`
	MaxOutputTokens *int64              `json:"max_output_tokens,omitempty"`
	DeclaredEfforts []string            `json:"declared_efforts,omitempty"`
	Pricing         CatalogModelPricing `json:"pricing"`
	Channels        []CatalogChannel    `json:"channels,omitempty"`
	Perf1h          *CatalogPerfSummary `json:"perf_1h,omitempty"`
	Metrics5m       MetricSample        `json:"metrics_5m"`
}
