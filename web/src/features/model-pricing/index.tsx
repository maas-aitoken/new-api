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
import { useMemo } from 'react'
import { useTranslation } from 'react-i18next'

import { ErrorState } from '@/components/error-state'
import { SettingsPageFrame } from '@/features/system-settings/components/settings-page'
import {
  getOptionValue,
  useSystemOptions,
} from '@/features/system-settings/hooks/use-system-options'
import { RatioSettingsCard } from '@/features/system-settings/models/ratio-settings-card'

const DEFAULT_MODEL_PRICING_OPTIONS = {
  ModelPrice: '',
  ModelRatio: '',
  CacheRatio: '',
  CreateCacheRatio: '',
  CompletionRatio: '',
  ImageRatio: '',
  AudioRatio: '',
  AudioCompletionRatio: '',
  ExposeRatioEnabled: false,
  'billing_setting.billing_mode': '{}',
  'billing_setting.billing_expr': '{}',
  'billing_setting.plugin_billing_expr': '{}',
  'tool_price_setting.prices': '{}',
}

const EMPTY_GROUP_DEFAULTS = {
  TopupGroupRatio: '{}',
  GroupRatio: '{}',
  UserUsableGroups: '{}',
  GroupGroupRatio: '{}',
  AutoGroups: '[]',
  MaxTokenAutoGroups: 5,
  DefaultUseAutoGroup: false,
  GroupSpecialUsableGroup: '{}',
}

export function ModelPricingPage() {
  const { t } = useTranslation()
  const { data, isLoading, isError, refetch } = useSystemOptions()

  const settings = useMemo(
    () => getOptionValue(data?.data, DEFAULT_MODEL_PRICING_OPTIONS),
    [data?.data]
  )

  if (isLoading) {
    return (
      <SettingsPageFrame title={t('Pricing')}>
        <div className='text-muted-foreground flex min-h-40 items-center justify-center text-sm'>
          {t('Loading settings...')}
        </div>
      </SettingsPageFrame>
    )
  }

  if (isError && !data) {
    return (
      <SettingsPageFrame title={t('Pricing')}>
        <ErrorState
          title={t('Failed to load settings')}
          onRetry={() => void refetch()}
        />
      </SettingsPageFrame>
    )
  }

  return (
    <SettingsPageFrame title={t('Pricing')}>
      <RatioSettingsCard
        titleKey='Pricing'
        modelDefaults={{
          ModelPrice: settings.ModelPrice,
          ModelRatio: settings.ModelRatio,
          CacheRatio: settings.CacheRatio,
          CreateCacheRatio: settings.CreateCacheRatio,
          CompletionRatio: settings.CompletionRatio,
          ImageRatio: settings.ImageRatio,
          AudioRatio: settings.AudioRatio,
          AudioCompletionRatio: settings.AudioCompletionRatio,
          ExposeRatioEnabled: settings.ExposeRatioEnabled,
          BillingMode: settings['billing_setting.billing_mode'],
          BillingExpr: settings['billing_setting.billing_expr'],
          PluginBillingExpr: settings['billing_setting.plugin_billing_expr'],
        }}
        groupDefaults={EMPTY_GROUP_DEFAULTS}
        toolPricesDefault={settings['tool_price_setting.prices']}
        visibleTabs={['models', 'unset-models', 'tool-prices', 'upstream-sync']}
      />
    </SettingsPageFrame>
  )
}
