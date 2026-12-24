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
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { useState } from 'react'
import { beforeEach, expect, test, vi } from 'vitest'

import { api } from '@/lib/api'

import { SettingsPageProvider } from '../../components/settings-page-context'
import { TrafficSection } from '../traffic-section'
import type { AutoRouterSettings } from '../types'

const baseSettings: AutoRouterSettings = {
  'autorouter_setting.enabled': true,
  'autorouter_setting.max_retries': 10,
  'autorouter_setting.default_preference': 'balanced',
  'autorouter_setting.strategies': JSON.stringify([
    {
      id: 'autorouter-v1',
      type: 'remote_http',
      endpoint: 'http://127.0.0.1:8310/v1/route',
    },
    {
      id: 'algo-b',
      type: 'remote_http',
      endpoint: 'http://127.0.0.1:8311/v1/route',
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
        <TrafficSection settings={{ ...baseSettings, ...props.values }} />
      </SettingsPageProvider>
    </>
  )
}

function renderTraffic(values?: Partial<AutoRouterSettings>) {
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

test('enabling an A/B experiment converts percentage share into weight_bps and saves traffic_policy', async () => {
  const user = userEvent.setup()
  renderTraffic()

  await user.click(
    screen.getByRole('switch', { name: 'Enable A/B bucketing experiment' })
  )
  const expIdInput = await screen.findByLabelText('Experiment ID')
  fireEvent.change(expIdInput, { target: { value: 'exp_2026_ab' } })

  const pctInput = screen.getByLabelText('Traffic share (%)')
  fireEvent.change(pctInput, { target: { value: '25.5' } })

  await user.click(screen.getByRole('button', { name: 'Save Changes' }))

  await waitFor(() => expect(api.put).toHaveBeenCalledTimes(1))
  const call = vi.mocked(api.put).mock.calls[0]
  expect(call).toBeDefined()
  if (!call) throw new Error('expected api.put call')
  expect(call[0]).toBe('/api/option/')
  const payload = JSON.parse(
    (call[1] as { key: string; value: string }).value
  ) as {
    experiment: { id: string; buckets: { weight_bps: number }[] }
  }
  expect(payload.experiment.id).toBe('exp_2026_ab')
  expect(payload.experiment.buckets[0]?.weight_bps).toBe(2550)
})

test('the active strategy can be handed back to the built-in strategy', async () => {
  const user = userEvent.setup()
  renderTraffic()

  await user.click(screen.getByRole('combobox', { name: 'Active strategy' }))
  await user.click(
    await screen.findByRole('option', { name: 'Built-in strategy' })
  )
  await user.click(screen.getByRole('button', { name: 'Save Changes' }))

  await waitFor(() => expect(api.put).toHaveBeenCalledTimes(1))
  const call = vi.mocked(api.put).mock.calls[0]
  if (!call) throw new Error('expected api.put call')
  const payload = JSON.parse(
    (call[1] as { key: string; value: string }).value
  ) as { active_strategy?: string }
  expect(payload.active_strategy).toBe('builtin')
})

test('rejects saving when experiment bucket percentages exceed 100%', async () => {
  const user = userEvent.setup()
  renderTraffic({
    'autorouter_setting.traffic_policy': JSON.stringify({
      active_strategy: 'autorouter-v1',
      experiment: {
        id: 'exp_over',
        unit: 'token',
        buckets: [
          { variant: 'a', strategy_id: 'autorouter-v1', weight_bps: 6000 },
          { variant: 'b', strategy_id: 'algo-b', weight_bps: 4000 },
        ],
      },
    }),
  })

  const shares = await screen.findAllByLabelText('Traffic share (%)')
  fireEvent.change(shares[1] as HTMLElement, { target: { value: '50' } })
  await user.click(screen.getByRole('button', { name: 'Save Changes' }))

  expect(api.put).not.toHaveBeenCalled()
})
