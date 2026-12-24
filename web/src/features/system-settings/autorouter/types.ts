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

export type AutoRouterSettings = {
  'autorouter_setting.enabled': boolean
  'autorouter_setting.max_retries': number
  'autorouter_setting.default_preference': string
  /** JSON array of StrategyConfig. */
  'autorouter_setting.strategies': string
  /** JSON object of TrafficPolicy. */
  'autorouter_setting.traffic_policy': string
  /** on or off; values saved before the switch (decisions, all) mean on. */
  'autorouter_setting.route_log_mode': string
  'autorouter_setting.route_log_retention_days': number
  /** Root address of feedback links; blank falls back to the server address. */
  'autorouter_setting.feedback_base_url': string
  /** Minimum seconds between two feedback links in one conversation; 0 means no wait. */
  'autorouter_setting.feedback_cooldown_seconds': number
}

export type AutoRouterConnectionSource = 'option' | 'env' | ''

export type AutoRouterConnectionKey = 'catalog_api_key'

export type AutoRouterBucketingUnit = 'token' | 'user' | 'token_session'

export type AutoRouterStrategyConfig = {
  id: string
  type: 'remote_http'
  endpoint: string
  api_key_env?: string
  timeout_ms?: number
  candidate_models?: string[]
  need_scheduler_preview?: boolean
  reroute_on_retry?: boolean
  /** Where user ratings are posted; blank derives /v1/feedback from the endpoint. */
  feedback_endpoint?: string
}

export type AutoRouterAllowlistRule = {
  user_ids?: number[]
  token_ids?: number[]
  strategy_id: string
  variant?: string
}

export type AutoRouterExperimentBucket = {
  variant: string
  strategy_id: string
  weight_bps: number
}

export type AutoRouterExperimentConfig = {
  id: string
  salt?: string
  unit?: AutoRouterBucketingUnit
  buckets: AutoRouterExperimentBucket[]
}

export type AutoRouterTrafficPolicy = {
  active_strategy?: string
  fallback_strategy?: string
  shadow_strategy?: string
  shadow_strategies?: string[]
  allowlist?: AutoRouterAllowlistRule[]
  experiment?: AutoRouterExperimentConfig
}

export type AutoRouterStatus = {
  enabled: boolean
  ready: boolean
  active_strategy: string
  strategy_count: number
  strategy_key_sources: Record<string, AutoRouterConnectionSource>
  sources: Record<AutoRouterConnectionKey, AutoRouterConnectionSource>
}

export type AutoRouterResponse<TData> = {
  success: boolean
  message: string
  data: TData
}
