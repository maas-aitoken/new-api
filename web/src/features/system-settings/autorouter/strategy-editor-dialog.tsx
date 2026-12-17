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
import { useEffect, useState } from 'react'
import { useTranslation } from 'react-i18next'

import { Dialog } from '@/components/dialog'
import { LearnMore } from '@/components/learn-more'
import { PasswordInput } from '@/components/password-input'
import { TagInput } from '@/components/tag-input'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select'
import { Switch } from '@/components/ui/switch'

import {
  BUILTIN_STRATEGY_ID,
  DEFAULT_STRATEGY_TIMEOUT_MS,
  FALLBACK_DISABLED,
  MAX_MESSAGE_WINDOW,
  MAX_STRATEGY_TIMEOUT_MS,
  MIN_STRATEGY_TIMEOUT_MS,
  isValidHttpUrl,
} from './settings'
import type {
  AutoRouterConnectionSource,
  AutoRouterMessagesMode,
  AutoRouterStrategyConfig,
} from './types'

type StrategyEditorDialogProps = {
  open: boolean
  onOpenChange: (open: boolean) => void
  initial?: AutoRouterStrategyConfig | null
  existingIds: string[]
  keySource?: AutoRouterConnectionSource
  saving?: boolean
  onSave: (
    strategy: AutoRouterStrategyConfig,
    apiKey: string
  ) => Promise<boolean>
}

