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
import { describe, expect, it, vi } from 'vitest'

import { getChannelModelEvents, updateSystemOption } from '../../api'
import { ChannelModelCircuitBreakerSection } from '../channel-model-circuit-breaker-section'

vi.mock('@/features/channels/api', () => ({
  getChannels: vi.fn().mockResolvedValue({
    success: true,
    data: {
      items: [{ id: 2, name: 'kiro-us' }],
      total: 1,
      page: 1,
      page_size: 100,
    },
  }),
}))

vi.mock('../../api', () => ({
  getChannelModelEvents: vi.fn().mockResolvedValue({
    success: true,
    data: { page: 1, page_size: 20, total: 0, items: [] },
  }),
  updateSystemOption: vi.fn(async (request: { key: string; value: unknown }) => ({
    success: true,
    message: '',
    data: { key: request.key, value: String(request.value) },
  })),
}))

function renderSection(
  circuitBreakerEnabled: boolean,
  recoveryEnabled = true,
  alertRulesJson = ''
) {
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  })
  render(
    <QueryClientProvider client={queryClient}>
      <ChannelModelCircuitBreakerSection
        defaultValues={{
          'monitor_setting.channel_model_circuit_breaker_enabled':
            circuitBreakerEnabled,
          'monitor_setting.channel_model_excluded_channel_ids': '',
          'monitor_setting.channel_error_window_minutes': 5,
          'monitor_setting.channel_error_threshold': 20,
          'monitor_setting.channel_error_consecutive_threshold': 10,
          'monitor_setting.channel_error_status_codes': '429,503',
          'monitor_setting.channel_error_alert_rules': alertRulesJson,
          'monitor_setting.channel_error_alert_rules_enabled': true,
          'monitor_setting.channel_error_alert_rules_allow_disable': true,
          'monitor_setting.channel_model_recovery_enabled': recoveryEnabled,
          'monitor_setting.channel_model_recovery_success_threshold': 2,
          'monitor_setting.channel_model_recovery_delay_minutes': 5,
          'monitor_setting.channel_model_recovery_interval_minutes': 1,
          'monitor_setting.channel_model_recovery_concurrency': 4,
          'monitor_setting.channel_model_event_retention_days': 30,
          'monitor_setting.channel_model_wecom_bot_enabled': false,
          'monitor_setting.channel_model_wecom_bot_url':
            'https://alertplus.intsig.net/api/alarm/receive/',
          'monitor_setting.channel_model_wecom_bot_webhook_key_configured': false,
          'monitor_setting.channel_model_wecom_bot_contact': '',
        }}
      />
    </QueryClientProvider>
  )
  return queryClient
}

