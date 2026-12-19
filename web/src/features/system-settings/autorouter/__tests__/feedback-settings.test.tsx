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
import { FeedbackSettings } from '../feedback-settings'
import type { AutoRouterSettings } from '../types'

const settings = {
  'autorouter_setting.feedback_base_url': 'https://maas.example.com',
  'autorouter_setting.feedback_cooldown_seconds': 60,
} as AutoRouterSettings

function Fixture() {
  const [container, setContainer] = useState<HTMLDivElement | null>(null)
  return (
    <>
      <div ref={setContainer} />
      <SettingsPageProvider actionsContainer={container}>
        <FeedbackSettings settings={settings} />
      </SettingsPageProvider>
    </>
  )
}

function renderSettings() {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  })
  render(
    <QueryClientProvider client={client}>
      <Fixture />
    </QueryClientProvider>
  )
}

beforeEach(() => {
  vi.spyOn(api, 'put').mockResolvedValue({ data: { success: true } })
})

test('shows the base URL and the cooldown stored on the server', () => {
  renderSettings()

  expect(screen.getByLabelText('Feedback link base URL')).toHaveValue(
    'https://maas.example.com'
  )
  expect(screen.getByLabelText('Feedback cooldown (seconds)')).toHaveValue(60)
})

test('clearing the base URL saves an empty value', async () => {
  const user = userEvent.setup()
  renderSettings()

  fireEvent.change(screen.getByLabelText('Feedback link base URL'), {
    target: { value: '' },
  })
  await user.click(screen.getByRole('button', { name: 'Save Changes' }))

  await waitFor(() => expect(api.put).toHaveBeenCalledTimes(1))
  expect(api.put).toHaveBeenCalledWith('/api/option/', {
    key: 'autorouter_setting.feedback_base_url',
    value: '',
  })
})

test.each(['maas.example.com', 'ftp://maas.example.com'])(
  'a base URL of %s is rejected on the field and nothing is saved',
  async (url) => {
    const user = userEvent.setup()
    renderSettings()

    const baseUrl = screen.getByLabelText('Feedback link base URL')
    fireEvent.change(baseUrl, { target: { value: url } })
    await user.click(screen.getByRole('button', { name: 'Save Changes' }))

    await waitFor(() => expect(baseUrl).toHaveAttribute('aria-invalid', 'true'))
    expect(api.put).not.toHaveBeenCalled()
  }
)

test('a cooldown of 0 is saved as a number', async () => {
  const user = userEvent.setup()
  renderSettings()

  fireEvent.change(screen.getByLabelText('Feedback cooldown (seconds)'), {
    target: { value: '0' },
  })
  await user.click(screen.getByRole('button', { name: 'Save Changes' }))

  await waitFor(() => expect(api.put).toHaveBeenCalledTimes(1))
  expect(api.put).toHaveBeenCalledWith('/api/option/', {
    key: 'autorouter_setting.feedback_cooldown_seconds',
    value: 0,
  })
})

test('a negative cooldown is rejected on the field and nothing is saved', async () => {
  const user = userEvent.setup()
  renderSettings()

  const cooldown = screen.getByLabelText('Feedback cooldown (seconds)')
  fireEvent.change(cooldown, { target: { value: '-1' } })
  await user.click(screen.getByRole('button', { name: 'Save Changes' }))

  await waitFor(() => expect(cooldown).toHaveAttribute('aria-invalid', 'true'))
  expect(api.put).not.toHaveBeenCalled()
})
