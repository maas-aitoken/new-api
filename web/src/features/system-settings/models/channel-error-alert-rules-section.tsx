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
import { Plus } from 'lucide-react'
import { useMemo, useRef, useState } from 'react'
import { useFieldArray, useForm, type UseFormReturn } from 'react-hook-form'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'
import * as z from 'zod'

import { Button } from '@/components/ui/button'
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
import { Separator } from '@/components/ui/separator'
import { Switch } from '@/components/ui/switch'
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs'

import {
  SettingsForm,
  SettingsSwitchContent,
  SettingsSwitchItem,
} from '../components/settings-form-layout'
import { SettingsPageFormActions } from '../components/settings-page-context'
import { WeComBotFields } from '../components/wecom-bot-fields'
import { useResetForm } from '../hooks/use-reset-form'
import { useUpdateOption } from '../hooks/use-update-option'
import type { UpdateOptionRequest } from '../types'
import { safeNumberFieldProps } from '../utils/numeric-field'
import { ChannelErrorAlertRulePresetMenu } from './channel-error-alert-rule-preset-menu'
import { channelErrorAlertRuleFromPreset } from './channel-error-alert-rule-presets'
import { ChannelErrorAlertRuleRow } from './channel-error-alert-rule-row'
import {
  DEFAULT_CHANNEL_ERROR_ALERT_RULE_COOLDOWN_MINUTES,
  DEFAULT_CHANNEL_ERROR_ALERT_RULE_WINDOW_MINUTES,
  formatChannelErrorAlertRuleError,
  MAX_CHANNEL_ERROR_ALERT_RULES,
  parseChannelErrorAlertRules,
  type ChannelErrorAlertRule,
} from './channel-error-alert-rules'
import { ChannelModelEventLogs } from './channel-model-event-logs'

const ENABLED_KEY = 'monitor_setting.channel_error_alert_rules_enabled'
const ALLOW_DISABLE_KEY =
  'monitor_setting.channel_error_alert_rules_allow_disable'
const RULES_KEY = 'monitor_setting.channel_error_alert_rules'
const RECOVERY_ENABLED_KEY =
  'monitor_setting.channel_error_alert_recovery_enabled'
const RECOVERY_SUCCESS_THRESHOLD_KEY =
  'monitor_setting.channel_error_alert_recovery_success_threshold'
const RECOVERY_DELAY_KEY =
  'monitor_setting.channel_error_alert_recovery_delay_minutes'
const RECOVERY_INTERVAL_KEY =
  'monitor_setting.channel_error_alert_recovery_interval_minutes'
const MAX_RECOVERY_SUCCESS_THRESHOLD = 100
const MAX_RECOVERY_DELAY_MINUTES = 43200
const MAX_RECOVERY_INTERVAL_MINUTES = 10080
const BOT_ENABLED_KEY = 'monitor_setting.channel_error_alert_wecom_bot_enabled'
const BOT_URL_KEY = 'monitor_setting.channel_error_alert_wecom_bot_url'
const BOT_CONTACT_KEY = 'monitor_setting.channel_error_alert_wecom_bot_contact'
const BOT_WEBHOOK_KEY =
  'monitor_setting.channel_error_alert_wecom_bot_webhook_key'
const BOT_WEBHOOK_KEY_CONFIGURED =
  'monitor_setting.channel_error_alert_wecom_bot_webhook_key_configured'

export type ChannelErrorAlertRulesDefaults = {
  [ENABLED_KEY]: boolean
  [ALLOW_DISABLE_KEY]: boolean
  [RULES_KEY]: string
  [RECOVERY_ENABLED_KEY]: boolean
  [RECOVERY_SUCCESS_THRESHOLD_KEY]: number
  [RECOVERY_DELAY_KEY]: number
  [RECOVERY_INTERVAL_KEY]: number
  [BOT_ENABLED_KEY]: boolean
  [BOT_URL_KEY]: string
  [BOT_CONTACT_KEY]: string
  [BOT_WEBHOOK_KEY_CONFIGURED]: boolean
}

