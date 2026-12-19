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
import { Link } from '@tanstack/react-router'
import { useTranslation } from 'react-i18next'

import { CopyButton } from '@/components/copy-button'
import type { StaticDataTableColumn } from '@/components/data-table'
import { TruncatedText } from '@/components/truncated-text'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { formatTimestampToDate } from '@/lib/format'

import {
  feedbackLabel,
  feedbackNote,
  feedbackTone,
  judgmentLabel,
  judgmentTone,
  outcomeLabel,
  outcomeTone,
  parseRouteParamsMeta,
  preferenceLabel,
} from './labels'
import { ToneBadge } from './route-process-parts'
import type { RouteLogItem, RouteLogScope } from './types'

export function useRouteLogColumns(
  onView: (requestId: string) => void,
  scope: RouteLogScope = 'all'
): StaticDataTableColumn<RouteLogItem>[] {
  const { t } = useTranslation()

  const cols: StaticDataTableColumn<RouteLogItem>[] = [
    {
      id: 'time',
      header: t('Time'),
      cellClassName: 'text-xs whitespace-nowrap',
      cell: (row) => formatTimestampToDate(row.created_at),
    },
    {
      id: 'result',
      header: t('Result'),
      cell: (row) => (
        <div className='flex flex-wrap items-center gap-1'>
          <ToneBadge
            tone={outcomeTone(row.outcome)}
            label={outcomeLabel(t, row.outcome)}
          />
          {row.feedback ? (
            <ToneBadge
              tone={feedbackTone(row.feedback)}
              label={feedbackLabel(t, row.feedback)}
              title={feedbackNote(row.feedback) || undefined}
            />
          ) : null}
        </div>
      ),
    },
  ]

  if (scope === 'all') {
    cols.push({
      id: 'strategy',
      header: t('Strategy'),
      cell: (row) => {
        const meta = parseRouteParamsMeta(row.request_params)
        if (!meta.strategy && !meta.experiment && !meta.fallback) {
          return <span className='text-muted-foreground text-xs'>-</span>
        }
        return (
          <div className='space-y-0.5 text-xs'>
            {meta.strategy ? (
              <div className='font-mono font-medium'>{meta.strategy}</div>
            ) : null}
            <div className='flex flex-wrap gap-1'>
              {meta.experiment || meta.variant ? (
                <Badge variant='secondary' className='font-mono text-[10px]'>
                  {[meta.experiment, meta.variant].filter(Boolean).join(':')}
                </Badge>
              ) : null}
              {meta.fallback ? (
                <Badge variant='outline' className='text-[10px]'>
                  {t('Fallback')}: {meta.fallback}
                </Badge>
              ) : null}
            </div>
          </div>
        )
      },
    })
  }

  cols.push(
    {
      id: 'model',
      header: t('Model'),
      cellClassName: 'font-mono text-xs',
      cell: (row) => row.model || '-',
    },
    {
      id: 'effort',
      header: t('Effort'),
      cellClassName: 'text-xs',
      cell: (row) => row.effort || '-',
    },
    {
      id: 'task-type',
      header: t('Task type'),
      cellClassName: 'font-mono text-xs',
      cell: (row) => row.task_type || '-',
    },
    {
      id: 'judgment',
      header: t('Judgment'),
      cell: (row) => (
        <ToneBadge
          tone={judgmentTone(row.judgment)}
          label={judgmentLabel(t, row.judgment)}
        />
      ),
    },
    {
      id: 'preference',
      header: t('Preference'),
      cellClassName: 'text-xs',
      cell: (row) =>
        row.preference ? preferenceLabel(t, row.preference) : '-',
    },
    {
      id: 'request-params',
      header: t('Request parameters'),
      cell: (row) => {
        const displayParams =
          scope === 'all'
            ? parseRouteParamsMeta(row.request_params).cleanParams
            : row.request_params
        return displayParams ? (
          <TruncatedText
            text={displayParams}
            className='font-mono text-xs'
            maxWidth='max-w-[220px]'
          />
        ) : (
          '-'
        )
      },
    },
    {
      id: 'request',
      header: t('Request ID'),
      className: 'min-w-[240px]',
      cell: (row) => (
        <div className='space-y-0.5'>
          <div className='flex items-center gap-1'>
            {row.request_id ? (
              <Link
                to='/usage-logs/$section'
                params={{ section: 'common' }}
                search={{ requestId: row.request_id }}
                className='text-primary font-mono text-xs break-all hover:underline'
              >
                {row.request_id}
              </Link>
            ) : (
              <span className='font-mono text-xs'>-</span>
            )}
            {row.request_id && (
              <CopyButton
                value={row.request_id}
                size='icon'
                className='size-7'
                tooltip={t('Copy request ID')}
                aria-label={t('Copy request ID')}
              />
            )}
          </div>
          {scope === 'all' && row.user_id > 0 && (
            <p className='text-muted-foreground text-xs'>
              {t('User')} {row.user_id}
            </p>
          )}
        </div>
      ),
    },
    {
      id: 'actions',
      header: <span className='sr-only'>{t('Actions')}</span>,
      cell: (row) => (
        <Button
          type='button'
          variant='outline'
          size='sm'
          disabled={!row.request_id}
          onClick={() => onView(row.request_id)}
        >
          {t('View process')}
        </Button>
      ),
    }
  )

  return cols
}
