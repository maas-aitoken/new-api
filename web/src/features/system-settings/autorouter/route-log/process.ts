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
import type { RouteLogDetail } from './types'

export type RouteProcessStepId =
  | 'request'
  | 'judgment'
  | 'validity'
  | 'continuation'
  | 'mode'
  | 'selection'
  | 'effort'
  | 'result'

// A validity check only means something when the classifier answered, or when its
// failure decided the route. The other judgments never reach one.
const JUDGMENTS_WITH_VALIDITY = new Set([
  'live',
  'live_failed',
  'cache',
  'recent_failure',
])

/**
 * The steps a request actually went through, in order. A log without a trace
 * (only the summary the usage log keeps) has nothing but its result.
 */
export function routeProcessSteps(
  detail: RouteLogDetail | null
): RouteProcessStepId[] {
  const trace = detail?.trace
  if (!trace) {
    return detail?.attempts?.length ? ['selection', 'result'] : ['result']
  }

  const steps: RouteProcessStepId[] = ['request', 'judgment']
  if (trace.validity && JUDGMENTS_WITH_VALIDITY.has(trace.judgment)) {
    steps.push('validity')
  }
  if (trace.continuation) steps.push('continuation')
  // The adaptive policy only matters to a request that compared model dimensions. One
  // that kept the previous model or took the first servable model never used it.
  const compared =
    trace.ladder?.some((step) => step.outcome === 'compared') ||
    detail?.attempts?.some((attempt) =>
      attempt.ladder?.some((step) => step.outcome === 'compared')
    )
  if (trace.mode && compared) {
    steps.push('mode')
  }
  const hasSelection =
    Boolean(trace.ladder?.length) || Boolean(detail?.attempts?.length)
  if (hasSelection) steps.push('selection')
  if (trace.effort) steps.push('effort')
  steps.push('result')
  return steps
}
