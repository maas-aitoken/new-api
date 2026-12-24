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
import { Code2, GitCompareArrows, ListOrdered, Split } from 'lucide-react'
import { useTranslation } from 'react-i18next'

import { CopyButton } from '@/components/copy-button'
import { Badge } from '@/components/ui/badge'

import { fallbackReasonLabel, formatScore } from './labels'
import {
  Facts,
  StepFrame,
  ToneBadge,
  type FactRow,
} from './route-process-parts'
import type { AutorouterdRecord } from './strategy-record'
import type {
  RouteAttempt,
  RouteDecisionItem,
  RouteResult,
  RouteShadowSummary,
} from './types'

export function StrategyGovernanceStep(props: {
  result: RouteResult
  record?: AutorouterdRecord | null
}) {
  const { t } = useTranslation()
  const r = props.result
  const record = props.record
  const rows: FactRow[] = []
  if (r.strategy_id) {
    rows.push([
      t('Strategy'),
      <span key='strat' className='font-mono font-medium'>
        {r.strategy_id}
      </span>,
    ])
  }
  if (r.experiment_id || r.variant) {
    rows.push([
      t('Experiment'),
      <span key='exp' className='font-mono'>
        {[r.experiment_id, r.variant].filter(Boolean).join(' : ')}
      </span>,
    ])
  }
  if (typeof r.strategy_latency_ms === 'number' && r.strategy_latency_ms > 0) {
    rows.push([t('Strategy latency'), `${r.strategy_latency_ms} ms`])
  }
  if (record) {
    rows.push(
      [
        t('Build'),
        <span key='build' className='font-mono'>
          {record.build}
        </span>,
      ],
      [
        t('Config fingerprint'),
        <span key='config' className='font-mono'>
          {record.config}
        </span>,
      ],
      [
        t('Catalog version'),
        <span key='catalog' className='font-mono'>
          {record.catalog_version || '-'}
        </span>,
      ]
    )
    if (record.ranking) {
      rows.push([
        t('Ranking snapshot'),
        <span key='ranking' className='font-mono'>
          {record.ranking}
        </span>,
      ])
    }
    rows.push([t('Strategy compute time'), `${record.elapsed_ms} ms`])
  }
  if (r.fallback_from) {
    rows.push([
      t('Automatic fallback'),
      <span key='fb' className='text-amber-600 dark:text-amber-400'>
        {t('Fell back from {{from}} ({{reason}})', {
          from: r.fallback_from,
          reason: fallbackReasonLabel(t, r.fallback_reason ?? ''),
        })}
      </span>,
    ])
  }
  if (rows.length === 0) return null

  return (
    <StepFrame icon={Split} title={t('Traffic split and strategy')}>
      <Facts rows={rows} />
    </StepFrame>
  )
}

export function TopKDecisionsStep(props: {
  decisions: RouteDecisionItem[]
  attempts?: RouteAttempt[]
  chosenModel?: string
}) {
  const { t } = useTranslation()
  const attemptByModel = new Map<string, string>()
  for (const att of props.attempts ?? []) {
    const m = att.route?.model || att.resolved_model
    if (m) attemptByModel.set(m, att.status)
  }

  return (
    <StepFrame icon={ListOrdered} title={t('Strategy Top-K candidates')}>
      <div className='border-border overflow-x-auto rounded-md border'>
        <table className='w-full text-left text-xs'>
          <thead className='bg-muted/50 text-muted-foreground border-b'>
            <tr>
              <th className='px-2.5 py-1.5 font-medium'>#</th>
              <th className='px-2.5 py-1.5 font-medium'>{t('Model')}</th>
              <th className='px-2.5 py-1.5 font-medium'>{t('Effort')}</th>
              <th className='px-2.5 py-1.5 font-medium'>{t('Score')}</th>
              <th className='px-2.5 py-1.5 font-medium'>{t('Reason')}</th>
              <th className='px-2.5 py-1.5 font-medium'>{t('Status')}</th>
            </tr>
          </thead>
          <tbody className='divide-border divide-y'>
            {props.decisions.map((item, index) => {
              const status = attemptByModel.get(item.model)
              const selected = !status && props.chosenModel === item.model
              let statusBadge = <Badge variant='outline'>{t('Standby')}</Badge>
              if (status === 'failed') {
                statusBadge = <ToneBadge tone='danger' label={t('Failed')} />
              } else if (status === 'succeeded' || selected) {
                statusBadge = <ToneBadge tone='success' label={t('Selected')} />
              }
              return (
                <tr key={item.model}>
                  <td className='text-muted-foreground px-2.5 py-1.5 font-mono'>
                    {index + 1}
                  </td>
                  <td className='px-2.5 py-1.5 font-mono font-medium'>
                    {item.model}
                  </td>
                  <td className='px-2.5 py-1.5 font-mono'>
                    {item.effort_mode === 'strip'
                      ? 'strip'
                      : item.effort || item.effort_mode || '-'}
                  </td>
                  <td className='px-2.5 py-1.5 font-mono'>
                    {typeof item.score === 'number'
                      ? formatScore(item.score)
                      : '-'}
                  </td>
                  <td className='text-muted-foreground px-2.5 py-1.5 font-mono'>
                    {item.reason || '-'}
                  </td>
                  <td className='px-2.5 py-1.5'>{statusBadge}</td>
                </tr>
              )
            })}
          </tbody>
        </table>
      </div>
    </StepFrame>
  )
}

