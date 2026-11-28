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
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { useMemo, useState } from 'react'
import { useForm } from 'react-hook-form'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'
import * as z from 'zod'

import { ConfirmDialog } from '@/components/confirm-dialog'
import { LoadingState } from '@/components/loading-state'
import { PasswordInput } from '@/components/password-input'
import { Button } from '@/components/ui/button'
import { Combobox } from '@/components/ui/combobox'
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
import { Switch } from '@/components/ui/switch'
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs'
import { toIntlLocale } from '@/i18n/languages'
import { formatNumber } from '@/lib/format'
import { handleServerError } from '@/lib/handle-server-error'

import {
  SettingsForm,
  SettingsFormGrid,
} from '../../components/settings-form-layout'
import { SettingsPageFormActions } from '../../components/settings-page-context'
import { useResetForm } from '../../hooks/use-reset-form'
import { safeNumberFieldProps } from '../../utils/numeric-field'
import {
  getTvWatchCandidateTokens,
  getTvWatchConfig,
  skipExistingTvWatchPairs,
  tvWatchQueryKeys,
  updateTvWatchConfig,
} from './api'
import { TvWatchSubmissionList } from './tvwatch-submission-list'

const createSchema = (t: (key: string) => string) =>
  z.object({
    enabled: z.boolean(),
    api_base: z.string().trim(),
    api_key: z.string(),
    gateway_base_url: z.string().trim(),
    token_id: z.coerce.number().int().min(0),
    debounce_seconds: z.coerce
      .number()
      .int()
      .min(0, t('Debounce seconds must be between 0 and 300'))
      .max(300, t('Debounce seconds must be between 0 and 300')),
  })

type FormValues = z.output<ReturnType<typeof createSchema>>
type FormInput = z.input<ReturnType<typeof createSchema>>

