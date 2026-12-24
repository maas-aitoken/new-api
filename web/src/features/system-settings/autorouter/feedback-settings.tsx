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
import { zodResolver } from '@hookform/resolvers/zod'
import type { TFunction } from 'i18next'
import { useMemo } from 'react'
import { useForm } from 'react-hook-form'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'
import * as z from 'zod'

import { Form } from '@/components/ui/form'

import { SettingsSection } from '../components/settings-section'
import {
  SettingsForm,
  SettingsFormGrid,
} from '../components/settings-form-layout'
import { SettingsPageFormActions } from '../components/settings-page-context'
import { useResetForm } from '../hooks/use-reset-form'
import { NumberSettingField, TextSettingField } from './fields'
import { useSaveAutoRouterOptions } from './hooks'
import { changedOptions, integerBetween, isValidHttpUrl } from './settings'
import type { AutoRouterSettings } from './types'

// Mirrors the range the server accepts for feedback_cooldown_seconds.
const MAX_FEEDBACK_COOLDOWN_SECONDS = 86400

function createSchema(t: TFunction) {
  return z.object({
    feedback_base_url: z
      .string()
      .trim()
      .refine(
        (value) => value === '' || isValidHttpUrl(value),
        t('Must be an http or https URL')
      ),
    feedback_cooldown_seconds: integerBetween(
      t,
      0,
      MAX_FEEDBACK_COOLDOWN_SECONDS
    ),
  })
}

type FeedbackSettingsValues = z.infer<ReturnType<typeof createSchema>>

/** Where feedback links point, and how often they are inserted. */
export function FeedbackSettings(props: { settings: AutoRouterSettings }) {
  const { t } = useTranslation()
  const { save, saving } = useSaveAutoRouterOptions()
  const schema = useMemo(() => createSchema(t), [t])
  const defaults = useMemo<FeedbackSettingsValues>(
    () => ({
      feedback_base_url:
        props.settings['autorouter_setting.feedback_base_url'] ?? '',
      feedback_cooldown_seconds:
        props.settings['autorouter_setting.feedback_cooldown_seconds'],
    }),
    [props.settings]
  )
  const form = useForm<FeedbackSettingsValues>({
    resolver: zodResolver(schema),
    defaultValues: defaults,
  })
  useResetForm(form, defaults)

  const onSubmit = async (values: FeedbackSettingsValues) => {
    const updates = changedOptions(defaults, values)
    if (updates.length === 0) {
      toast.info(t('No changes to save'))
      return
    }
    await save(updates)
  }

  return (
    <SettingsSection title={t('Routing feedback')}>
      <Form {...form}>
        <SettingsForm onSubmit={form.handleSubmit(onSubmit)}>
          <SettingsPageFormActions
            onSave={form.handleSubmit(onSubmit)}
            isSaving={saving}
          />
          <SettingsFormGrid>
            <TextSettingField
              control={form.control}
              name='feedback_base_url'
              label={t('Feedback link base URL')}
              description={t(
                'Root address of the feedback links appended to auto replies, for example https://maas.example.com. Leave blank to use the server address; links stay off when neither is set.'
              )}
              placeholder='https://maas.example.com'
            />
            <NumberSettingField
              control={form.control}
              name='feedback_cooldown_seconds'
              label={t('Feedback cooldown (seconds)')}
              description={t(
                'Minimum wait before another feedback link is inserted into the same conversation. 0 inserts without waiting.'
              )}
              min={0}
              max={MAX_FEEDBACK_COOLDOWN_SECONDS}
              step={1}
            />
          </SettingsFormGrid>
        </SettingsForm>
      </Form>
    </SettingsSection>
  )
}
