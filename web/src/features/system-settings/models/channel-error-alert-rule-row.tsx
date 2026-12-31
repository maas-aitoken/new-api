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
import { Trash2 } from 'lucide-react'
import { useState } from 'react'
import { useTranslation } from 'react-i18next'

import { TagInput } from '@/components/tag-input'
import { Button } from '@/components/ui/button'
import {
  FormControl,
  FormField,
  FormItem,
  FormLabel,
  FormMessage,
} from '@/components/ui/form'
import { Input } from '@/components/ui/input'
import {
  Select,
  SelectContent,
  SelectGroup,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select'

import { safeNumberFieldProps } from '../utils/numeric-field'
import { ChannelErrorAlertRuleChannelsDialog } from './channel-error-alert-rule-channels-dialog'
import type { ChannelErrorAlertRulesForm } from './channel-error-alert-rules-section'

const ACTION_OPTIONS = [
  { value: 'alert', label: 'Alert only' },
  { value: 'alert_and_disable', label: 'Alert and disable channel' },
] as const

const NUMBER_FIELDS = [
  { name: 'window_minutes', label: 'Window (minutes)' },
  { name: 'threshold', label: 'Window failure threshold' },
  { name: 'consecutive_threshold', label: 'Consecutive failure threshold' },
  { name: 'alert_cooldown_minutes', label: 'Alert cooldown (minutes)' },
] as const

type ChannelErrorAlertRuleRowProps = {
  form: ChannelErrorAlertRulesForm
  index: number
  disabled: boolean
  onRemove: () => void
}

export function ChannelErrorAlertRuleRow(props: ChannelErrorAlertRuleRowProps) {
  const { t } = useTranslation()
  const [channelsOpen, setChannelsOpen] = useState(false)
  const prefix = `rules.${props.index}` as const
  const ruleName = props.form.watch(`${prefix}.name`)
  const channelIds = props.form.watch(`${prefix}.channel_ids`)

  return (
    <div
      role='group'
      aria-label={t('Alert rule {{name}}', { name: ruleName })}
      className='space-y-3 rounded-md border p-3 sm:p-4'
    >
      <div className='grid gap-3 md:grid-cols-[minmax(0,1fr)_minmax(0,1fr)_minmax(0,2fr)_auto]'>
        <FormField
          control={props.form.control}
          name={`${prefix}.name`}
          render={({ field }) => (
            <FormItem>
              <FormLabel>{t('Rule name')}</FormLabel>
              <FormControl>
                <Input {...field} disabled={props.disabled} />
              </FormControl>
              <FormMessage />
            </FormItem>
          )}
        />
        <FormField
          control={props.form.control}
          name={`${prefix}.status_codes`}
          render={({ field }) => (
            <FormItem>
              <FormLabel>{t('Status codes')}</FormLabel>
              <FormControl>
                <Input
                  {...field}
                  placeholder={t('e.g. 429,500-599')}
                  disabled={props.disabled}
                />
              </FormControl>
            </FormItem>
          )}
        />
        <FormField
          control={props.form.control}
          name={`${prefix}.keywords`}
          render={({ field }) => (
            <FormItem>
              <FormLabel>{t('Keywords')}</FormLabel>
              <FormControl>
                <TagInput
                  value={field.value}
                  onChange={field.onChange}
                  placeholder={t('Press Enter to add a keyword')}
                  disabled={props.disabled}
                />
              </FormControl>
            </FormItem>
          )}
        />
        <div className='flex items-end'>
          <Button
            type='button'
            variant='ghost'
            size='icon'
            onClick={props.onRemove}
            disabled={props.disabled}
            aria-label={t('Remove rule {{name}}', { name: ruleName })}
          >
            <Trash2 aria-hidden='true' />
          </Button>
        </div>
      </div>

      <div className='grid gap-3 sm:grid-cols-2 lg:grid-cols-6'>
        <FormField
          control={props.form.control}
          name={`${prefix}.action`}
          render={({ field }) => (
            <FormItem className='lg:col-span-2'>
              <FormLabel>{t('Action')}</FormLabel>
              <Select
                items={ACTION_OPTIONS.map((option) => ({
                  value: option.value,
                  label: t(option.label),
                }))}
                value={field.value}
                onValueChange={(value) =>
                  value !== null && field.onChange(value)
                }
                disabled={props.disabled}
              >
                <FormControl>
                  <SelectTrigger>
                    <SelectValue />
                  </SelectTrigger>
                </FormControl>
                <SelectContent alignItemWithTrigger={false}>
                  <SelectGroup>
                    {ACTION_OPTIONS.map((option) => (
                      <SelectItem key={option.value} value={option.value}>
                        {t(option.label)}
                      </SelectItem>
                    ))}
                  </SelectGroup>
                </SelectContent>
              </Select>
            </FormItem>
          )}
        />
        {NUMBER_FIELDS.map((numberField) => (
          <FormField
            key={numberField.name}
            control={props.form.control}
            name={`${prefix}.${numberField.name}`}
            render={({ field }) => (
              <FormItem>
                <FormLabel>{t(numberField.label)}</FormLabel>
                <FormControl>
                  <Input
                    type='number'
                    min={0}
                    {...safeNumberFieldProps(field)}
                    disabled={props.disabled}
                  />
                </FormControl>
              </FormItem>
            )}
          />
        ))}
      </div>

      <div className='flex flex-wrap items-center gap-2'>
        <span className='text-sm font-medium'>{t('Channels')}</span>
        <span className='text-muted-foreground text-sm'>
          {channelIds.length === 0
            ? t('All channels')
            : t('{{count}} channels selected', { count: channelIds.length })}
        </span>
        <Button
          type='button'
          variant='outline'
          size='sm'
          onClick={() => setChannelsOpen(true)}
          disabled={props.disabled}
        >
          {t('Select channels')}
        </Button>
      </div>
      {channelsOpen && (
        <ChannelErrorAlertRuleChannelsDialog
          open
          onOpenChange={setChannelsOpen}
          ruleName={ruleName}
          selected={channelIds}
          onConfirm={(ids) =>
            props.form.setValue(`${prefix}.channel_ids`, ids, {
              shouldDirty: true,
            })
          }
        />
      )}
    </div>
  )
}
