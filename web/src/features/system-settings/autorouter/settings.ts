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
import type { TFunction } from 'i18next'
import * as z from 'zod'

import type { AUTO_PREFERENCES } from '@/features/keys/lib'

import type { UpdateOptionRequest } from '../types'
import type {
  AutoRouterAllowlistRule,
  AutoRouterBucketingUnit,
  AutoRouterExperimentBucket,
  AutoRouterMessagesMode,
  AutoRouterStrategyConfig,
  AutoRouterTrafficPolicy,
} from './types'

export const OPTION_PREFIX = 'autorouter_setting.'
export const FALLBACK_DISABLED = 'none'
// 网关内置兜底策略的保留 ID，不能拿来注册外部策略。
export const BUILTIN_STRATEGY_ID = 'builtin'
export const DEFAULT_STRATEGY_TIMEOUT_MS = 1500
export const MIN_STRATEGY_TIMEOUT_MS = 50
export const MAX_STRATEGY_TIMEOUT_MS = 30000
export const MAX_MESSAGE_WINDOW = 200
export const MAX_SHADOW_STRATEGIES = 4

export type AutoPreference = (typeof AUTO_PREFERENCES)[number]

export const BUCKETING_UNITS: readonly AutoRouterBucketingUnit[] = [
  'token',
  'user',
  'token_session',
]

export const MESSAGES_MODES: readonly AutoRouterMessagesMode[] = [
  'none',
  'window',
  'full_sanitized',
]

export function integerBetween(t: TFunction, min: number, max: number) {
  return z
    .number()
    .int(t('Must be an integer between {{min}} and {{max}}', { min, max }))
    .min(min, t('Must be an integer between {{min}} and {{max}}', { min, max }))
    .max(max, t('Must be an integer between {{min}} and {{max}}', { min, max }))
}

export function plainText(t: TFunction, maxLength: number) {
  return z
    .string()
    .trim()
    .max(maxLength, t('Must be at most {{max}} characters', { max: maxLength }))
    .regex(/^\S*$/, t('Must not contain spaces or line breaks'))
}

export function isValidHttpUrl(value: string): boolean {
  try {
    const parsed = new URL(value.trim())
    return (
      Boolean(parsed.host) &&
      (parsed.protocol === 'http:' || parsed.protocol === 'https:')
    )
  } catch {
    return false
  }
}

export function normalizeStrategyConfig(
  raw: Record<string, unknown>
): AutoRouterStrategyConfig | null {
  const id = typeof raw.id === 'string' ? raw.id.trim() : ''
  const endpoint = typeof raw.endpoint === 'string' ? raw.endpoint.trim() : ''
  if (!id || !endpoint) {
    return null
  }
  const modeRaw = typeof raw.messages_mode === 'string' ? raw.messages_mode : ''
  const messagesMode: AutoRouterMessagesMode =
    modeRaw === 'window' || modeRaw === 'full_sanitized' ? modeRaw : 'none'

  const cfg: AutoRouterStrategyConfig = {
    id,
    type: 'remote_http',
    endpoint,
  }
  if (typeof raw.api_key_env === 'string' && raw.api_key_env.trim() !== '') {
    cfg.api_key_env = raw.api_key_env.trim()
  }
  if (
    typeof raw.timeout_ms === 'number' &&
    Number.isFinite(raw.timeout_ms) &&
    raw.timeout_ms >= MIN_STRATEGY_TIMEOUT_MS &&
    raw.timeout_ms <= MAX_STRATEGY_TIMEOUT_MS
  ) {
    cfg.timeout_ms = Math.trunc(raw.timeout_ms)
  }
  if (Array.isArray(raw.candidate_models)) {
    const models = raw.candidate_models
      .filter((item): item is string => typeof item === 'string')
      .map((item) => item.trim())
      .filter(Boolean)
    if (models.length > 0) {
      cfg.candidate_models = [...new Set(models)]
    }
  }
  if (raw.need_scheduler_preview === true) {
    cfg.need_scheduler_preview = true
  }
  if (raw.reroute_on_retry === true) {
    cfg.reroute_on_retry = true
  }
  if (messagesMode !== 'none') {
    cfg.messages_mode = messagesMode
  }
  if (messagesMode === 'window') {
    const head =
      typeof raw.head_messages === 'number' &&
      Number.isFinite(raw.head_messages)
        ? Math.max(0, Math.min(MAX_MESSAGE_WINDOW, Math.trunc(raw.head_messages)))
        : 0
    const tail =
      typeof raw.tail_messages === 'number' &&
      Number.isFinite(raw.tail_messages)
        ? Math.max(0, Math.min(MAX_MESSAGE_WINDOW, Math.trunc(raw.tail_messages)))
        : 0
    cfg.head_messages = head
    cfg.tail_messages = tail
  }
  return cfg
}

