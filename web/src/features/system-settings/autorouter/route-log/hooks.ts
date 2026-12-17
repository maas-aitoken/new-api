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
import { keepPreviousData, useQuery } from '@tanstack/react-query'

import { requireServerSuccess } from '@/lib/server-error-message'

import { getRouteLog, getRouteLogs } from './api'
import type { RouteLogFilters, RouteLogScope } from './types'

export const ROUTE_LOG_PAGE_SIZE = 20

export const EMPTY_ROUTE_LOG_FILTERS: RouteLogFilters = {
  request_id: '',
  request_params: '',
  strategy: '',
  experiment: '',
  user_id: '',
  model: '',
  task_type: '',
  outcome: '',
  judgment: '',
  start_time: '',
  end_time: '',
}

/** Empty filters are left out of the request instead of being sent as blanks. */
function activeFilters(filters: RouteLogFilters, scope: RouteLogScope) {
  return Object.fromEntries(
    Object.entries(filters).filter(([key, value]) => {
      if (value === '') return false
      if (
        scope === 'self' &&
        (key === 'user_id' || key === 'strategy' || key === 'experiment')
      ) {
        return false
      }
      return true
    })
  ) as Partial<RouteLogFilters>
}

export function useRouteLogs(
  filters: RouteLogFilters,
  pageIndex: number,
  scope: RouteLogScope = 'all'
) {
  return useQuery({
    queryKey: ['auto-route-logs', scope, filters, pageIndex],
    queryFn: async () =>
      requireServerSuccess(
        await getRouteLogs(
          {
            ...activeFilters(filters, scope),
            p: pageIndex + 1,
            page_size: ROUTE_LOG_PAGE_SIZE,
          },
          scope
        )
      ).data,
    placeholderData: keepPreviousData,
    retry: false,
  })
}

/** The log of one request; data is null when none was recorded. */
export function useRouteLog(
  requestId: string,
  enabled: boolean,
  scope: RouteLogScope = 'all'
) {
  return useQuery({
    queryKey: ['auto-route-log', scope, requestId],
    queryFn: async () =>
      requireServerSuccess(await getRouteLog(requestId, scope)).data,
    enabled: enabled && requestId !== '',
    retry: false,
  })
}
