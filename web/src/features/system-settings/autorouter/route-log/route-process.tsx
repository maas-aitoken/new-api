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
import { Info } from 'lucide-react'
import { useTranslation } from 'react-i18next'

import { EmptyState } from '@/components/empty-state'
import { Alert, AlertDescription } from '@/components/ui/alert'

import { ContinuationStep, ModeStep, ValidityStep } from './decision-steps'
import { JudgmentStep, RequestStep } from './input-steps'
import {
  detailShadows,
  routeProcessSteps,
  type RouteProcessStepId,
} from './process'
import { EffortStep, ResultStep } from './result-steps'
import { SelectionStep } from './selection-step'
import {
  autorouterdRecord,
  withAutorouterdRecord,
  type AutorouterdRecord,
} from './strategy-record'
import {
  ShadowComparisonStep,
  StrategyGovernanceStep,
  StrategyTraceStep,
  TopKDecisionsStep,
} from './strategy-steps'
import type {
  RouteLogDetail,
  RouteLogScope,
  RouteLogTruncation,
} from './types'

function TruncationNotice(props: { truncated?: RouteLogTruncation }) {
  const { t } = useTranslation()
  const fields = props.truncated?.fields ?? []
  const strings = props.truncated?.strings ?? []
  const collections = Object.entries(props.truncated?.collections ?? {}).filter(
    ([path]) => path !== 'result.pick.band'
  )
  const reason = props.truncated?.reason
  if (
    !reason &&
    fields.length === 0 &&
    strings.length === 0 &&
    collections.length === 0
  ) {
    return null
  }

  return (
    <Alert>
      <Info />
      <AlertDescription>
        <p>
          {reason === 'encoding_error'
            ? t(
                'The original routing detail could not be encoded; only the readable core is shown.'
              )
            : t(
                'Some routing details were omitted or shortened to fit the log.'
              )}
        </p>
        {collections.map(([path, summary]) => (
          <p key={path} className='font-mono break-all'>
            {path}: {summary.kept}/{summary.total}
          </p>
        ))}
        {fields.length > 0 && (
          <p className='font-mono break-all'>{fields.join(', ')}</p>
        )}
        {strings.length > 0 && (
          <p className='font-mono break-all'>{strings.join(', ')}</p>
        )}
      </AlertDescription>
    </Alert>
  )
}

function ProcessStep(props: {
  id: RouteProcessStepId
  detail: RouteLogDetail
  record: AutorouterdRecord | null
  hasSelection: boolean
  onOpenErrorLog?: () => void
}) {
  const { result, trace, attempts, error, truncated, langfuse_trace_url } =
    props.detail
  switch (props.id) {
    case 'request':
      return trace?.request ? <RequestStep request={trace.request} /> : null
    case 'strategy':
      return result ? (
        <StrategyGovernanceStep result={result} record={props.record} />
      ) : null
    case 'judgment':
      return trace ? (
        <JudgmentStep
          trace={trace}
          result={result}
          langfuseTraceUrl={langfuse_trace_url}
        />
      ) : null
    case 'validity':
      return trace?.validity ? <ValidityStep validity={trace.validity} /> : null
    case 'continuation':
      return trace?.continuation ? (
        <ContinuationStep
          continuation={trace.continuation}
          pressure={trace.previous_pressure}
        />
      ) : null
    case 'mode':
      return trace?.mode ? <ModeStep mode={trace.mode} /> : null
    case 'decisions':
      return props.detail.decisions?.length ? (
        <TopKDecisionsStep
          decisions={props.detail.decisions}
          attempts={attempts}
          chosenModel={result?.model}
        />
      ) : null
    case 'selection':
      return (
        <SelectionStep
          ladder={trace?.ladder}
          attempts={attempts}
          pick={
            props.record || !props.detail.decisions?.length
              ? result?.pick
              : undefined
          }
          pressure={trace?.continuation ? undefined : trace?.previous_pressure}
          failedModels={trace?.failed_models}
          truncated={truncated}
          onOpenErrorLog={props.onOpenErrorLog}
        />
      )
    case 'effort':
      return trace?.effort ? (
        <EffortStep effort={trace.effort} result={result} />
      ) : null
    case 'result':
      return (
        <ResultStep
          result={result}
          error={error}
          unroutable={trace?.unroutable?.reasons}
          pick={
            props.hasSelection || props.detail.decisions?.length
              ? undefined
              : result?.pick
          }
          truncated={truncated}
        />
      )
    case 'shadow': {
      const shadows = detailShadows(props.detail)
      return shadows.length > 0 ? (
        <ShadowComparisonStep shadows={shadows} />
      ) : null
    }
    case 'strategy_trace':
      return props.detail.strategy_trace !== undefined ? (
        <StrategyTraceStep traceData={props.detail.strategy_trace} />
      ) : null
  }
}

export function RouteProcess(props: {
  detail: RouteLogDetail
  scope?: RouteLogScope
  onOpenErrorLog?: () => void
}) {
  const { t } = useTranslation()
  const scope = props.scope ?? 'all'
  const detail = withAutorouterdRecord(props.detail)
  const record = autorouterdRecord(props.detail.strategy_trace)
  const empty =
    !detail.result &&
    !detail.trace &&
    !detail.decisions?.length &&
    !detail.attempts?.length &&
    detailShadows(detail).length === 0 &&
    !detail.error
  const steps = routeProcessSteps(detail, scope)
  const hasSelection = steps.includes('selection')
  return (
    <div className='space-y-4'>
      <TruncationNotice truncated={detail.truncated} />
      {empty ? (
        <EmptyState
          title={t('No routing process details were stored for this request')}
          className='min-h-40'
        />
      ) : (
        steps.map((id) => (
          <ProcessStep
            key={id}
            id={id}
            detail={detail}
            record={record}
            hasSelection={hasSelection}
            onOpenErrorLog={props.onOpenErrorLog}
          />
        ))
      )}
    </div>
  )
}
