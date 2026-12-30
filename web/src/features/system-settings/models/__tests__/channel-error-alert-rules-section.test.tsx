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
import { afterEach, describe, expect, it, vi } from 'vitest'

import { getChannelModelEvents, updateSystemOption } from '../../api'
import { ChannelErrorAlertRulesSection } from '../channel-error-alert-rules-section'

vi.mock('@/features/channels/api', () => ({
  getChannels: vi.fn().mockResolvedValue({
    success: true,
    data: {
      items: [
        { id: 2, name: 'kiro-us', type: 14 },
        { id: 5, name: 'kiro-jp', type: 14 },
        { id: 7, name: 'openai-main', type: 1 },
      ],
      total: 3,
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
  updateSystemOption: vi.fn(
    async (request: { key: string; value: unknown }) => ({
      success: true,
      message: '',
      data: { key: request.key, value: String(request.value) },
    })
  ),
}))

function renderSection(enabled: boolean, rules = '') {
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  })
  render(
    <QueryClientProvider client={queryClient}>
      <ChannelErrorAlertRulesSection
        defaultValues={{
          'monitor_setting.channel_error_alert_rules_enabled': enabled,
          'monitor_setting.channel_error_alert_rules_allow_disable': false,
          'monitor_setting.channel_error_alert_rules': rules,
          'monitor_setting.channel_error_alert_recovery_enabled': false,
          'monitor_setting.channel_error_alert_recovery_success_threshold': 2,
          'monitor_setting.channel_error_alert_recovery_delay_minutes': 5,
          'monitor_setting.channel_error_alert_recovery_interval_minutes': 1,
          'monitor_setting.channel_error_alert_wecom_bot_enabled': false,
          'monitor_setting.channel_error_alert_wecom_bot_url':
            'https://alertplus.intsig.net/api/alarm/receive/',
          'monitor_setting.channel_error_alert_wecom_bot_webhook_key_configured': false,
          'monitor_setting.channel_error_alert_wecom_bot_contact': '',
        }}
      />
    </QueryClientProvider>
  )
  return queryClient
}

function submitForm() {
  const form = document.querySelector('form')
  if (!form) throw new Error('settings form not found')
  fireEvent.submit(form)
}

afterEach(() => {
  vi.mocked(updateSystemOption).mockClear()
  vi.mocked(getChannelModelEvents).mockClear()
})

describe('ChannelErrorAlertRulesSection', () => {
  it('saves a rule added from the list with a whole vendor selected', async () => {
    const user = userEvent.setup()
    const queryClient = renderSection(true)

    await user.click(screen.getByRole('button', { name: 'Add rule' }))
    await user.type(screen.getByLabelText('Status codes'), '503, 429')
    await user.type(
      screen.getByPlaceholderText('Press Enter to add a keyword'),
      'Upstream Rate Limit{Enter}'
    )
    await user.click(screen.getByRole('button', { name: 'Select channels' }))
    await user.click(await screen.findByRole('checkbox', { name: 'Anthropic' }))
    await user.click(screen.getByRole('button', { name: 'Confirm (2)' }))
    expect(screen.getByText('2 channels selected')).toBeInTheDocument()
    submitForm()

    await waitFor(() => {
      expect(updateSystemOption).toHaveBeenCalledWith({
        key: 'monitor_setting.channel_error_alert_rules',
        value: JSON.stringify([
          {
            name: 'rule-1',
            channel_ids: [2, 5],
            status_codes: '429,503',
            keywords: ['upstream rate limit'],
            window_minutes: 5,
            threshold: 10,
            consecutive_threshold: 3,
            action: 'alert',
            alert_cooldown_minutes: 10,
          },
        ]),
      })
    })

    queryClient.clear()
  })

  it('adding the same preset twice saves two rules with unique names', async () => {
    const user = userEvent.setup()
    const queryClient = renderSection(true)

    for (let i = 0; i < 2; i++) {
      await user.click(screen.getByRole('button', { name: 'Add from preset' }))
      await user.click(
        await screen.findByRole('menuitem', { name: /Account pool exhausted/ })
      )
    }
    submitForm()

    await waitFor(() => {
      expect(updateSystemOption).toHaveBeenCalledWith(
        expect.objectContaining({
          key: 'monitor_setting.channel_error_alert_rules',
        })
      )
    })
    const saved = vi
      .mocked(updateSystemOption)
      .mock.calls.find(
        ([request]) =>
          request.key === 'monitor_setting.channel_error_alert_rules'
      )?.[0]
    const rules = JSON.parse(String(saved?.value))
    expect(rules.map((rule: { name: string }) => rule.name)).toEqual([
      'codex2api-pool-exhausted',
      'codex2api-pool-exhausted-2',
    ])
    expect(rules[0]).toMatchObject({
      channel_ids: [],
      status_codes: '503',
      action: 'alert_and_disable',
    })
    expect(rules[0].keywords).toContain('无可用账号，请稍后重试')

    queryClient.clear()
  })

  it('rejects a rule without status codes or keywords and does not save', async () => {
    const user = userEvent.setup()
    const queryClient = renderSection(true)

    await user.click(screen.getByRole('button', { name: 'Add rule' }))
    submitForm()

    expect(
      await screen.findByText(
        'Channel error alert rule #1: at least one of status_codes or keywords is required'
      )
    ).toBeInTheDocument()
    expect(updateSystemOption).not.toHaveBeenCalled()

    queryClient.clear()
  })

  it('keeps saved rules read-only while the master switch is off', () => {
    const queryClient = renderSection(
      false,
      JSON.stringify([{ name: 'kiro-429', status_codes: '429', threshold: 1 }])
    )

    expect(screen.getByLabelText('Rule name')).toHaveValue('kiro-429')
    expect(screen.getByLabelText('Rule name')).toBeDisabled()
    expect(screen.getByRole('button', { name: 'Add rule' })).toBeDisabled()
    expect(
      screen.getByRole('button', { name: 'Add from preset' })
    ).toBeDisabled()
    expect(
      screen.getByRole('switch', {
        name: 'Allow alert rules to disable channels',
      })
    ).toHaveAttribute('aria-disabled', 'true')

    queryClient.clear()
  })

  it('queries alert rule events only on the log tab', async () => {
    const user = userEvent.setup()
    const queryClient = renderSection(true)

    expect(getChannelModelEvents).not.toHaveBeenCalled()
    await user.click(screen.getByRole('tab', { name: 'Log Query' }))

    await waitFor(() => {
      expect(getChannelModelEvents).toHaveBeenCalledWith(
        expect.objectContaining({ scope: 'alert_rule' })
      )
    })
    expect(
      await screen.findByText('No alert rule events found')
    ).toBeInTheDocument()

    queryClient.clear()
  })

  it('saves a new bot key before turning the alert rule bot on', async () => {
    const user = userEvent.setup()
    const queryClient = renderSection(true)

    await user.click(
      screen.getByRole('switch', { name: 'Enable WeCom bot notifications' })
    )
    await user.type(screen.getByLabelText('Webhook Key'), 'rule-secret')
    submitForm()

    await waitFor(() => {
      expect(updateSystemOption).toHaveBeenCalledTimes(2)
    })
    expect(
      vi.mocked(updateSystemOption).mock.calls.map(([call]) => call)
    ).toEqual([
      {
        key: 'monitor_setting.channel_error_alert_wecom_bot_webhook_key',
        value: 'rule-secret',
      },
      {
        key: 'monitor_setting.channel_error_alert_wecom_bot_enabled',
        value: true,
      },
    ])

    queryClient.clear()
  })

  it('refuses to turn the bot on without a webhook key', async () => {
    const user = userEvent.setup()
    const queryClient = renderSection(true)

    await user.click(
      screen.getByRole('switch', { name: 'Enable WeCom bot notifications' })
    )
    submitForm()

    expect(
      await screen.findByText(
        'Webhook Key is required before enabling notifications'
      )
    ).toBeInTheDocument()
    expect(updateSystemOption).not.toHaveBeenCalled()

    queryClient.clear()
  })

  it('saves recovery settings before turning recovery on', async () => {
    const user = userEvent.setup()
    const queryClient = renderSection(true)

    await user.click(
      screen.getByRole('switch', { name: 'Enable automatic recovery' })
    )
    fireEvent.change(screen.getByLabelText('Recovery success threshold'), {
      target: { value: '3' },
    })
    submitForm()

    await waitFor(() => {
      expect(updateSystemOption).toHaveBeenCalledTimes(2)
    })
    expect(
      vi.mocked(updateSystemOption).mock.calls.map(([call]) => call)
    ).toEqual([
      {
        key: 'monitor_setting.channel_error_alert_recovery_success_threshold',
        value: 3,
      },
      {
        key: 'monitor_setting.channel_error_alert_recovery_enabled',
        value: true,
      },
    ])

    queryClient.clear()
  })

  it('hides the model filter on the alert rule log', async () => {
    const user = userEvent.setup()
    const queryClient = renderSection(true)

    await user.click(screen.getByRole('tab', { name: 'Log Query' }))

    expect(await screen.findByLabelText('Channel ID')).toBeInTheDocument()
    expect(screen.queryByLabelText('Model')).not.toBeInTheDocument()

    queryClient.clear()
  })
})
