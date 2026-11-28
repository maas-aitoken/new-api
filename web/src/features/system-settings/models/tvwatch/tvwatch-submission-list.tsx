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
  keepPreviousData,
  useMutation,
  useQuery,
  useQueryClient,
} from '@tanstack/react-query'
import { Play, RefreshCw } from 'lucide-react'
import { useState, type ReactNode } from 'react'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'

import { CopyButton } from '@/components/copy-button'
import { EmptyState } from '@/components/empty-state'
import { LoadingState } from '@/components/loading-state'
import { StatusBadge } from '@/components/status-badge'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import {
  Select,
  SelectContent,
  SelectGroup,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select'
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from '@/components/ui/table'
import { toIntlLocale } from '@/i18n/languages'
import { formatNumber, formatTimestampToDate } from '@/lib/format'
import { handleServerError } from '@/lib/handle-server-error'
import { cn } from '@/lib/utils'

import {
  getTvWatchSubmissions,
  retryTvWatchSubmission,
  tvWatchQueryKeys,
} from './api'
import type { TvWatchSubmissionItem, TvWatchSubmissionStatus } from './types'

const PAGE_SIZE = 20

const STATUS_VARIANTS: Record<
  TvWatchSubmissionStatus,
  'success' | 'warning' | 'danger' | 'info'
> = {
  submitted: 'success',
  pending: 'warning',
  failed: 'danger',
  ignored: 'info',
  skipped_existing: 'info',
}

const STATUS_LABELS: Record<TvWatchSubmissionStatus, string> = {
  submitted: 'Submitted',
  pending: 'Pending debounce',
  failed: 'Failed',
  ignored: 'Ignored (non-LLM)',
  skipped_existing: 'Skipped (existing)',
}

export function TvWatchSubmissionList() {
  const { t, i18n } = useTranslation()
  const locale = toIntlLocale(i18n.resolvedLanguage || i18n.language)
  const queryClient = useQueryClient()

  const [statusFilter, setStatusFilter] = useState('all')
  const [keyword, setKeyword] = useState('')
  const [page, setPage] = useState(1)

  const queryParams = {
    page,
    page_size: PAGE_SIZE,
    status: statusFilter,
    keyword,
  }

  const listQuery = useQuery({
    queryKey: tvWatchQueryKeys.submissions(queryParams),
    queryFn: () => getTvWatchSubmissions(queryParams),
    placeholderData: keepPreviousData,
  })

  const retryMutation = useMutation({
    mutationFn: (id: number) => retryTvWatchSubmission(id),
    onSuccess: () => {
      toast.success(t('Purity check submission triggered'))
      void queryClient.invalidateQueries({ queryKey: tvWatchQueryKeys.all })
    },
    onError: (error) => {
      handleServerError(error)
      void queryClient.invalidateQueries({ queryKey: tvWatchQueryKeys.all })
    },
  })

  const items: TvWatchSubmissionItem[] = listQuery.data?.items ?? []
  const total = listQuery.data?.total ?? 0
  const totalPages = Math.max(1, Math.ceil(total / PAGE_SIZE))

  let content: ReactNode
  if (listQuery.isLoading) {
    content = <LoadingState />
  } else if (items.length === 0) {
    content = (
      <EmptyState
        bordered
        title={t('No submission records')}
        description={t(
          'Newly enabled and priced channel models will appear here once auto-submission is turned on.'
        )}
      />
    )
  } else {
    content = (
      <div className='rounded-md border'>
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>{t('Channel')}</TableHead>
              <TableHead>{t('External model')}</TableHead>
              <TableHead>{t('Upstream model')}</TableHead>
              <TableHead>{t('Status')}</TableHead>
              <TableHead>{t('TV-Watch ID')}</TableHead>
              <TableHead>{t('Updated at')}</TableHead>
              <TableHead className='text-right'>{t('Actions')}</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {items.map((item) => {
              const canTrigger = item.status !== 'submitted'
              return (
                <TableRow key={item.id}>
                  <TableCell>
                    <div className='font-medium'>
                      #{item.channel_id} {item.channel_name}
                    </div>
                  </TableCell>
                  <TableCell className='font-mono text-xs'>
                    {item.external_model}
                  </TableCell>
                  <TableCell className='font-mono text-xs text-muted-foreground'>
                    {item.upstream_model}
                  </TableCell>
                  <TableCell>
                    <div className='space-y-1'>
                      <StatusBadge variant={STATUS_VARIANTS[item.status]}>
                        {t(STATUS_LABELS[item.status])}
                      </StatusBadge>
                      {item.last_error ? (
                        <p className='max-w-xs truncate text-xs text-muted-foreground'>
                          {item.last_error}
                        </p>
                      ) : null}
                    </div>
                  </TableCell>
                  <TableCell>
                    {item.submission_id ? (
                      <div className='flex items-center gap-1 font-mono text-xs'>
                        <span>{item.submission_id}</span>
                        <CopyButton value={item.submission_id} />
                      </div>
                    ) : (
                      '-'
                    )}
                  </TableCell>
                  <TableCell className='text-xs text-muted-foreground'>
                    {formatTimestampToDate(item.updated_at)}
                  </TableCell>
                  <TableCell className='text-right'>
                    {canTrigger ? (
                      <Button
                        type='button'
                        size='sm'
                        variant='outline'
                        disabled={retryMutation.isPending}
                        onClick={() => retryMutation.mutate(item.id)}
                      >
                        <Play aria-hidden='true' className='mr-1 size-3.5' />
                        {item.status === 'failed'
                          ? t('Retry')
                          : t('Submit now')}
                      </Button>
                    ) : null}
                  </TableCell>
                </TableRow>
              )
            })}
          </TableBody>
        </Table>
      </div>
    )
  }

  return (
    <div className='space-y-4'>
      <div className='flex flex-wrap items-end gap-3'>
        <div className='w-48 space-y-1'>
          <Label htmlFor='tvwatch-status-filter'>{t('Status')}</Label>
          <Select
            value={statusFilter}
            onValueChange={(value) => {
              setStatusFilter(value ?? 'all')
              setPage(1)
            }}
          >
            <SelectTrigger id='tvwatch-status-filter'>
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectGroup>
                <SelectItem value='all'>{t('All statuses')}</SelectItem>
                <SelectItem value='submitted'>{t('Submitted')}</SelectItem>
                <SelectItem value='pending'>{t('Pending debounce')}</SelectItem>
                <SelectItem value='failed'>{t('Failed')}</SelectItem>
                <SelectItem value='ignored'>{t('Ignored (non-LLM)')}</SelectItem>
                <SelectItem value='skipped_existing'>
                  {t('Skipped (existing)')}
                </SelectItem>
              </SelectGroup>
            </SelectContent>
          </Select>
        </div>

        <div className='min-w-56 flex-1 space-y-1'>
          <Label htmlFor='tvwatch-keyword-filter'>{t('Search')}</Label>
          <Input
            id='tvwatch-keyword-filter'
            value={keyword}
            placeholder={t('Filter by channel, model, or submission ID')}
            onChange={(e) => {
              setKeyword(e.target.value)
              setPage(1)
            }}
          />
        </div>

        <Button
          type='button'
          variant='outline'
          disabled={listQuery.isFetching}
          onClick={() => void listQuery.refetch()}
        >
          <RefreshCw
            aria-hidden='true'
            className={cn('mr-1.5 size-4', listQuery.isFetching && 'animate-spin')}
          />
          {t('Refresh')}
        </Button>
      </div>

      {content}

      {total > 0 ? (
        <div className='flex items-center justify-between text-sm text-muted-foreground'>
          <span>
            {t('Total {{count}} records', {
              count: formatNumber(total, locale) as unknown as number,
            })}
          </span>
          <div className='flex items-center gap-2'>
            <Button
              type='button'
              size='sm'
              variant='outline'
              disabled={page <= 1}
              onClick={() => setPage((prev) => Math.max(1, prev - 1))}
            >
              {t('Previous')}
            </Button>
            <span>
              {formatNumber(page, locale)} / {formatNumber(totalPages, locale)}
            </span>
            <Button
              type='button'
              size='sm'
              variant='outline'
              disabled={page >= totalPages}
              onClick={() => setPage((prev) => Math.min(totalPages, prev + 1))}
            >
              {t('Next')}
            </Button>
          </div>
        </div>
      ) : null}
    </div>
  )
}
