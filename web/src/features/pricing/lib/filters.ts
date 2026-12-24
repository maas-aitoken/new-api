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
import {
  SORT_OPTIONS,
  MODEL_ORDER_SORTS,
  FILTER_ALL,
  QUOTA_TYPES,
  QUOTA_TYPE_VALUES,
  ENDPOINT_TYPES,
  type QuotaTypeOption,
  type SortOption,
} from '../constants'
import type { ModelOrder, PricingModel } from '../types'
import { compileBillingExpression } from './billing-expression/parser'
import { visitExpression } from './billing-expression/types'
import {
  getCardExamplePrice,
  getDynamicPricingSummary,
  hasTaskUsageSchema,
  isUnconfiguredTaskUsageModel,
} from './dynamic-price'
import { isTokenBasedModel } from './model-helpers'
import { withBasePricing } from './plugin-pricing'
import { calculateTokenPrice } from './price'

export type PricingAdvancedFilters = {
  contextLength: string
  parameterCount: string
  releaseDate: string
}

const RANGE_LIMITS = [8192, 32768, 131072]

function parseParameterCount(value?: string): number | null {
  if (!value) return null
  const match = value
    .trim()
    .toUpperCase()
    .match(/([\d.]+)\s*([KMBT])?/)
  if (!match) return null
  const amount = Number(match[1])
  if (!Number.isFinite(amount)) return null
  const multiplier =
    { K: 1e3, M: 1e6, B: 1e9, T: 1e12 }[match[2] as 'K' | 'M' | 'B' | 'T'] ?? 1
  return amount * multiplier
}

function matchesRange(value: number | null, range: string): boolean {
  if (value == null || range === FILTER_ALL) return range === FILTER_ALL
  if (range === 'lte-8k') return value <= RANGE_LIMITS[0]
  if (range === '8k-32k') {
    return value > RANGE_LIMITS[0] && value <= RANGE_LIMITS[1]
  }
  if (range === '32k-128k') {
    return value > RANGE_LIMITS[1] && value <= RANGE_LIMITS[2]
  }
  if (range === 'gte-128k') return value >= RANGE_LIMITS[2]
  return true
}

function filterByRange(
  models: PricingModel[],
  range: string,
  getValue: (model: PricingModel) => number | null
): PricingModel[] {
  if (range === FILTER_ALL) return models
  return models.filter((model) => matchesRange(getValue(model), range))
}

function filterByParameterRange(
  models: PricingModel[],
  range: string
): PricingModel[] {
  if (range === FILTER_ALL) return models
  return models.filter((model) => {
    const value = parseParameterCount(model.parameter_count)
    if (value == null) return false
    if (range === 'lte-10b') return value <= 10e9
    if (range === '10b-50b') return value > 10e9 && value <= 50e9
    if (range === '50b-100b') return value > 50e9 && value <= 100e9
    if (range === 'gte-100b') return value >= 100e9
    return true
  })
}

export function hasValues(
  models: PricingModel[],
  getValues: (model: PricingModel) => unknown
): boolean {
  return models.some((model) => {
    const value = getValues(model)
    return Array.isArray(value)
      ? value.length > 0
      : value != null && value !== ''
  })
}

export const ADVANCED_RANGE_OPTIONS = [
  { value: 'lte-8k', label: '≤ 8K' },
  { value: '8k-32k', label: '8K–32K' },
  { value: '32k-128k', label: '32K–128K' },
  { value: 'gte-128k', label: '≥ 128K' },
] as const

export const PARAMETER_RANGE_OPTIONS = [
  { value: 'lte-10b', label: '≤ 10B' },
  { value: '10b-50b', label: '10B–50B' },
  { value: '50b-100b', label: '50B–100B' },
  { value: 'gte-100b', label: '≥ 100B' },
] as const

// ----------------------------------------------------------------------------
// Filter Utilities
// ----------------------------------------------------------------------------

/**
 * Filter models by search query
 */
export function filterBySearch(
  models: PricingModel[],
  query: string
): PricingModel[] {
  if (!query) return models

  const lowerQuery = query.toLowerCase()
  return models.filter(
    (m) =>
      m.model_name?.toLowerCase().includes(lowerQuery) ||
      m.description?.toLowerCase().includes(lowerQuery) ||
      m.tags?.toLowerCase().includes(lowerQuery) ||
      m.vendor_name?.toLowerCase().includes(lowerQuery)
  )
}

/**
 * Filter models by vendor
 */
