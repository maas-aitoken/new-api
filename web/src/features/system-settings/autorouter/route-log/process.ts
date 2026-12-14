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
import { autorouterdRecord } from './strategy-record'
import type { RouteLogDetail, RouteLogScope, RouteShadowSummary } from './types'

export function detailShadows(
  detail: RouteLogDetail | null | undefined
): RouteShadowSummary[] {
  if (detail?.shadows && detail.shadows.length > 0) {
    return detail.shadows
  }
  return detail?.shadow ? [detail.shadow] : []
}

export type RouteProcessStepId =
  | 'request'
  | 'strategy'
  | 'judgment'
  | 'validity'
  | 'continuation'
  | 'mode'
  | 'decisions'
  | 'selection'
  | 'effort'
  | 'result'
  | 'shadow'
  | 'strategy_trace'

const JUDGMENTS_WITH_VALIDITY = new Set([
  'live',
  'live_failed',
  'cache',
  'recent_failure',
])

export function routeProcessSteps(
  detail: RouteLogDetail | null,
  scope: RouteLogScope = 'all'
): RouteProcessStepId[] {
  const trace = detail?.trace
  const r = detail?.result
  const hasStrategyMeta =
    scope === 'all' &&
    Boolean(
      r?.strategy_id ||
      r?.experiment_id ||
      r?.fallback_from ||
      autorouterdRecord(detail?.strategy_trace)
    )

  if (!trace) {
    const minimal: RouteProcessStepId[] = []
    if (hasStrategyMeta) minimal.push('strategy')
    if (scope === 'all' && detail?.decisions?.length) minimal.push('decisions')
    if (detail?.attempts?.length) minimal.push('selection')
    minimal.push('result')
    if (scope === 'all' && detailShadows(detail).length > 0) {
      minimal.push('shadow')
    }
    if (scope === 'all' && detail?.strategy_trace !== undefined) {
      minimal.push('strategy_trace')
    }
    return minimal
  }

  const steps: RouteProcessStepId[] = ['request']
  if (hasStrategyMeta) {
    steps.push('strategy')
  }
  steps.push('judgment')
  if (trace.validity && JUDGMENTS_WITH_VALIDITY.has(trace.judgment)) {
    steps.push('validity')
  }
  if (trace.continuation) steps.push('continuation')
  const compared =
    trace.ladder?.some((step) => step.outcome === 'compared') ||
    detail?.attempts?.some((attempt) =>
      attempt.ladder?.some((step) => step.outcome === 'compared')
    )
  if (trace.mode && compared) {
    steps.push('mode')
  }
  if (scope === 'all' && detail?.decisions?.length) {
    steps.push('decisions')
  }
  // 会话失败名单写在选模型这一步里，策略只回一个决策、没有比价表时也要显示。
  const hasLegacyLadderOrRetry =
    Boolean(detail?.attempts?.length) ||
    Boolean(trace.failed_models?.length) ||
    (Boolean(trace.ladder?.length) &&
      (trace.judgment !== 'remote' || Boolean(r?.pick)))
  // 会话里失败过、被这次选路跳过的模型列在模型选择里。
  if (hasLegacyLadderOrRetry || Boolean(trace.failed_models?.length)) {
    steps.push('selection')
  }
  if (trace.effort) steps.push('effort')
  steps.push('result')
  if (scope === 'all' && detailShadows(detail).length > 0) {
    steps.push('shadow')
  }
  if (scope === 'all' && detail?.strategy_trace !== undefined) {
    steps.push('strategy_trace')
  }
  return steps
}
