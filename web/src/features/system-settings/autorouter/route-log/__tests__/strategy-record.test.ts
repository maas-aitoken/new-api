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
import {
  AUTOROUTERD_TRACE_SCHEMA,
  withAutorouterdRecord,
} from '../strategy-record'
import type { RouteLogDetail } from '../types'

const record = {
  schema: AUTOROUTERD_TRACE_SCHEMA,
  engine: 'standalone_autorouterd',
  request_id: 'req-1',
  build: 'a968e090c',
  config: '9c41e2d0',
  catalog_version: 'cat-1',
  ranking: '2026-12-14T07:36:49Z',
  elapsed_ms: 412,
  judgment: 'live',
  source: 'jev',
  jev_latency_ms: 388,
  jev: { model: 'd3-ultra-nvfp4', server_ms: 301.2 },
  decision: {
    task_type: 'code.build',
    task_type_probability: 0.9,
    difficulty: 3,
    task_change: 1,
    larger_model_benefit: 0.2,
  },
  trace: {
    request: { human_turns: 0, text_runes: 40, truncated: true },
    judgment: 'live',
    validity: { profiles: ['code.build', 'code'] },
    effort: { difficulty: 3, base: 'high', threshold: 0.5, benefit: 0.2 },
    ladder: [
      {
        profile: 'code.build',
        models: 39,
        outcome: 'compared',
        model: 'coder-pro',
        skipped: [{ model: 'coder-max', score: 0.97, reason: 'not_candidate' }],
      },
    ],
  },
  pick: {
    chosen: 'coder-pro',
    band: [
      { model: 'coder-pro', score: 0.92, price: 5, utility: 0.8 },
      { model: 'coder-lite', score: 0.8, price: 1.25, utility: 0.7 },
    ],
    band_total: 115,
  },
  route: {
    profile: 'code.build',
    model: 'coder-pro',
    effort: 'high',
    effort_mode: 'set',
  },
}

const remoteDetail: RouteLogDetail = {
  result: {
    model: 'coder-pro',
    resolved_model: 'coder-pro-high',
    source: 'remote',
    strategy_id: 'autorouterd',
    strategy_latency_ms: 430,
  },
  trace: {
    request: { protocol: 'anthropic', human_turns: 3, text_runes: 40 },
    judgment: 'remote',
    ladder: [
      {
        profile: 'code.build',
        models: 2,
        outcome: 'compared',
        model: 'coder-pro',
      },
    ],
  },
  decisions: [{ model: 'coder-pro', effort_mode: 'set', effort: 'high' }],
  attempts: [
    { retry_index: 0, route: { model: 'coder-pro' }, status: 'succeeded' },
  ],
  strategy_trace: record,
}

test('a strategy trace without the autorouterd schema leaves the detail as stored', () => {
  const detail = { ...remoteDetail, strategy_trace: { debug: true } }
  expect(withAutorouterdRecord(detail)).toBe(detail)
})

test.each([
  ['without a route', { ...record, route: undefined }],
  ['with a trace that is not an object', { ...record, trace: 'broken' }],
])(
  'a malformed autorouterd record %s leaves the detail as stored',
  (_, malformed) => {
    const detail = { ...remoteDetail, strategy_trace: malformed }
    expect(withAutorouterdRecord(detail)).toBe(detail)
  }
)

test('the autorouterd record supplies the classification, rankings and comparison', () => {
  const merged = withAutorouterdRecord(remoteDetail)

  expect(merged.trace?.judgment).toBe('live')
  expect(merged.trace?.validity).toEqual(record.trace.validity)
  expect(merged.trace?.ladder).toEqual(record.trace.ladder)
  expect(merged.trace?.effort).toEqual(record.trace.effort)
  // 协议和对话轮数只有网关知道，送给 jev 前的截断只有 autorouterd 知道。
  expect(merged.trace?.request).toEqual({
    protocol: 'anthropic',
    human_turns: 3,
    text_runes: 40,
    truncated: true,
  })
  expect(merged.result).toMatchObject({
    model: 'coder-pro',
    resolved_model: 'coder-pro-high',
    strategy_id: 'autorouterd',
    profile: 'code.build',
    source: 'jev',
    decision: record.decision,
    pick: record.pick,
    jev: { latency_ms: 388 },
  })
  expect(merged.decisions).toBe(remoteDetail.decisions)
  expect(merged.attempts).toBe(remoteDetail.attempts)
})

test('a merged record routes through the same steps as the built-in algorithm', () => {
  expect(routeProcessSteps(withAutorouterdRecord(remoteDetail), 'all')).toEqual(
    [
      'request',
      'strategy',
      'judgment',
      'validity',
      'decisions',
      'selection',
      'effort',
      'result',
      'strategy_trace',
    ]
  )
})
