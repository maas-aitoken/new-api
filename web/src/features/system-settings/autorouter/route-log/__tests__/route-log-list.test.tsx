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
import {
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import type { ReactNode } from 'react'
import { afterEach, expect, test, vi } from 'vitest'

import { api } from '@/lib/api'
import { ROLE } from '@/lib/roles'
import { useAuthStore } from '@/stores/auth-store'

import { RouteLogList } from '../route-log-list'
import type { RouteLogItem } from '../types'

vi.mock('@tanstack/react-router', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@tanstack/react-router')>()),
  Link: (props: {
    params: { section: string }
    search: { requestId: string }
    className?: string
    children: ReactNode
  }) => (
    <a
      href={`/usage-logs/${props.params.section}?requestId=${props.search.requestId}`}
      className={props.className}
    >
      {props.children}
    </a>
  ),
}))

afterEach(() => {
  useAuthStore.setState(useAuthStore.getInitialState(), true)
})

function item(id: number, overrides: Partial<RouteLogItem> = {}): RouteLogItem {
  return {
    id,
    created_at: 1_760_000_000 + id,
    request_id: `req-${id}`,
    request_params: '',
    user_id: 42,
    token_id: 7,
    using_group: 'vip',
    outcome: 'routed',
    judgment: 'live',
    source: 'jev',
    task_type: 'code.build',
    model: `model-${id}`,
    effort: 'high',
    preference: 'balanced',
    jev_latency_ms: 90,
    ...overrides,
  }
}

function mockApi(items: RouteLogItem[], total = items.length) {
  return vi.spyOn(api, 'get').mockImplementation(async (url: string) => {
    if (
      url === '/api/auto-route-logs/' ||
      url === '/api/auto-route-logs/self'
    ) {
      return {
        data: { success: true, data: { items, total, page: 1, page_size: 20 } },
      }
    }
    return { data: { success: true, data: null } }
  })
}

function listCalls(get: ReturnType<typeof mockApi>) {
  return get.mock.calls
    .filter(([url]) => url === '/api/auto-route-logs/')
    .map(([, config]) => (config as { params: Record<string, unknown> }).params)
}

function renderList(role: number = ROLE.ADMIN) {
  useAuthStore.getState().auth.setUser({ id: 1, username: 'viewer', role })
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  render(
    <QueryClientProvider client={client}>
      <RouteLogList />
    </QueryClientProvider>
  )
}

test('a row shows the request parameters, or a dash when it has none', async () => {
  mockApi([
    item(1, { request_params: '{"experiment_id":"tau3_bench_1"}' }),
    item(2),
  ])
  renderList()

  await screen.findByText('model-1')
  const [, withParams, withoutParams] = screen.getAllByRole('row')
  expect(
    within(withParams).getByText('{"experiment_id":"tau3_bench_1"}')
  ).toBeVisible()
  expect(within(withoutParams).queryByText(/experiment_id/)).toBeNull()
})

test('the request ID links to the usage logs filtered by that request', async () => {
  mockApi([item(1), item(2, { request_id: '' })])
  renderList()

  await screen.findByText('model-1')
  const [, withRequest, withoutRequest] = screen.getAllByRole('row')
  expect(
    within(withRequest).getByRole('link', { name: 'req-1' })
  ).toHaveAttribute('href', '/usage-logs/common?requestId=req-1')
  expect(within(withoutRequest).queryByRole('link')).toBeNull()
})

test('the first page is requested without filters and its rows show the outcome of each request', async () => {
  const get = mockApi([
    item(1),
    item(2, { outcome: 'failed', judgment: 'unroutable', model: '' }),
  ])
  renderList()

  expect(await screen.findByText('model-1')).toBeVisible()
  expect(listCalls(get)[0]).toEqual({ p: 1, page_size: 20 })
  // The filter's own options carry the same labels, so look inside the rows.
  const [, routedRow, failedRow] = screen.getAllByRole('row')
  expect(within(routedRow).getByText('Routed')).toBeVisible()
  expect(within(failedRow).getByText('Failed')).toBeVisible()
  expect(within(failedRow).getByText('No model available')).toBeVisible()
})

test('a row shows the user feedback beside the outcome, with the notes as its tooltip', async () => {
  mockApi([
    item(1, {
      feedback: {
        rating: -1,
        tags: ['slow'],
        comment: '等了很久',
        submitted_at: 1700000000,
      },
    }),
    item(2, { feedback: { rating: 1, submitted_at: 1700000000 } }),
    item(3),
  ])
  renderList()

  await screen.findByText('model-3')
  const [, negativeRow, positiveRow, unratedRow] = screen.getAllByRole('row')
  const negative = within(negativeRow).getByText('Negative feedback')
  expect(negative).toBeVisible()
  expect(negative.closest('span[title]')).toHaveAttribute(
    'title',
    'slow · 等了很久'
  )
  const positive = within(positiveRow).getByText('Positive feedback')
  expect(positive).toBeVisible()
  expect(positive.closest('span[title]')).toHaveAttribute(
    'title',
    'Positive feedback'
  )
  expect(within(unratedRow).queryByText(/feedback/)).toBeNull()
})

