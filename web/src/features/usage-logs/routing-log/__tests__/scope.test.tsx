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
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { cleanup, render, screen } from '@testing-library/react'
import type { ReactNode } from 'react'
import { afterEach, expect, test, vi } from 'vitest'

import { api } from '@/lib/api'
import { ROLE } from '@/lib/roles'
import { useAuthStore } from '@/stores/auth-store'

import { RoutingLogs } from '..'

vi.mock('@tanstack/react-router', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@tanstack/react-router')>()),
  Link: (props: { className?: string; children: ReactNode }) => (
    <a href='/usage-logs/common' className={props.className}>
      {props.children}
    </a>
  ),
}))

afterEach(() => {
  cleanup()
  vi.restoreAllMocks()
  useAuthStore.setState(useAuthStore.getInitialState(), true)
})

function renderPage(role: number) {
  useAuthStore.getState().auth.setUser({ id: 1, username: 'viewer', role })
  const get = vi.spyOn(api, 'get').mockResolvedValue({
    data: {
      success: true,
      data: { items: [], total: 0, page: 1, page_size: 20 },
    },
  })
  render(
    <QueryClientProvider client={new QueryClient()}>
      <RoutingLogs />
    </QueryClientProvider>
  )
  return get
}

test('an admin opening the routing logs page gets the same full view as the settings page', async () => {
  const get = renderPage(ROLE.ADMIN)

  expect(await screen.findByText('No routing logs found')).toBeVisible()
  expect(get).toHaveBeenCalledWith('/api/auto-route-logs/', {
    params: { p: 1, page_size: 20 },
  })
  expect(screen.getByLabelText('Strategy')).toBeVisible()
  expect(screen.getByLabelText('Experiment')).toBeVisible()
  expect(screen.getByLabelText('User ID')).toBeVisible()
})

test('a regular user opening the routing logs page sees only their own logs', async () => {
  const get = renderPage(ROLE.USER)

  expect(await screen.findByText('No routing logs found')).toBeVisible()
  expect(get).toHaveBeenCalledWith('/api/auto-route-logs/self', {
    params: { p: 1, page_size: 20 },
  })
  expect(screen.queryByLabelText('Strategy')).not.toBeInTheDocument()
  expect(screen.queryByLabelText('User ID')).not.toBeInTheDocument()
})
