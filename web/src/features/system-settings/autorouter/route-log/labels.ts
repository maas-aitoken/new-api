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

import type { RoutePresentationSchema } from './presentation'
import type {
  RoutePreviewOutcome,
  RouteResult,
  RouteTraceSkipped,
} from './types'

export type RouteTone = 'success' | 'warning' | 'danger' | 'info' | 'neutral'

/** Leaderboard-style scores and probabilities keep four decimals. */
export function formatScore(value?: number | null): string {
  return typeof value === 'number' && Number.isFinite(value)
    ? value.toFixed(4)
    : '-'
}

export function outcomeLabel(t: TFunction, outcome: string): string {
  return outcome === 'failed' ? t('Failed') : t('Routed')
}

export function outcomeTone(outcome: string): RouteTone {
  return outcome === 'failed' ? 'danger' : 'success'
}

export function judgmentLabel(t: TFunction, judgment: string): string {
  switch (judgment) {
    case 'live':
      return t('Classified just now')
    case 'live_failed':
      return t('Classifier failed')
    case 'cache':
      return t('Classification cached')
    case 'recent_failure':
      return t('Classifier failed recently')
    case 'session':
      return t('Followed the session')
    case 'compaction':
      return t('Context compaction')
    case 'no_instruction':
      return t('No instruction to classify')
    case 'unroutable':
      return t('No model available')
    case 'remote':
      return t('Strategy decision')
    case 'remote_failed':
      return t('Strategy failed')
    default:
      return judgment
  }
}

export function judgmentNote(t: TFunction, judgment: string): string {
  switch (judgment) {
    case 'live':
      return t('The classifier was called for this request.')
    case 'live_failed':
      return t(
        'The classifier was called and failed, so the route follows the previous instruction or the default models.'
      )
    case 'cache':
      return t(
        'The same instruction was classified before, so the cached answer was reused and the classifier was not called.'
      )
    case 'recent_failure':
      return t(
        'The classifier failed moments ago and is not retried yet, so the route follows the previous instruction or the default models.'
      )
    case 'session':
      return t(
        'The request follows the route of its session: it continues the previous task, or it is a sub-agent task without readable text.'
      )
    case 'compaction':
      return t(
        'A context compaction summarizes the conversation for the model that holds it, so it follows the route of its session.'
      )
    case 'no_instruction':
      return t('The request holds no readable instruction to classify.')
    case 'unroutable':
      return t(
        'None of the ranked models can serve this request, so the classifier was not called.'
      )
    case 'remote':
      return t(
        'Selected by a pluggable HTTP routing strategy using gateway candidate signals.'
      )
    case 'remote_failed':
      return t(
        'No strategy, including the built-in fallback, returned a valid decision.'
      )
    default:
      return ''
  }
}

export function judgmentTone(judgment: string): RouteTone {
  switch (judgment) {
    case 'live':
    case 'remote':
      return 'success'
    case 'cache':
    case 'session':
    case 'compaction':
      return 'info'
    case 'recent_failure':
      return 'warning'
    case 'live_failed':
    case 'remote_failed':
    case 'unroutable':
      return 'danger'
    default:
      return 'neutral'
  }
}

/** Why a capability-rejected model cannot serve: no declaration, or each dimension it falls short on. */
export function shortfallLabel(
  t: TFunction,
  skipped: RouteTraceSkipped
): string {
  if (skipped.undeclared) return t('No capability declaration')
  return (skipped.shortfalls ?? [])
    .map((shortfall) => {
      if (!shortfall.required) return shortfall.dimension
      if (!shortfall.supported) {
        return t('{{dimension}} requires {{required}}', shortfall)
      }
      return t(
        '{{dimension}} requires {{required}}, declares {{supported}}',
        shortfall
      )
    })
    .join('; ')
}

