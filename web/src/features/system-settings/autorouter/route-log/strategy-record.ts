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
import type {
  RouteDecision,
  RouteLogDetail,
  RoutePick,
  RouteTrace,
} from './types'

/** autorouterd 写进策略 trace 的完整选路记录的 schema。 */
export const AUTOROUTERD_TRACE_SCHEMA = 'autorouterd.trace/v1'

/** autorouterd 的选路记录：判断、有效性、任务变化、模型选择和推理强度与内置算法同构。 */
export type AutorouterdRecord = {
  schema: typeof AUTOROUTERD_TRACE_SCHEMA
  request_id?: string
  build: string
  config: string
  catalog_version: string
  ranking?: string
  /** autorouterd 自己算这次选路用的时间，不含网络往返。 */
  elapsed_ms: number
  judgment: string
  source: string
  jev_latency_ms: number
  jev?: { model?: string; server_ms?: number; error?: string }
  decision?: RouteDecision
  trace: RouteTrace
  /** band 只留效用最高的几行和 Top-K 成员。 */
  pick?: RoutePick
  route: {
    profile?: string
    model: string
    effort?: string
    effort_mode: string
    fallback?: string
  }
}

const isObject = (value: unknown): value is object =>
  Boolean(value) && typeof value === 'object'

/** strategy_trace 是外部策略原样返回的 JSON，结构不对时按普通诊断 JSON 处理。 */
export function autorouterdRecord(value: unknown): AutorouterdRecord | null {
  if (!isObject(value)) return null
  const record = value as Partial<AutorouterdRecord>
  return record.schema === AUTOROUTERD_TRACE_SCHEMA &&
    isObject(record.trace) &&
    isObject(record.route)
    ? (record as AutorouterdRecord)
    : null
}

/**
 * 把 autorouterd 的选路记录并进网关的选路详情，交给内置算法的步骤展示。请求特征以网关为准，
 * 它看得到协议和对话轮数；送给 jev 前的截断只有 autorouterd 知道。
 */
export function withAutorouterdRecord(detail: RouteLogDetail): RouteLogDetail {
  const record = autorouterdRecord(detail.strategy_trace)
  if (!record) return detail
  const gatewayRequest = detail.trace?.request
  const request = gatewayRequest
    ? {
        ...gatewayRequest,
        truncated: gatewayRequest.truncated || record.trace.request?.truncated,
      }
    : record.trace.request
  const result = {
    ...detail.result,
    profile: detail.result?.profile || record.route.profile,
    source: record.source,
    decision: record.decision ?? detail.result?.decision,
    pick: record.pick ?? detail.result?.pick,
    jev: record.jev
      ? {
          endpoint: '',
          latency_ms: record.jev_latency_ms,
          error: record.jev.error,
        }
      : detail.result?.jev,
  }
  // autorouterd 只知道网关没把这些模型给它（not_candidate），原因在网关自己的跳过名单里。
  const gatewaySkipped = new Map(
    (detail.trace?.ladder ?? [])
      .flatMap((step) => step.skipped ?? [])
      .map((skipped) => [skipped.model, skipped])
  )
  const ladder = record.trace.ladder?.map((step) => ({
    ...step,
    skipped: step.skipped?.map((skipped) => {
      const gateway = gatewaySkipped.get(skipped.model)
      return skipped.reason === 'not_candidate' && gateway
        ? { ...gateway, score: skipped.score }
        : skipped
    }),
  }))
  return {
    ...detail,
    trace: {
      ...record.trace,
      request,
      // 会话失败名单只有网关知道；合并后要保留它，顶部汇总才不会漏掉这些模型。
      failed_models: detail.trace?.failed_models ?? record.trace.failed_models,
      ladder,
    },
    result,
  }
}
