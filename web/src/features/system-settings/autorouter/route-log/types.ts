/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
import type { AutoRouterResponse } from '../types'

export type RouteLogOutcome = 'routed' | 'failed'

/**
 * 'all' 走管理员接口看全部留痕；'self' 走 /self 接口，服务端只返回当前用户自己的。
 */
export type RouteLogScope = 'all' | 'self'

/** One row of the routing log list; the process itself is only in the detail. */
export type RouteLogItem = {
  id: number
  created_at: number
  request_id: string
  request_params: string
  user_id: number
  token_id: number
  using_group: string
  outcome: RouteLogOutcome
  judgment: string
  source: string
  task_type: string
  model: string
  effort: string
  preference: string
  jev_latency_ms: number
}

export type RouteLogPage = {
  items: RouteLogItem[]
  total: number
  page: number
  page_size: number
}

/** The list filters as typed into the toolbar; an empty string means no filter. */
export type RouteLogFilters = {
  request_id: string
  request_params: string
  strategy: string
  experiment: string
  user_id: string
  model: string
  task_type: string
  outcome: '' | RouteLogOutcome
  judgment: string
  /** 时间范围的起止，Unix 秒的十进制字符串，两端都含；空串表示不限。 */
  start_time: string
  end_time: string
}

export type RouteDecision = {
  task_type: string
  task_type_probability: number
  task_type_probabilities?: Record<string, number>
  difficulty: number
  task_change?: number | null
  larger_model_benefit?: number | null
}

export type RouteCostSource = 'scheduler' | 'affinity' | 'expected'

export type RoutePickCandidate = {
  model: string
  score: number
  /** 用户侧混合价（美元/百万 token）。 */
  price: number
  /**
   * 首次会落到的渠道的费用倍率（几个渠道时是期望）。有它时比较的是 cost = price × 倍率
   * （平台成本，不参与计费）；没有表示没估算，按 price 比较。
   */
  cost_multiplier?: number
  cost?: number
  channel_id?: number
  channels?: number
  cost_source?: RouteCostSource
  preview?: string
  /** Historical five-minute request-share evidence; new channel-capacity logs omit it. */
  requests?: number
  /** Five-minute successful/failed outcome samples. */
  samples?: number
  cost_score?: number
  /** Amounts subtracted from this candidate's utility. */
  cost_penalty?: number
  capacity_penalty?: number
  success_penalty?: number
  /** Five-minute average time to first content and its sample count. */
  ttft_ms?: number
  ttft_samples?: number
  /** Fastest TTFT in the band divided by this model's; the penalty is (1 - score) times the latency weight. */
  ttft_score?: number
  ttft_penalty?: number
  capacity?: number
  success?: number
  utility: number
  probability?: number
  /** Legacy quality/price comparison and capacity-pricing evidence. */
  discount?: number
  capacity_premium?: number
  capacity_pressure?: number
}

/**
 * 一次比价问调度器预览的结果。answered 表示调度器回答了；其余是没拿到回答的原因：
 * not_scheduler_decided、not_configured、circuit_open、unsupported、timeout、failed、bad_response。
 */
export type RoutePreviewOutcome = {
  status: string
  /** failed 时调度器回的状态码，连不上时没有。 */
  http_status?: number
}

export type PickDimensions = {
  quality: number
  cost: number
  capacity: number
  success: number
  temperature: number
}

export type RoutePick = {
  chosen: string
  band: RoutePickCandidate[]
  quality_scale?: number
  cost_scale?: number
  capacity_penalty?: number
  success_penalty?: number
  /** Latency weight of the pick and the band's fastest measured TTFT. */
  ttft_penalty?: number
  ttft_reference_ms?: number
  /** Current four-dimensional policy; legacy quality/price logs have weight instead. */
  dimensions?: PickDimensions | null
  weight?: number
  /** Balanced only: the capability need from task difficulty that set the quality and cost weights. */
  need?: number
  /** False when no difficulty was available and the neutral need applied. */
  need_from_difficulty?: boolean
  /** 没配调度器、或这次没估算比较成本时没有。 */
  preview?: RoutePreviewOutcome
}

export type RouteEffortAction = 'keep' | 'set' | 'strip'

/** The routing outcome; the consume log keeps the same object in admin_info.auto_router. */
export type RouteResult = {
  resolved_model?: string
  profile?: string
  model?: string
  effort?: string
  source?: string
  preference?: string
  strategy_id?: string
  experiment_id?: string
  variant?: string
  fallback_from?: string
  fallback_reason?: string
  strategy_latency_ms?: number
  decision?: RouteDecision
  pick?: RoutePick
  effort_in_body?: boolean
  effort_override?: boolean
  applied_effort?: string
  effort_action?: RouteEffortAction
  jev?: { endpoint: string; latency_ms: number; error?: string }
}