export function filterByVendor(
  models: PricingModel[],
  vendor: string
): PricingModel[] {
  if (vendor === FILTER_ALL) return models
  return models.filter((m) => m.vendor_name === vendor)
}

/**
 * Filter models by group
 */
export function filterByGroup(
  models: PricingModel[],
  group: string
): PricingModel[] {
  if (group === FILTER_ALL) return models
  return models.filter((m) => m.enable_groups?.includes(group))
}

/** Pricing category of the active configuration, shared by filters and counts. */
export function getModelQuotaType(
  listedModel: PricingModel
): Exclude<QuotaTypeOption, 'all'> | undefined {
  const model = withBasePricing(listedModel)
  // Task-usage models retain their own category.
  if (hasTaskUsageSchema(model)) return QUOTA_TYPES.TASK

  if (model.billing_mode === 'tiered_expr' && model.billing_expr) {
    const compiled = compileBillingExpression(model.billing_expr)
    if (compiled.status === 'ready') {
      if (!compiled.functions.has('fixed')) return QUOTA_TYPES.TOKEN

      // Only models whose pricing leaves are all fixed count as per-request.
      let hasTokenPricing = false
      visitExpression(compiled.ast, (node) => {
        if (node.kind !== 'call' || node.name !== 'tier') return
        const price = node.args[1]
        if (price.kind !== 'call' || price.name !== 'fixed') {
          hasTokenPricing = true
        }
      })
      return hasTokenPricing ? QUOTA_TYPES.TOKEN : QUOTA_TYPES.REQUEST
    }
  }

  // Preserve legacy classification when the expression cannot be parsed.
  if (model.quota_type === QUOTA_TYPE_VALUES.TOKEN) return QUOTA_TYPES.TOKEN
  if (model.quota_type === QUOTA_TYPE_VALUES.REQUEST) {
    return QUOTA_TYPES.REQUEST
  }
  return undefined
}

/**
 * Filter models by quota type
 */
export function filterByQuotaType(
  models: PricingModel[],
  quotaType: string
): PricingModel[] {
  if (quotaType === QUOTA_TYPES.ALL) return models
  return models.filter((model) => getModelQuotaType(model) === quotaType)
}

/**
 * Filter models by endpoint type
 */
export function filterByEndpointType(
  models: PricingModel[],
  endpointType: string
): PricingModel[] {
  if (endpointType === ENDPOINT_TYPES.ALL) return models
  return models.filter((m) =>
    m.supported_endpoint_types?.includes(endpointType)
  )
}

type SortPriceKind = 'input' | 'output' | 'request'

const PRICE_SORTS: Partial<
  Record<SortOption, { kind: SortPriceKind; dir: 1 | -1 }>
> = {
  [SORT_OPTIONS.INPUT_PRICE_LOW]: { kind: 'input', dir: 1 },
  [SORT_OPTIONS.INPUT_PRICE_HIGH]: { kind: 'input', dir: -1 },
  [SORT_OPTIONS.OUTPUT_PRICE_LOW]: { kind: 'output', dir: 1 },
  [SORT_OPTIONS.OUTPUT_PRICE_HIGH]: { kind: 'output', dir: -1 },
  [SORT_OPTIONS.REQUEST_PRICE_LOW]: { kind: 'request', dir: 1 },
  [SORT_OPTIONS.REQUEST_PRICE_HIGH]: { kind: 'request', dir: -1 },
}

/**
 * Base USD price shown on the model card: input/output per 1M tokens, request
 * per call (task models use their first usage example). Undefined when the
 * model has no price of that kind.
 */
function getSortPrice(
  listedModel: PricingModel,
  kind: SortPriceKind
): number | undefined {
  const model = withBasePricing(listedModel)
  if (kind === 'request') {
    const example = getCardExamplePrice(model, { tokenUnit: 'M' })
    if (example) return example.total
  }
  const summary = getDynamicPricingSummary(model, { tokenUnit: 'M' })
  if (kind === 'request') {
    if (summary) {
      return summary.entries.find(
        (entry) => entry.field === 'fixedPrice' || entry.field === 'modelPrice'
      )?.value
    }
    return isTokenBasedModel(model) ? undefined : model.model_price
  }
  if (summary) {
    const field = kind === 'input' ? 'inputPrice' : 'outputPrice'
    return summary.entries.find(
      (entry) => entry.field === field && entry.unit === 'token'
    )?.value
  }
  if (!isTokenBasedModel(model) || isUnconfiguredTaskUsageModel(model)) {
    return undefined
  }
  return calculateTokenPrice(model, kind, 1)
}

