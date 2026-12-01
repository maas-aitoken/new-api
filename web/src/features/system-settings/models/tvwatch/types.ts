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

export type TvWatchSubmissionStatus =
  | 'pending'
  | 'submitted'
  | 'ignored'
  | 'skipped_existing'
  | 'failed'

export type TvWatchTokenSummary = {
  id: number
  name: string
  user_id: number
  username: string
  scene: string
  status: number
  unlimited_quota: boolean
  remain_quota: number
  used_quota: number
  valid: boolean
  invalid_reason?: string
}

export type TvWatchConfig = {
  enabled: boolean
  api_base: string
  effective_api_base: string
  api_base_source: '' | 'option' | 'env'
  api_key_set: boolean
  api_key_source: '' | 'option' | 'env'
  gateway_base_url: string
  effective_gateway_base_url: string
  gateway_base_url_source: '' | 'option' | 'server_address'
  token_id: number
  token_summary?: TvWatchTokenSummary
  debounce_seconds: number
  baseline_initialized: boolean
  status_counts: Record<TvWatchSubmissionStatus, number>
}

export type TvWatchConfigUpdatePayload = {
  enabled?: boolean
  api_base?: string
  api_key?: string
  clear_api_key?: boolean
  gateway_base_url?: string
  token_id?: number
  debounce_seconds?: number
}

export type TvWatchSubmissionItem = {
  id: number
  channel_id: number
  channel_name: string
  external_model: string
  upstream_model: string
  status: TvWatchSubmissionStatus
  submission_id?: string
  attempts: number
  ready_at: number
  submitted_at?: number
  last_error?: string
  trigger_actor_id?: number
  trigger_username?: string
  created_at: number
  updated_at: number
}

export type TvWatchSubmissionsPage = {
  items: TvWatchSubmissionItem[]
  total: number
  page: number
  page_size: number
}

export type TvWatchSubmissionsQuery = {
  page?: number
  page_size?: number
  status?: string
  channel_id?: number
  keyword?: string
}
