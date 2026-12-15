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
import { toast } from 'sonner'

import { CopyButton } from '@/components/copy-button'
import { Dialog } from '@/components/dialog'
import { Button } from '@/components/ui/button'
import { Textarea } from '@/components/ui/textarea'

import { useSaveAutoRouterOptions } from './hooks'
import {
  BUILTIN_STRATEGY_ID,
  FALLBACK_DISABLED,
  OPTION_PREFIX,
  isValidHttpUrl,
  parseStrategies,
  parseTrafficPolicy,
  serializeStrategies,
  serializeTrafficPolicy,
} from './settings'
import type { AutoRouterStrategyConfig, AutoRouterTrafficPolicy } from './types'

type JsonTransferDialogProps = {
  open: boolean
  onOpenChange: (open: boolean) => void
  strategies: AutoRouterStrategyConfig[]
  trafficPolicy: AutoRouterTrafficPolicy
  onImported?: () => void
}

export function JsonTransferDialog(props: JsonTransferDialogProps) {
  const { t } = useTranslation()
  const { save, saving } = useSaveAutoRouterOptions()
  const [text, setText] = useState('')
  const [error, setError] = useState('')

  useEffect(() => {
    if (props.open) {
      setText(
        JSON.stringify(
          {
            strategies: props.strategies,
            traffic_policy: props.trafficPolicy,
          },
          null,
          2
        )
      )
      setError('')
    }
  }, [props.open, props.strategies, props.trafficPolicy])

  const handleApply = async () => {
    setError('')
    let parsed: unknown
    try {
      parsed = JSON.parse(text)
    } catch {
      setError(t('Invalid JSON syntax'))
      return
    }
    if (typeof parsed !== 'object' || parsed === null || Array.isArray(parsed)) {
      setError(
        t('JSON must be an object containing strategies and traffic_policy')
      )
      return
    }
    const record = parsed as Record<string, unknown>
    const rawStrategies = Array.isArray(record.strategies)
      ? record.strategies
      : props.strategies
    const strategies = parseStrategies(JSON.stringify(rawStrategies))
    if (
      Array.isArray(record.strategies) &&
      strategies.length !== record.strategies.length
    ) {
      setError(t('Every strategy requires a unique id and a valid HTTP(S) URL'))
      return
    }
    for (const item of strategies) {
      if (
        item.id === FALLBACK_DISABLED ||
        item.id === BUILTIN_STRATEGY_ID ||
        /\s/.test(item.id)
      ) {
        setError(t('Each custom strategy must have a unique non-reserved id'))
        return
      }
      if (!isValidHttpUrl(item.endpoint)) {
        setError(t('Must be an http or https URL'))
        return
      }
      if (
        item.messages_mode === 'window' &&
        (item.head_messages ?? 0) === 0 &&
        (item.tail_messages ?? 0) === 0
      ) {
        setError(
          t(
            'Window messages mode requires at least 1 head or tail message'
          )
        )
        return
      }
    }

    const rawPolicy =
      typeof record.traffic_policy === 'object' &&
      record.traffic_policy !== null
        ? record.traffic_policy
        : props.trafficPolicy
    const policy = parseTrafficPolicy(JSON.stringify(rawPolicy))
    if (policy.experiment) {
      const totalBps = policy.experiment.buckets.reduce(
        (sum, b) => sum + b.weight_bps,
        0
      )
      if (totalBps > 10000) {
        setError(t('Total experiment traffic share cannot exceed 100%'))
        return
      }
    }

    const ok = await save([
      {
        key: `${OPTION_PREFIX}strategies`,
        value: serializeStrategies(strategies),
      },
      {
        key: `${OPTION_PREFIX}traffic_policy`,
        value: serializeTrafficPolicy(policy),
      },
    ])
    if (ok) {
      toast.success(t('Configuration imported'))
      props.onImported?.()
      props.onOpenChange(false)
    }
  }

  return (
    <Dialog
      open={props.open}
      onOpenChange={props.onOpenChange}
      title={t('Import / export routing configuration')}
      description={t(
        'Copy or paste the JSON representation of strategies and traffic policy. Secret API keys are excluded.'
      )}
      footer={
        <div className='flex w-full items-center justify-between gap-2'>
          <CopyButton
            value={text}
            variant='outline'
            size='sm'
            tooltip={t('Copy JSON')}
          >
            {t('Copy JSON')}
          </CopyButton>
          <div className='flex items-center gap-2'>
            <Button
              type='button'
              variant='outline'
              disabled={saving}
              onClick={() => props.onOpenChange(false)}
            >
              {t('Cancel')}
            </Button>
            <Button
              type='button'
              disabled={saving}
              onClick={() => void handleApply()}
            >
              {t('Apply JSON')}
            </Button>
          </div>
        </div>
      }
    >
      <div className='space-y-2'>
        <Textarea
          aria-label={t('Routing configuration JSON')}
          value={text}
          onChange={(e) => setText(e.target.value)}
          rows={14}
          className='font-mono text-xs'
          spellCheck={false}
        />
        {error ? <p className='text-destructive text-xs'>{error}</p> : null}
      </div>
    </Dialog>
  )
}