export type RouteTraceRequest = {
  protocol?: string
  agent?: boolean
  human_turns: number
  session?: boolean
  text_runes: number
  previous_runes?: number
  truncated?: boolean
}

export type RouteTraceReason = {
  reason: string
  count: number
  examples?: string[]
}

export type RouteTraceValidity = {
  /** Empty for a valid decision: 'no_decision', 'no_difficulty' or 'invalid_task_type' otherwise. */
  error?: string
  /** Rankings tried, most specific first; none when the task type is unknown. */
  profiles?: string[]
}

/** Continuation keeps the previous model while it can serve the request. */
export type RouteTraceContinuation = {
  previous: string
  task_change: number
  threshold: number
  continued: boolean
  /** The previous route was a fallback, so a classified request ranked again. */
  previous_fallback?: boolean
}

/** Legacy pool pressure that forced a previous route to be compared again. */
export type RoutePreviousPressure = {
  model: string
  pressure: number
  knee: number
  reused: boolean
}

/** How an adaptive request got its policy; absent for a key with a fixed preference. */
export type RouteTraceMode = {
  /** Empty when the policy was judged; 'no_answer' when it used the balanced policy. */
  reason?: string
  /** Each preference's share of the judged probability. */
  shares?: Record<string, number>
  /** Expected position on the capability (0), balanced (1), cost (2) scale. */
  position?: number
  weight?: number
  cost_scale?: number
  weights?: PickDimensions | null
  /** Current object policies or legacy numeric cost weights. */
  tiers?: Record<string, PickDimensions | number | null | undefined>
}

export type RouteTraceEffort = {
  difficulty: number
  base: string
  benefit?: number | null
  threshold: number
  upgraded?: boolean
  floored?: boolean
}

/** One capability dimension a model cannot serve; required and supported are empty when nothing is declared. */
export type RouteShortfall = {
  dimension: string
  required?: string
  supported?: string
}

export type RouteTraceSkipped = {
  model: string
  score: number
  reason: string
  /** Capability reason only: no channel has a declaration to check. */
  undeclared?: boolean
  /** Capability reason only: the dimensions every channel falls short on. */
  shortfalls?: RouteShortfall[]
}

export type RouteTraceStep = {
  profile?: string
  models?: number
  outcome: string
  model?: string
  skipped?: RouteTraceSkipped[]
  skipped_more?: number
}

export type RouteTrace = {
  request: RouteTraceRequest
  judgment: string
  unroutable?: { reasons: RouteTraceReason[] }
  validity?: RouteTraceValidity
  mode?: RouteTraceMode
  continuation?: RouteTraceContinuation
  previous_pressure?: RoutePreviousPressure
  effort?: RouteTraceEffort
  ladder?: RouteTraceStep[]
  /** Models a recent request of the same conversation failed on, left out of this selection. */
  failed_models?: string[]
}

export type RouteLogCollectionTruncation = {
  total: number
  kept: number
  omitted_probability?: number
}

export type RouteLogTruncation = {
  collections?: Record<string, RouteLogCollectionTruncation>
  fields?: string[]
  strings?: string[]
  reason?: string
}

export type RouteAttemptStatus = 'succeeded' | 'failed'

export type RouteAttemptRoute = {
  profile?: string
  model?: string
  effort?: string
}

/** One failed upstream request of an attempt; native retries of the same model each add one. */
export type RouteAttemptFailure = {
  channel_id?: number
  status_code?: number
  code?: string
  error: string
}

export type RouteAttempt = {
  retry_index: number
  route: RouteAttemptRoute
  resolved_model?: string
  ladder?: RouteTraceStep[]
  status: RouteAttemptStatus
  failures?: RouteAttemptFailure[]
  /** Failed requests past the stored ones, only counted. */
  failures_more?: number
}

export type RouteDecisionItem = {
  model: string
  effort_mode?: string
  effort?: string
  score?: number | null
  reason?: string
}

export type RouteShadowSummary = {
  strategy_id: string
  model?: string
  effort_mode?: string
  effort?: string
  task_type?: string
  abstained?: boolean
  agreed_with_live: boolean
  latency_ms: number
  error?: string
  strategy_trace?: unknown
}

/** What the log stores about the process; every part can be absent. */
export type RouteLogDetail = {
  result?: RouteResult
  trace?: RouteTrace
  decisions?: RouteDecisionItem[]
  attempts?: RouteAttempt[]
  strategy_trace?: unknown
  shadow?: RouteShadowSummary
  shadows?: RouteShadowSummary[]
  langfuse_trace_url?: string
  error?: string
  truncated?: RouteLogTruncation
}

export type RouteLog = RouteLogItem & { detail: RouteLogDetail | null }

export type RouteLogResponse<TData> = AutoRouterResponse<TData>