export function skipReasonLabel(t: TFunction, reason: string): string {
  switch (reason) {
    case 'token_limit':
      return t("Not allowed by the key's model list")
    case 'group_disabled':
      return t('Not enabled in the group')
    case 'no_channel':
      return t('No enabled channel serves it')
    case 'unpriced':
      return t('No price configured')
    case 'invalid_cost':
      return t('Invalid comparison cost')
    case 'capability':
      return t('Capabilities fall short of the request')
    case 'per_call':
      return t('Billed per call, so it cannot be compared by price')
    case 'client_reasoning':
      return t("Ruled out by the client's own reasoning settings")
    case 'unavailable':
      return t('Unavailable')
    case 'not_candidate':
      return t('Not among the gateway candidates')
    case 'scheduler_no_candidate':
      return t('The scheduler has no channel that can take it right now')
    default:
      return reason
  }
}

/** 为什么这次比价没拿到调度器预览的回答；回答了或没配调度器时为空串。 */
export function previewOutcomeLabel(
  t: TFunction,
  outcome?: RoutePreviewOutcome
): string {
  if (!outcome) {
    return ''
  }
  switch (outcome.status) {
    case 'answered':
      return ''
    case 'not_scheduler_decided':
      return t(
        'The scheduler does not pick the channel for this request (shadow mode, a canary miss or the kill switch), so every multiplier follows the native routing rules.'
      )
    case 'not_configured':
      return t(
        'The scheduler picks the channel for this request but has no address or token, so every multiplier follows the native routing rules.'
      )
    case 'circuit_open':
      return t(
        'The scheduler circuit is open, so the preview was not asked and every multiplier follows the native routing rules.'
      )
    case 'unsupported':
      return t(
        'The scheduler address does not serve /v1/preview (HTTP 404: the scheduler is too old, or a gateway in front of it only passes /v1/schedule), so every multiplier follows the native routing rules.'
      )
    case 'timeout':
      return t(
        'The scheduler preview timed out, so every multiplier follows the native routing rules.'
      )
    case 'failed':
      return outcome.http_status
        ? t(
            'The scheduler preview failed with HTTP {{status}}, so every multiplier follows the native routing rules.',
            { status: outcome.http_status }
          )
        : t(
            'The scheduler could not be reached for the preview, so every multiplier follows the native routing rules.'
          )
    case 'bad_response':
      return t(
        'The scheduler preview answer could not be used, so every multiplier follows the native routing rules.'
      )
    default:
      return outcome.status
  }
}

/** 调度器回答了预览、却没用上它给这个模型的答案的原因。 */
export function previewNoteLabel(t: TFunction, note: string): string {
  switch (note) {
    case 'not_cached':
      return t('The scheduler has not loaded this model yet')
    case 'error':
      return t('The scheduler could not place this model')
    case 'unusable_channel':
      return t('The channel the scheduler gave cannot be priced here')
    case 'over_limit':
      return t('Beyond the 64 models one preview can ask about')
    default:
      return note
  }
}

export function decisionErrorLabel(t: TFunction, error: string): string {
  switch (error) {
    case 'no_decision':
      return t('The classifier gave no answer')
    case 'no_difficulty':
      return t('The answer carries no difficulty')
    case 'invalid_task_type':
      return t('The task type is none of the options')
    default:
      return error
  }
}

export function ladderOutcomeLabel(
  t: TFunction,
  outcome: string,
  schema: RoutePresentationSchema = 'current'
): string {
  switch (outcome) {
    case 'compared':
      if (schema === 'legacy') return t('Picked by quality and price')
      if (schema === 'partial') return t('Compared models')
      return t('Picked by quality, cost, capacity and success')
    case 'first_available':
      return t('First servable model in list order')
    case 'none':
      return t('No servable model')
    case 'inherited':
      return t('Kept the previous route')
    default:
      return outcome
  }
}

