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
import { useState } from 'react'
import { beforeEach, expect, test, vi } from 'vitest'

import { api } from '@/lib/api'

import { SettingsPageProvider } from '../../components/settings-page-context'
import { ConnectionSection } from '../connection-section'
import type { AutoRouterConnectionSource, AutoRouterSettings } from '../types'

const baseSettings: AutoRouterSettings = {
  'autorouter_setting.enabled': true,
  'autorouter_setting.max_retries': 10,
  'autorouter_setting.default_preference': 'balanced',
  'autorouter_setting.strategies': JSON.stringify([
    {
      id: 'autorouter-v1',
      type: 'remote_http',
      endpoint: 'http://127.0.0.1:8310/v1/route',
      timeout_ms: 1500,
    },
  ]),
  'autorouter_setting.traffic_policy': '{"active_strategy":"autorouter-v1"}',
  'autorouter_setting.route_log_mode': 'on',
  'autorouter_setting.route_log_retention_days': 7,
  'autorouter_setting.feedback_base_url': '',
  'autorouter_setting.feedback_cooldown_seconds': 60,
}

function Fixture(props: { values?: Partial<AutoRouterSettings> }) {
  const [container, setContainer] = useState<HTMLDivElement | null>(null)
  return (
    <>
      <div ref={setContainer} />
      <SettingsPageProvider actionsContainer={container}>
        <ConnectionSection settings={{ ...baseSettings, ...props.values }} />
      </SettingsPageProvider>
    </>
  )
}

function mockStatus(
  catalogKeySource: AutoRouterConnectionSource = 'option',
  strategyKeySources: Record<string, AutoRouterConnectionSource> = {}
) {
  vi.spyOn(api, 'get').mockResolvedValue({
    data: {
      success: true,
      data: {
        enabled: true,
        ready: true,
        active_strategy: 'autorouter-v1',
        strategy_count: 1,
        strategy_key_sources: strategyKeySources,
        sources: {
          catalog_api_key: catalogKeySource,
        },
      },
    },
  })
}

function renderSection(values?: Partial<AutoRouterSettings>) {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  })
  render(
    <QueryClientProvider client={client}>
      <Fixture values={values} />
    </QueryClientProvider>
  )
}

beforeEach(() => {
  vi.spyOn(api, 'put').mockResolvedValue({ data: { success: true } })
})

test('saving writes only the catalog token when typed and clears the input afterwards', async () => {
  const user = userEvent.setup()
  mockStatus('option')
  renderSection()

  const key = await screen.findByLabelText('Catalog read-only token')
  expect(key).toHaveValue('')
  await user.type(key, 'cat-new-token')
  await user.click(screen.getByRole('button', { name: 'Save Changes' }))

  await waitFor(() => expect(api.put).toHaveBeenCalledTimes(1))
  expect(api.put).toHaveBeenCalledWith('/api/option/', {
    key: 'autorouter_setting.catalog_api_key',
    value: 'cat-new-token',
  })
  await waitFor(() => expect(key).toHaveValue(''))
})

test('enabled without any registered strategy warns the administrator', async () => {
  mockStatus('', {})
  renderSection({ 'autorouter_setting.strategies': '[]' })

  expect(
    await screen.findByText('No routing strategy service is registered')
  ).toBeVisible()
})

test('adding a strategy writes strategies and patches strategy_api_key when a key is entered', async () => {
  const user = userEvent.setup()
  mockStatus('option')
  renderSection()

  await user.click(await screen.findByRole('button', { name: 'Add strategy' }))
  const dialog = await screen.findByRole('dialog')
  await user.type(within(dialog).getByLabelText('Strategy ID'), 'algo-team-b')
  await user.type(
    within(dialog).getByLabelText('Route endpoint URL'),
    'http://algo-b.internal:9000/v1/route'
  )
  await user.type(within(dialog).getByLabelText('Strategy API key'), 'sk-b-1')
  await user.click(within(dialog).getByRole('button', { name: 'Save' }))

  await waitFor(() => expect(api.put).toHaveBeenCalledTimes(2))
  expect(api.put).toHaveBeenNthCalledWith(1, '/api/option/', {
    key: 'autorouter_setting.strategies',
    value: expect.stringContaining('"id":"algo-team-b"'),
  })
  // 没填反馈回调地址时不写这个字段，由网关从选路地址推导。
  expect(api.put).toHaveBeenNthCalledWith(1, '/api/option/', {
    key: 'autorouter_setting.strategies',
    value: expect.not.stringContaining('feedback_endpoint'),
  })
  expect(api.put).toHaveBeenNthCalledWith(2, '/api/option/', {
    key: 'autorouter_setting.strategy_api_key',
    value: '{"algo-team-b":"sk-b-1"}',
  })
})

test('a feedback endpoint entered for a strategy is saved with it', async () => {
  const user = userEvent.setup()
  mockStatus('option')
  renderSection()

  await user.click(await screen.findByRole('button', { name: 'Add strategy' }))
  const dialog = await screen.findByRole('dialog')
  await user.type(within(dialog).getByLabelText('Strategy ID'), 'algo-team-c')
  await user.type(
    within(dialog).getByLabelText('Route endpoint URL'),
    'http://algo-c.internal:9000/v1/route'
  )
  await user.type(
    within(dialog).getByLabelText('Feedback endpoint URL'),
    'http://feedback.internal/ratings'
  )
  await user.click(within(dialog).getByRole('button', { name: 'Save' }))

  await waitFor(() => expect(api.put).toHaveBeenCalledTimes(1))
  expect(api.put).toHaveBeenCalledWith('/api/option/', {
    key: 'autorouter_setting.strategies',
    value: expect.stringContaining(
      '"feedback_endpoint":"http://feedback.internal/ratings"'
    ),
  })
})

test('a feedback endpoint that is not an http URL is refused and nothing is saved', async () => {
  const user = userEvent.setup()
  mockStatus('option')
  renderSection()

  await user.click(await screen.findByRole('button', { name: 'Add strategy' }))
  const dialog = await screen.findByRole('dialog')
  await user.type(within(dialog).getByLabelText('Strategy ID'), 'algo-team-d')
  await user.type(
    within(dialog).getByLabelText('Route endpoint URL'),
    'http://algo-d.internal:9000/v1/route'
  )
  await user.type(
    within(dialog).getByLabelText('Feedback endpoint URL'),
    'feedback.internal/ratings'
  )
  await user.click(within(dialog).getByRole('button', { name: 'Save' }))

  expect(await within(dialog).findByText('Must be an http or https URL')).toBeVisible()
  expect(api.put).not.toHaveBeenCalled()
})

test('an auto retry limit above 100 is rejected on the field and nothing is saved', async () => {
  const user = userEvent.setup()
  mockStatus('option')
  renderSection()

  const limit = await screen.findByLabelText('Auto retry limit')
  fireEvent.change(limit, { target: { value: '101' } })
  await user.click(screen.getByRole('button', { name: 'Save Changes' }))

  await waitFor(() => expect(limit).toHaveAttribute('aria-invalid', 'true'))
  expect(api.put).not.toHaveBeenCalled()
})