test('the list shows only the final succeeded model after retries, and shows dashes when every attempt failed', async () => {
  mockApi([
    item(1, {
      outcome: 'routed',
      model: 'glm-5.3-flash',
      effort: 'medium',
    }),
    item(2, {
      outcome: 'failed',
      judgment: 'live',
      model: '',
      effort: '',
    }),
  ])
  renderList()

  expect(await screen.findByText('glm-5.3-flash')).toBeVisible()
  const [, retriedRow, allFailedRow] = screen.getAllByRole('row')
  expect(within(retriedRow).getByText('glm-5.3-flash')).toBeVisible()
  expect(within(retriedRow).getByText('medium')).toBeVisible()
  expect(within(allFailedRow).getByText('Failed')).toBeVisible()
  const failedCells = within(allFailedRow).getAllByRole('cell')
  // 列顺序：Time(0), Result(1), Strategy(2), Model(3), Effort(4)
  expect(failedCells[3]).toHaveTextContent('-')
  expect(failedCells[4]).toHaveTextContent('-')
})

test('filters are sent only after Search, trimmed and without the empty ones, and start again from the first page', async () => {
  const user = userEvent.setup()
  const get = mockApi([item(1)])
  renderList()
  await screen.findByText('model-1')

  await user.type(screen.getByLabelText('Request ID'), '  req-9  ')
  await user.type(screen.getByLabelText('Request parameters'), ' tau3_bench_1 ')
  await user.type(screen.getByLabelText('Model'), 'sonnet')
  expect(listCalls(get)).toHaveLength(1)
  await user.selectOptions(screen.getByLabelText('Result'), 'failed')
  await user.click(screen.getByRole('button', { name: 'Search' }))

  await waitFor(() => expect(listCalls(get)).toHaveLength(2))
  expect(listCalls(get)[1]).toEqual({
    request_id: 'req-9',
    request_params: 'tau3_bench_1',
    model: 'sonnet',
    outcome: 'failed',
    p: 1,
    page_size: 20,
  })
})

test('Reset clears the filters and asks for the unfiltered list again', async () => {
  const user = userEvent.setup()
  const get = mockApi([item(1)])
  renderList()
  await screen.findByText('model-1')

  await user.type(screen.getByLabelText('Model'), 'sonnet')
  await user.click(screen.getByRole('button', { name: 'Search' }))
  await waitFor(() => expect(listCalls(get)).toHaveLength(2))
  await user.click(screen.getByRole('button', { name: 'Reset' }))

  await waitFor(() => expect(listCalls(get)).toHaveLength(3))
  expect(listCalls(get)[2]).toEqual({ p: 1, page_size: 20 })
  expect(screen.getByLabelText('Model')).toHaveValue('')
})

test('the next page is requested when there are more rows than one page holds', async () => {
  const user = userEvent.setup()
  const get = mockApi([item(1)], 45)
  renderList()
  await screen.findByText('model-1')

  await user.click(screen.getByRole('button', { name: 'Go to next page' }))

  await waitFor(() => expect(listCalls(get)).toHaveLength(2))
  expect(listCalls(get)[1]).toEqual({ p: 2, page_size: 20 })
})

test('a new search starts from the first page even when the list was on a later one', async () => {
  const user = userEvent.setup()
  const get = mockApi([item(1)], 45)
  renderList()
  await screen.findByText('model-1')
  await user.click(screen.getByRole('button', { name: 'Go to next page' }))
  await waitFor(() => expect(listCalls(get)).toHaveLength(2))

  await user.type(screen.getByLabelText('Model'), 'sonnet')
  await user.click(screen.getByRole('button', { name: 'Search' }))

  await waitFor(() => expect(listCalls(get)).toHaveLength(3))
  expect(listCalls(get)[2]).toEqual({ model: 'sonnet', p: 1, page_size: 20 })
})

test('View process opens the drawer for that row’s request', async () => {
  const user = userEvent.setup()
  const get = mockApi([item(1), item(2)])
  renderList()
  await screen.findByText('model-2')

  await user.click(screen.getAllByRole('button', { name: 'View process' })[1])

  expect(await screen.findByText('Routing process')).toBeVisible()
  await waitFor(() =>
    expect(get).toHaveBeenCalledWith('/api/auto-route-logs/req-2')
  )
})

