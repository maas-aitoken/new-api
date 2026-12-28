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
import { useMemo, useRef, useEffect } from 'react'
import { useForm } from 'react-hook-form'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'
import * as z from 'zod'

import {
  Form,
  FormControl,
  FormDescription,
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
import { Separator } from '@/components/ui/separator'
import { Switch } from '@/components/ui/switch'
import { Textarea } from '@/components/ui/textarea'
import { handleServerError } from '@/lib/handle-server-error'
import { parseHttpStatusCodeRules } from '@/lib/http-status-code-rules'

import {
  SettingsControlChildren,
  SettingsControlGroup,
  SettingsForm,
  SettingsFormGrid,
  SettingsSwitchContent,
  SettingsSwitchItem,
} from '../components/settings-form-layout'
import { SettingsPageFormActions } from '../components/settings-page-context'
import { SettingsSection } from '../components/settings-section'
import { WeComBotFields } from '../components/wecom-bot-fields'
import { useResetForm } from '../hooks/use-reset-form'
import { useUpdateOption } from '../hooks/use-update-option'
import { safeNumberFieldProps } from '../utils/numeric-field'
import { defaultRequestPolicySettings, type HealthSettings } from './defaults'
import { useSavePolicy } from './use-save-policy'

const numericString = z.string().refine((value) => {
  const trimmed = value.trim()
  if (!trimmed) return true
  return !Number.isNaN(Number(trimmed)) && Number(trimmed) >= 0
}, 'Enter a non-negative number or leave empty')

const channelTestModes = [
  'scheduled_all',
  'auto_ban_only',
  'passive_recovery',
] as const
type ChannelTestMode = (typeof channelTestModes)[number]
const MAX_CHANNEL_TEST_CONCURRENCY = 32

const createChannelHealthSchema = (
  t: (key: string, options?: Record<string, unknown>) => string
) =>
  z
    .object({
      ChannelDisableThreshold: numericString,
      AutomaticDisableChannelEnabled: z.boolean(),
      AutomaticDisableFailureRateEnabled: z.boolean(),
      AutomaticDisableFailureRateWindowMinutes: z.coerce
        .number()
        .int(t('Enter a positive integer'))
        .min(1, t('The window must be at least 1 minute')),
      AutomaticDisableFailureRateThreshold: z.coerce
        .number()
        .int(t('Enter a positive integer'))
        .min(1, t('The gate must be between 1 and 100'))
        .max(100, t('The gate must be between 1 and 100')),
      AutomaticDisableFailureRateMinAttempts: z.coerce
        .number()
        .int(t('Enter a non-negative integer'))
        .min(0, t('The attempt threshold cannot be negative')),
      AutomaticEnableChannelEnabled: z.boolean(),
      AutomaticDisableKeywords: z.string(),
      AutomaticDisableStatusCodes: z.string(),
      monitor_setting: z.object({
        auto_test_channel_enabled: z.boolean(),
        auto_test_channel_minutes: z.coerce
          .number()
          .int()
          .min(1, t('Interval must be at least 1 minute')),
        channel_test_concurrency: z.coerce
          .number()
          .int(t('Enter a positive integer'))
          .min(1, t('Channel test concurrency must be between 1 and 32'))
          .max(
            MAX_CHANNEL_TEST_CONCURRENCY,
            t('Channel test concurrency must be between 1 and 32')
          ),
        channel_test_mode: z.enum(channelTestModes),
        channel_wecom_bot_enabled: z.boolean(),
        channel_wecom_bot_url: z.url(),
        channel_wecom_bot_webhook_key: z.string().max(1024),
        channel_wecom_bot_webhook_key_configured: z.boolean(),
        channel_wecom_bot_contact: z.string().max(2048),
      }),
    })
    .superRefine((values, ctx) => {
      if (
        values.AutomaticDisableChannelEnabled &&
        values.AutomaticDisableFailureRateEnabled
      ) {
        ctx.addIssue({
          code: 'custom',
          path: ['AutomaticDisableFailureRateEnabled'],
          message: t('Only one automatic disable mode can be enabled'),
        })
      }
      if (
        values.monitor_setting.channel_wecom_bot_enabled &&
        !values.monitor_setting.channel_wecom_bot_webhook_key.trim() &&
        !values.monitor_setting.channel_wecom_bot_webhook_key_configured
      ) {
        ctx.addIssue({
          code: 'custom',
          path: ['monitor_setting', 'channel_wecom_bot_webhook_key'],
          message: t('Webhook Key is required before enabling notifications'),
        })
      }
      const disableParsed = parseHttpStatusCodeRules(
        values.AutomaticDisableStatusCodes
      )
      if (!disableParsed.ok) {
        ctx.addIssue({
          code: 'custom',
          path: ['AutomaticDisableStatusCodes'],
          message: t('Invalid status code rules: {{tokens}}', {
            tokens: disableParsed.invalidTokens.join(', '),
          }),
        })
      }
    })

type ChannelHealthSchema = ReturnType<typeof createChannelHealthSchema>
type ChannelHealthFormValues = z.output<ChannelHealthSchema>
type ChannelHealthFormInput = z.input<ChannelHealthSchema>

type ChannelHealthSectionProps = {
  defaultValues: HealthSettings
}

function normalizeLineEndings(value: string) {
  return value.replaceAll('\r\n', '\n')
}

type NormalizedChannelHealthValues = {
  ChannelDisableThreshold: string
  AutomaticDisableChannelEnabled: boolean
  AutomaticDisableFailureRateEnabled: boolean
  AutomaticDisableFailureRateWindowMinutes: number
  AutomaticDisableFailureRateThreshold: number
  AutomaticDisableFailureRateMinAttempts: number
  AutomaticEnableChannelEnabled: boolean
  AutomaticDisableKeywords: string
  AutomaticDisableStatusCodes: string
  'monitor_setting.auto_test_channel_enabled': boolean
  'monitor_setting.auto_test_channel_minutes': number
  'monitor_setting.channel_test_concurrency': number
  'monitor_setting.channel_test_mode': ChannelTestMode
  'monitor_setting.channel_wecom_bot_url': string
  'monitor_setting.channel_wecom_bot_contact': string
  'monitor_setting.channel_wecom_bot_enabled': boolean
}

// Saved through the system option API rather than the request policy API.
// The switch stays last so the server sees the URL and key before enabling.
const WECOM_BOT_OPTION_KEYS = [
  'monitor_setting.channel_wecom_bot_url',
  'monitor_setting.channel_wecom_bot_contact',
  'monitor_setting.channel_wecom_bot_enabled',
] as const
const WECOM_BOT_WEBHOOK_KEY = 'monitor_setting.channel_wecom_bot_webhook_key'

function normalizeChannelTestMode(value?: string): ChannelTestMode {
  if (value === 'auto_ban_only' || value === 'passive_recovery') {
    return value
  }
  return 'scheduled_all'
}

const buildFormDefaults = (
  defaults: ChannelHealthSectionProps['defaultValues']
): ChannelHealthFormInput => ({
  ChannelDisableThreshold: defaults.ChannelDisableThreshold ?? '',
  AutomaticDisableChannelEnabled: defaults.AutomaticDisableChannelEnabled,
  AutomaticDisableFailureRateEnabled:
    defaults.AutomaticDisableFailureRateEnabled,
  AutomaticDisableFailureRateWindowMinutes:
    defaults.AutomaticDisableFailureRateWindowMinutes,
  AutomaticDisableFailureRateThreshold:
    defaults.AutomaticDisableFailureRateThreshold,
  AutomaticDisableFailureRateMinAttempts:
    defaults.AutomaticDisableFailureRateMinAttempts,
  AutomaticEnableChannelEnabled: defaults.AutomaticEnableChannelEnabled,
  AutomaticDisableKeywords: normalizeLineEndings(
    defaults.AutomaticDisableKeywords ?? ''
  ),
  AutomaticDisableStatusCodes: defaults.AutomaticDisableStatusCodes ?? '',
  monitor_setting: {
    auto_test_channel_enabled:
      defaults['monitor_setting.auto_test_channel_enabled'],
    auto_test_channel_minutes:
      defaults['monitor_setting.auto_test_channel_minutes'],
    channel_test_concurrency:
      defaults['monitor_setting.channel_test_concurrency'],
    channel_test_mode: normalizeChannelTestMode(
      defaults['monitor_setting.channel_test_mode']
    ),
    channel_wecom_bot_enabled:
      defaults['monitor_setting.channel_wecom_bot_enabled'],
    channel_wecom_bot_url: defaults['monitor_setting.channel_wecom_bot_url'],
    channel_wecom_bot_webhook_key: '',
    channel_wecom_bot_webhook_key_configured:
      defaults['monitor_setting.channel_wecom_bot_webhook_key_configured'],
    channel_wecom_bot_contact:
      defaults['monitor_setting.channel_wecom_bot_contact'],
  },
})

const normalizeDefaults = (
  defaults: ChannelHealthSectionProps['defaultValues']
): NormalizedChannelHealthValues => ({
  ChannelDisableThreshold: (defaults.ChannelDisableThreshold ?? '').trim(),
  AutomaticDisableChannelEnabled: defaults.AutomaticDisableChannelEnabled,
  AutomaticDisableFailureRateEnabled:
    defaults.AutomaticDisableFailureRateEnabled,
  AutomaticDisableFailureRateWindowMinutes:
    defaults.AutomaticDisableFailureRateWindowMinutes,
  AutomaticDisableFailureRateThreshold:
    defaults.AutomaticDisableFailureRateThreshold,
  AutomaticDisableFailureRateMinAttempts:
    defaults.AutomaticDisableFailureRateMinAttempts,
  AutomaticEnableChannelEnabled: defaults.AutomaticEnableChannelEnabled,
  AutomaticDisableKeywords: normalizeLineEndings(
    defaults.AutomaticDisableKeywords ?? ''
  ),
  AutomaticDisableStatusCodes: parseHttpStatusCodeRules(
    defaults.AutomaticDisableStatusCodes ?? ''
  ).normalized,
  'monitor_setting.auto_test_channel_enabled':
    defaults['monitor_setting.auto_test_channel_enabled'],
  'monitor_setting.auto_test_channel_minutes':
    defaults['monitor_setting.auto_test_channel_minutes'],
  'monitor_setting.channel_test_concurrency':
    defaults['monitor_setting.channel_test_concurrency'],
  'monitor_setting.channel_test_mode': normalizeChannelTestMode(
    defaults['monitor_setting.channel_test_mode']
  ),
  'monitor_setting.channel_wecom_bot_url':
    defaults['monitor_setting.channel_wecom_bot_url'].trim(),
  'monitor_setting.channel_wecom_bot_contact':
    defaults['monitor_setting.channel_wecom_bot_contact'].trim(),
  'monitor_setting.channel_wecom_bot_enabled':
    defaults['monitor_setting.channel_wecom_bot_enabled'],
})

const normalizeFormValues = (
  values: ChannelHealthFormValues
): NormalizedChannelHealthValues => ({
  ChannelDisableThreshold: values.ChannelDisableThreshold.trim(),
  AutomaticDisableChannelEnabled: values.AutomaticDisableChannelEnabled,
  AutomaticDisableFailureRateEnabled: values.AutomaticDisableFailureRateEnabled,
  AutomaticDisableFailureRateWindowMinutes:
    values.AutomaticDisableFailureRateWindowMinutes,
  AutomaticDisableFailureRateThreshold:
    values.AutomaticDisableFailureRateThreshold,
  AutomaticDisableFailureRateMinAttempts:
    values.AutomaticDisableFailureRateMinAttempts,
  AutomaticEnableChannelEnabled: values.AutomaticEnableChannelEnabled,
  AutomaticDisableKeywords: normalizeLineEndings(
    values.AutomaticDisableKeywords
  ),
  AutomaticDisableStatusCodes: parseHttpStatusCodeRules(
    values.AutomaticDisableStatusCodes
  ).normalized,
  'monitor_setting.auto_test_channel_enabled':
    values.monitor_setting.auto_test_channel_enabled,
  'monitor_setting.auto_test_channel_minutes':
    values.monitor_setting.auto_test_channel_minutes,
  'monitor_setting.channel_test_concurrency':
    values.monitor_setting.channel_test_concurrency,
  'monitor_setting.channel_test_mode': values.monitor_setting.channel_test_mode,
  'monitor_setting.channel_wecom_bot_url':
    values.monitor_setting.channel_wecom_bot_url.trim(),
  'monitor_setting.channel_wecom_bot_contact':
    values.monitor_setting.channel_wecom_bot_contact.trim(),
  'monitor_setting.channel_wecom_bot_enabled':
    values.monitor_setting.channel_wecom_bot_enabled,
})

export function ChannelHealthSection({
  defaultValues,
}: ChannelHealthSectionProps) {
  const { t } = useTranslation()
  const updateOption = useSavePolicy()
  const updateSystemOption = useUpdateOption()
  const channelHealthSchema = createChannelHealthSchema(t)
  const baselineRef = useRef<NormalizedChannelHealthValues>(
    normalizeDefaults(defaultValues)
  )

  const formDefaults = useMemo(
    () => buildFormDefaults(defaultValues),
    [defaultValues]
  )

  const form = useForm<
    ChannelHealthFormInput,
    unknown,
    ChannelHealthFormValues
  >({
    resolver: zodResolver(channelHealthSchema),
    defaultValues: formDefaults,
  })

  useResetForm(form, formDefaults)
  useEffect(() => {
    baselineRef.current = normalizeDefaults(defaultValues)
  }, [defaultValues])

  const autoDisableStatusCodes = form.watch('AutomaticDisableStatusCodes')
  const weComBotEnabled = form.watch('monitor_setting.channel_wecom_bot_enabled')
  const weComBotWebhookKeyConfigured = form.watch(
    'monitor_setting.channel_wecom_bot_webhook_key_configured'
  )
  const channelTestMode = form.watch('monitor_setting.channel_test_mode')
  let channelTestModeDescription: string
  switch (channelTestMode) {
    case 'auto_ban_only':
      channelTestModeDescription = t(
        'Periodically checks only channels with auto-disable enabled, excluding manually disabled channels.'
      )
      break
    case 'passive_recovery':
      channelTestModeDescription = t(
        'Does not check healthy channels. It only rechecks auto-disabled channels and restores them after they recover.'
      )
      break
    default:
      channelTestModeDescription = t(
        'Periodically checks all channels except manually disabled ones to detect failures and recover channels automatically.'
      )
  }
  const autoDisableParsed = useMemo(
    () => parseHttpStatusCodeRules(autoDisableStatusCodes),
    [autoDisableStatusCodes]
  )

  const onSubmit = async (values: ChannelHealthFormValues) => {
    const normalized = normalizeFormValues(values)
    const changed = (
      Object.keys(normalized) as Array<keyof NormalizedChannelHealthValues>
    ).filter((key) => normalized[key] !== baselineRef.current[key])
    const weComKeys = new Set<string>(WECOM_BOT_OPTION_KEYS)
    const policyUpdates = changed.filter((key) => !weComKeys.has(key))
    const weComUpdates = WECOM_BOT_OPTION_KEYS.filter((key) =>
      changed.includes(key)
    )
    const webhookKey = values.monitor_setting.channel_wecom_bot_webhook_key.trim()

    if (policyUpdates.length === 0 && weComUpdates.length === 0 && !webhookKey) {
      toast.info(t('No changes to save'))
      return
    }

    try {
      if (policyUpdates.length > 0) {
        await updateOption.mutateAsync(
          Object.fromEntries(
            policyUpdates.map((key) => [key, String(normalized[key])])
          )
        )
      }
      const weComRequests: Array<{ key: string; value: string | boolean }> =
        weComUpdates
          .filter((key) => key !== 'monitor_setting.channel_wecom_bot_enabled')
          .map((key) => ({ key, value: normalized[key] }))
      if (webhookKey) {
        weComRequests.push({ key: WECOM_BOT_WEBHOOK_KEY, value: webhookKey })
      }
      if (weComUpdates.includes('monitor_setting.channel_wecom_bot_enabled')) {
        weComRequests.push({
          key: 'monitor_setting.channel_wecom_bot_enabled',
          value: normalized['monitor_setting.channel_wecom_bot_enabled'],
        })
      }
      for (const request of weComRequests) {
        await updateSystemOption.mutateAsync(request)
      }
      baselineRef.current = normalized
      if (webhookKey) {
        form.setValue('monitor_setting.channel_wecom_bot_webhook_key', '')
        form.setValue(
          'monitor_setting.channel_wecom_bot_webhook_key_configured',
          true
        )
      }
    } catch (error) {
      handleServerError(error)
    }
  }

  return (
    <SettingsSection title={t('Channel health')}>
      <div className='text-muted-foreground space-y-1 text-sm'>
        <p>{t('Source: global settings. Changes take effect after saving.')}</p>
        <p>
          {form.watch('AutomaticDisableChannelEnabled') ||
          form.watch('AutomaticDisableFailureRateEnabled')
            ? t(
                'Channels must also enable Auto Ban before automatic disabling can take effect.'
              )
            : t(
                'With these settings, automatic disabling is off for all channels.'
              )}
        </p>
        {form.watch('AutomaticEnableChannelEnabled') &&
          !form.watch('monitor_setting.auto_test_channel_enabled') && (
            <p>
              {t(
                'Scheduled recovery is off. Bulk channel tests can still re-enable automatically disabled channels.'
              )}
            </p>
          )}
      </div>
      <Form {...form}>
        <SettingsForm onSubmit={form.handleSubmit(onSubmit)}>
          <SettingsPageFormActions
            onSave={form.handleSubmit(onSubmit)}
            isSaving={form.formState.isSubmitting}
          />

          <div className='flex min-w-0 flex-col gap-4'>
            <h4 className='text-sm font-medium'>
              {t('Channel health checks')}
            </h4>
            <SettingsFormGrid>
              <SettingsControlGroup>
                <FormField
                  control={form.control}
                  name='monitor_setting.auto_test_channel_enabled'
                  render={({ field }) => (
                    <SettingsSwitchItem>
                      <SettingsSwitchContent>
                        <FormLabel>{t('Scheduled channel tests')}</FormLabel>
                        <FormDescription>
                          {t(
                            'Run background checks using the selected test mode'
                          )}
                        </FormDescription>
                      </SettingsSwitchContent>
                      <FormControl>
                        <Switch
                          checked={field.value}
                          onCheckedChange={field.onChange}
                        />
                      </FormControl>
                    </SettingsSwitchItem>
                  )}
                />

                <SettingsControlChildren
                  role='group'
                  aria-label={t('Scheduled test options')}
                  className='grid gap-x-5 gap-y-4 lg:grid-cols-2'
                >
                  <FormField
                    control={form.control}
                    name='monitor_setting.channel_test_mode'
                    render={({ field }) => (
                      <FormItem>
                        <FormLabel>{t('Channel test mode')}</FormLabel>
                        <Select
                          items={[
                            {
                              value: 'scheduled_all',
                              label: t('Actively check all channels'),
                            },
                            {
                              value: 'auto_ban_only',
                              label: t(
                                'Actively check auto-disable-enabled channels'
                              ),
                            },
                            {
                              value: 'passive_recovery',
                              label: t('Check channels awaiting recovery only'),
                            },
                          ]}
                          value={field.value}
                          onValueChange={field.onChange}
                        >
                          <FormControl>
                            <SelectTrigger className='w-full'>
                              <SelectValue />
                            </SelectTrigger>
                          </FormControl>
                          <SelectContent alignItemWithTrigger={false}>
                            <SelectGroup>
                              <SelectItem value='scheduled_all'>
                                {t('Actively check all channels')}
                              </SelectItem>
                              <SelectItem value='auto_ban_only'>
                                {t(
                                  'Actively check auto-disable-enabled channels'
                                )}
                              </SelectItem>
                              <SelectItem value='passive_recovery'>
                                {t('Check channels awaiting recovery only')}
                              </SelectItem>
                            </SelectGroup>
                          </SelectContent>
                        </Select>
                        <FormDescription>
                          {channelTestModeDescription}
                        </FormDescription>
                        <FormMessage />
                      </FormItem>
                    )}
                  />

                  <FormField
                    control={form.control}
                    name='monitor_setting.auto_test_channel_minutes'
                    render={({ field }) => (
                      <FormItem>
                        <FormLabel>{t('Test interval (minutes)')}</FormLabel>
                        <FormControl>
                          <Input
                            type='number'
                            min={1}
                            step={1}
                            {...safeNumberFieldProps(field)}
                          />
                        </FormControl>
                        <FormDescription>
                          {channelTestMode === 'passive_recovery'
                            ? t(
                                'How frequently the system checks auto-disabled channels for recovery'
                              )
                            : t('Time between scheduled channel checks')}
                        </FormDescription>
                        <FormMessage />
                      </FormItem>
                    )}
                  />
                </SettingsControlChildren>
              </SettingsControlGroup>

              <FormField
                control={form.control}
                name='monitor_setting.channel_test_concurrency'
                render={({ field }) => (
                  <FormItem>
                    <FormLabel>{t('Channel test concurrency')}</FormLabel>
                    <FormControl>
                      <Input
                        type='number'
                        min={1}
                        max={MAX_CHANNEL_TEST_CONCURRENCY}
                        step={1}
                        {...safeNumberFieldProps(field)}
                      />
                    </FormControl>
                    <FormDescription>
                      {t(
                        'Maximum number of channels tested at the same time (1-32)'
                      )}
                    </FormDescription>
                    <FormMessage />
                  </FormItem>
                )}
              />

              <FormField
                control={form.control}
                name='AutomaticEnableChannelEnabled'
                render={({ field }) => (
                  <SettingsSwitchItem>
                    <SettingsSwitchContent>
                      <FormLabel>{t('Re-enable on success')}</FormLabel>
                      <FormDescription>
                        {t(
                          'Successful scheduled or bulk checks can restore automatically disabled channels. Manually disabled channels stay disabled.'
                        )}
                      </FormDescription>
                    </SettingsSwitchContent>
                    <FormControl>
                      <Switch
                        checked={field.value}
                        onCheckedChange={field.onChange}
                      />
                    </FormControl>
                  </SettingsSwitchItem>
                )}
              />
            </SettingsFormGrid>
          </div>

          <Separator />

          <div className='flex min-w-0 flex-col gap-4'>
            <h4 className='text-sm font-medium'>{t('Auto-disable rules')}</h4>
            <SettingsFormGrid>
              <FormField
                control={form.control}
                name='AutomaticDisableFailureRateEnabled'
                render={({ field }) => (
                  <SettingsSwitchItem>
                    <SettingsSwitchContent>
                      <FormLabel>{t('Disable by failure rate')}</FormLabel>
                      <FormDescription>
                        {t(
                          'Disable the channel when its failure rate within the window reaches the gate.'
                        )}
                      </FormDescription>
                    </SettingsSwitchContent>
                    <FormControl>
                      <Switch
                        checked={field.value}
                        onCheckedChange={(checked) => {
                          field.onChange(checked)
                          if (checked) {
                            form.setValue(
                              'AutomaticDisableChannelEnabled',
                              false
                            )
                          }
                        }}
                      />
                    </FormControl>
                  </SettingsSwitchItem>
                )}
              />

              <FormField
                control={form.control}
                name='AutomaticDisableFailureRateWindowMinutes'
                render={({ field }) => (
                  <FormItem>
                    <FormLabel>
                      {t('Failure window (minutes)')}
                    </FormLabel>
                    <FormControl>
                      <Input
                        type='number'
                        min={1}
                        step={1}
                        {...safeNumberFieldProps(field)}
                      />
                    </FormControl>
                    <FormDescription>
                      {t(
                        'Sliding window used to calculate the channel failure rate.'
                      )}
                    </FormDescription>
                    <FormMessage />
                  </FormItem>
                )}
              />

              <FormField
                control={form.control}
                name='AutomaticDisableFailureRateThreshold'
                render={({ field }) => (
                  <FormItem>
                    <FormLabel>{t('Failure rate gate (%)')}</FormLabel>
                    <FormControl>
                      <Input
                        type='number'
                        min={1}
                        max={100}
                        step={1}
                        {...safeNumberFieldProps(field)}
                      />
                    </FormControl>
                    <FormDescription>
                      {t(
                        'Disable the channel when the failure rate in the window reaches this percentage.'
                      )}
                    </FormDescription>
                    <FormMessage />
                  </FormItem>
                )}
              />

              <FormField
                control={form.control}
                name='AutomaticDisableFailureRateMinAttempts'
                render={({ field }) => (
                  <FormItem>
                    <FormLabel>{t('Minimum attempts in window')}</FormLabel>
                    <FormControl>
                      <Input
                        type='number'
                        min={0}
                        step={1}
                        {...safeNumberFieldProps(field)}
                      />
                    </FormControl>
                    <FormDescription>
                      {t(
                        'The channel is disabled only after this many attempts in the window. Default: {{value}}; 0 disables this minimum-attempts requirement.',
                        {
                          value:
                            defaultRequestPolicySettings.AutomaticDisableFailureRateMinAttempts,
                        }
                      )}
                    </FormDescription>
                    <FormMessage />
                  </FormItem>
                )}
              />

              <FormField
                control={form.control}
                name='AutomaticDisableChannelEnabled'
                render={({ field }) => (
                  <SettingsSwitchItem>
                    <SettingsSwitchContent>
                      <FormLabel>
                        {t('Disable by failure status or keyword')}
                      </FormLabel>
                      <FormDescription>
                        {t(
                          'Apply disable rules to upstream request errors and scheduled or bulk health checks'
                        )}
                      </FormDescription>
                    </SettingsSwitchContent>
                    <FormControl>
                      <Switch
                        checked={field.value}
                        onCheckedChange={(checked) => {
                          field.onChange(checked)
                          if (checked) {
                            form.setValue(
                              'AutomaticDisableFailureRateEnabled',
                              false
                            )
                          }
                        }}
                      />
                    </FormControl>
                  </SettingsSwitchItem>
                )}
              />

              <FormField
                control={form.control}
                name='ChannelDisableThreshold'
                render={({ field }) => (
                  <FormItem>
                    <FormLabel>
                      {t('Health check timeout threshold (seconds)')}
                    </FormLabel>
                    <FormControl>
                      <Input
                        type='number'
                        min={0}
                        step={1}
                        value={field.value}
                        onChange={(event) => field.onChange(event.target.value)}
                      />
                    </FormControl>
                    <FormDescription>
                      {t(
                        'Scheduled or bulk health checks can disable a channel when this duration is exceeded, if both global and channel auto-disable are enabled.'
                      )}
                    </FormDescription>
                    <FormMessage />
                  </FormItem>
                )}
              />

              <FormField
                control={form.control}
                name='AutomaticDisableStatusCodes'
                render={({ field }) => (
                  <FormItem>
                    <FormLabel>{t('Auto-disable status codes')}</FormLabel>
                    <FormControl>
                      <Input
                        placeholder={t('e.g. 401, 403, 429, 500-599')}
                        value={field.value}
                        onChange={(event) => field.onChange(event.target.value)}
                      />
                    </FormControl>
                    <FormDescription>
                      {t(
                        'Accepts comma-separated status codes and inclusive ranges.'
                      )}{' '}
                      {autoDisableParsed.ok &&
                        autoDisableParsed.normalized &&
                        autoDisableParsed.normalized !== field.value.trim() && (
                          <span className='text-muted-foreground'>
                            {t('Normalized:')} {autoDisableParsed.normalized}
                          </span>
                        )}
                    </FormDescription>
                    <FormMessage />
                  </FormItem>
                )}
              />

              <FormField
                control={form.control}
                name='AutomaticDisableKeywords'
                render={({ field }) => (
                  <FormItem>
                    <FormLabel>{t('Failure keywords')}</FormLabel>
                    <FormControl>
                      <Textarea
                        rows={6}
                        placeholder={t('one keyword per line')}
                        {...field}
                        onChange={(event) => field.onChange(event.target.value)}
                      />
                    </FormControl>
                    <FormDescription>
                      {t(
                        'If an upstream error contains any of these keywords (case insensitive), the channel will be disabled automatically.'
                      )}
                    </FormDescription>
                    <FormMessage />
                  </FormItem>
                )}
              />
            </SettingsFormGrid>
          </div>

          <Separator />

          <div className='flex min-w-0 flex-col gap-4'>
            <h4 className='text-sm font-medium'>
              {t('WeCom bot notifications')}
            </h4>
            <WeComBotFields
              control={form.control}
              names={{
                enabled: 'monitor_setting.channel_wecom_bot_enabled',
                url: 'monitor_setting.channel_wecom_bot_url',
                webhookKey: 'monitor_setting.channel_wecom_bot_webhook_key',
                contact: 'monitor_setting.channel_wecom_bot_contact',
              }}
              enabled={weComBotEnabled}
              webhookKeyConfigured={weComBotWebhookKeyConfigured}
            />
          </div>
        </SettingsForm>
      </Form>
    </SettingsSection>
  )
}