const ruleSchema = z.object({
  name: z.string(),
  status_codes: z.string(),
  keywords: z.array(z.string()),
  window_minutes: z.coerce.number().int().min(0),
  threshold: z.coerce.number().int().min(0),
  consecutive_threshold: z.coerce.number().int().min(0),
  action: z.enum(['alert', 'alert_and_disable']),
  alert_cooldown_minutes: z.coerce.number().int().min(0),
  channel_ids: z.array(z.number()),
})

const createSchema = (
  t: (key: string, options?: Record<string, unknown>) => string
) =>
  z
    .object({
      enabled: z.boolean(),
      allow_disable: z.boolean(),
      rules: z.array(ruleSchema),
      recovery_enabled: z.boolean(),
      recovery_success_threshold: z.coerce
        .number()
        .int()
        .min(1)
        .max(MAX_RECOVERY_SUCCESS_THRESHOLD),
      recovery_delay_minutes: z.coerce
        .number()
        .int()
        .min(0)
        .max(MAX_RECOVERY_DELAY_MINUTES),
      recovery_interval_minutes: z.coerce
        .number()
        .int()
        .min(1)
        .max(MAX_RECOVERY_INTERVAL_MINUTES),
      bot_enabled: z.boolean(),
      bot_url: z.url(),
      bot_webhook_key: z.string().max(1024),
      bot_webhook_key_configured: z.boolean(),
      bot_contact: z.string().max(2048),
    })
    .superRefine((values, ctx) => {
      if (
        values.bot_enabled &&
        !values.bot_webhook_key.trim() &&
        !values.bot_webhook_key_configured
      ) {
        ctx.addIssue({
          code: 'custom',
          path: ['bot_webhook_key'],
          message: t('Webhook Key is required before enabling notifications'),
        })
      }
      const parsed = parseChannelErrorAlertRules(JSON.stringify(values.rules))
      if (parsed.ok) return
      const index = parsed.error.index
      ctx.addIssue({
        code: 'custom',
        path: index === undefined ? ['rules'] : ['rules', index - 1, 'name'],
        message: formatChannelErrorAlertRuleError(parsed.error, t),
      })
    })

type AlertRulesFormInput = z.input<ReturnType<typeof createSchema>>
type AlertRulesFormValues = z.output<ReturnType<typeof createSchema>>

function newChannelErrorAlertRule(index: number): ChannelErrorAlertRule {
  return {
    name: `rule-${index}`,
    channel_ids: [],
    status_codes: '',
    keywords: [],
    window_minutes: DEFAULT_CHANNEL_ERROR_ALERT_RULE_WINDOW_MINUTES,
    threshold: 10,
    consecutive_threshold: 3,
    action: 'alert',
    alert_cooldown_minutes: DEFAULT_CHANNEL_ERROR_ALERT_RULE_COOLDOWN_MINUTES,
  }
}

function buildDefaults(
  defaults: ChannelErrorAlertRulesDefaults
): AlertRulesFormInput {
  const parsed = parseChannelErrorAlertRules(defaults[RULES_KEY] ?? '')
  return {
    enabled: defaults[ENABLED_KEY],
    allow_disable: defaults[ALLOW_DISABLE_KEY],
    rules: parsed.ok ? parsed.rules : [],
    recovery_enabled: defaults[RECOVERY_ENABLED_KEY],
    recovery_success_threshold: defaults[RECOVERY_SUCCESS_THRESHOLD_KEY],
    recovery_delay_minutes: defaults[RECOVERY_DELAY_KEY],
    recovery_interval_minutes: defaults[RECOVERY_INTERVAL_KEY],
    bot_enabled: defaults[BOT_ENABLED_KEY],
    bot_url: defaults[BOT_URL_KEY],
    bot_webhook_key: '',
    bot_webhook_key_configured: defaults[BOT_WEBHOOK_KEY_CONFIGURED],
    bot_contact: defaults[BOT_CONTACT_KEY],
  }
}