test('a row without a request id has no process to open', async () => {
  mockApi([item(1, { request_id: '' })])
  renderList()

  expect(
    await screen.findByRole('button', { name: 'View process' })
  ).toBeDisabled()
})

test('an empty result says there are no routing logs', async () => {
  mockApi([])
  renderList()
  expect(await screen.findByText('No routing logs found')).toBeVisible()
})

test('Refresh asks for the same page with the same filters again and spins until the answer arrives', async () => {
  const user = userEvent.setup()
  const get = mockApi([item(1)], 45)
  renderList()
  await screen.findByText('model-1')
  await user.type(screen.getByLabelText('Model'), 'sonnet')
  await user.click(screen.getByRole('button', { name: 'Search' }))
  await waitFor(() => expect(listCalls(get)).toHaveLength(2))
  await user.click(screen.getByRole('button', { name: 'Go to next page' }))
  await waitFor(() => expect(listCalls(get)).toHaveLength(3))
  await screen.findByText('model-1')

  let answer: (value: { data: unknown }) => void = () => undefined
  get.mockImplementationOnce(() => new Promise((resolve) => (answer = resolve)))
  const refresh = screen.getByRole('button', { name: 'Refresh' })
  await user.click(refresh)

  await waitFor(() => expect(listCalls(get)).toHaveLength(4))
  expect(listCalls(get)[3]).toEqual({ model: 'sonnet', p: 2, page_size: 20 })
  expect(refresh).toHaveAttribute('aria-busy', 'true')
  expect(refresh).toBeDisabled()
  answer({
    data: {
      success: true,
      data: { items: [item(3)], total: 45, page: 2, page_size: 20 },
    },
  })
  expect(await screen.findByText('model-3')).toBeVisible()
  expect(refresh).toHaveAttribute('aria-busy', 'false')
  expect(refresh).toBeEnabled()
})

test('a time range is sent in Unix seconds only after Search, and Reset clears it', async () => {
  const user = userEvent.setup()
  const get = mockApi([item(1)])
  renderList()
  await screen.findByText('model-1')

  await user.click(screen.getByRole('button', { name: 'Date Range' }))
  fireEvent.change(screen.getByLabelText('Start Time'), {
    target: { value: '2026-11-06T09:00:00' },
  })
  fireEvent.change(screen.getByLabelText('End Time'), {
    target: { value: '2026-11-06T18:30:59' },
  })
  await user.click(screen.getByRole('button', { name: 'Confirm' }))
  expect(
    screen.getByRole('button', {
      name: '2026-11-06 09:00:00 ~ 2026-11-06 18:30:59',
    })
  ).toBeVisible()
  expect(listCalls(get)).toHaveLength(1)
  await user.click(screen.getByRole('button', { name: 'Search' }))

  await waitFor(() => expect(listCalls(get)).toHaveLength(2))
  expect(listCalls(get)[1]).toEqual({
    start_time: String(new Date(2026, 10, 6, 9, 0, 0).getTime() / 1000),
    end_time: String(new Date(2026, 10, 6, 18, 30, 59).getTime() / 1000),
    p: 1,
    page_size: 20,
  })

  await user.click(screen.getByRole('button', { name: 'Reset' }))
  await waitFor(() => expect(listCalls(get)).toHaveLength(3))
  expect(listCalls(get)[2]).toEqual({ p: 1, page_size: 20 })
  expect(screen.getByRole('button', { name: 'Date Range' })).toBeVisible()
})

test('a failed request shows the error with a retry', async () => {
  vi.spyOn(api, 'get').mockRejectedValue(new Error('network down'))
  renderList()

  expect(
    await screen.findByText('Failed to load the routing logs')
  ).toBeVisible()
  expect(screen.getByText('network down')).toBeVisible()
})

test('a regular user asks the /self endpoint, has no admin filters and opens the process the same way', async () => {
  const user = userEvent.setup()
  const get = mockApi([item(1)])
  renderList(ROLE.USER)

  expect(await screen.findByText('model-1')).toBeVisible()
  expect(listCalls(get)).toHaveLength(0)
  expect(get).toHaveBeenCalledWith('/api/auto-route-logs/self', {
    params: { p: 1, page_size: 20 },
  })
  expect(screen.queryByLabelText('User ID')).not.toBeInTheDocument()
  expect(screen.queryByLabelText('Strategy')).not.toBeInTheDocument()
  expect(screen.queryByLabelText('Experiment')).not.toBeInTheDocument()

  await user.click(screen.getByRole('button', { name: 'View process' }))

  expect(await screen.findByText('Routing process')).toBeVisible()
  await waitFor(() =>
    expect(get).toHaveBeenCalledWith('/api/auto-route-logs/self/req-1')
  )
})
