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
import { ArrowDown, ArrowUp, ArrowUpDown } from 'lucide-react'
import { useState } from 'react'
import { useTranslation } from 'react-i18next'

import {
  StaticDataTable,
  staticDataTableClassNames as tableStyles,
  type StaticDataTableColumn,
} from '@/components/data-table'
import { Button } from '@/components/ui/button'
import { toIntlLocale } from '@/i18n/languages'
import { formatBillingCurrencyFromUSD } from '@/lib/currency'
import { formatNumber } from '@/lib/format'
import { cn } from '@/lib/utils'

import { formatScore, previewNoteLabel, previewOutcomeLabel } from './labels'
import { routePickSchema } from './presentation'
import { ErrorEntry, ToneBadge } from './route-process-parts'
import type {
  RouteAttemptStatus,
  RouteLogTruncation,
  RoutePick,
  RoutePickCandidate,
} from './types'

const priceFormat = { digitsLarge: 4, digitsSmall: 6, abbreviate: false }

type NumericCandidateKey =
  | 'score'
  | 'cost_score'
  | 'cost_penalty'
  | 'capacity'
  | 'success'
  | 'ttft_score'
  | 'ttft_penalty'
  | 'utility'
  | 'probability'
  | 'discount'

function scoreColumn(
  id: NumericCandidateKey,
  header: string
): StaticDataTableColumn<RoutePickCandidate> {
  return {
    id,
    header,
    className: 'h-9 text-right',
    cellClassName: tableStyles.topNumericCell,
    cell: (row) => formatScore(row[id]),
  }
}

/** 可点击排序的数值指标：质量、价格、比较成本、容量、成功；效用分是默认排序。 */
type SortableMetric = 'score' | 'price' | 'cost' | 'capacity' | 'success'

/** 降序 → 升序 → 默认（效用分降序）三态循环。 */
type SortState = { metric: SortableMetric; direction: 'desc' | 'asc' } | null

function candidateMetric(
  row: RoutePickCandidate,
  metric: SortableMetric
): number | undefined {
  let value: number | null | undefined
  if (metric === 'price') value = row.price
  else if (metric === 'cost') {
    value = row.cost_multiplier && row.cost != null ? row.cost : row.price
  } else value = row[metric]
  return typeof value === 'number' && Number.isFinite(value) ? value : undefined
}

function sortCandidates(
  band: RoutePickCandidate[],
  sort: SortState
): RoutePickCandidate[] {
  if (!sort) return band
  const { metric, direction } = sort
  const factor = direction === 'desc' ? -1 : 1
  return [...band].sort((a, b) => {
    const av = candidateMetric(a, metric)
    const bv = candidateMetric(b, metric)
    // 缺失值的行排末尾；其余按指标排，指标相同时保持效用分次序。
    if (av === undefined) return bv === undefined ? 0 : 1
    if (bv === undefined) return -1
    const diff = (av - bv) * factor
    if (diff !== 0) return diff
    const au =
      typeof a.utility === 'number' && Number.isFinite(a.utility)
        ? a.utility
        : undefined
    const bu =
      typeof b.utility === 'number' && Number.isFinite(b.utility)
        ? b.utility
        : undefined
    if (au === undefined) return bu === undefined ? 0 : 1
    if (bu === undefined) return -1
    return bu - au
  })
}

function sortableHeader(
  t: TFunction,
  title: string,
  metric: SortableMetric,
  sort: SortState,
  onToggle: (metric: SortableMetric) => void
): StaticDataTableColumn<RoutePickCandidate>['header'] {
  const active = sort?.metric === metric
  const direction = active && sort ? sort.direction : undefined
  let Icon = ArrowUpDown
  let directionLabel = ''
  if (direction === 'desc') {
    Icon = ArrowDown
    directionLabel = t('Descending')
  } else if (direction === 'asc') {
    Icon = ArrowUp
    directionLabel = t('Ascending')
  }
  return (
    <Button
      type='button'
      variant='ghost'
      size='sm'
      className='-ms-2 h-7 px-2 font-medium'
      aria-label={directionLabel ? `${title}: ${directionLabel}` : title}
      onClick={() => onToggle(metric)}
    >
      {title}
      <Icon
        className='text-muted-foreground ms-1 size-3.5'
        aria-hidden='true'
      />
    </Button>
  )
}

function countColumn(
  id: 'requests' | 'samples',
  header: string,
  locale: Intl.LocalesArgument
): StaticDataTableColumn<RoutePickCandidate> {
  return {
    id,
    header,
    className: 'h-9 text-right',
    cellClassName: tableStyles.topNumericCell,
    cell: (row) => {
      const value = row[id]
      return typeof value === 'number' && Number.isFinite(value)
        ? formatNumber(value, locale)
        : '-'
    },
  }
}

