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
import { parseHttpStatusCodeRules } from '@/lib/http-status-code-rules'

export const MAX_CHANNEL_ERROR_ALERT_RULES = 100
export const DEFAULT_CHANNEL_ERROR_ALERT_RULE_WINDOW_MINUTES = 5
export const DEFAULT_CHANNEL_ERROR_ALERT_RULE_COOLDOWN_MINUTES = 10

export type ChannelErrorAlertRuleAction = 'alert' | 'alert_and_disable'

export type ChannelErrorAlertRule = {
  name: string
  channel_ids: number[]
  status_codes: string
  keywords: string[]
  window_minutes: number
  threshold: number
  consecutive_threshold: number
  action: ChannelErrorAlertRuleAction
  alert_cooldown_minutes: number
}

export type ChannelErrorAlertRuleParseError = {
  index?: number
  key: string
  options?: Record<string, unknown>
}

export type ParseChannelErrorAlertRulesResult =
  | {
      ok: true
      rules: ChannelErrorAlertRule[]
      normalized: string
    }
  | {
      ok: false
      error: ChannelErrorAlertRuleParseError
    }

type FieldResult<T> =
  | { ok: true; value: T }
  | { ok: false; error: ChannelErrorAlertRuleParseError }

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

function normalizeAlertRuleStrings(values: unknown[]): string[] {
  const seen = new Set<string>()
  const normalized: string[] = []
  for (const value of values) {
    if (typeof value !== 'string') continue
    const trimmed = value.trim().toLowerCase()
    if (!trimmed || seen.has(trimmed)) continue
    seen.add(trimmed)
    normalized.push(trimmed)
  }
  return normalized
}

function parseStringArrayField(
  value: unknown,
  field: string,
  index: number
): FieldResult<string[]> {
  if (value === undefined || value === null) {
    return { ok: true, value: [] }
  }
  if (
    !Array.isArray(value) ||
    !value.every((item) => typeof item === 'string')
  ) {
    return {
      ok: false,
      error: {
        index,
        key: '{{field}} must be an array of strings',
        options: { field },
      },
    }
  }
  return { ok: true, value: normalizeAlertRuleStrings(value) }
}

function parseNonNegativeIntegerField(
  value: unknown,
  field: string,
  index: number
): FieldResult<number> {
  if (value === undefined || value === null) {
    return { ok: true, value: 0 }
  }
  if (typeof value !== 'number' || !Number.isInteger(value) || value < 0) {
    return {
      ok: false,
      error: {
        index,
        key: '{{field}} must be a non-negative integer',
        options: { field },
      },
    }
  }
  return { ok: true, value }
}

function parseChannelErrorAlertRule(
  raw: unknown,
  index: number
): FieldResult<ChannelErrorAlertRule> {
  if (!isRecord(raw)) {
    return {
      ok: false,
      error: { index, key: 'Rule must be a JSON object' },
    }
  }
  if (typeof raw.name !== 'string' || raw.name.trim() === '') {
    return { ok: false, error: { index, key: 'name is required' } }
  }
  const name = raw.name.trim()

  let channelIds: number[] = []
  if (raw.channel_ids !== undefined && raw.channel_ids !== null) {
    if (!Array.isArray(raw.channel_ids)) {
      return {
        ok: false,
        error: {
          index,
          key: 'channel_ids must be an array of positive integers',
        },
      }
    }
    const ids = new Set<number>()
    for (const id of raw.channel_ids) {
      if (typeof id !== 'number' || !Number.isSafeInteger(id) || id <= 0) {
        return {
          ok: false,
          error: {
            index,
            key: 'channel_ids must be an array of positive integers',
          },
        }
      }
      ids.add(id)
    }
    channelIds = [...ids].sort((left, right) => left - right)
  }

  let rawStatusCodes = ''
  if (raw.status_codes !== undefined && raw.status_codes !== null) {
    if (typeof raw.status_codes !== 'string') {
      return {
        ok: false,
        error: { index, key: 'status_codes must be a string' },
      }
    }
    rawStatusCodes = raw.status_codes.trim()
  }
  const parsedStatusCodes = parseHttpStatusCodeRules(rawStatusCodes)
  if (!parsedStatusCodes.ok) {
    return {
      ok: false,
      error: {
        index,
        key: 'invalid status codes: {{tokens}}',
        options: { tokens: parsedStatusCodes.invalidTokens.join(', ') },
      },
    }
  }

  const keywords = parseStringArrayField(raw.keywords, 'keywords', index)
  if (!keywords.ok) return keywords

  if (parsedStatusCodes.normalized === '' && keywords.value.length === 0) {
    return {
      ok: false,
      error: {
        index,
        key: 'at least one of status_codes or keywords is required',
      },
    }
  }

  const windowMinutes = parseNonNegativeIntegerField(
    raw.window_minutes,
    'window_minutes',
    index
  )
  if (!windowMinutes.ok) return windowMinutes
  const threshold = parseNonNegativeIntegerField(
    raw.threshold,
    'threshold',
    index
  )
  if (!threshold.ok) return threshold
  const consecutiveThreshold = parseNonNegativeIntegerField(
    raw.consecutive_threshold,
    'consecutive_threshold',
    index
  )
  if (!consecutiveThreshold.ok) return consecutiveThreshold
  if (threshold.value === 0 && consecutiveThreshold.value === 0) {
    return {
      ok: false,
      error: {
        index,
        key: 'threshold or consecutive_threshold must be greater than 0',
      },
    }
  }

  let action: ChannelErrorAlertRuleAction = 'alert'
  if (typeof raw.action === 'string' && raw.action.trim() !== '') {
    const trimmedAction = raw.action.trim()
    if (trimmedAction !== 'alert' && trimmedAction !== 'alert_and_disable') {
      return {
        ok: false,
        error: {
          index,
          key: 'action must be alert or alert_and_disable',
        },
      }
    }
    action = trimmedAction
  } else if (raw.action !== undefined && raw.action !== null) {
    if (typeof raw.action !== 'string') {
      return {
        ok: false,
        error: {
          index,
          key: 'action must be alert or alert_and_disable',
        },
      }
    }
  }

  const alertCooldownMinutes = parseNonNegativeIntegerField(
    raw.alert_cooldown_minutes,
    'alert_cooldown_minutes',
    index
  )
  if (!alertCooldownMinutes.ok) return alertCooldownMinutes

  return {
    ok: true,
    value: {
      name,
      channel_ids: channelIds,
      status_codes: parsedStatusCodes.normalized,
      keywords: keywords.value,
      window_minutes:
        windowMinutes.value || DEFAULT_CHANNEL_ERROR_ALERT_RULE_WINDOW_MINUTES,
      threshold: threshold.value,
      consecutive_threshold: consecutiveThreshold.value,
      action,
      alert_cooldown_minutes:
        alertCooldownMinutes.value ||
        DEFAULT_CHANNEL_ERROR_ALERT_RULE_COOLDOWN_MINUTES,
    },
  }
}