function normalize(values: AlertRulesFormValues) {
  const parsed = parseChannelErrorAlertRules(JSON.stringify(values.rules))
  return {
    [ENABLED_KEY]: values.enabled,
    [ALLOW_DISABLE_KEY]: values.allow_disable,
    [RULES_KEY]: parsed.ok ? parsed.normalized : '',
    [RECOVERY_SUCCESS_THRESHOLD_KEY]: values.recovery_success_threshold,
    [RECOVERY_DELAY_KEY]: values.recovery_delay_minutes,
    [RECOVERY_INTERVAL_KEY]: values.recovery_interval_minutes,
    [RECOVERY_ENABLED_KEY]: values.recovery_enabled,
    [BOT_URL_KEY]: values.bot_url.trim(),
    [BOT_CONTACT_KEY]: values.bot_contact.trim(),
    [BOT_ENABLED_KEY]: values.bot_enabled,
  }
}

// Saved first to last: rules and bot settings before the switches that put
// them to use, so a switch never turns on against stale settings, and the bot
// key before the bot switch because the server refuses to enable a bot
// without one.
const SAVE_ORDER = [
  RULES_KEY,
  RECOVERY_SUCCESS_THRESHOLD_KEY,
  RECOVERY_DELAY_KEY,
  RECOVERY_INTERVAL_KEY,
  RECOVERY_ENABLED_KEY,
  BOT_URL_KEY,
  BOT_CONTACT_KEY,
  BOT_WEBHOOK_KEY,
  BOT_ENABLED_KEY,
  ALLOW_DISABLE_KEY,
  ENABLED_KEY,
] as const

type NormalizedValues = ReturnType<typeof normalize>

type ChannelErrorAlertRulesSectionProps = {
  defaultValues: ChannelErrorAlertRulesDefaults
}