export function parseStrategies(raw: string): AutoRouterStrategyConfig[] {
  if (!raw || raw.trim() === '') {
    return []
  }
  try {
    const parsed: unknown = JSON.parse(raw)
    if (!Array.isArray(parsed)) {
      return []
    }
    const result: AutoRouterStrategyConfig[] = []
    const seen = new Set<string>()
    for (const item of parsed) {
      if (typeof item !== 'object' || item === null) continue
      const normalized = normalizeStrategyConfig(
        item as Record<string, unknown>
      )
      if (!normalized || seen.has(normalized.id)) continue
      seen.add(normalized.id)
      result.push(normalized)
    }
    return result
  } catch {
    return []
  }
}

export function serializeStrategies(
  strategies: readonly AutoRouterStrategyConfig[]
): string {
  return JSON.stringify(strategies)
}

function parsePositiveIntArray(value: unknown): number[] {
  if (!Array.isArray(value)) return []
  const nums: number[] = []
  for (const item of value) {
    if (typeof item === 'number' && Number.isInteger(item) && item > 0) {
      nums.push(item)
    }
  }
  return [...new Set(nums)]
}

export function parseTrafficPolicy(raw: string): AutoRouterTrafficPolicy {
  if (!raw || raw.trim() === '') {
    return {}
  }
  try {
    const parsed: unknown = JSON.parse(raw)
    if (typeof parsed !== 'object' || parsed === null || Array.isArray(parsed)) {
      return {}
    }
    const obj = parsed as Record<string, unknown>
    const policy: AutoRouterTrafficPolicy = {}
    if (
      typeof obj.active_strategy === 'string' &&
      obj.active_strategy.trim() !== ''
    ) {
      policy.active_strategy = obj.active_strategy.trim()
    }
    if (
      typeof obj.fallback_strategy === 'string' &&
      obj.fallback_strategy.trim() !== ''
    ) {
      policy.fallback_strategy = obj.fallback_strategy.trim()
    }
    const shadows: string[] = []
    if (Array.isArray(obj.shadow_strategies)) {
      for (const item of obj.shadow_strategies) {
        if (typeof item === 'string') {
          const trimmed = item.trim()
          if (trimmed && trimmed !== FALLBACK_DISABLED && !shadows.includes(trimmed)) {
            shadows.push(trimmed)
          }
        }
      }
    }
    if (
      typeof obj.shadow_strategy === 'string' &&
      obj.shadow_strategy.trim() !== '' &&
      obj.shadow_strategy.trim() !== FALLBACK_DISABLED &&
      !shadows.includes(obj.shadow_strategy.trim())
    ) {
      shadows.push(obj.shadow_strategy.trim())
    }
    if (shadows.length > 0) {
      policy.shadow_strategies = shadows
    }
    if (Array.isArray(obj.allowlist)) {
      const rules: AutoRouterAllowlistRule[] = []
      for (const item of obj.allowlist) {
        if (typeof item !== 'object' || item === null) continue
        const r = item as Record<string, unknown>
        const strategyId =
          typeof r.strategy_id === 'string' ? r.strategy_id.trim() : ''
        const userIds = parsePositiveIntArray(r.user_ids)
        const tokenIds = parsePositiveIntArray(r.token_ids)
        if (!strategyId || (userIds.length === 0 && tokenIds.length === 0)) {
          continue
        }
        const rule: AutoRouterAllowlistRule = { strategy_id: strategyId }
        if (userIds.length > 0) rule.user_ids = userIds
        if (tokenIds.length > 0) rule.token_ids = tokenIds
        if (typeof r.variant === 'string' && r.variant.trim() !== '') {
          rule.variant = r.variant.trim()
        }
        rules.push(rule)
      }
      if (rules.length > 0) {
        policy.allowlist = rules
      }
    }
    if (typeof obj.experiment === 'object' && obj.experiment !== null) {
      const exp = obj.experiment as Record<string, unknown>
      const id = typeof exp.id === 'string' ? exp.id.trim() : ''
      const bucketsRaw = Array.isArray(exp.buckets) ? exp.buckets : []
      const buckets: AutoRouterExperimentBucket[] = []
      for (const b of bucketsRaw) {
        if (typeof b !== 'object' || b === null) continue
        const bucketObj = b as Record<string, unknown>
        const variant =
          typeof bucketObj.variant === 'string' ? bucketObj.variant.trim() : ''
        const strategyId =
          typeof bucketObj.strategy_id === 'string'
            ? bucketObj.strategy_id.trim()
            : ''
        const weightBps =
          typeof bucketObj.weight_bps === 'number' &&
          Number.isFinite(bucketObj.weight_bps)
            ? Math.trunc(bucketObj.weight_bps)
            : 0
        if (variant && strategyId && weightBps > 0 && weightBps <= 10000) {
          buckets.push({
            variant,
            strategy_id: strategyId,
            weight_bps: weightBps,
          })
        }
      }
      if (id) {
        const unitRaw = typeof exp.unit === 'string' ? exp.unit : ''
        const unit: AutoRouterBucketingUnit =
          unitRaw === 'user' || unitRaw === 'token_session'
            ? unitRaw
            : 'token'
        policy.experiment = {
          id,
          unit,
          buckets,
          ...(typeof exp.salt === 'string' && exp.salt.trim() !== ''
            ? { salt: exp.salt.trim() }
            : {}),
        }
      }
    }
    return policy
  } catch {
    return {}
  }
}

