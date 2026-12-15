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
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { useState } from 'react'

import { requireServerSuccess } from '@/lib/server-error-message'

import { useUpdateOption } from '../hooks/use-update-option'
import type { UpdateOptionRequest } from '../types'
import { getAutoRouterStatus } from './api'

export const AUTOROUTER_STATUS_KEY = ['autorouter-status']

export function useAutoRouterStatus() {
  return useQuery({
    queryKey: AUTOROUTER_STATUS_KEY,
    queryFn: async () => requireServerSuccess(await getAutoRouterStatus()),
  })
}

export function useSaveAutoRouterOptions() {
  const queryClient = useQueryClient()
  const updateOption = useUpdateOption()
  const [saving, setSaving] = useState(false)

  const save = async (updates: UpdateOptionRequest[]) => {
    setSaving(true)
    try {
      for (const update of updates) {
        await updateOption.mutateAsync(update)
      }
      return true
    } catch {
      return false
    } finally {
      setSaving(false)
      await queryClient.invalidateQueries({ queryKey: AUTOROUTER_STATUS_KEY })
    }
  }

  return { save, saving }
}