export function TvWatchPuritySection() {
  const { t, i18n } = useTranslation()
  const locale = toIntlLocale(i18n.resolvedLanguage || i18n.language)
  const queryClient = useQueryClient()
  const [activeTab, setActiveTab] = useState('configuration')
  const [confirmClearKey, setConfirmClearKey] = useState(false)
  const [confirmSkipExisting, setConfirmSkipExisting] = useState(false)

  const configQuery = useQuery({
    queryKey: tvWatchQueryKeys.config(),
    queryFn: getTvWatchConfig,
  })

  const tokensQuery = useQuery({
    queryKey: tvWatchQueryKeys.candidateTokens(''),
    queryFn: () => getTvWatchCandidateTokens(''),
  })

  const schema = useMemo(() => createSchema(t), [t])
  const formDefaults = useMemo<FormValues>(
    () => ({
      enabled: configQuery.data?.enabled ?? false,
      api_base: configQuery.data?.api_base ?? '',
      api_key: '',
      gateway_base_url: configQuery.data?.gateway_base_url ?? '',
      token_id: configQuery.data?.token_id ?? 0,
      debounce_seconds: configQuery.data?.debounce_seconds ?? 20,
    }),
    [configQuery.data]
  )

  const form = useForm<FormInput, unknown, FormValues>({
    resolver: zodResolver(schema),
    defaultValues: formDefaults,
  })
  useResetForm(form, formDefaults)

  const saveMutation = useMutation({
    mutationFn: updateTvWatchConfig,
    onSuccess: () => {
      toast.success(t('Settings updated'))
      form.setValue('api_key', '', { shouldDirty: false })
      void queryClient.invalidateQueries({ queryKey: tvWatchQueryKeys.all })
    },
    onError: (error) => handleServerError(error),
  })

  const clearKeyMutation = useMutation({
    mutationFn: () => updateTvWatchConfig({ clear_api_key: true }),
    onSuccess: () => {
      toast.success(t('Saved key cleared'))
      setConfirmClearKey(false)
      void queryClient.invalidateQueries({ queryKey: tvWatchQueryKeys.all })
    },
    onError: (error) => handleServerError(error),
  })

  const skipMutation = useMutation({
    mutationFn: skipExistingTvWatchPairs,
    onSuccess: (res) => {
      toast.success(
        t('Marked {{count}} existing pairs as skipped', {
          count: res.skipped_count,
        })
      )
      setConfirmSkipExisting(false)
      void queryClient.invalidateQueries({ queryKey: tvWatchQueryKeys.all })
    },
    onError: (error) => handleServerError(error),
  })

  const tokenOptions = useMemo(() => {
    const items = tokensQuery.data ?? []
    const list = items.map((tok) => ({
      value: String(tok.id),
      label: `#${tok.id} ${tok.name} (${tok.username})`,
      keywords: [tok.name, tok.username, String(tok.id)],
    }))
    const bound = configQuery.data?.token_summary
    if (bound && !items.some((tok) => tok.id === bound.id)) {
      list.unshift({
        value: String(bound.id),
        label: `#${bound.id} ${bound.name || '-'} (${bound.username || '-'})`,
        keywords: [bound.name, bound.username, String(bound.id)],
      })
    }
    return list
  }, [tokensQuery.data, configQuery.data?.token_summary])

  const onSubmit = (values: FormValues) => {
    saveMutation.mutate({
      enabled: values.enabled,
      api_base: values.api_base,
      api_key: values.api_key.trim() ? values.api_key.trim() : undefined,
      gateway_base_url: values.gateway_base_url,
      token_id: values.token_id,
      debounce_seconds: values.debounce_seconds,
    })
  }

  if (configQuery.isLoading) {
    return <LoadingState />
  }

  const cfg = configQuery.data
  const counts = cfg?.status_counts
  let apiKeyDescription = t(
    'TV-Watch M2M key with submissions:create permission.'
  )
  if (cfg?.api_key_source === 'option') {
    apiKeyDescription = t('Leave blank to keep the existing key')
  } else if (cfg?.api_key_source === 'env') {
    apiKeyDescription = t('Using TVWATCH_API_KEY environment variable.')
  }

  return (
    <Tabs value={activeTab} onValueChange={setActiveTab} className='space-y-4'>
      <div className='flex flex-wrap items-center justify-between gap-3'>
        <TabsList>
          <TabsTrigger value='configuration'>{t('Configuration')}</TabsTrigger>
          <TabsTrigger value='submissions'>
            {t('Submission records')}
            {counts ? (
              <span className='ml-1.5 text-xs text-muted-foreground'>
                ({formatNumber(counts.submitted ?? 0, locale)})
              </span>
            ) : null}
          </TabsTrigger>
        </TabsList>

        <Button
          type='button'
          variant='outline'
          size='sm'
          disabled={skipMutation.isPending}
          onClick={() => setConfirmSkipExisting(true)}
        >
          {t('Mark current pairs as skipped')}
        </Button>
      </div>

      <TabsContent value='configuration'>
        <Form {...form}>
          <SettingsForm onSubmit={form.handleSubmit(onSubmit)}>
            {activeTab === 'configuration' ? (
              <SettingsPageFormActions
                onSave={form.handleSubmit(onSubmit)}
                isSaving={saveMutation.isPending}
              />
            ) : null}

            <FormField
              control={form.control}
              name='enabled'
              render={({ field }) => (
                <FormItem className='flex items-center justify-between gap-4 rounded-lg border p-4'>
                  <div className='space-y-1'>
                    <FormLabel>
                      {t('Enable automatic purity check submission')}
                    </FormLabel>
                    <FormDescription>
                      {t(
                        'Disabled by default. Turning it on for the first time automatically marks all existing enabled and priced channel models as skipped, and only submits newly callable language models afterwards.'
                      )}
                    </FormDescription>
                  </div>
                  <FormControl>
                    <Switch
                      checked={Boolean(field.value)}
                      onCheckedChange={field.onChange}
                    />
                  </FormControl>
                </FormItem>
              )}
            />

            <SettingsFormGrid>
              <FormField
                control={form.control}
                name='api_base'
                render={({ field }) => (
                  <FormItem>
                    <FormLabel>{t('TV-Watch API base URL')}</FormLabel>
                    <FormControl>
                      <Input
                        {...field}
                        placeholder={
                          cfg?.api_base_source === 'env'
                            ? cfg.effective_api_base
                            : 'https://tvwatch.example.com'
                        }
                      />
                    </FormControl>
                    <FormDescription>
                      {cfg?.api_base_source === 'env'
                        ? t(
                            'Currently falling back to TVWATCH_API_BASE ({{url}}).',
                            { url: cfg.effective_api_base }
                          )
                        : t(
                            'Base address of the TV-Watch server receiving POST /api/v1/submissions.'
                          )}
                    </FormDescription>
                    <FormMessage />
                  </FormItem>
                )}
              />

              <FormField
                control={form.control}
                name='api_key'
                render={({ field }) => (
                  <FormItem>
                    <FormLabel>{t('TV-Watch API key')}</FormLabel>
                    <div className='flex items-start gap-2'>
                      <FormControl>
                        <PasswordInput
                          {...field}
                          className='min-w-0 flex-1'
                          autoComplete='new-password'
                          placeholder={
                            cfg?.api_key_set
                              ? t('Enter new token to update')
                              : 'tvw_ak_...'
                          }
                        />
                      </FormControl>
                      {cfg?.api_key_source === 'option' ? (
                        <Button
                          type='button'
                          variant='outline'
                          disabled={clearKeyMutation.isPending}
                          onClick={() => setConfirmClearKey(true)}
                        >
                          {t('Clear saved key')}
                        </Button>
                      ) : null}
                    </div>
                    <FormDescription>{apiKeyDescription}</FormDescription>
                    <FormMessage />
                  </FormItem>
                )}
              />

              <FormField
                control={form.control}
                name='gateway_base_url'
                render={({ field }) => (
                  <FormItem>
                    <FormLabel>{t('Gateway relay base URL')}</FormLabel>
                    <FormControl>
                      <Input
                        {...field}
                        placeholder={
                          cfg?.effective_gateway_base_url ||
                          'https://api.example.com/v1'
                        }
                      />
                    </FormControl>
                    <FormDescription>
                      {t(
                        'Endpoint base URL TV-Watch calls back to probe models. Defaults to ServerAddress + /v1 ({{url}}).',
                        { url: cfg?.effective_gateway_base_url || '-' }
                      )}
                    </FormDescription>
                    <FormMessage />
                  </FormItem>
                )}
              />

              <FormField
                control={form.control}
                name='debounce_seconds'
                render={({ field }) => (
                  <FormItem>
                    <FormLabel>{t('Debounce window (seconds)')}</FormLabel>
                    <FormControl>
                      <Input
                        type='number'
                        min={0}
                        max={300}
                        {...safeNumberFieldProps(field)}
                      />
                    </FormControl>
                    <FormDescription>
                      {t(
                        'Wait window (0-300s) after a channel model becomes callable before sending the submission.'
                      )}
                    </FormDescription>
                    <FormMessage />
                  </FormItem>
                )}
              />
            </SettingsFormGrid>

            <FormField
              control={form.control}
              name='token_id'
              render={({ field }) => (
                <FormItem>
                  <FormLabel>{t('Billing business API key')}</FormLabel>
                  <FormControl>
                    <Combobox
                      aria-label={t('Billing business API key')}
                      options={tokenOptions}
                      value={field.value ? String(field.value) : null}
                      onValueChange={(val) =>
                        field.onChange(val ? Number(val) : 0)
                      }
                      placeholder={t(
                        'Select an unrestricted business API key owned by an admin/root user'
                      )}
                      searchPlaceholder={t(
                        'Search by key name or owner username'
                      )}
                      emptyText={t('No eligible business API keys found')}
                    />
                  </FormControl>
                  <FormDescription>
                    {t(
                      'Probe traffic bills to this business key owner and appends -<channel_id> to lock the target channel. Only enabled unrestricted business keys owned by admin/root users are selectable.'
                    )}
                  </FormDescription>
                  {cfg?.token_summary && !cfg.token_summary.valid ? (
                    <p className='text-xs text-destructive'>
                      {cfg.token_summary.invalid_reason}
                    </p>
                  ) : null}
                  <FormMessage />
                </FormItem>
              )}
            />
          </SettingsForm>
        </Form>
      </TabsContent>

      <TabsContent value='submissions'>
        <TvWatchSubmissionList />
      </TabsContent>

      <ConfirmDialog
        open={confirmClearKey}
        onOpenChange={setConfirmClearKey}
        title={t('Clear the saved key?')}
        desc={t(
          'The saved TV-Watch API key will be removed from database settings.'
        )}
        confirmText={t('Clear')}
        destructive
        isLoading={clearKeyMutation.isPending}
        handleConfirm={() => clearKeyMutation.mutate()}
      />

      <ConfirmDialog
        open={confirmSkipExisting}
        onOpenChange={setConfirmSkipExisting}
        title={t('Mark current pairs as skipped?')}
        desc={t(
          'All currently enabled and priced channel-model pairs without a submission record will be marked as skipped so they do not trigger automatic submission.'
        )}
        confirmText={t('Confirm')}
        isLoading={skipMutation.isPending}
        handleConfirm={() => skipMutation.mutate()}
      />
    </Tabs>
  )
}
