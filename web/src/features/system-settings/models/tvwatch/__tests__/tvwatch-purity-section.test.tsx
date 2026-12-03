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
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { api } from '@/lib/api'

import { TvWatchPuritySection } from '../tvwatch-purity-section'

vi.mock('@/lib/api', () => ({
  api: {
    get: vi.fn(),
    put: vi.fn(),
    post: vi.fn(),
  },
}))

vi.mock('../../../components/settings-page-context', () => ({
  SettingsPageFormActions: (props: {
    onSave: () => void
    isSaving?: boolean
  }) => (
    <button
      type='button'
      disabled={props.isSaving}
      onClick={() => props.onSave()}
    >
      Save Settings
    </button>
  ),
}))

function renderWithQueryClient() {
  const client = new QueryClient({
    defaultOptions: {
      queries: { retry: false },
      mutations: { retry: false },
    },
  })
  return render(
    <QueryClientProvider client={client}>
      <TvWatchPuritySection />
    </QueryClientProvider>
  )
}

describe('TvWatchPuritySection', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    vi.mocked(api.get).mockImplementation(async (url: string) => {
      if (url === '/api/tvwatch/config') {
        return {
          data: {
            success: true,
            data: {
              enabled: false,
              api_base: 'https://tvwatch.example.com',
              effective_api_base: 'https://tvwatch.example.com',
              api_base_source: 'option',
              api_key_set: true,
              api_key_source: 'option',
              gateway_base_url: 'https://maas.example.com/v1',
              effective_gateway_base_url: 'https://maas.example.com/v1',
              gateway_base_url_source: 'option',
              token_id: 42,
              token_summary: {
                id: 42,
                name: 'purity-biz-key',
                user_id: 2,
                username: 'root_billing',
                scene: 'business',
                status: 1,
                unlimited_quota: true,
                remain_quota: 0,
                used_quota: 100,
                valid: true,
              },
              debounce_seconds: 20,
              baseline_initialized: true,
              status_counts: {
                pending: 0,
                submitted: 1,
                ignored: 1,
                skipped_existing: 3,
                failed: 1,
              },
            },
          },
        }
      }
      if (url.startsWith('/api/tvwatch/candidate-tokens')) {
        return {
          data: {
            success: true,
            data: [
              {
                id: 42,
                name: 'purity-biz-key',
                user_id: 2,
                username: 'root_billing',
                scene: 'business',
                status: 1,
                unlimited_quota: true,
                remain_quota: 0,
                used_quota: 100,
                valid: true,
              },
            ],
          },
        }
      }
      if (url.startsWith('/api/tvwatch/submissions')) {
        return {
          data: {
            success: true,
            data: {
              items: [
                {
                  id: 7,
                  channel_id: 12,
                  channel_name: 'Relay-A',
                  external_model: 'qwen-4-max-alias',
                  upstream_model: 'qwen-4-max',
                  status: 'failed',
                  attempts: 3,
                  ready_at: 0,
                  last_error: 'HTTP 429: daily quota exceeded',
                  created_at: 1795840000,
                  updated_at: 1795840100,
                },
              ],
              total: 1,
              page: 1,
              page_size: 20,
            },
          },
        }
      }
      throw new Error(`Unexpected GET ${url}`)
    })
  })

  afterEach(() => {
    vi.restoreAllMocks()
  })

  it('loads default-disabled configuration and displays bound business key owner', async () => {
    renderWithQueryClient()

    const toggle = await screen.findByRole('switch')
    expect(toggle).toHaveAttribute('aria-checked', 'false')
    expect(
      screen.getByDisplayValue('https://tvwatch.example.com')
    ).toBeInTheDocument()
    expect(
      screen.getByDisplayValue('#42 purity-biz-key (root_billing)')
    ).toBeInTheDocument()
  })

  it('switches to submission records tab and triggers manual retry on failed row', async () => {
    const user = userEvent.setup()
    vi.mocked(api.post).mockResolvedValueOnce({
      data: {
        success: true,
        data: {
          id: 7,
          channel_id: 12,
          channel_name: 'Relay-A',
          external_model: 'qwen-4-max',
          upstream_model: 'qwen-4-max',
          status: 'submitted',
          submission_id: 'sub_99',
          attempts: 1,
          ready_at: 0,
          created_at: 1795840000,
          updated_at: 1795840200,
        },
      },
    })

    renderWithQueryClient()
    await screen.findByRole('switch')

    await user.click(screen.getByRole('tab', { name: /Submission records/i }))
    expect(await screen.findByText('qwen-4-max-alias')).toBeInTheDocument()
    expect(screen.getByText('qwen-4-max')).toBeInTheDocument()
    expect(
      screen.getByText('HTTP 429: daily quota exceeded')
    ).toBeInTheDocument()

    await user.click(screen.getByRole('button', { name: /Retry/i }))
    await waitFor(() => {
      expect(api.post).toHaveBeenCalledWith('/api/tvwatch/submissions/7/retry')
    })
  })
})
