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
import type { Control, FieldValues, Path } from 'react-hook-form'
import { useTranslation } from 'react-i18next'

import { PasswordInput } from '@/components/password-input'
import {
  FormControl,
  FormDescription,
  FormField,
  FormItem,
  FormLabel,
  FormMessage,
} from '@/components/ui/form'
import { Input } from '@/components/ui/input'
import { Switch } from '@/components/ui/switch'

import {
  SettingsSwitchContent,
  SettingsSwitchItem,
} from './settings-form-layout'

export const DEFAULT_WECOM_BOT_URL =
  'https://alertplus.intsig.net/api/alarm/receive/'

type WeComBotFieldsProps<T extends FieldValues> = {
  control: Control<T>
  names: {
    enabled: Path<T>
    url: Path<T>
    webhookKey: Path<T>
    contact: Path<T>
  }
  enabled: boolean
  webhookKeyConfigured: boolean
}

// The AlertPlus WeCom bot settings: switch, webhook URL, webhook key and
// mentioned contacts. Each notification keeps its own option keys.
export function WeComBotFields<T extends FieldValues>(
  props: WeComBotFieldsProps<T>
) {
  const { t } = useTranslation()
  return (
    <div className='grid gap-6 lg:grid-cols-2'>
      <FormField
        control={props.control}
        name={props.names.enabled}
        render={({ field }) => (
          <SettingsSwitchItem className='lg:col-span-2'>
            <SettingsSwitchContent>
              <FormLabel>{t('Enable WeCom bot notifications')}</FormLabel>
              <FormDescription>
                {t('Each bot is limited to 20 messages per rolling minute.')}
              </FormDescription>
            </SettingsSwitchContent>
            <FormControl>
              <Switch
                checked={Boolean(field.value)}
                onCheckedChange={field.onChange}
              />
            </FormControl>
          </SettingsSwitchItem>
        )}
      />
      <FormField
        control={props.control}
        name={props.names.url}
        render={({ field }) => (
          <FormItem className='lg:col-span-2'>
            <FormLabel>{t('Alert webhook URL')}</FormLabel>
            <FormControl>
              <Input type='url' {...field} disabled={!props.enabled} />
            </FormControl>
            <FormDescription>
              {t('Default: {{value}}', { value: DEFAULT_WECOM_BOT_URL })}
            </FormDescription>
            <FormMessage />
          </FormItem>
        )}
      />
      <FormField
        control={props.control}
        name={props.names.webhookKey}
        render={({ field }) => (
          <FormItem>
            <FormLabel>{t('Webhook Key')}</FormLabel>
            <FormControl>
              <PasswordInput
                autoComplete='new-password'
                placeholder={t('Enter new key to update')}
                {...field}
                disabled={!props.enabled}
              />
            </FormControl>
            <FormDescription>
              {props.webhookKeyConfigured
                ? t('Configured; leave blank to keep the existing key')
                : t('Not configured')}
            </FormDescription>
            <FormMessage />
          </FormItem>
        )}
      />
      <FormField
        control={props.control}
        name={props.names.contact}
        render={({ field }) => (
          <FormItem>
            <FormLabel>{t('Mention contacts')}</FormLabel>
            <FormControl>
              <Input
                placeholder={t('e.g. user@example.com|@all')}
                {...field}
                disabled={!props.enabled}
              />
            </FormControl>
            <FormDescription>
              {t(
                'Separate multiple contacts with |; use @all to mention everyone.'
              )}
            </FormDescription>
            <FormMessage />
          </FormItem>
        )}
      />
    </div>
  )
}