export function routeSourceLabel(t: TFunction, source: string): string {
  switch (source) {
    case 'jev':
      return t('Classifier')
    case 'cache':
      return t('Cache')
    case 'inherit':
      return t('Previous route')
    case 'default':
      return t('Default models')
    case 'remote':
      return t('External strategy')
    default:
      return source
  }
}

export function fallbackReasonLabel(t: TFunction, reason: string): string {
  switch (reason) {
    case 'strategy_timeout':
      return t('Strategy timed out')
    case 'strategy_error':
      return t('Strategy call failed')
    case 'abstained':
      return t('Strategy abstained')
    case 'invalid_decision':
      return t('Returned ineligible model')
    case 'strategy_not_found':
      return t('Strategy not registered')
    case 'no_candidates':
      return t('No candidate in the strategy pool')
    case 'empty_response':
      return t('Empty strategy response')
    default:
      return reason
  }
}

export type RouteParamsMeta = {
  strategy?: string
  experiment?: string
  variant?: string
  fallback?: string
  cleanParams: string
}

export function parseRouteParamsMeta(raw: string): RouteParamsMeta {
  if (!raw || raw.trim() === '') {
    return { cleanParams: '' }
  }
  try {
    const parsed: unknown = JSON.parse(raw)
    if (
      typeof parsed !== 'object' ||
      parsed === null ||
      Array.isArray(parsed)
    ) {
      return { cleanParams: raw }
    }
    const obj = parsed as Record<string, unknown>
    const strategy =
      typeof obj._auto_strategy === 'string' ? obj._auto_strategy : undefined
    const experiment =
      typeof obj._auto_exp === 'string' ? obj._auto_exp : undefined
    const variant =
      typeof obj._auto_var === 'string' ? obj._auto_var : undefined
    const fallback =
      typeof obj._auto_fallback === 'string' ? obj._auto_fallback : undefined
    const rest: Record<string, unknown> = {}
    for (const [k, v] of Object.entries(obj)) {
      if (!k.startsWith('_auto_')) {
        rest[k] = v
      }
    }
    const cleanParams = Object.keys(rest).length > 0 ? JSON.stringify(rest) : ''
    return { strategy, experiment, variant, fallback, cleanParams }
  } catch {
    return { cleanParams: raw }
  }
}

/**
 * How the reasoning effort reached the model. A model that declares reasoning gets it
 * in the request body; any other carries it as a suffix of its name, and the bare name
 * means no variant existed, so the provider's own default effort applies.
 */
export function effortDeliveryNote(t: TFunction, result: RouteResult): string {
  if (result.effort_in_body) {
    switch (result.effort_action) {
      case 'set':
        return t(
          "Written into the request, replacing the client's own setting."
        )
      case 'strip':
        return t(
          "The model does not support reasoning, so the client's reasoning settings were removed."
        )
      default:
        return t("The client's own reasoning settings were left untouched.")
    }
  }
  if (result.resolved_model && result.resolved_model !== result.model) {
    return t('Sent as part of the model name.')
  }
  return t(
    'No model variant carries this effort, so the provider default applies.'
  )
}

export function preferenceLabel(t: TFunction, preference: string): string {
  switch (preference) {
    case 'capability':
      return t('Capability first')
    case 'balanced':
      return t('Balanced')
    case 'cost':
      return t('Cost first')
    case 'adaptive':
      return t('Decide per request')
    default:
      return preference
  }
}

/** The gateway's own sentence is a locale key; anything else is shown as it came. */
export function routeErrorLabel(t: TFunction, error: string): string {
  if (
    error === 'auto router found no available model for this token and group'
  ) {
    return t('auto router found no available model for this token and group')
  }
  return error
}

/** The inbound API names are proper nouns, so they are not translated. */
export function protocolLabel(protocol?: string): string {
  switch (protocol) {
    case 'chat':
      return 'Chat Completions'
    case 'responses':
      return 'Responses'
    case 'anthropic':
      return 'Anthropic Messages'
    default:
      return protocol ?? '-'
  }
}