function formatSeconds(ms: number | undefined, locale: Intl.LocalesArgument) {
  return typeof ms === 'number' && Number.isFinite(ms) && ms > 0
    ? `${formatNumber(ms / 1000, locale)} s`
    : '-'
}

function formatPrice(value?: number): string {
  return typeof value === 'number' && Number.isFinite(value)
    ? formatBillingCurrencyFromUSD(value, priceFormat)
    : '-'
}

function comparedPrice(row: RoutePickCandidate): string {
  if (row.cost_multiplier && row.cost != null) {
    return formatPrice(row.cost)
  }
  return formatPrice(row.price)
}

function costSourceLabel(t: TFunction, row: RoutePickCandidate): string {
  switch (row.cost_source) {
    case 'scheduler':
      return t('Scheduler picks channel #{{id}}', { id: row.channel_id })
    case 'affinity':
      return t('Session bound to channel #{{id}}', { id: row.channel_id })
    default:
      if (row.channel_id) {
        return t('Only channel #{{id}}', { id: row.channel_id })
      }
      return t('Expected over {{count}} channels', { count: row.channels ?? 0 })
  }
}

/** The compared candidates, described by the algorithm that actually produced the log. */
export function PickTable(props: {
  pick: RoutePick
  truncated?: RouteLogTruncation
  /** What became of each model that served an attempt; without it the chosen model is the one that served. */
  outcomes?: ReadonlyMap<string, RouteAttemptStatus>
  onOpenErrorLog?: () => void
}) {
  const { t, i18n } = useTranslation()
  const [sortState, setSortState] = useState<{
    pick: RoutePick
    sort: SortState
  } | null>(null)
  const locale = toIntlLocale(i18n.resolvedLanguage || i18n.language)
  const pick = props.pick
  const rowOutcome = (
    row: RoutePickCandidate
  ): RouteAttemptStatus | undefined => {
    if (props.outcomes) return props.outcomes.get(row.model)
    return row.model === pick.chosen ? 'succeeded' : undefined
  }
  const sort = sortState?.pick === pick ? sortState.sort : null
  const band = Array.isArray(pick.band) ? pick.band : []
  const schema = routePickSchema(pick)
  const comparesCost = band.some((row) => (row.cost_multiplier ?? 0) > 0)
  const hasRequestShareCapacity = band.some(
    (row) => typeof row.requests === 'number' && Number.isFinite(row.requests)
  )
  const hasCapacityPremium = band.some((row) => (row.capacity_premium ?? 0) > 0)
  const hasTtft = band.some((row) => (row.ttft_samples ?? 0) > 0)
  const previewOutcome = previewOutcomeLabel(t, pick.preview)
  const bandTruncation = props.truncated?.collections?.['result.pick.band']
  const deterministic = typeof pick.cost_scale === 'number'
  const omittedProbability = bandTruncation?.omitted_probability
  const rows = sortCandidates(band, sort)
  const toggleSort = (metric: SortableMetric) => {
    setSortState((current) => {
      const currentSort = current?.pick === pick ? current.sort : null
      if (currentSort?.metric !== metric) {
        return { pick, sort: { metric, direction: 'desc' } }
      }
      if (currentSort.direction === 'desc') {
        return { pick, sort: { metric, direction: 'asc' } }
      }
      return null
    })
  }

  const columns: StaticDataTableColumn<RoutePickCandidate>[] = [
    {
      id: 'model',
      header: t('Model'),
      className: 'h-9',
      cellClassName: 'py-2',
      cell: (row) => {
        const outcome = rowOutcome(row)
        return (
          <div className='flex flex-col items-start gap-0.5'>
            <div className='flex flex-wrap items-center gap-1.5'>
              <span className='font-mono'>{row.model}</span>
              {outcome === 'succeeded' && (
                <ToneBadge tone='success' label={t('Chosen')} />
              )}
            </div>
            {outcome === 'failed' && (
              <ErrorEntry onOpenErrorLog={props.onOpenErrorLog} />
            )}
          </div>
        )
      },
    },
    {
      ...scoreColumn(
        'score',
        schema === 'legacy' ? t('Leaderboard score') : t('Quality')
      ),
      header: sortableHeader(
        t,
        schema === 'legacy' ? t('Leaderboard score') : t('Quality'),
        'score',
        sort,
        toggleSort
      ),
    },
    {
      id: 'price',
      header: sortableHeader(
        t,
        t('Price per million tokens'),
        'price',
        sort,
        toggleSort
      ),
      className: 'h-9 text-right',
      cellClassName: tableStyles.topNumericCell,
      cell: (row) => formatPrice(row.price),
    },
  ]

  if (comparesCost) {
    columns.push(
      {
        id: 'cost_multiplier',
        header: t('Cost multiplier'),
        className: 'h-9 text-right',
        cellClassName: tableStyles.topNumericCell,
        cell: (row) =>
          row.cost_multiplier ? (
            <div className='flex flex-col items-end'>
              <span>× {formatScore(row.cost_multiplier)}</span>
              <span className='text-muted-foreground text-xs font-normal'>
                {costSourceLabel(t, row)}
              </span>
              {row.preview && (
                <span className='text-muted-foreground text-xs font-normal'>
                  {previewNoteLabel(t, row.preview)}
                </span>
              )}
            </div>
          ) : (
            '-'
          ),
      },
      {
        id: 'cost',
        header: sortableHeader(t, t('Compared cost'), 'cost', sort, toggleSort),
        className: 'h-9 text-right',
        cellClassName: tableStyles.topNumericCell,
        cell: comparedPrice,
      }
    )
  }
  if (hasCapacityPremium) {
    columns.push({
      id: 'capacity_premium',
      header: t('Capacity premium'),
      className: 'h-9 text-right',
      cellClassName: tableStyles.topNumericCell,
      cell: (row) =>
        row.capacity_premium ? (
          <div className='flex flex-col items-end'>
            <span>× {formatScore(row.capacity_premium)}</span>
            <span className='text-muted-foreground text-xs font-normal'>
              {t('Pool pressure')}{' '}
              {typeof row.capacity_pressure === 'number' &&
              Number.isFinite(row.capacity_pressure)
                ? `${Math.round(row.capacity_pressure * 100)}%`
                : '-'}
            </span>
          </div>
        ) : (
          '-'
        ),
    })
  }

  if (schema === 'current') {
    if (deterministic) {
      columns.push(scoreColumn('cost_penalty', t('Cost penalty')))
    } else {
      columns.push(scoreColumn('cost_score', t('Cost score')))
    }
    columns.push(
      {
        ...scoreColumn('capacity', t('Capacity')),
        header: sortableHeader(t, t('Capacity'), 'capacity', sort, toggleSort),
      },
      {
        ...scoreColumn('success', t('Success')),
        header: sortableHeader(t, t('Success'), 'success', sort, toggleSort),
      }
    )
    if (hasRequestShareCapacity) {
      columns.push(countColumn('requests', t('Requests'), locale))
    }
    columns.push(countColumn('samples', t('Samples'), locale))
    if (hasTtft) {
      columns.push(
        {
          id: 'ttft_ms',
          header: t('TTFT'),
          className: 'h-9 text-right',
          cellClassName: tableStyles.topNumericCell,
          cell: (row) => formatSeconds(row.ttft_ms, locale),
        },
        scoreColumn('ttft_score', t('TTFT score')),
        scoreColumn('ttft_penalty', t('TTFT penalty'))
      )
    }
  } else if (schema === 'legacy') {
    columns.push(scoreColumn('discount', t('Price discount')))
  }
  columns.push({
    ...scoreColumn(
      'utility',
      schema === 'legacy' ? t('Score after discount') : t('Utility')
    ),
    cellClassName: cn(tableStyles.topNumericCell, 'font-semibold'),
  })
  if (schema === 'current' && !deterministic) {
    columns.push(scoreColumn('probability', t('Probability')))
  }
  return (
    <div className='space-y-1'>
      {schema === 'current' && pick.dimensions && (
        <p className='text-muted-foreground text-xs'>
          {deterministic
            ? t(
                'Quality {{quality}}, cost {{cost}}, capacity {{capacity}} and success {{success}}.',
                {
                  quality: formatScore(pick.dimensions.quality),
                  cost: formatScore(pick.dimensions.cost),
                  capacity: formatScore(pick.dimensions.capacity),
                  success: formatScore(pick.dimensions.success),
                }
              )
            : t(
                'Quality {{quality}}, cost {{cost}}, capacity {{capacity}} and success {{success}}; sampling temperature {{temperature}}.',
                {
                  quality: formatScore(pick.dimensions.quality),
                  cost: formatScore(pick.dimensions.cost),
                  capacity: formatScore(pick.dimensions.capacity),
                  success: formatScore(pick.dimensions.success),
                  temperature: formatScore(pick.dimensions.temperature),
                }
              )}
          {comparesCost
            ? ` ${t('The cost multiplier never changes what the user is billed.')}`
            : null}
        </p>
      )}
      {schema === 'current' &&
        typeof pick.need === 'number' &&
        Number.isFinite(pick.need) && (
          <p className='text-muted-foreground text-xs'>
            {pick.need_from_difficulty
              ? t(
                  'Capability need {{need}} from task difficulty sets the capability and cost weights.',
                  { need: formatScore(pick.need) }
                )
              : t(
                  'No task difficulty was available, so the neutral capability need {{need}} applies.',
                  { need: formatScore(pick.need) }
                )}
          </p>
        )}
      {schema === 'current' && deterministic && (
        <p className='text-muted-foreground text-xs'>
          {t(
            'Quality scale {{qualityScale}}. Cost tolerance {{costScale}} per million tokens. Capacity penalty coefficient {{capacityPenalty}}, success penalty coefficient {{successPenalty}}.',
            {
              qualityScale: formatScore(pick.quality_scale),
              costScale: formatPrice(pick.cost_scale),
              capacityPenalty: formatScore(pick.capacity_penalty),
              successPenalty: formatScore(pick.success_penalty),
            }
          )}
        </p>
      )}
      {schema === 'current' && hasTtft && (
        <p className='text-muted-foreground text-xs'>
          {pick.ttft_reference_ms
            ? t(
                'TTFT score is the fastest TTFT {{reference}} divided by each model’s own; a model loses (1 - score) times the latency weight {{penalty}}.',
                {
                  reference: formatSeconds(pick.ttft_reference_ms, locale),
                  penalty: formatScore(pick.ttft_penalty),
                }
              )
            : t(
                'Fewer than two models have enough TTFT samples, so TTFT did not affect this pick.'
              )}
        </p>
      )}
      {schema === 'current' && (
        <p className='text-muted-foreground text-xs'>
          {t(
            hasRequestShareCapacity
              ? 'Capacity is one minus the request share. Success adds four prior successes to the measured outcomes; Samples shows the evidence strength.'
              : 'Capacity is the lowest remaining fraction of configured RPM, TPM and in-flight limits. Scheduler and affinity use their concrete channel; native estimates use first-attempt probabilities. No effective limit or estimate means full capacity; an exhausted pool means none.'
          )}
        </p>
      )}
      {schema === 'legacy' && (
        <p className='text-muted-foreground text-xs'>
          {typeof pick.weight === 'number' && Number.isFinite(pick.weight)
            ? t(
                'Candidates within {{weight}} of the best score, ranked by score after the price discount.',
                { weight: formatScore(pick.weight) }
              )
            : t('Picked by quality and price')}
          {comparesCost
            ? ` ${t('The discount uses the compared cost: the user price times the cost multiplier of the channel the first attempt lands on. The multiplier never changes what the user is billed.')}`
            : null}
        </p>
      )}
      {hasCapacityPremium && (
        <p className='text-muted-foreground text-xs'>
          {t(
            'The capacity premium raises the compared cost when the pool is close to its RPM, TPM or in-flight limit, so traffic shifts to models with headroom. Pools without a limit have no premium, and it never changes what the user is billed.'
          )}
        </p>
      )}
      {previewOutcome && (
        <p className='text-muted-foreground text-xs'>{previewOutcome}</p>
      )}
      {bandTruncation && (
        <>
          <p className='text-muted-foreground text-xs'>
            {deterministic ||
            typeof omittedProbability !== 'number' ||
            !Number.isFinite(omittedProbability)
              ? t('Showing {{kept}} of {{total}} compared models.', {
                  kept: bandTruncation.kept,
                  total: bandTruncation.total,
                })
              : t(
                  'Showing {{kept}} of {{total}} compared models; omitted sampling probability {{probability}}.',
                  {
                    kept: bandTruncation.kept,
                    total: bandTruncation.total,
                    probability: formatScore(omittedProbability),
                  }
                )}
          </p>
          <p className='text-muted-foreground text-xs'>
            {deterministic
              ? t(
                  'Retained candidates keep their scores from the full comparison.'
                )
              : t(
                  'Retained candidates keep their scores and probabilities from the full comparison.'
                )}
          </p>
        </>
      )}
      <StaticDataTable
        className={tableStyles.sectionContainer}
        headerRowClassName={tableStyles.mutedHeaderRow}
        columns={columns}
        data={rows}
        getRowKey={(row) => row.model}
        getRowClassName={(row) => {
          const outcome = rowOutcome(row)
          return cn(
            outcome === 'succeeded' && 'bg-success/10',
            outcome === 'failed' && 'bg-destructive/10'
          )
        }}
      />
    </div>
  )
}
