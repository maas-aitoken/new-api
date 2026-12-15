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
import { expect, test } from 'vitest'

import { routeProcessSteps } from '../process'
import type { RouteLogDetail, RouteTrace } from '../types'

const request = { human_turns: 1, text_runes: 12 }
const validity = { profiles: ['code.build'] }
const ladder = [{ profile: 'code.build', outcome: 'first_available' }]
const effort = { difficulty: 2, base: 'medium', threshold: 0.5 }
const continuation = {
  previous: 'coder',
  task_change: 0.9,
  threshold: 0.5,
  continued: false,
}
const mode = {
  shares: { capability: 0.1, balanced: 0.6, cost: 0.3 },
  position: 1.2,
  weight: 0.116,
  weights: {
    quality: 0.884,
    cost: 0.116,
    capacity: 0.12,
    success: 0.18,
    temperature: 0.12,
  },
  tiers: {
    capability: {
      quality: 1,
      cost: 0,
      capacity: 0.12,
      success: 0.18,
      temperature: 0.12,
    },
    balanced: {
      quality: 0.93,
      cost: 0.07,
      capacity: 0.12,
      success: 0.18,
      temperature: 0.12,
    },
    cost: {
      quality: 0.7,
      cost: 0.3,
      capacity: 0.12,
      success: 0.18,
      temperature: 0.12,
    },
  },
}
const comparedLadder = [
  { profile: 'code.build', outcome: 'compared', model: 'sonnet' },
]

function detailOf(trace: Partial<RouteTrace> & { judgment: string }) {
  return { trace: { request, ...trace } } as RouteLogDetail
}

test.each([
  ['no detail at all', null, ['result']],
  [
    'only the summary the usage log keeps',
    { result: { model: 'coder' } },
    ['result'],
  ],
  [
    'a live classification with a valid answer',
    detailOf({ judgment: 'live', validity, ladder, effort }),
    ['request', 'judgment', 'validity', 'selection', 'effort', 'result'],
  ],
  [
    'a cached classification checked against the previous task',
    detailOf({ judgment: 'cache', validity, continuation, ladder, effort }),
    [
      'request',
      'judgment',
      'validity',
      'continuation',
      'selection',
      'effort',
      'result',
    ],
  ],
  [
    'a classifier failure, which leaves no decision to route by',
    detailOf({
      judgment: 'live_failed',
      validity: { error: 'no_decision' },
      ladder,
    }),
    ['request', 'judgment', 'validity', 'selection', 'result'],
  ],
  [
    'a request without an instruction, which is never classified and so has no validity check',
    detailOf({
      judgment: 'no_instruction',
      validity: { error: 'no_decision' },
      ladder,
    }),
    ['request', 'judgment', 'selection', 'result'],
  ],
  [
    'a sub-agent task that followed its session',
    detailOf({ judgment: 'session', ladder }),
    ['request', 'judgment', 'selection', 'result'],
  ],
  [
    'a request no model could serve',
    detailOf({ judgment: 'unroutable' }),
    ['request', 'judgment', 'result'],
  ],
  [
    'an adaptive request that compared model dimensions shows how its policy was judged, right before the selection',
    detailOf({
      judgment: 'live',
      validity,
      mode,
      continuation,
      ladder: comparedLadder,
      effort,
    }),
    [
      'request',
      'judgment',
      'validity',
      'continuation',
      'mode',
      'selection',
      'effort',
      'result',
    ],
  ],
  [
    'an adaptive request that kept the previous model never used its policy',
    detailOf({
      judgment: 'cache',
      validity,
      mode,
      continuation,
      ladder: [{ outcome: 'inherited' }],
      effort,
    }),
    [
      'request',
      'judgment',
      'validity',
      'continuation',
      'selection',
      'effort',
      'result',
    ],
  ],
  [
    'an adaptive request that took the first servable model never used it either',
    detailOf({ judgment: 'live', validity, mode, ladder, effort }),
    ['request', 'judgment', 'validity', 'selection', 'effort', 'result'],
  ],
  [
    'a fixed preference leaves no mode, so none is shown even when it compared',
    detailOf({ judgment: 'live', validity, ladder: comparedLadder, effort }),
    ['request', 'judgment', 'validity', 'selection', 'effort', 'result'],
  ],
])('%s lists exactly the steps it went through', (_name, detail, expected) => {
  expect(routeProcessSteps(detail as RouteLogDetail | null)).toEqual(expected)
})

test('remote strategy steps render in admin scope and are hidden in self scope', () => {
  const remoteDetail: RouteLogDetail = {
    result: {
      model: 'gpt-5',
      resolved_model: 'gpt-5-high',
      strategy_id: 'autorouter-v1',
      experiment_id: 'exp_1',
      variant: 'treatment',
    },
    trace: {
      request,
      judgment: 'remote',
      ladder: [{ profile: 'code.build', outcome: 'compared', model: 'gpt-5' }],
    },
    decisions: [{ model: 'gpt-5', effort_mode: 'set', effort: 'high' }],
    shadow: {
      strategy_id: 'algo-b',
      model: 'claude-sonnet',
      agreed_with_live: false,
      latency_ms: 15,
    },
    strategy_trace: { debug: true },
  }
  expect(routeProcessSteps(remoteDetail, 'all')).toEqual([
    'request',
    'strategy',
    'judgment',
    'decisions',
    'result',
    'shadow',
    'strategy_trace',
  ])
  expect(routeProcessSteps(remoteDetail, 'self')).toEqual([
    'request',
    'judgment',
    'result',
  ])

  const skippedFailed: RouteLogDetail = {
    ...remoteDetail,
    trace: {
      request,
      judgment: 'remote',
      ladder: [{ profile: 'code.build', outcome: 'compared', model: 'gpt-5' }],
      failed_models: ['claude-sonnet'],
    },
  }
  expect(routeProcessSteps(skippedFailed, 'self')).toEqual([
    'request',
    'judgment',
    'selection',
    'result',
  ])
})
