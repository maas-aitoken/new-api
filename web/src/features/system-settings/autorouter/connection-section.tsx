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
import {
  FileJson,
  KeyRound,
  Pencil,
  Plus,
  Trash2,
  TriangleAlert,
} from 'lucide-react'
import { useMemo, useState } from 'react'
import { useForm } from 'react-hook-form'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'
import * as z from 'zod'

import { ConfirmDialog } from '@/components/confirm-dialog'
import { CopyButton } from '@/components/copy-button'
import { EmptyState } from '@/components/empty-state'
import { AUTO_PREFERENCES } from '@/features/keys/lib'
import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import {
  Form,
  FormControl,
  FormDescription,
  FormField,
  FormItem,
  FormLabel,
} from '@/components/ui/form'
import { Switch } from '@/components/ui/switch'

import {
  SettingsForm,
  SettingsFormGrid,
  SettingsSwitchContent,
  SettingsSwitchItem,
} from '../components/settings-form-layout'
import { SettingsPageFormActions } from '../components/settings-page-context'
import { SettingsSection } from '../components/settings-section'
import { useResetForm } from '../hooks/use-reset-form'
import type { UpdateOptionRequest } from '../types'
import { NumberSettingField, SelectSettingField } from './fields'
import { useAutoRouterStatus, useSaveAutoRouterOptions } from './hooks'
import { JsonTransferDialog } from './json-transfer-dialog'
import { preferenceLabel } from './route-log/labels'
import { SecretField } from './secret-field'
import {
  DEFAULT_STRATEGY_TIMEOUT_MS,
  OPTION_PREFIX,
  changedOptions,
  effectiveShadowStrategies,
  findStrategyPolicyUsages,
  integerBetween,
  parseStrategies,
  parseTrafficPolicy,
  plainText,
  serializeStrategies,
} from './settings'
import { StrategyEditorDialog } from './strategy-editor-dialog'
import type { AutoRouterSettings, AutoRouterStrategyConfig } from './types'

const MAX_RETRIES = 100
const CATALOG_PATH = '/api/autorouter/catalog'

function createSchema(t: TFunction) {
  return z.object({
    enabled: z.boolean(),
    max_retries: integerBetween(t, 0, MAX_RETRIES),
    default_preference: z.enum(AUTO_PREFERENCES),
    catalog_api_key: plainText(t, 512),
  })
}

type BasicsValues = z.infer<ReturnType<typeof createSchema>>

type ConnectionSectionProps = {
  settings: AutoRouterSettings
}