function compareModelNames(a: PricingModel, b: PricingModel): number {
  return (a.model_name || '').localeCompare(b.model_name || '')
}

/**
 * Orders models for the usage sorts of the model square: most used first,
 * equal usage in plain string order like the server's list, and models
 * without usage by name like the rest of the square.
 */
export function compareModelUsage(
  a: { name: string; usage: number },
  b: { name: string; usage: number }
): number {
  if (a.usage !== b.usage) return b.usage - a.usage
  if (a.usage === 0) return a.name.localeCompare(b.name)
  if (a.name === b.name) return 0
  return a.name < b.name ? -1 : 1
}

/**
 * Sort models by specified option
 */
export function sortModels(
  models: PricingModel[],
  sortBy: string,
  modelOrder?: ModelOrder
): PricingModel[] {
  const sorted = [...models]

  const priceSort = PRICE_SORTS[sortBy as SortOption]
  if (priceSort) {
    // Extracting the price parses the billing expression, so compute once
    const price = new Map(
      sorted.map((m) => [m, getSortPrice(m, priceSort.kind)])
    )
    // Models without this kind of price stay last in both directions
    sorted.sort((a, b) => {
      const priceA = price.get(a)
      const priceB = price.get(b)
      if (priceA === undefined || priceB === undefined) {
        return Number(priceA === undefined) - Number(priceB === undefined)
      }
      return priceSort.dir * (priceA - priceB)
    })
    return sorted
  }

  if (MODEL_ORDER_SORTS.has(sortBy)) {
    // Models missing from the order follow it by name
    const order = modelOrder?.[sortBy as keyof ModelOrder] ?? []
    const rank = new Map(order.map((name, index) => [name, index]))
    sorted.sort(
      (a, b) =>
        (rank.get(a.model_name) ?? order.length) -
          (rank.get(b.model_name) ?? order.length) || compareModelNames(a, b)
    )
    return sorted
  }

  switch (sortBy) {
    case SORT_OPTIONS.NAME:
      sorted.sort(compareModelNames)
      break
  }

  return sorted
}

/**
 * Apply all filters and sorting to models
 */
export function filterAndSortModels(
  models: PricingModel[],
  filters: {
    search: string
    vendor: string
    group: string
    quotaType: string
    endpointType: string
    tag: string
    sortBy: string
    modelOrder?: ModelOrder
  }
): PricingModel[] {
  let result = filterBySearch(models, filters.search)
  result = filterByVendor(result, filters.vendor)
  result = filterByGroup(result, filters.group)
  result = filterByQuotaType(result, filters.quotaType)
  result = filterByEndpointType(result, filters.endpointType)
  result = filterByTag(result, filters.tag)
  result = sortModels(result, filters.sortBy, filters.modelOrder)

  return result
}

/**
 * Parse tags from comma-separated string
 */
export function parseTags(tagsString?: string): string[] {
  if (!tagsString) return []
  return tagsString
    .split(/[,;|\s]+/)
    .map((t) => t.trim())
    .filter(Boolean)
}

/**
 * Extract all unique tags from models
 */
export function extractAllTags(models: PricingModel[]): string[] {
  const tagSet = new Set<string>()

  models.forEach((model) => {
    if (model.tags) {
      const tags = parseTags(model.tags)
      tags.forEach((tag) => {
        tagSet.add(tag.toLowerCase())
      })
    }
  })

  return [...tagSet].sort((a, b) => a.localeCompare(b))
}

/**
 * Filter models by tag
 */
export function filterByTag(
  models: PricingModel[],
  tag: string
): PricingModel[] {
  if (tag === FILTER_ALL) return models

  const tagLower = tag.toLowerCase()
  return models.filter((m) => {
    if (!m.tags) return false
    const modelTags = parseTags(m.tags).map((t) => t.toLowerCase())
    return modelTags.includes(tagLower)
  })
}

export function filterByAdvanced(
  models: PricingModel[],
  filters: PricingAdvancedFilters
): PricingModel[] {
  let result = filterByRange(
    models,
    filters.contextLength,
    (model) => model.context_length ?? null
  )
  result = filterByParameterRange(result, filters.parameterCount)
  if (filters.releaseDate !== FILTER_ALL) {
    const days = Number(filters.releaseDate)
    const cutoff = Date.now() - days * 24 * 60 * 60 * 1000
    result = result.filter((model) => {
      const time = model.release_date
        ? Date.parse(model.release_date)
        : Number.NaN
      return Number.isFinite(time) && time >= cutoff
    })
  }
  return result
}