export function ShadowComparisonStep(props: { shadows: RouteShadowSummary[] }) {
  const { t } = useTranslation()
  if (props.shadows.length === 0) return null

  return (
    <StepFrame icon={GitCompareArrows} title={t('Shadow sidecar comparison')}>
      <div className='border-border overflow-x-auto rounded-md border'>
        <table className='w-full text-left text-xs'>
          <thead className='bg-muted/50 text-muted-foreground border-b'>
            <tr>
              <th className='px-2.5 py-1.5 font-medium'>
                {t('Shadow strategy')}
              </th>
              <th className='px-2.5 py-1.5 font-medium'>{t('Shadow model')}</th>
              <th className='px-2.5 py-1.5 font-medium'>{t('Task type')}</th>
              <th className='px-2.5 py-1.5 font-medium'>
                {t('Shadow latency')}
              </th>
              <th className='px-2.5 py-1.5 font-medium'>{t('Status')}</th>
            </tr>
          </thead>
          <tbody className='divide-border divide-y'>
            {props.shadows.map((sh) => {
              let verdictTone: 'success' | 'warning' | 'danger' | 'neutral' =
                'warning'
              let verdictText = t('Diverged from live')
              if (sh.error) {
                verdictTone = 'danger'
                verdictText = t('Shadow error')
              } else if (sh.abstained) {
                verdictTone = 'neutral'
                verdictText = t('Abstained')
              } else if (sh.agreed_with_live) {
                verdictTone = 'success'
                verdictText = t('Agreed with live')
              }
              let modelLabel = '-'
              if (sh.model) {
                modelLabel = sh.effort ? `${sh.model} (${sh.effort})` : sh.model
              }
              return (
                <tr key={sh.strategy_id}>
                  <td className='px-2.5 py-1.5 font-mono font-medium'>
                    {sh.strategy_id}
                  </td>
                  <td className='px-2.5 py-1.5 font-mono'>{modelLabel}</td>
                  <td className='text-muted-foreground px-2.5 py-1.5 font-mono'>
                    {sh.task_type || '-'}
                  </td>
                  <td className='px-2.5 py-1.5 font-mono'>
                    {sh.latency_ms} ms
                  </td>
                  <td className='px-2.5 py-1.5'>
                    <ToneBadge tone={verdictTone} label={verdictText} />
                    {sh.error ? (
                      <p className='text-destructive mt-1 font-mono text-[11px] break-words'>
                        {sh.error}
                      </p>
                    ) : null}
                  </td>
                </tr>
              )
            })}
          </tbody>
        </table>
      </div>
    </StepFrame>
  )
}

export function StrategyTraceStep(props: { traceData: unknown }) {
  const { t } = useTranslation()
  const formatted = JSON.stringify(props.traceData, null, 2)
  if (!formatted) return null

  return (
    <StepFrame icon={Code2} title={t('Strategy diagnostic trace')}>
      <details className='border-border rounded-md border'>
        <summary className='cursor-pointer px-3 py-1.5 text-xs font-medium select-none'>
          {t('View raw strategy_trace JSON')}
        </summary>
        <div className='border-border space-y-2 border-t p-3'>
          <div className='flex justify-end'>
            <CopyButton
              value={formatted}
              variant='outline'
              size='sm'
              tooltip={t('Copy JSON')}
            >
              {t('Copy')}
            </CopyButton>
          </div>
          <pre className='bg-muted/40 max-h-60 overflow-auto rounded p-2 font-mono text-[11px] leading-relaxed'>
            {formatted}
          </pre>
        </div>
      </details>
    </StepFrame>
  )
}