export function ConnectionSection(props: ConnectionSectionProps) {
  const { t } = useTranslation()
  const { save, saving } = useSaveAutoRouterOptions()
  const status = useAutoRouterStatus()
  const schema = useMemo(() => createSchema(t), [t])

  const strategies = useMemo(
    () => parseStrategies(props.settings['autorouter_setting.strategies']),
    [props.settings]
  )
  const trafficPolicy = useMemo(
    () =>
      parseTrafficPolicy(props.settings['autorouter_setting.traffic_policy']),
    [props.settings]
  )

  const defaults = useMemo<BasicsValues>(() => {
    const storedPref = props.settings['autorouter_setting.default_preference']
    const defaultPreference = (
      AUTO_PREFERENCES as readonly string[]
    ).includes(storedPref)
      ? (storedPref as BasicsValues['default_preference'])
      : 'balanced'
    return {
      enabled: props.settings['autorouter_setting.enabled'],
      max_retries: props.settings['autorouter_setting.max_retries'],
      default_preference: defaultPreference,
      catalog_api_key: '',
    }
  }, [props.settings])

  const form = useForm<BasicsValues>({
    resolver: zodResolver(schema),
    defaultValues: defaults,
  })
  useResetForm(form, defaults)

  const [editorOpen, setEditorOpen] = useState(false)
  const [editingStrategy, setEditingStrategy] =
    useState<AutoRouterStrategyConfig | null>(null)
  const [deletingStrategy, setDeletingStrategy] =
    useState<AutoRouterStrategyConfig | null>(null)
  const [clearingKeyId, setClearingKeyId] = useState<string | null>(null)
  const [jsonDialogOpen, setJsonDialogOpen] = useState(false)

  const onSubmit = async (values: BasicsValues) => {
    const updates = changedOptions(defaults, values)
    if (updates.length === 0) {
      toast.info(t('No changes to save'))
      return
    }
    if (await save(updates)) {
      form.setValue('catalog_api_key', '')
    }
  }

  const handleSaveStrategy = async (
    nextItem: AutoRouterStrategyConfig,
    apiKey: string
  ) => {
    const nextList = editingStrategy
      ? strategies.map((item) =>
          item.id === editingStrategy.id ? nextItem : item
        )
      : [...strategies, nextItem]

    const updates: UpdateOptionRequest[] = [
      {
        key: `${OPTION_PREFIX}strategies`,
        value: serializeStrategies(nextList),
      },
    ]
    if (apiKey !== '') {
      updates.push({
        key: `${OPTION_PREFIX}strategy_api_key`,
        value: JSON.stringify({ [nextItem.id]: apiKey }),
      })
    }
    const ok = await save(updates)
    if (ok) {
      toast.success(t('Strategy saved'))
    }
    return ok
  }

  const handleDeleteStrategy = async () => {
    if (!deletingStrategy) return
    const usages = findStrategyPolicyUsages(deletingStrategy.id, trafficPolicy)
    if (usages.length > 0) {
      toast.error(
        t(
          'Strategy {{id}} is still referenced in Canary and experiments ({{usages}}). Update traffic policy first.',
          { id: deletingStrategy.id, usages: usages.join(', ') }
        )
      )
      setDeletingStrategy(null)
      return
    }
    const nextList = strategies.filter(
      (item) => item.id !== deletingStrategy.id
    )
    const updates: UpdateOptionRequest[] = [
      {
        key: `${OPTION_PREFIX}strategies`,
        value: serializeStrategies(nextList),
      },
    ]
    if (keySources[deletingStrategy.id] === 'option') {
      updates.push({
        key: `${OPTION_PREFIX}strategy_api_key`,
        value: JSON.stringify({ [deletingStrategy.id]: '' }),
      })
    }
    if (await save(updates)) {
      toast.success(t('Strategy removed'))
      setDeletingStrategy(null)
    }
  }

  const handleClearStrategyKey = async () => {
    if (!clearingKeyId) return
    const ok = await save([
      {
        key: `${OPTION_PREFIX}strategy_api_key`,
        value: JSON.stringify({ [clearingKeyId]: '' }),
      },
    ])
    if (ok) {
      toast.success(t('Saved key cleared'))
      setClearingKeyId(null)
    }
  }

  const enabled = form.watch('enabled')
  const sources = status.data?.data.sources
  const keySources = status.data?.data.strategy_key_sources ?? {}
  const effectiveActive =
    trafficPolicy.active_strategy || strategies[0]?.id || ''
  const noStrategyReady = enabled && strategies.length === 0

  const preferenceOptions = AUTO_PREFERENCES.map((pref) => ({
    value: pref,
    label: preferenceLabel(t, pref),
  }))

  const messagesSummary = (item: AutoRouterStrategyConfig) => {
    if (item.messages_mode === 'full_sanitized') {
      return t('Sanitized full messages')
    }
    if (item.messages_mode === 'window') {
      return t('Window ({{head}} head + {{tail}} tail)', {
        head: item.head_messages ?? 0,
        tail: item.tail_messages ?? 0,
      })
    }
    return t('No message body')
  }

  const roleBadges = (id: string) => {
    const badges: string[] = []
    if (effectiveActive === id) badges.push(t('Active'))
    if (trafficPolicy.fallback_strategy === id) badges.push(t('Fallback'))
    if (effectiveShadowStrategies(trafficPolicy).includes(id)) {
      badges.push(t('Shadow'))
    }
    if (trafficPolicy.allowlist?.some((r) => r.strategy_id === id)) {
      badges.push(t('Allowlist'))
    }
    if (trafficPolicy.experiment?.buckets.some((b) => b.strategy_id === id)) {
      badges.push(t('Experiment'))
    }
    return badges
  }

  return (
    <div className='space-y-6'>
      <SettingsSection title={t('Basics and strategies')}>
        <Form {...form}>
          <SettingsForm
            onSubmit={form.handleSubmit(onSubmit)}
            autoComplete='off'
          >
            <SettingsPageFormActions
              onSave={form.handleSubmit(onSubmit)}
              isSaving={saving}
            />

            <FormField
              control={form.control}
              name='enabled'
              render={({ field }) => (
                <SettingsSwitchItem>
                  <SettingsSwitchContent>
                    <FormLabel>{t('Enable auto routing')}</FormLabel>
                    <FormDescription>
                      {t(
                        'Intercepts "auto" model requests through the pluggable routing middleware and dispatches them to registered strategy services.'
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

            {noStrategyReady ? (
              <Alert>
                <TriangleAlert aria-hidden='true' />
                <AlertTitle>
                  {t('No routing strategy service is registered')}
                </AlertTitle>
                <AlertDescription>
                  {t(
                    'Until one is registered, auto requests are routed by the built-in fallback strategy: it keeps the model the session used last turn, otherwise ranks models by price at their highest reasoning effort.'
                  )}
                </AlertDescription>
              </Alert>
            ) : null}

            <SettingsFormGrid>
              <NumberSettingField
                control={form.control}
                name='max_retries'
                label={t('Auto retry limit')}
                helpText={t(
                  'Maximum number of model/channel failover retries after the first upstream attempt fails. 0 disables retries.'
                )}
                min={0}
                max={MAX_RETRIES}
              />
              <SelectSettingField
                control={form.control}
                name='default_preference'
                label={t('Default routing preference')}
                helpText={t(
                  'Passed to strategy services when an API key uses Follow platform default: Capability first prioritizes model quality, Balanced weighs quality and cost dynamically, Cost first minimizes unit cost.'
                )}
                options={preferenceOptions}
              />
              <SecretField
                control={form.control}
                name='catalog_api_key'
                connection='catalog_api_key'
                label={t('Catalog read-only token')}
                envName='AUTOROUTER_CATALOG_TOKEN'
                source={sources?.catalog_api_key}
              />
              <FormItem>
                <FormLabel>{t('Catalog pull endpoint')}</FormLabel>
                <div className='border-input bg-muted/30 flex h-9 items-center justify-between gap-2 rounded-md border px-3'>
                  <code className='truncate font-mono text-xs'>
                    GET {CATALOG_PATH}
                  </code>
                  <CopyButton
                    value={CATALOG_PATH}
                    size='icon'
                    className='size-7'
                    tooltip={t('Copy endpoint path')}
                  />
                </div>
                <FormDescription>
                  {t(
                    'Read-only catalog exposing model split prices, channel multipliers, capabilities, capacity, and rolling metrics without upstream credentials.'
                  )}
                </FormDescription>
              </FormItem>
            </SettingsFormGrid>
          </SettingsForm>
        </Form>

        <div className='border-border mt-6 space-y-3 border-t pt-6'>
          <div className='flex flex-wrap items-center justify-between gap-2'>
            <div>
              <h4 className='text-sm font-medium'>
                {t('Strategy services')}
              </h4>
              <p className='text-muted-foreground mt-0.5 text-xs'>
                {t(
                  'External HTTP services implementing POST /v1/route (including standalone autorouterd and algorithm team services).'
                )}
              </p>
            </div>
            <div className='flex items-center gap-2'>
              <Button
                type='button'
                variant='outline'
                size='sm'
                onClick={() => setJsonDialogOpen(true)}
              >
                <FileJson className='mr-1.5 size-4' aria-hidden='true' />
                {t('Import / export JSON')}
              </Button>
              <Button
                type='button'
                size='sm'
                onClick={() => {
                  setEditingStrategy(null)
                  setEditorOpen(true)
                }}
              >
                <Plus className='mr-1.5 size-4' aria-hidden='true' />
                {t('Add strategy')}
              </Button>
            </div>
          </div>

          {strategies.length === 0 ? (
            <EmptyState
              title={t('No strategy services registered')}
              description={t(
                'Add your standalone autorouterd endpoint or custom algorithm service to start routing.'
              )}
              className='min-h-32'
              bordered
            />
          ) : (
            <div className='divide-border border-border divide-y rounded-lg border'>
              {strategies.map((item) => {
                const roles = roleBadges(item.id)
                const keySrc = keySources[item.id] ?? ''
                return (
                  <div
                    key={item.id}
                    className='flex flex-col justify-between gap-3 p-4 sm:flex-row sm:items-center'
                  >
                    <div className='min-w-0 space-y-1'>
                      <div className='flex flex-wrap items-center gap-1.5'>
                        <span className='font-mono text-sm font-semibold'>
                          {item.id}
                        </span>
                        {roles.map((role) => (
                          <Badge key={role} variant='secondary'>
                            {role}
                          </Badge>
                        ))}
                        {keySrc === 'option' ? (
                          <Badge variant='outline'>{t('Saved key')}</Badge>
                        ) : null}
                        {keySrc === 'env' ? (
                          <Badge variant='outline'>
                            {t('Env')}: {item.api_key_env}
                          </Badge>
                        ) : null}
                      </div>
                      <p className='text-muted-foreground truncate font-mono text-xs'>
                        {item.endpoint}
                      </p>
                      <div className='text-muted-foreground flex flex-wrap gap-x-3 gap-y-1 text-xs'>
                        <span>
                          {t('Timeout')}:{' '}
                          {item.timeout_ms ?? DEFAULT_STRATEGY_TIMEOUT_MS} ms
                        </span>
                        <span>· {messagesSummary(item)}</span>
                        <span>
                          ·{' '}
                          {item.reroute_on_retry
                            ? t('Reroute on retry')
                            : t('Top-K queue failover')}
                        </span>
                        {item.need_scheduler_preview ? (
                          <span>· {t('Scheduler preview')}</span>
                        ) : null}
                        {item.candidate_models?.length ? (
                          <span>
                            ·{' '}
                            {t('{{count}} candidate models', {
                              count: item.candidate_models.length,
                            })}
                          </span>
                        ) : null}
                      </div>
                    </div>

                    <div className='flex shrink-0 items-center gap-1.5'>
                      {keySrc === 'option' ? (
                        <Button
                          type='button'
                          variant='ghost'
                          size='sm'
                          disabled={saving}
                          onClick={() => setClearingKeyId(item.id)}
                        >
                          <KeyRound
                            className='mr-1 size-3.5'
                            aria-hidden='true'
                          />
                          {t('Clear saved key')}
                        </Button>
                      ) : null}
                      <Button
                        type='button'
                        variant='outline'
                        size='sm'
                        disabled={saving}
                        onClick={() => {
                          setEditingStrategy(item)
                          setEditorOpen(true)
                        }}
                      >
                        <Pencil className='mr-1 size-3.5' aria-hidden='true' />
                        {t('Edit')}
                      </Button>
                      <Button
                        type='button'
                        variant='outline'
                        size='sm'
                        disabled={saving}
                        aria-label={t('Delete strategy {{id}}', {
                          id: item.id,
                        })}
                        onClick={() => setDeletingStrategy(item)}
                      >
                        <Trash2 className='size-3.5' aria-hidden='true' />
                      </Button>
                    </div>
                  </div>
                )
              })}
            </div>
          )}
        </div>
      </SettingsSection>

      <StrategyEditorDialog
        open={editorOpen}
        onOpenChange={setEditorOpen}
        initial={editingStrategy}
        existingIds={strategies.map((s) => s.id)}
        keySource={editingStrategy ? keySources[editingStrategy.id] : ''}
        saving={saving}
        onSave={handleSaveStrategy}
      />

      <JsonTransferDialog
        open={jsonDialogOpen}
        onOpenChange={setJsonDialogOpen}
        strategies={strategies}
        trafficPolicy={trafficPolicy}
      />

      <ConfirmDialog
        open={Boolean(deletingStrategy)}
        onOpenChange={(open) => !open && setDeletingStrategy(null)}
        title={t('Delete strategy service?')}
        desc={t(
          'Strategy "{{id}}" and its saved API key (if any) will be removed from the gateway.',
          { id: deletingStrategy?.id ?? '' }
        )}
        confirmText={t('Delete')}
        destructive
        isLoading={saving}
        handleConfirm={() => void handleDeleteStrategy()}
      />

      <ConfirmDialog
        open={Boolean(clearingKeyId)}
        onOpenChange={(open) => !open && setClearingKeyId(null)}
        title={t('Clear the saved key?')}
        desc={t(
          'The saved API key for strategy "{{id}}" will be removed.',
          { id: clearingKeyId ?? '' }
        )}
        confirmText={t('Clear')}
        destructive
        isLoading={saving}
        handleConfirm={() => void handleClearStrategyKey()}
      />
    </div>
  )
}
