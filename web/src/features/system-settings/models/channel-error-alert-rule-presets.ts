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
import {
  DEFAULT_CHANNEL_ERROR_ALERT_RULE_COOLDOWN_MINUTES,
  DEFAULT_CHANNEL_ERROR_ALERT_RULE_WINDOW_MINUTES,
  type ChannelErrorAlertRule,
  type ChannelErrorAlertRuleAction,
} from './channel-error-alert-rules'

export type ChannelErrorAlertRulePreset = {
  /** i18n key shown in the preset menu. */
  title: string
  name: string
  status_codes: string
  keywords: string[]
  action: ChannelErrorAlertRuleAction
}

export type ChannelErrorAlertRulePresetGroup = {
  upstream: string
  presets: ChannelErrorAlertRulePreset[]
}

// Error responses of the upstream gateways most channels point at. Keywords
// are lowercase substrings of the upstream error.message, in both the Chinese
// source text and the English translation where the gateway localizes it.
// Only pool-level failures default to disabling the channel; capacity,
// transport and API key problems only alert.
export const CHANNEL_ERROR_ALERT_RULE_PRESET_GROUPS: ChannelErrorAlertRulePresetGroup[] =
  [
    {
      upstream: 'codex2api',
      presets: [
        {
          title: 'Account pool exhausted',
          name: 'codex2api-pool-exhausted',
          status_codes: '503',
          keywords: [
            '无可用账号，请稍后重试',
            'no available accounts, please retry later',
            'no available account, please retry later',
            '无可用付费或未知套餐账号',
            '账号池额度已耗尽',
            'account pool quota exhausted',
            'no eligible codex oauth account',
          ],
          action: 'alert_and_disable',
        },
        {
          title: 'Upstream accounts unauthorized or forbidden',
          name: 'codex2api-upstream-auth',
          status_codes: '503',
          keywords: [
            '账号池暂无可用账号',
            'no available accounts in pool',
            'no available account in the pool',
          ],
          action: 'alert_and_disable',
        },
        {
          title: 'All accounts rate limited',
          name: 'codex2api-pool-rate-limited',
          status_codes: '429',
          keywords: [
            'codex 账号用量窗口已达上限',
            'codex account usage window limit reached',
            'codex 账号瞬时限流中',
            'codex account is temporarily rate limited',
            'all accounts rate limited',
            'antigravity account quota exhausted',
          ],
          action: 'alert',
        },
        {
          title: 'Account concurrency saturated',
          name: 'codex2api-pool-saturated',
          status_codes: '503',
          keywords: [
            '账号并发窗口已满',
            'account concurrency window is full',
            'scheduler wait queue is full',
            'account selection timed out',
          ],
          action: 'alert',
        },
        {
          title: 'Upstream stream broken or timed out',
          name: 'codex2api-upstream-stream-failure',
          status_codes: '502,504',
          keywords: [
            '上游流提前结束',
            'upstream stream ended early',
            '上游流读取失败',
            'failed to read upstream stream',
            '上游首字超时',
            'upstream first token timeout',
            '未收到完整的上游响应',
            'did not receive a complete upstream response',
            'continuous retry time limit exceeded',
            'upstream request timeout',
          ],
          action: 'alert',
        },
        {
          title: 'Channel API key limit reached',
          name: 'codex2api-key-limit',
          status_codes: '429',
          keywords: ['api key'],
          action: 'alert',
        },
        {
          title: 'Channel API key invalid',
          name: 'codex2api-key-invalid',
          status_codes: '401',
          keywords: [
            'invalid api key provided',
            'api key is disabled',
            'api key has expired',
          ],
          action: 'alert',
        },
      ],
    },
    {
      upstream: 'kiro.rs-admin',
      presets: [
        {
          title: 'Upstream request failed',
          name: 'kiro-upstream-failed',
          status_codes: '502',
          keywords: ['upstream api request failed'],
          action: 'alert',
        },
        {
          title: 'Upstream rate limited',
          name: 'kiro-upstream-rate-limited',
          status_codes: '429',
          keywords: ['upstream rate limit exceeded'],
          action: 'alert',
        },
        {
          title: 'Gateway account limits reached',
          name: 'kiro-gateway-capacity',
          status_codes: '429',
          keywords: ['gateway per-account', 'local claude'],
          action: 'alert',
        },
        {
          title: 'No account available for the model',
          name: 'kiro-model-unavailable',
          status_codes: '403',
          keywords: ['no available account has access to model'],
          action: 'alert',
        },
        {
          title: 'Upstream timed out or model unavailable',
          name: 'kiro-upstream-timeout',
          status_codes: '503,504',
          keywords: [
            'upstream timed out before returning a response',
            'upstream model is temporarily unavailable',
          ],
          action: 'alert',
        },
        {
          title: 'Channel API key limit reached',
          name: 'kiro-key-limit',
          status_codes: '429',
          keywords: ['该 api key 已达到'],
          action: 'alert',
        },
        {
          title: 'Channel API key invalid',
          name: 'kiro-key-invalid',
          status_codes: '401',
          keywords: ['invalid api key'],
          action: 'alert',
        },
      ],
    },
  ]

/**
 * Builds a rule from a preset. The name gets a numeric suffix when a rule with
 * it already exists, since rule names must be unique.
 */
export function channelErrorAlertRuleFromPreset(
  preset: ChannelErrorAlertRulePreset,
  existingNames: string[]
): ChannelErrorAlertRule {
  let name = preset.name
  for (let suffix = 2; existingNames.includes(name); suffix++) {
    name = `${preset.name}-${suffix}`
  }
  return {
    name,
    channel_ids: [],
    status_codes: preset.status_codes,
    keywords: [...preset.keywords],
    window_minutes: DEFAULT_CHANNEL_ERROR_ALERT_RULE_WINDOW_MINUTES,
    threshold: 10,
    consecutive_threshold: 3,
    action: preset.action,
    alert_cooldown_minutes: DEFAULT_CHANNEL_ERROR_ALERT_RULE_COOLDOWN_MINUTES,
  }
}
