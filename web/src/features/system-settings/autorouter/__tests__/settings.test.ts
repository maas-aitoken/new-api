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
import { describe, expect, test } from 'vitest'

import {
  bpsToPercent,
  changedOptions,
  findStrategyPolicyUsages,
  parseStrategies,
  parseTrafficPolicy,
  percentToBps,
  serializeStrategies,
  serializeTrafficPolicy,
} from '../settings'

describe('parseStrategies and serializeStrategies', () => {
  test.each(['', '[]', '{not json', 'null'])(
    'returns empty array for %s',
    (raw) => {
      expect(parseStrategies(raw)).toEqual([])
    }
  )

  test('normalizes valid strategy entries and deduplicates IDs', () => {
    const raw = JSON.stringify([
      {
        id: ' autorouter-v1 ',
        type: 'remote_http',
        endpoint: 'http://127.0.0.1:8310/v1/route',
        timeout_ms: 1200,
        need_scheduler_preview: true,
        candidate_models: ['gpt-5', 'gpt-5', 'claude-sonnet-4-5'],
      },
      {
        id: 'autorouter-v1',
        endpoint: 'http://duplicate.example',
      },
    ])
    const parsed = parseStrategies(raw)
    expect(parsed).toEqual([
      {
        id: 'autorouter-v1',
        type: 'remote_http',
        endpoint: 'http://127.0.0.1:8310/v1/route',
        timeout_ms: 1200,
        need_scheduler_preview: true,
        candidate_models: ['gpt-5', 'claude-sonnet-4-5'],
      },
    ])
    expect(parseStrategies(serializeStrategies(parsed))).toEqual(parsed)
  })

  test('keeps a feedback endpoint only when one is configured', () => {
    const parsed = parseStrategies(
      JSON.stringify([
        {
          id: 'with-feedback',
          endpoint: 'http://127.0.0.1:8310',
          feedback_endpoint: ' http://127.0.0.1:8310/v1/feedback ',
        },
        {
          id: 'derived',
          endpoint: 'http://127.0.0.1:8311',
          feedback_endpoint: '   ',
        },
      ])
    )

    expect(parsed[0].feedback_endpoint).toBe(
      'http://127.0.0.1:8310/v1/feedback'
    )
    expect(parsed[1]).not.toHaveProperty('feedback_endpoint')
    expect(parseStrategies(serializeStrategies(parsed))).toEqual(parsed)
  })
})

describe('parseTrafficPolicy and findStrategyPolicyUsages', () => {
  test('parses allowlist and experiment buckets and detects strategy references', () => {
    const raw = JSON.stringify({
      active_strategy: 'autorouter-v1',
      fallback_strategy: 'autorouter-v1',
      shadow_strategy: 'algo-legacy',
      shadow_strategies: ['algo-b', 'algo-c'],
      allowlist: [{ user_ids: [42], token_ids: [7], strategy_id: 'algo-b' }],
      experiment: {
        id: 'exp_1',
        salt: 's1',
        unit: 'token',
        buckets: [
          { variant: 'control', strategy_id: 'autorouter-v1', weight_bps: 5000 },
          { variant: 'treatment', strategy_id: 'algo-b', weight_bps: 2500 },
        ],
      },
    })
    const policy = parseTrafficPolicy(raw)
    expect(policy.shadow_strategies).toEqual(['algo-b', 'algo-c', 'algo-legacy'])
    expect(findStrategyPolicyUsages('algo-b', policy)).toEqual([
      'shadow_strategies',
      'allowlist',
      'experiment',
    ])
    expect(parseTrafficPolicy(serializeTrafficPolicy(policy))).toEqual(policy)
  })

  test('converts basis points and percentages accurately', () => {
    expect(percentToBps(0.05)).toBe(5)
    expect(percentToBps(50)).toBe(5000)
    expect(bpsToPercent(5)).toBe(0.05)
    expect(bpsToPercent(10000)).toBe(100)
  })
})

describe('changedOptions', () => {
  test('returns only the options whose value differs, under the option prefix', () => {
    expect(
      changedOptions(
        { enabled: false, max_retries: 10, default_preference: 'balanced' },
        { enabled: true, max_retries: 10, default_preference: 'cost' }
      )
    ).toEqual([
      { key: 'autorouter_setting.enabled', value: true },
      { key: 'autorouter_setting.default_preference', value: 'cost' },
    ])
  })

  test('a secret whose default is empty is returned only once something is typed', () => {
    expect(
      changedOptions({ catalog_api_key: '' }, { catalog_api_key: '' })
    ).toEqual([])
    expect(
      changedOptions({ catalog_api_key: '' }, { catalog_api_key: 'cat-new' })
    ).toEqual([{ key: 'autorouter_setting.catalog_api_key', value: 'cat-new' }])
  })
})
