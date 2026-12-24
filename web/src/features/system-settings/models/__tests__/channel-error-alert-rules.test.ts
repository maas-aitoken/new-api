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
import { describe, expect, it } from 'vitest'

import {
  MAX_CHANNEL_ERROR_ALERT_RULES,
  parseChannelErrorAlertRules,
  setChannelErrorAlertRuleChannelIds,
} from '../channel-error-alert-rules'

describe('parseChannelErrorAlertRules', () => {
  it('accepts empty input and returns an empty normalized value', () => {
    expect(parseChannelErrorAlertRules('   ')).toEqual({
      ok: true,
      rules: [],
      normalized: '',
    })
  })

  it('rejects invalid JSON and non-array values', () => {
    const invalidJson = parseChannelErrorAlertRules('[{')
    expect(invalidJson.ok).toBe(false)
    if (!invalidJson.ok) {
      expect(invalidJson.error.key).toBe(
        'Invalid channel error alert rules JSON: {{detail}}'
      )
    }

    const notArray = parseChannelErrorAlertRules('{}')
    expect(notArray.ok).toBe(false)
    if (!notArray.ok) {
      expect(notArray.error.key).toBe(
        'Channel error alert rules must be a JSON array'
      )
    }
  })

  it('rejects more than the maximum number of rules', () => {
    const rules = Array.from(
      { length: MAX_CHANNEL_ERROR_ALERT_RULES + 1 },
      (_, index) => ({
        name: `rule-${index}`,
        status_codes: '503',
        threshold: 1,
      })
    )
    const result = parseChannelErrorAlertRules(JSON.stringify(rules))
    expect(result.ok).toBe(false)
    if (!result.ok) {
      expect(result.error.key).toBe(
        'At most {{count}} channel error alert rules are allowed'
      )
    }
  })

  it('normalizes rule fields and applies defaults', () => {
    const result = parseChannelErrorAlertRules(
      JSON.stringify([
        {
          name: '  Kiro Upstream  ',
          channel_ids: [10, 2, 10],
          status_codes: '503, 429',
          keywords: [' Timeout ', 'TIMEOUT'],
          threshold: 3,
        },
      ])
    )
    expect(result.ok).toBe(true)
    if (!result.ok) return
    expect(result.rules).toEqual([
      {
        name: 'Kiro Upstream',
        channel_ids: [2, 10],
        status_codes: '429,503',
        keywords: ['timeout'],
        window_minutes: 5,
        threshold: 3,
        consecutive_threshold: 0,
        action: 'alert',
        alert_cooldown_minutes: 10,
      },
    ])
    expect(result.normalized).toBe(JSON.stringify(result.rules))
  })

  it('requires a name, a condition, and a positive threshold', () => {
    const missingName = parseChannelErrorAlertRules(
      JSON.stringify([{ status_codes: '503', threshold: 1 }])
    )
    expect(missingName.ok).toBe(false)
    if (!missingName.ok) {
      expect(missingName.error).toMatchObject({
        index: 1,
        key: 'name is required',
      })
    }

    const duplicateName = parseChannelErrorAlertRules(
      JSON.stringify([
        { name: 'dup', status_codes: '503', threshold: 1 },
        { name: 'dup', status_codes: '503', threshold: 1 },
      ])
    )
    expect(duplicateName.ok).toBe(false)
    if (!duplicateName.ok) {
      expect(duplicateName.error).toMatchObject({
        index: 2,
        key: 'duplicate name: {{name}}',
      })
    }

    const noCondition = parseChannelErrorAlertRules(
      JSON.stringify([{ name: 'empty', threshold: 1 }])
    )
    expect(noCondition.ok).toBe(false)
    if (!noCondition.ok) {
      expect(noCondition.error.key).toBe(
        'at least one of status_codes or keywords is required'
      )
    }

    const noThreshold = parseChannelErrorAlertRules(
      JSON.stringify([{ name: 'no-threshold', status_codes: '503' }])
    )
    expect(noThreshold.ok).toBe(false)
    if (!noThreshold.ok) {
      expect(noThreshold.error.key).toBe(
        'threshold or consecutive_threshold must be greater than 0'
      )
    }
  })

  it('validates channel ids, status codes, numeric fields, and action', () => {
    const badChannelId = parseChannelErrorAlertRules(
      JSON.stringify([
        { name: 'bad-id', channel_ids: [0], status_codes: '503', threshold: 1 },
      ])
    )
    expect(badChannelId.ok).toBe(false)
    if (!badChannelId.ok) {
      expect(badChannelId.error.key).toBe(
        'channel_ids must be an array of positive integers'
      )
    }

    const badStatusCode = parseChannelErrorAlertRules(
      JSON.stringify([
        { name: 'bad-status', status_codes: '999', threshold: 1 },
      ])
    )
    expect(badStatusCode.ok).toBe(false)
    if (!badStatusCode.ok) {
      expect(badStatusCode.error.key).toBe('invalid status codes: {{tokens}}')
    }

    const negativeWindow = parseChannelErrorAlertRules(
      JSON.stringify([
        {
          name: 'negative-window',
          status_codes: '503',
          threshold: 1,
          window_minutes: -1,
        },
      ])
    )
    expect(negativeWindow.ok).toBe(false)
    if (!negativeWindow.ok) {
      expect(negativeWindow.error.key).toBe(
        '{{field}} must be a non-negative integer'
      )
    }

    const badAction = parseChannelErrorAlertRules(
      JSON.stringify([
        {
          name: 'bad-action',
          status_codes: '503',
          threshold: 1,
          action: 'disable',
        },
      ])
    )
    expect(badAction.ok).toBe(false)
    if (!badAction.ok) {
      expect(badAction.error.key).toBe(
        'action must be alert or alert_and_disable'
      )
    }
  })
})

describe('setChannelErrorAlertRuleChannelIds', () => {
  it('replaces channel_ids of the named rule and keeps other fields', () => {
    const input = JSON.stringify([
      { name: 'a', status_codes: '503', threshold: 1, channel_ids: [9] },
      { name: 'b', keywords: ['timeout'], threshold: 2 },
    ])

    const next = setChannelErrorAlertRuleChannelIds(input, 'b', [12, 3, 12])

    expect(next).not.toBeNull()
    expect(JSON.parse(next as string)).toEqual([
      { name: 'a', status_codes: '503', threshold: 1, channel_ids: [9] },
      { name: 'b', keywords: ['timeout'], threshold: 2, channel_ids: [3, 12] },
    ])
  })

  it('returns null when the JSON is invalid or the rule is missing', () => {
    expect(setChannelErrorAlertRuleChannelIds('[{', 'a', [1])).toBeNull()
    expect(
      setChannelErrorAlertRuleChannelIds('[{"name":"a"}]', 'missing', [1])
    ).toBeNull()
  })
})