describe('ChannelModelCircuitBreakerSection', () => {
  it('shows configuration first and only loads logs after switching tabs', async () => {
    const user = userEvent.setup()
    const queryClient = renderSection(true)

    expect(
      screen.getByRole('tab', { name: 'Parameter Configuration' })
    ).toHaveAttribute('data-active')
    expect(screen.queryByText('Circuit breaker and recovery logs')).not.toBeInTheDocument()
    expect(getChannelModelEvents).not.toHaveBeenCalled()

    await user.click(screen.getByRole('tab', { name: 'Log Query' }))

    expect(screen.getByText('Circuit breaker and recovery logs')).toBeInTheDocument()
    expect(getChannelModelEvents).toHaveBeenCalledTimes(1)

    queryClient.clear()
  })

  it('shows recovery defaults and disables dependent fields when circuit breaker is off', () => {
    const queryClient = renderSection(false)

    expect(
      screen.getByRole('switch', {
        name: 'Enable channel-model circuit breaker',
      })
    ).not.toBeChecked()
    expect(
      screen.getByRole('spinbutton', { name: 'Failure window (minutes)' })
    ).toBeDisabled()
    expect(
      screen.getByRole('textbox', { name: 'Excluded channel IDs' })
    ).toBeDisabled()
    expect(
      screen.getByRole('spinbutton', {
        name: 'Consecutive successes to recover',
      })
    ).toHaveValue(2)
    expect(
      screen.getByRole('spinbutton', {
        name: 'Wait before first probe (minutes)',
      })
    ).toHaveValue(5)
    expect(
      screen.getByRole('spinbutton', {
        name: 'Recovery probe interval (minutes)',
      })
    ).toHaveValue(1)
    expect(
      screen.getByRole('spinbutton', { name: 'Recovery probe concurrency' })
    ).toHaveValue(4)

    queryClient.clear()
  })

  it('enables circuit breaker and recovery inputs through their switches', async () => {
    const user = userEvent.setup()
    const queryClient = renderSection(false)
    const circuitBreakerSwitch = screen.getByRole('switch', {
      name: 'Enable channel-model circuit breaker',
    })

    await user.click(circuitBreakerSwitch)

    expect(
      screen.getByRole('spinbutton', { name: 'Failure window (minutes)' })
    ).toBeEnabled()
    expect(
      screen.getByRole('textbox', { name: 'Excluded channel IDs' })
    ).toBeEnabled()
    expect(
      screen.getByRole('spinbutton', {
        name: 'Consecutive successes to recover',
      })
    ).toBeEnabled()

    queryClient.clear()
  })

  it('accepts full-width separators and duplicate excluded channel IDs', async () => {
    const user = userEvent.setup()
    const queryClient = renderSection(true)
    const excludedInput = screen.getByRole('textbox', {
      name: 'Excluded channel IDs',
    })

    await user.type(excludedInput, '10，2,10')

    expect(excludedInput).toHaveValue('10，2,10')
    expect(screen.queryByText(/Invalid channel IDs/)).not.toBeInTheDocument()

    queryClient.clear()
  })

  it('keeps alert rules editable when the circuit breaker is off', () => {
    const queryClient = renderSection(false)

    expect(
      screen.getByRole('textbox', { name: 'Alert rules JSON' })
    ).toBeEnabled()
    expect(screen.getByText('Channel error alert rules')).toBeInTheDocument()

    queryClient.clear()
  })

  it('rejects invalid alert rules even when the circuit breaker is off', async () => {
    const queryClient = renderSection(
      false,
      true,
      JSON.stringify([{ name: 'missing-condition', threshold: 1 }])
    )

    const form = document.querySelector('form')
    if (!form) throw new Error('settings form not found')
    fireEvent.submit(form)

    expect(
      await screen.findByText(
        'Channel error alert rule #1: at least one of status_codes or keywords is required'
      )
    ).toBeInTheDocument()
    expect(updateSystemOption).not.toHaveBeenCalled()

    queryClient.clear()
  })

  it('saves channels picked for a rule as normalized channel_ids', async () => {
    const user = userEvent.setup()
    vi.mocked(updateSystemOption).mockClear()
    const queryClient = renderSection(
      false,
      true,
      JSON.stringify([
        {
          name: 'kiro-upstream',
          channel_ids: [10],
          status_codes: '503, 429',
          keywords: [' Timeout '],
          threshold: 3,
        },
      ])
    )

    const channelInput = screen
      .getAllByRole('combobox')
      .find((element) => element.tagName === 'INPUT')
    if (!channelInput) throw new Error('channel picker input not found')
    await user.click(channelInput)
    await user.click(await screen.findByRole('option', { name: /#2 kiro-us/ }))
    const form = document.querySelector('form')
    if (!form) throw new Error('settings form not found')
    fireEvent.submit(form)

    await waitFor(() => {
      expect(updateSystemOption).toHaveBeenCalledWith({
        key: 'monitor_setting.channel_error_alert_rules',
        value: JSON.stringify([
          {
            name: 'kiro-upstream',
            channel_ids: [2, 10],
            status_codes: '429,503',
            keywords: ['timeout'],
            window_minutes: 5,
            threshold: 3,
            consecutive_threshold: 0,
            action: 'alert',
            alert_cooldown_minutes: 10,
          },
        ]),
      })
    })

    queryClient.clear()
  })

  it('requires a webhook key before WeCom notifications can be enabled', async () => {
    const user = userEvent.setup()
    const queryClient = renderSection(true)
    const notificationSwitch = screen.getByRole('switch', {
      name: 'Enable WeCom bot notifications',
    })

    expect(notificationSwitch).not.toBeChecked()
    await user.click(notificationSwitch)
    const form = document.querySelector('form')
    if (!form) throw new Error('settings form not found')
    fireEvent.submit(form)

    expect(
      await screen.findByText(
        'Webhook Key is required before enabling notifications'
      )
    ).toBeInTheDocument()

    queryClient.clear()
  })
})