export function StrategyEditorDialog(props: StrategyEditorDialogProps) {
  const { t } = useTranslation()
  const isEditing = Boolean(props.initial)

  const [id, setId] = useState('')
  const [endpoint, setEndpoint] = useState('')
  const [timeoutMs, setTimeoutMs] = useState(
    String(DEFAULT_STRATEGY_TIMEOUT_MS)
  )
  const [apiKeyEnv, setApiKeyEnv] = useState('')
  const [apiKey, setApiKey] = useState('')
  const [messagesMode, setMessagesMode] =
    useState<AutoRouterMessagesMode>('none')
  const [headMessages, setHeadMessages] = useState('1')
  const [tailMessages, setTailMessages] = useState('4')
  const [needPreview, setNeedPreview] = useState(true)
  const [rerouteOnRetry, setRerouteOnRetry] = useState(false)
  const [candidateModels, setCandidateModels] = useState<string[]>([])
  const [error, setError] = useState('')

  useEffect(() => {
    if (!props.open) return
    const init = props.initial
    setId(init?.id ?? '')
    setEndpoint(init?.endpoint ?? '')
    setTimeoutMs(String(init?.timeout_ms ?? DEFAULT_STRATEGY_TIMEOUT_MS))
    setApiKeyEnv(init?.api_key_env ?? '')
    setApiKey('')
    setMessagesMode(init?.messages_mode ?? 'none')
    setHeadMessages(String(init?.head_messages ?? 1))
    setTailMessages(String(init?.tail_messages ?? 4))
    setNeedPreview(Boolean(init?.need_scheduler_preview))
    setRerouteOnRetry(Boolean(init?.reroute_on_retry))
    setCandidateModels(init?.candidate_models ?? [])
    setError('')
  }, [props.open, props.initial])

  const messagesOptions = [
    { value: 'none', label: t('No message body') },
    { value: 'window', label: t('Head and tail window') },
    { value: 'full_sanitized', label: t('Sanitized full messages') },
  ]

  const handleSubmit = async () => {
    setError('')
    const trimmedId = id.trim()
    if (
      !trimmedId ||
      trimmedId === FALLBACK_DISABLED ||
      trimmedId === BUILTIN_STRATEGY_ID ||
      trimmedId.length > 64 ||
      /\s/.test(trimmedId)
    ) {
      setError(t('Each custom strategy must have a unique non-reserved id'))
      return
    }
    if (!isEditing && props.existingIds.includes(trimmedId)) {
      setError(t('Strategy ID already exists'))
      return
    }
    const trimmedEndpoint = endpoint.trim()
    if (!isValidHttpUrl(trimmedEndpoint)) {
      setError(t('Must be an http or https URL'))
      return
    }
    const parsedTimeout = Number(timeoutMs)
    if (
      !Number.isInteger(parsedTimeout) ||
      parsedTimeout < MIN_STRATEGY_TIMEOUT_MS ||
      parsedTimeout > MAX_STRATEGY_TIMEOUT_MS
    ) {
      setError(
        t('Must be an integer between {{min}} and {{max}}', {
          min: MIN_STRATEGY_TIMEOUT_MS,
          max: MAX_STRATEGY_TIMEOUT_MS,
        })
      )
      return
    }
    const trimmedEnv = apiKeyEnv.trim()
    if (trimmedEnv && /\s/.test(trimmedEnv)) {
      setError(t('Must not contain spaces or line breaks'))
      return
    }
    const trimmedSecret = apiKey.trim()
    if (trimmedSecret && /\s/.test(trimmedSecret)) {
      setError(t('Must not contain spaces or line breaks'))
      return
    }

    let head = 0
    let tail = 0
    if (messagesMode === 'window') {
      head = Number(headMessages)
      tail = Number(tailMessages)
      if (
        !Number.isInteger(head) ||
        !Number.isInteger(tail) ||
        head < 0 ||
        head > MAX_MESSAGE_WINDOW ||
        tail < 0 ||
        tail > MAX_MESSAGE_WINDOW ||
        (head === 0 && tail === 0)
      ) {
        setError(
          t('Window messages mode requires at least 1 head or tail message')
        )
        return
      }
    }

    const nextStrategy: AutoRouterStrategyConfig = {
      id: trimmedId,
      type: 'remote_http',
      endpoint: trimmedEndpoint,
      timeout_ms: parsedTimeout,
      ...(trimmedEnv ? { api_key_env: trimmedEnv } : {}),
      ...(candidateModels.length > 0
        ? { candidate_models: candidateModels }
        : {}),
      ...(needPreview ? { need_scheduler_preview: true } : {}),
      ...(rerouteOnRetry ? { reroute_on_retry: true } : {}),
      ...(messagesMode !== 'none' ? { messages_mode: messagesMode } : {}),
      ...(messagesMode === 'window'
        ? { head_messages: head, tail_messages: tail }
        : {}),
    }

    const ok = await props.onSave(nextStrategy, trimmedSecret)
    if (ok) {
      props.onOpenChange(false)
    }
  }

  let keyHint = t('Optional Bearer token sent on POST /v1/route.')
  if (props.keySource === 'option') {
    keyHint = t('Leave blank to keep the existing key')
  } else if (props.keySource === 'env' && apiKeyEnv.trim()) {
    keyHint = t(
      'Using the {{name}} environment variable. A value entered here overrides it.',
      { name: apiKeyEnv.trim() }
    )
  }

  return (
    <Dialog
      open={props.open}
      onOpenChange={props.onOpenChange}
      title={isEditing ? t('Edit strategy service') : t('Add strategy service')}
      description={t(
        'Register an external HTTP service implementing the POST /v1/route protocol.'
      )}
      footer={
        <div className='flex items-center justify-end gap-2'>
          <Button
            type='button'
            variant='outline'
            disabled={props.saving}
            onClick={() => props.onOpenChange(false)}
          >
            {t('Cancel')}
          </Button>
          <Button
            type='button'
            disabled={props.saving}
            onClick={() => void handleSubmit()}
          >
            {t('Save')}
          </Button>
        </div>
      }
    >
      <div className='space-y-4'>
        <div className='grid gap-4 sm:grid-cols-2'>
          <div className='space-y-1.5'>
            <Label htmlFor='autorouter-strategy-id'>{t('Strategy ID')}</Label>
            <Input
              id='autorouter-strategy-id'
              value={id}
              disabled={isEditing}
              onChange={(e) => setId(e.target.value)}
              placeholder='autorouter-v1'
              autoComplete='off'
            />
          </div>
          <div className='space-y-1.5'>
            <Label htmlFor='autorouter-strategy-timeout'>
              {t('Request timeout (ms)')}
            </Label>
            <Input
              id='autorouter-strategy-timeout'
              type='number'
              min={MIN_STRATEGY_TIMEOUT_MS}
              max={MAX_STRATEGY_TIMEOUT_MS}
              value={timeoutMs}
              onChange={(e) => setTimeoutMs(e.target.value)}
            />
          </div>
        </div>

        <div className='space-y-1.5'>
          <Label htmlFor='autorouter-strategy-endpoint'>
            {t('Route endpoint URL')}
          </Label>
          <Input
            id='autorouter-strategy-endpoint'
            value={endpoint}
            onChange={(e) => setEndpoint(e.target.value)}
            placeholder='http://autorouterd:8310/v1/route'
            autoComplete='off'
          />
        </div>

        <div className='grid gap-4 sm:grid-cols-2'>
          <div className='space-y-1.5'>
            <Label htmlFor='autorouter-strategy-key'>
              {t('Strategy API key')}
            </Label>
            <PasswordInput
              id='autorouter-strategy-key'
              value={apiKey}
              onChange={(e) => setApiKey(e.target.value)}
              autoComplete='new-password'
              placeholder={
                props.keySource === 'option'
                  ? t('Enter new token to update')
                  : ''
              }
            />
            <p className='text-muted-foreground text-xs'>{keyHint}</p>
          </div>
          <div className='space-y-1.5'>
            <Label htmlFor='autorouter-strategy-key-env'>
              {t('Fallback API key env var')}
            </Label>
            <Input
              id='autorouter-strategy-key-env'
              value={apiKeyEnv}
              onChange={(e) => setApiKeyEnv(e.target.value)}
              placeholder='AUTOROUTER_SERVER_API_KEY'
              autoComplete='off'
            />
          </div>
        </div>

        <div className='grid gap-4 sm:grid-cols-3'>
          <div className='space-y-1.5'>
            <div className='flex items-center gap-1.5'>
              <Label>{t('Message payload mode')}</Label>
              <LearnMore>
                {t(
                  'No message body sends only extracted instructions and turn signals; Head and tail window keeps the first N and last M messages with an omitted marker in between; Sanitized full messages sends all turns with inline base64 media replaced by media_ref.'
                )}
              </LearnMore>
            </div>
            <Select
              items={messagesOptions}
              value={messagesMode}
              onValueChange={(val) =>
                setMessagesMode((val as AutoRouterMessagesMode) ?? 'none')
              }
            >
              <SelectTrigger className='w-full'>
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {messagesOptions.map((opt) => (
                  <SelectItem key={opt.value} value={opt.value}>
                    {opt.label}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </div>
          {messagesMode === 'window' ? (
            <>
              <div className='space-y-1.5'>
                <Label htmlFor='autorouter-strategy-head'>
                  {t('Head messages')}
                </Label>
                <Input
                  id='autorouter-strategy-head'
                  type='number'
                  min={0}
                  max={MAX_MESSAGE_WINDOW}
                  value={headMessages}
                  onChange={(e) => setHeadMessages(e.target.value)}
                />
              </div>
              <div className='space-y-1.5'>
                <Label htmlFor='autorouter-strategy-tail'>
                  {t('Tail messages')}
                </Label>
                <Input
                  id='autorouter-strategy-tail'
                  type='number'
                  min={0}
                  max={MAX_MESSAGE_WINDOW}
                  value={tailMessages}
                  onChange={(e) => setTailMessages(e.target.value)}
                />
              </div>
            </>
          ) : null}
        </div>

        <div className='space-y-1.5'>
          <div className='flex items-center gap-1.5'>
            <Label>{t('Candidate model pool')}</Label>
            <LearnMore>
              {t(
                'Leave empty to pass all capability-qualified models for the request; specify base model names to restrict candidates sent to this strategy.'
              )}
            </LearnMore>
          </div>
          <TagInput
            value={candidateModels}
            onChange={setCandidateModels}
            placeholder={t('All eligible models (press Enter to add filter)')}
          />
        </div>

        <div className='grid gap-3 sm:grid-cols-2'>
          <div className='border-border flex items-center justify-between gap-3 rounded-md border p-3'>
            <div className='space-y-0.5'>
              <p className='text-xs font-medium'>
                {t('Prefetch scheduler preview')}
              </p>
              <p className='text-muted-foreground text-xs'>
                {t('Filter exhausted pools and pass preselected channels')}
              </p>
            </div>
            <Switch checked={needPreview} onCheckedChange={setNeedPreview} />
          </div>
          <div className='border-border flex items-center justify-between gap-3 rounded-md border p-3'>
            <div className='space-y-0.5'>
              <p className='text-xs font-medium'>
                {t('Reroute on upstream retry')}
              </p>
              <p className='text-muted-foreground text-xs'>
                {t('Re-call strategy with failure context instead of Top-K queue')}
              </p>
            </div>
            <Switch
              checked={rerouteOnRetry}
              onCheckedChange={setRerouteOnRetry}
            />
          </div>
        </div>

        {error ? <p className='text-destructive text-xs'>{error}</p> : null}
      </div>
    </Dialog>
  )
}
