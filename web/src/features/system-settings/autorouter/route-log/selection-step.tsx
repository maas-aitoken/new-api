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
import { ListOrdered } from 'lucide-react'
import type { ReactNode } from 'react'
import { useTranslation } from 'react-i18next'

import { cn } from '@/lib/utils'

import {
  formatScore,
  ladderOutcomeLabel,
  shortfallLabel,
  skipReasonLabel,
} from './labels'
import { PickTable } from './pick-table'
import { routePickSchema, type RoutePresentationSchema } from './presentation'
import { ErrorEntry, StepFrame } from './route-process-parts'
import type {
  RouteAttempt,
  RouteAttemptStatus,
  RoutePick,
  RoutePreviousPressure,
  RouteTraceStep,
} from './types'

function attemptModel(attempt: RouteAttempt): string {
  return attempt.route?.model || attempt.resolved_model || ''
}

function attemptLadder(
  attempt: RouteAttempt,
  initialLadder?: RouteTraceStep[]
): RouteTraceStep[] | undefined {
  if (attempt.ladder && attempt.ladder.length > 0) return attempt.ladder
  return attempt.retry_index === 0 ? initialLadder : undefined
}

function RoutedModel(props: {
  model: string
  status?: RouteAttemptStatus
  /** Rendered under the model when the attempt failed; omitted when the candidate table below already shows it. */
  error?: ReactNode
}) {
  const failed = props.status === 'failed'
  return (
    <span className='inline-flex flex-col items-start'>
      <span
        className={cn(
          'font-mono font-medium',
          failed ? 'text-destructive' : 'text-success'
        )}
      >
        → {props.model}
      </span>
      {failed && props.error}
    </span>
  )
}

function StepSummary(props: {
  step: RouteTraceStep
  schema: RoutePresentationSchema
  status?: RouteAttemptStatus
  error?: ReactNode
}) {
  const { t } = useTranslation()
  const step = props.step
  const profile = step.profile || t('Default models')

  return (
    <div className='space-y-1'>
      <div className='flex flex-wrap items-start gap-x-2 text-xs'>
        <span className='font-mono font-medium'>{profile}</span>
        {step.models ? (
          <span className='text-muted-foreground'>
            {t('{{count}} models ranked', { count: step.models })}
          </span>
        ) : null}
        <span className='text-muted-foreground'>
          {ladderOutcomeLabel(t, step.outcome, props.schema)}
        </span>
        {step.model && (
          <RoutedModel
            model={step.model}
            status={props.status}
            error={props.error}
          />
        )}
      </div>
    </div>
  )
}

/** The models that scored high enough to matter but could not be picked, and why. */
function SkippedModels(props: { step: RouteTraceStep }) {
  const { t } = useTranslation()
  // 会话里失败过的模型已经在顶部汇总里列出，名单里不再重复。
  const skipped = (props.step.skipped ?? []).filter(
    (item) => item.reason !== 'conversation_failed'
  )
  if (skipped.length === 0 && !props.step.skipped_more) return null
  return (
    <div className='space-y-1'>
      <p className='text-muted-foreground text-xs font-medium'>
        {t('Skipped')}
      </p>
      <ul className='space-y-0.5 text-xs break-words'>
        {skipped.map((item) => {
          const shortfall = shortfallLabel(t, item)
          return (
            <li key={item.model}>
              <span className='font-mono'>{item.model}</span>
              {item.score > 0 && (
                <span className='text-muted-foreground font-mono'>
                  {' '}
                  {formatScore(item.score)}
                </span>
              )}
              <span className='text-muted-foreground'>
                {' · '}
                {skipReasonLabel(t, item.reason)}
              </span>
              {shortfall && <span className='font-mono'> · {shortfall}</span>}
            </li>
          )
        })}
        {props.step.skipped_more ? (
          <li className='text-muted-foreground'>
            {t('And {{count}} more models', {
              count: props.step.skipped_more,
            })}
          </li>
        ) : null}
      </ul>
    </div>
  )
}

function LadderBlock(props: {
  ladder: RouteTraceStep[]
  pick?: RoutePick
  outcomes?: ReadonlyMap<string, RouteAttemptStatus>
  status?: RouteAttemptStatus
  onOpenErrorLog?: () => void
}) {
  const compared = props.ladder.find(
    (step) => step.outcome === 'compared' && step.model === props.pick?.chosen
  )
  const schema = props.pick ? routePickSchema(props.pick) : 'partial'
  const seen = new Map<string, number>()
  const rows = props.ladder.map((step) => {
    const name = step.profile ?? 'default'
    const occurrence = (seen.get(name) ?? 0) + 1
    seen.set(name, occurrence)
    return { step, key: `${name}#${occurrence}` }
  })
  // 候选表紧随其后，会标出各模型的结果和 error；带表格的榜单行只保留着色，不再重复 error。
  return (
    <div className='space-y-2'>
      {rows.map((row) => {
        const showTable = row.step === compared && Boolean(props.pick)
        return (
          <div key={row.key} className='space-y-2'>
            <StepSummary
              step={row.step}
              schema={schema}
              status={row.step.model ? props.status : undefined}
              error={
                props.status === 'failed' && !showTable ? (
                  <ErrorEntry onOpenErrorLog={props.onOpenErrorLog} />
                ) : null
              }
            />
            {showTable && props.pick && (
              <PickTable
                pick={props.pick}
                outcomes={props.outcomes}
                onOpenErrorLog={props.onOpenErrorLog}
              />
            )}
            <SkippedModels step={row.step} />
          </div>
        )
      })}
    </div>
  )
}

