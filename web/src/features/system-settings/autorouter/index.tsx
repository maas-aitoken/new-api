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
import { SettingsPage } from '../components/settings-page'
import {
  AUTOROUTER_DEFAULT_SECTION,
  getAutoRouterSectionContent,
  getAutoRouterSectionMeta,
} from './section-registry.tsx'
import type { AutoRouterSettings } from './types'

const defaultAutoRouterSettings: AutoRouterSettings = {
  'autorouter_setting.enabled': false,
  'autorouter_setting.max_retries': 10,
  'autorouter_setting.default_preference': 'balanced',
  'autorouter_setting.strategies': '[]',
  'autorouter_setting.traffic_policy': '{}',
  'autorouter_setting.route_log_mode': 'on',
  'autorouter_setting.route_log_retention_days': 7,
  'autorouter_setting.feedback_base_url': '',
  'autorouter_setting.feedback_cooldown_seconds': 60,
}

export function AutoRouterSettingsPage() {
  return (
    <SettingsPage
      routePath='/_authenticated/system-settings/autorouter/$section'
      defaultSettings={defaultAutoRouterSettings}
      defaultSection={AUTOROUTER_DEFAULT_SECTION}
      getSectionContent={getAutoRouterSectionContent}
      getSectionMeta={getAutoRouterSectionMeta}
      loadingMessage='Loading auto routing settings...'
    />
  )
}
