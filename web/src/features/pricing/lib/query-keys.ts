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
import type { QueryClient } from '@tanstack/react-query'

export const modelSquareQueryKeys = {
  all: ['model-square'] as const,
  lists: () => [...modelSquareQueryKeys.all, 'list'] as const,
  list: (params: { offset: number; limit: number }) =>
    [...modelSquareQueryKeys.lists(), params] as const,
  details: () => [...modelSquareQueryKeys.all, 'detail'] as const,
  detail: (modelId: string | number) =>
    [...modelSquareQueryKeys.details(), String(modelId)] as const,
}

export function invalidateModelSquareQueries(
  queryClient: QueryClient | undefined
): Promise<void> {
  if (!queryClient) return Promise.resolve()
  return queryClient.invalidateQueries({ queryKey: modelSquareQueryKeys.all })
}