export function parseChannelErrorAlertRules(
  input: string
): ParseChannelErrorAlertRulesResult {
  const raw = input.trim()
  if (raw === '') {
    return { ok: true, rules: [], normalized: '' }
  }

  let parsed: unknown
  try {
    parsed = JSON.parse(raw)
  } catch (error) {
    const detail = error instanceof Error ? error.message : ''
    return {
      ok: false,
      error: {
        key: 'Invalid channel error alert rules JSON: {{detail}}',
        options: { detail },
      },
    }
  }
  if (!Array.isArray(parsed)) {
    return {
      ok: false,
      error: { key: 'Channel error alert rules must be a JSON array' },
    }
  }
  if (parsed.length > MAX_CHANNEL_ERROR_ALERT_RULES) {
    return {
      ok: false,
      error: {
        key: 'At most {{count}} channel error alert rules are allowed',
        options: { count: MAX_CHANNEL_ERROR_ALERT_RULES },
      },
    }
  }

  const rules: ChannelErrorAlertRule[] = []
  const seenNames = new Set<string>()
  for (const [index, rawRule] of parsed.entries()) {
    const result = parseChannelErrorAlertRule(rawRule, index + 1)
    if (!result.ok) {
      return { ok: false, error: result.error }
    }
    if (seenNames.has(result.value.name)) {
      return {
        ok: false,
        error: {
          index: index + 1,
          key: 'duplicate name: {{name}}',
          options: { name: result.value.name },
        },
      }
    }
    seenNames.add(result.value.name)
    rules.push(result.value)
  }

  return { ok: true, rules, normalized: JSON.stringify(rules) }
}

export function formatChannelErrorAlertRuleError(
  error: ChannelErrorAlertRuleParseError,
  t: (key: string, options?: Record<string, unknown>) => string
): string {
  const message = t(error.key, error.options)
  if (error.index === undefined) {
    return message
  }
  return `${t('Channel error alert rule #{{index}}', { index: error.index })}: ${message}`
}

/**
 * Rewrites channel_ids of the rule with the given name in the raw JSON,
 * keeping every other field as the user typed it. Returns null when the JSON
 * is not an array or no rule has that name.
 */
export function setChannelErrorAlertRuleChannelIds(
  input: string,
  ruleName: string,
  channelIds: number[]
): string | null {
  let parsed: unknown
  try {
    parsed = JSON.parse(input)
  } catch {
    return null
  }
  if (!Array.isArray(parsed)) return null
  const rule = parsed.find(
    (item): item is Record<string, unknown> =>
      isRecord(item) &&
      typeof item.name === 'string' &&
      item.name.trim() === ruleName
  )
  if (!rule) return null
  const ids = [...new Set(channelIds)]
    .filter((id) => Number.isSafeInteger(id) && id > 0)
    .sort((left, right) => left - right)
  rule.channel_ids = ids
  return JSON.stringify(parsed, null, 2)
}