export function effectiveShadowStrategies(
  policy: AutoRouterTrafficPolicy
): string[] {
  const out: string[] = []
  for (const item of policy.shadow_strategies ?? []) {
    const trimmed = item.trim()
    if (trimmed && trimmed !== FALLBACK_DISABLED && !out.includes(trimmed)) {
      out.push(trimmed)
    }
  }
  if (policy.shadow_strategy) {
    const legacy = policy.shadow_strategy.trim()
    if (legacy && legacy !== FALLBACK_DISABLED && !out.includes(legacy)) {
      out.push(legacy)
    }
  }
  return out
}

export function serializeTrafficPolicy(policy: AutoRouterTrafficPolicy): string {
  const clean: AutoRouterTrafficPolicy = {}
  if (policy.active_strategy?.trim()) {
    clean.active_strategy = policy.active_strategy.trim()
  }
  if (policy.fallback_strategy?.trim()) {
    clean.fallback_strategy = policy.fallback_strategy.trim()
  }
  const shadows = effectiveShadowStrategies(policy)
  if (shadows.length > 0) {
    clean.shadow_strategies = shadows
  }
  if (policy.allowlist && policy.allowlist.length > 0) {
    clean.allowlist = policy.allowlist
  }
  if (policy.experiment && policy.experiment.id.trim()) {
    clean.experiment = {
      id: policy.experiment.id.trim(),
      ...(policy.experiment.salt?.trim()
        ? { salt: policy.experiment.salt.trim() }
        : {}),
      unit: policy.experiment.unit ?? 'token',
      buckets: policy.experiment.buckets,
    }
  }
  return JSON.stringify(clean)
}

export function bpsToPercent(bps: number): number {
  return Math.round(bps) / 100
}

export function percentToBps(percent: number): number {
  if (!Number.isFinite(percent)) return 0
  return Math.round(percent * 100)
}

export function generateRandomSalt(): string {
  const bytes = new Uint8Array(4)
  if (typeof crypto !== 'undefined' && typeof crypto.getRandomValues === 'function') {
    crypto.getRandomValues(bytes)
  } else {
    for (let i = 0; i < bytes.length; i++) {
      bytes[i] = Math.floor(Math.random() * 256)
    }
  }
  return Array.from(bytes, (b) => b.toString(16).padStart(2, '0')).join('')
}

/** Find references to a strategy ID in TrafficPolicy before deleting it. */
export function findStrategyPolicyUsages(
  strategyId: string,
  policy: AutoRouterTrafficPolicy
): string[] {
  const usages: string[] = []
  if (policy.active_strategy === strategyId) {
    usages.push('active_strategy')
  }
  if (policy.fallback_strategy === strategyId) {
    usages.push('fallback_strategy')
  }
  if (effectiveShadowStrategies(policy).includes(strategyId)) {
    usages.push('shadow_strategies')
  }
  if (policy.allowlist?.some((rule) => rule.strategy_id === strategyId)) {
    usages.push('allowlist')
  }
  if (
    policy.experiment?.buckets.some(
      (bucket) => bucket.strategy_id === strategyId
    )
  ) {
    usages.push('experiment')
  }
  return usages
}

export function changedOptions(
  previous: Record<string, string | number | boolean>,
  next: Record<string, string | number | boolean>
): UpdateOptionRequest[] {
  return Object.keys(next)
    .filter((name) => next[name] !== previous[name])
    .map((name) => ({ key: OPTION_PREFIX + name, value: next[name] }))
}
