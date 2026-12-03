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
import { api } from '@/lib/api'
import { requireServerSuccess } from '@/lib/server-error-message'

import type {
  TvWatchConfig,
  TvWatchConfigUpdatePayload,
  TvWatchSubmissionItem,
  TvWatchSubmissionsPage,
  TvWatchSubmissionsQuery,
  TvWatchTokenSummary,
} from './types'

type ServerEnvelope<T> = {
  success: boolean
  message?: string
  data: T
}

export const tvWatchQueryKeys = {
  all: ['tvwatch'] as const,
  config: () => ['tvwatch', 'config'] as const,
  candidateTokens: (keyword: string) =>
    ['tvwatch', 'candidate-tokens', keyword] as const,
  submissions: (query: TvWatchSubmissionsQuery) =>
    ['tvwatch', 'submissions', query] as const,
}

export async function getTvWatchConfig(): Promise<TvWatchConfig> {
  const res = await api.get<ServerEnvelope<TvWatchConfig>>('/api/tvwatch/config')
  return requireServerSuccess(res.data).data
}

export async function updateTvWatchConfig(
  payload: TvWatchConfigUpdatePayload
): Promise<TvWatchConfig> {
  const res = await api.put<ServerEnvelope<TvWatchConfig>>(
    '/api/tvwatch/config',
    payload
  )
  return requireServerSuccess(res.data).data
}

export async function getTvWatchCandidateTokens(
  keyword = ''
): Promise<TvWatchTokenSummary[]> {
  const params = new URLSearchParams()
  if (keyword.trim()) params.set('keyword', keyword.trim())
  const suffix = params.toString() ? `?${params.toString()}` : ''
  const res = await api.get<ServerEnvelope<TvWatchTokenSummary[]>>(
    `/api/tvwatch/candidate-tokens${suffix}`
  )
  return requireServerSuccess(res.data).data ?? []
}

export async function skipExistingTvWatchPairs(): Promise<{
  skipped_count: number
}> {
  const res = await api.post<ServerEnvelope<{ skipped_count: number }>>(
    '/api/tvwatch/skip-existing'
  )
  return requireServerSuccess(res.data).data
}

export async function getTvWatchSubmissions(
  query: TvWatchSubmissionsQuery
): Promise<TvWatchSubmissionsPage> {
  const params = new URLSearchParams()
  params.set('page', String(query.page ?? 1))
  params.set('page_size', String(query.page_size ?? 20))
  if (query.status && query.status !== 'all') {
    params.set('status', query.status)
  }
  if (query.channel_id && query.channel_id > 0) {
    params.set('channel_id', String(query.channel_id))
  }
  if (query.keyword?.trim()) {
    params.set('keyword', query.keyword.trim())
  }
  const res = await api.get<ServerEnvelope<TvWatchSubmissionsPage>>(
    `/api/tvwatch/submissions?${params.toString()}`
  )
  return requireServerSuccess(res.data).data
}

export async function retryTvWatchSubmission(
  id: number
): Promise<TvWatchSubmissionItem> {
  const res = await api.post<ServerEnvelope<TvWatchSubmissionItem>>(
    `/api/tvwatch/submissions/${id}/retry`
  )
  return requireServerSuccess(res.data).data
}