/** Every failed upstream request in order, the native retries of one model included. */
function FailedTries(props: { attempts: RouteAttempt[] }) {
  const { t } = useTranslation()
  const rows = props.attempts.flatMap((attempt) => {
    const model = attemptModel(attempt)
    const lines = (attempt.failures ?? []).map((failure, index) => ({
      key: `${attempt.retry_index}-${index}`,
      text: [
        model,
        failure.channel_id
          ? t('Channel #{{id}}', { id: failure.channel_id })
          : '',
        failure.status_code ? String(failure.status_code) : '',
        failure.code ?? '',
        failure.error,
      ]
        .filter(Boolean)
        .join(' · '),
    }))
    if (attempt.failures_more) {
      lines.push({
        key: `${attempt.retry_index}-more`,
        text: `${model} · ${t('{{count}} more failed tries', { count: attempt.failures_more })}`,
      })
    }
    return lines
  })
  if (rows.length === 0) return null
  return (
    <ul className='text-destructive space-y-0.5 font-mono text-xs break-words'>
      {rows.map((row) => (
        <li key={row.key}>{row.text}</li>
      ))}
    </ul>
  )
}

/** Every ranking tried in order, the comparison, and every failed upstream request. */
export function SelectionStep(props: {
  ladder?: RouteTraceStep[]
  attempts?: RouteAttempt[]
  pick?: RoutePick
  pressure?: RoutePreviousPressure
  failedModels?: string[]
  onOpenErrorLog?: () => void
}) {
  const { t } = useTranslation()
  const attempts = props.attempts ?? []
  const failedModels = props.failedModels ?? []
  // 各模型的最终结果：同模型任一次尝试成功即成功。
  const outcomes = new Map<string, RouteAttemptStatus>()
  for (const attempt of attempts) {
    const model = attemptModel(attempt)
    if (model && outcomes.get(model) !== 'succeeded') {
      outcomes.set(model, attempt.status)
    }
  }
  // 唯一带候选表的尝试：首个在榜单里匹配顶层 pick.chosen 的尝试，其余同表模型重试并入该表。
  const band = Array.isArray(props.pick?.band) ? props.pick.band : []
  const baseIndex = band.length
    ? attempts.findIndex((attempt) =>
        attemptLadder(attempt, props.ladder)?.some(
          (step) =>
            step.outcome === 'compared' && step.model === props.pick?.chosen
        )
      )
    : -1
  const baseModels = new Set(baseIndex >= 0 ? band.map((row) => row.model) : [])

  return (
    <StepFrame icon={ListOrdered} title={t('Model selection')}>
      {failedModels.length > 0 && (
        <p className='text-muted-foreground text-xs'>
          {t('Skipped after failing in this conversation: {{models}}', {
            models: failedModels.join(', '),
          })}
        </p>
      )}
      {props.pressure && !props.pressure.reused && (
        <p className='text-muted-foreground text-xs'>
          {t(
            'Previous model {{model}} was not reused: pool pressure {{value}} exceeds the knee {{knee}}.',
            {
              model: props.pressure.model,
              value: formatScore(props.pressure.pressure),
              knee: formatScore(props.pressure.knee),
            }
          )}
        </p>
      )}
      {props.pressure?.reused && (
        <p className='text-muted-foreground text-xs'>
          {t('Previous model {{model}} is within the no-premium knee.', {
            model: props.pressure.model,
          })}
        </p>
      )}
      {attempts.length > 0 &&
        attempts.map((attempt, index) => {
          const model = attemptModel(attempt)
          if (index !== baseIndex && baseModels.has(model)) {
            return null
          }
          const ladder = attemptLadder(attempt, props.ladder)
          return (
            <div key={attempt.retry_index} className='space-y-2'>
              {attempt.retry_index > 0 && (
                <p className='text-muted-foreground text-xs font-medium'>
                  {t('Retry #{{index}}', { index: attempt.retry_index })}
                </p>
              )}
              {ladder && ladder.length > 0 ? (
                <LadderBlock
                  ladder={ladder}
                  pick={index === baseIndex ? props.pick : undefined}
                  outcomes={outcomes.size > 0 ? outcomes : undefined}
                  status={attempt.status}
                  onOpenErrorLog={props.onOpenErrorLog}
                />
              ) : (
                <div className='flex flex-wrap items-start gap-x-2 text-xs'>
                  {attempt.route?.profile ? (
                    <span className='font-mono font-medium'>
                      {attempt.route.profile}
                    </span>
                  ) : null}
                  {model && (
                    <RoutedModel
                      model={model}
                      status={attempt.status}
                      error={
                        attempt.status === 'failed' &&
                        !band.some((row) => row.model === model) ? (
                          <ErrorEntry onOpenErrorLog={props.onOpenErrorLog} />
                        ) : null
                      }
                    />
                  )}
                </div>
              )}
            </div>
          )
        })}
      {attempts.length > 0 &&
        baseIndex < 0 &&
        props.pick &&
        band.length > 0 && (
          <PickTable
            pick={props.pick}
            outcomes={outcomes.size > 0 ? outcomes : undefined}
            onOpenErrorLog={props.onOpenErrorLog}
          />
        )}
      {attempts.length === 0 && props.ladder && props.ladder.length > 0 && (
        <LadderBlock ladder={props.ladder} pick={props.pick} />
      )}
      <FailedTries attempts={attempts} />
    </StepFrame>
  )
}
