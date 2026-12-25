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
  FormLabel,
} from '@/components/ui/form'
import { Separator } from '@/components/ui/separator'
import { Switch } from '@/components/ui/switch'
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs'

import {
  SettingsForm,
  SettingsSwitchContent,
  SettingsSwitchItem,
} from '../components/settings-form-layout'
import { SettingsPageFormActions } from '../components/settings-page-context'
import { useResetForm } from '../hooks/use-reset-form'
import { useUpdateOption } from '../hooks/use-update-option'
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

export type ChannelErrorAlertRulesDefaults = {
  [ENABLED_KEY]: boolean
  [ALLOW_DISABLE_KEY]: boolean
  [RULES_KEY]: string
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
    })
    .superRefine((values, ctx) => {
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
  }
}

function normalize(values: AlertRulesFormValues) {
  const parsed = parseChannelErrorAlertRules(JSON.stringify(values.rules))
  return {
    [ENABLED_KEY]: values.enabled,
    [ALLOW_DISABLE_KEY]: values.allow_disable,
    [RULES_KEY]: parsed.ok ? parsed.normalized : '',
  }
}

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

  const onSubmit = async (values: AlertRulesFormValues) => {
    const normalized = normalize(values)
    const changedKeys = (
      Object.keys(normalized) as Array<keyof NormalizedValues>
    ).filter((key) => normalized[key] !== baselineRef.current[key])
    if (changedKeys.length === 0) {
      toast.info(t('No changes to save'))
      return
    }
    // Save the rules before turning the feature on, so enabling never runs
    // against the previous rule set.
    const ordered = [
      ...changedKeys.filter((key) => key === RULES_KEY),
      ...changedKeys.filter((key) => key !== RULES_KEY),
    ]
    for (const key of ordered) {
      await updateOption.mutateAsync({ key, value: normalized[key] })
    }
    baselineRef.current = normalized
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
                </div>
                <Button
                  type='button'
                  variant='outline'
                  size='sm'
                  disabled={
                    !enabled ||
                    rules.fields.length >= MAX_CHANNEL_ERROR_ALERT_RULES
                  }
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