export function ChannelErrorAlertRulesSection(
  props: ChannelErrorAlertRulesSectionProps
) {
  const { t } = useTranslation()
  const [activeTab, setActiveTab] = useState('configuration')
  const updateOption = useUpdateOption()
  const schema = createSchema(t)
  const formDefaults = useMemo(
    () => buildDefaults(props.defaultValues),
    [props.defaultValues]
  )
  const baselineRef = useRef<NormalizedValues>(
    normalize(formDefaults as AlertRulesFormValues)
  )
  const form = useForm<AlertRulesFormInput, unknown, AlertRulesFormValues>({
    resolver: zodResolver(schema),
    defaultValues: formDefaults,
  })
  useResetForm(form, formDefaults)
  const rules = useFieldArray({ control: form.control, name: 'rules' })
  const enabled = form.watch('enabled')
  const recoveryEnabled = form.watch('recovery_enabled')
  const recoveryFieldsEnabled = enabled && recoveryEnabled
  const botEnabled = form.watch('bot_enabled')
  const botWebhookKeyConfigured = form.watch('bot_webhook_key_configured')
  const canAddRule =
    enabled && rules.fields.length < MAX_CHANNEL_ERROR_ALERT_RULES

  const onSubmit = async (values: AlertRulesFormValues) => {
    const normalized = normalize(values)
    const webhookKey = values.bot_webhook_key.trim()
    const updates = SAVE_ORDER.flatMap((key): UpdateOptionRequest[] => {
      if (key === BOT_WEBHOOK_KEY) {
        return webhookKey ? [{ key, value: webhookKey }] : []
      }
      return normalized[key] === baselineRef.current[key]
        ? []
        : [{ key, value: normalized[key] }]
    })
    if (updates.length === 0) {
      toast.info(t('No changes to save'))
      return
    }
    for (const update of updates) {
      await updateOption.mutateAsync(update)
    }
    baselineRef.current = normalized
    if (webhookKey) {
      form.setValue('bot_webhook_key', '')
      form.setValue('bot_webhook_key_configured', true)
    }
  }

  const rulesError =
    form.formState.errors.rules?.root?.message ??
    form.formState.errors.rules?.message

  return (
    <Tabs value={activeTab} onValueChange={setActiveTab}>
      <TabsList className='grid w-full grid-cols-2'>
        <TabsTrigger value='configuration'>
          {t('Parameter Configuration')}
        </TabsTrigger>
        <TabsTrigger value='logs'>{t('Log Query')}</TabsTrigger>
      </TabsList>

      <TabsContent value='configuration' className='pt-4'>
        <Form {...form}>
          <SettingsForm onSubmit={form.handleSubmit(onSubmit)}>
            <SettingsPageFormActions
              onSave={form.handleSubmit(onSubmit)}
              isSaving={updateOption.isPending}
            />

            <div className='space-y-4'>
              <div>
                <h3 className='text-sm font-semibold'>
                  {t('Channel error alert rules')}
                </h3>
                <p className='text-muted-foreground mt-1 text-xs'>
                  {t(
                    'Match upstream status codes and response keywords per channel. Alert rules only send notifications; alert_and_disable rules also disable the whole channel when automatic disabling is allowed.'
                  )}
                </p>
              </div>
              <FormField
                control={form.control}
                name='enabled'
                render={({ field }) => (
                  <SettingsSwitchItem>
                    <SettingsSwitchContent>
                      <FormLabel>
                        {t('Enable channel error alert rules')}
                      </FormLabel>
                      <FormDescription>
                        {t(
                          'Turning this off disables all alert rules without deleting them.'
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
              <FormField
                control={form.control}
                name='allow_disable'
                render={({ field }) => (
                  <SettingsSwitchItem>
                    <SettingsSwitchContent>
                      <FormLabel>
                        {t('Allow alert rules to disable channels')}
                      </FormLabel>
                      <FormDescription>
                        {t(
                          'When off, alert_and_disable rules only send alerts and never disable channels.'
                        )}
                      </FormDescription>
                    </SettingsSwitchContent>
                    <FormControl>
                      <Switch
                        checked={field.value}
                        onCheckedChange={field.onChange}
                        disabled={!enabled}
                      />
                    </FormControl>
                  </SettingsSwitchItem>
                )}
              />
            </div>

            <Separator />

            <div className='space-y-3'>
              <div className='flex items-center justify-between gap-3'>
                <div>
                  <h3 className='text-sm font-semibold'>{t('Rules')}</h3>
                  <p className='text-muted-foreground mt-1 text-xs'>
                    {t(
                      'A rule matches when every configured condition matches: the upstream status code, any keyword, and the selected channels.'
                    )}
                  </p>
                  <p className='text-muted-foreground mt-1 text-xs'>
                    {t(
                      'Presets fill in the status codes and keywords returned by common upstream gateways. Select the channels that use that gateway after adding one.'
                    )}
                  </p>
                </div>
                <div className='flex shrink-0 flex-wrap justify-end gap-2'>
                  <ChannelErrorAlertRulePresetMenu
                    disabled={!canAddRule}
                    onSelect={(preset) =>
                      rules.append(
                        channelErrorAlertRuleFromPreset(
                          preset,
                          form.getValues('rules').map((rule) => rule.name)
                        )
                      )
                    }
                  />
                  <Button
                    type='button'
                    variant='outline'
                    size='sm'
                    disabled={!canAddRule}
                    onClick={() =>
                      rules.append(
                        newChannelErrorAlertRule(rules.fields.length + 1)
                      )
                    }
                  >
                    <Plus data-icon='inline-start' aria-hidden='true' />
                    {t('Add rule')}
                  </Button>
                </div>
              </div>
              {rules.fields.length === 0 && (
                <p className='text-muted-foreground rounded-md border border-dashed p-6 text-center text-sm'>
                  {t('No alert rules yet.')}
                </p>
              )}
              {rules.fields.map((field, index) => (
                <ChannelErrorAlertRuleRow
                  key={field.id}
                  form={form}
                  index={index}
                  disabled={!enabled}
                  onRemove={() => rules.remove(index)}
                />
              ))}
              {rulesError && (
                <p role='alert' className='text-destructive text-sm'>
                  {rulesError}
                </p>
              )}
            </div>

            <Separator />

            <div className='space-y-4'>
              <div>
                <h3 className='text-sm font-semibold'>
                  {t('Automatic recovery')}
                </h3>
                <p className='text-muted-foreground mt-1 text-xs'>
                  {t(
                    'Probe channels disabled by alert rules and re-enable them after enough consecutive successes. Channels disabled for other reasons are not touched.'
                  )}
                </p>
              </div>
              <div className='grid gap-6 lg:grid-cols-3'>
                <FormField
                  control={form.control}
                  name='recovery_enabled'
                  render={({ field }) => (
                    <SettingsSwitchItem className='lg:col-span-3'>
                      <SettingsSwitchContent>
                        <FormLabel>{t('Enable automatic recovery')}</FormLabel>
                        <FormDescription>
                          {t(
                            'Recovered channels are re-enabled and their rule counters are cleared.'
                          )}
                        </FormDescription>
                      </SettingsSwitchContent>
                      <FormControl>
                        <Switch
                          checked={field.value}
                          onCheckedChange={field.onChange}
                          disabled={!enabled}
                        />
                      </FormControl>
                    </SettingsSwitchItem>
                  )}
                />
                <FormField
                  control={form.control}
                  name='recovery_success_threshold'
                  render={({ field }) => (
                    <FormItem>
                      <FormLabel>{t('Recovery success threshold')}</FormLabel>
                      <FormControl>
                        <Input
                          type='number'
                          min={1}
                          max={MAX_RECOVERY_SUCCESS_THRESHOLD}
                          {...safeNumberFieldProps(field)}
                          disabled={!recoveryFieldsEnabled}
                        />
                      </FormControl>
                      <FormDescription>
                        {t('Default: {{value}}', { value: 2 })}
                      </FormDescription>
                      <FormMessage />
                    </FormItem>
                  )}
                />
                <FormField
                  control={form.control}
                  name='recovery_delay_minutes'
                  render={({ field }) => (
                    <FormItem>
                      <FormLabel>{t('Recovery delay (minutes)')}</FormLabel>
                      <FormControl>
                        <Input
                          type='number'
                          min={0}
                          max={MAX_RECOVERY_DELAY_MINUTES}
                          {...safeNumberFieldProps(field)}
                          disabled={!recoveryFieldsEnabled}
                        />
                      </FormControl>
                      <FormDescription>
                        {t('Default: {{value}}', { value: 5 })}
                      </FormDescription>
                      <FormMessage />
                    </FormItem>
                  )}
                />
                <FormField
                  control={form.control}
                  name='recovery_interval_minutes'
                  render={({ field }) => (
                    <FormItem>
                      <FormLabel>{t('Probe interval (minutes)')}</FormLabel>
                      <FormControl>
                        <Input
                          type='number'
                          min={1}
                          max={MAX_RECOVERY_INTERVAL_MINUTES}
                          {...safeNumberFieldProps(field)}
                          disabled={!recoveryFieldsEnabled}
                        />
                      </FormControl>
                      <FormDescription>
                        {t('Default: {{value}}', { value: 1 })}
                      </FormDescription>
                      <FormMessage />
                    </FormItem>
                  )}
                />
              </div>
            </div>

            <Separator />

            <div className='space-y-4'>
              <div>
                <h3 className='text-sm font-semibold'>
                  {t('WeCom bot notifications')}
                </h3>
                <p className='text-muted-foreground mt-1 text-xs'>
                  {t(
                    'Send rule alerts and rule-triggered channel disables. This bot is configured separately from the channel health and channel-model circuit breaker bots.'
                  )}
                </p>
              </div>
              <WeComBotFields
                control={form.control}
                names={{
                  enabled: 'bot_enabled',
                  url: 'bot_url',
                  webhookKey: 'bot_webhook_key',
                  contact: 'bot_contact',
                }}
                enabled={botEnabled}
                webhookKeyConfigured={botWebhookKeyConfigured}
              />
            </div>
          </SettingsForm>
        </Form>
      </TabsContent>

      <TabsContent value='logs' className='pt-4'>
        {activeTab === 'logs' && <ChannelModelEventLogs scope='alert_rule' />}
      </TabsContent>
    </Tabs>
  )
}

export type ChannelErrorAlertRulesForm = UseFormReturn<
  AlertRulesFormInput,
  unknown,
  AlertRulesFormValues
>
