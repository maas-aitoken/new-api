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
import { Dices, FileJson, Plus, Trash2 } from 'lucide-react'
import { nanoid } from 'nanoid'
import { useEffect, useMemo, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'

import { EmptyState } from '@/components/empty-state'
import { LearnMore } from '@/components/learn-more'
import { MultiSelect } from '@/components/multi-select'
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

import { SettingsPageFormActions } from '../components/settings-page-context'
import { SettingsSection } from '../components/settings-section'
import { useSaveAutoRouterOptions } from './hooks'
import { JsonTransferDialog } from './json-transfer-dialog'
import {
  BUILTIN_STRATEGY_ID,
  FALLBACK_DISABLED,
  MAX_SHADOW_STRATEGIES,
  OPTION_PREFIX,
  bpsToPercent,
  effectiveShadowStrategies,
  generateRandomSalt,
  parseStrategies,
  parseTrafficPolicy,
  percentToBps,
  serializeTrafficPolicy,
} from './settings'
import type {
  AutoRouterBucketingUnit,
  AutoRouterSettings,
  AutoRouterTrafficPolicy,
} from './types'

type AllowlistDraft = {
  rowId: string
  userTags: string[]
  tokenTags: string[]
  strategyId: string
  variant: string
}

type BucketDraft = {
  rowId: string
  variant: string
  strategyId: string
  percent: string
}

type TrafficSectionProps = {
  settings: AutoRouterSettings
}

function parsePositiveIds(tags: readonly string[]): number[] {
  const out: number[] = []
  for (const raw of tags) {
    const num = Number(raw.trim())
    if (Number.isInteger(num) && num > 0 && !out.includes(num)) {
      out.push(num)
    }
  }
  return out
}

export function TrafficSection(props: TrafficSectionProps) {
  const { t } = useTranslation()
  const { save, saving } = useSaveAutoRouterOptions()

  const strategies = useMemo(
    () => parseStrategies(props.settings['autorouter_setting.strategies']),
    [props.settings]
  )
  const storedRaw = props.settings['autorouter_setting.traffic_policy']
  const initialPolicy = useMemo(() => parseTrafficPolicy(storedRaw), [storedRaw])

  const [activeStrategy, setActiveStrategy] = useState('')
  const [fallbackStrategy, setFallbackStrategy] = useState(FALLBACK_DISABLED)
  const [shadowStrategies, setShadowStrategies] = useState<string[]>([])
  const [allowlist, setAllowlist] = useState<AllowlistDraft[]>([])
  const [expEnabled, setExpEnabled] = useState(false)
  const [expId, setExpId] = useState('')
  const [expSalt, setExpSalt] = useState('')
  const [expUnit, setExpUnit] = useState<AutoRouterBucketingUnit>('token')
  const [buckets, setBuckets] = useState<BucketDraft[]>([])
  const [jsonDialogOpen, setJsonDialogOpen] = useState(false)

  useEffect(() => {
    const defaultStrat =
      initialPolicy.active_strategy || strategies[0]?.id || ''
    setActiveStrategy(defaultStrat)
    setFallbackStrategy(initialPolicy.fallback_strategy || FALLBACK_DISABLED)
    setShadowStrategies(effectiveShadowStrategies(initialPolicy))
    setAllowlist(
      (initialPolicy.allowlist ?? []).map((rule) => ({
        rowId: nanoid(),
        userTags: (rule.user_ids ?? []).map(String),
        tokenTags: (rule.token_ids ?? []).map(String),
        strategyId: rule.strategy_id,
        variant: rule.variant ?? '',
      }))
    )
    if (initialPolicy.experiment) {
      setExpEnabled(true)
      setExpId(initialPolicy.experiment.id)
      setExpSalt(initialPolicy.experiment.salt ?? '')
      setExpUnit(initialPolicy.experiment.unit ?? 'token')
      setBuckets(
        initialPolicy.experiment.buckets.map((b) => ({
          rowId: nanoid(),
          variant: b.variant,
          strategyId: b.strategy_id,
          percent: String(bpsToPercent(b.weight_bps)),
        }))
      )
    } else {
      setExpEnabled(false)
      setExpId('')
      setExpSalt('')
      setExpUnit('token')
      setBuckets([])
    }
  }, [initialPolicy, strategies])

  const strategyOptions = useMemo(
    () => strategies.map((s) => ({ value: s.id, label: s.id })),
    [strategies]
  )

  const routingTargetOptions = useMemo(
    () => [
      { value: BUILTIN_STRATEGY_ID, label: t('Built-in strategy') },
      ...strategyOptions,
    ],
    [strategyOptions, t]
  )

  const fallbackOptions = useMemo(
    () => [
      {
        value: FALLBACK_DISABLED,
        label: t('Built-in strategy only'),
      },
      ...strategyOptions,
    ],
    [strategyOptions, t]
  )

  const unitOptions = useMemo(
    () => [
      { value: 'token', label: t('Token stickiness') },
      { value: 'user', label: t('User stickiness') },
      { value: 'token_session', label: t('Token + session stickiness') },
    ],
    [t]
  )

  const totalBps = buckets.reduce(
    (sum, b) => sum + Math.max(0, percentToBps(Number(b.percent))),
    0
  )
  const remainingPercent = Math.max(0, Math.round((10000 - totalBps)) / 100)

  const handleSave = async () => {
    const rules: NonNullable<AutoRouterTrafficPolicy['allowlist']> = []
    for (const draft of allowlist) {
      const userIds = parsePositiveIds(draft.userTags)
      const tokenIds = parsePositiveIds(draft.tokenTags)
      if (!draft.strategyId) {
        toast.error(t('Allowlist rule requires a target strategy'))
        return
      }
      if (userIds.length === 0 && tokenIds.length === 0) {
        toast.error(
          t('Allowlist rule must specify at least one User ID or Token ID')
        )
        return
      }
      rules.push({
        strategy_id: draft.strategyId,
        ...(userIds.length > 0 ? { user_ids: userIds } : {}),
        ...(tokenIds.length > 0 ? { token_ids: tokenIds } : {}),
        ...(draft.variant.trim() ? { variant: draft.variant.trim() } : {}),
      })
    }

    let experiment: AutoRouterTrafficPolicy['experiment']
    if (expEnabled) {
      const trimmedId = expId.trim()
      if (!trimmedId || /\s/.test(trimmedId)) {
        toast.error(t('Experiment ID is required and must not contain spaces'))
        return
      }
      if (buckets.length === 0) {
        toast.error(t('Add at least one experiment bucket'))
        return
      }
      const seenVariants = new Set<string>()
      const builtBuckets = []
      let sumBps = 0
      for (const b of buckets) {
        const variant = b.variant.trim()
        if (!variant || /\s/.test(variant) || seenVariants.has(variant)) {
          toast.error(t('Each experiment bucket must have a unique variant name'))
          return
        }
        seenVariants.add(variant)
        if (!b.strategyId) {
          toast.error(t('Experiment bucket requires a target strategy'))
          return
        }
        const bps = percentToBps(Number(b.percent))
        if (bps < 1 || bps > 10000) {
          toast.error(t('Bucket traffic share must be between 0.01% and 100%'))
          return
        }
        sumBps += bps
        builtBuckets.push({
          variant,
          strategy_id: b.strategyId,
          weight_bps: bps,
        })
      }
      if (sumBps > 10000) {
        toast.error(t('Total experiment traffic share cannot exceed 100%'))
        return
      }
      experiment = {
        id: trimmedId,
        ...(expSalt.trim() ? { salt: expSalt.trim() } : {}),
        unit: expUnit,
        buckets: builtBuckets,
      }
    }

    if (shadowStrategies.length > MAX_SHADOW_STRATEGIES) {
      toast.error(
        t('At most {{max}} shadow strategies can be enabled at once', {
          max: MAX_SHADOW_STRATEGIES,
        })
      )
      return
    }

    const nextPolicy: AutoRouterTrafficPolicy = {
      ...(activeStrategy ? { active_strategy: activeStrategy } : {}),
      fallback_strategy: fallbackStrategy || FALLBACK_DISABLED,
      ...(shadowStrategies.length > 0
        ? { shadow_strategies: shadowStrategies }
        : {}),
      ...(rules.length > 0 ? { allowlist: rules } : {}),
      ...(experiment ? { experiment } : {}),
    }

    const serialized = serializeTrafficPolicy(nextPolicy)
    if (serialized === serializeTrafficPolicy(initialPolicy)) {
      toast.info(t('No changes to save'))
      return
    }
    if (
      await save([
        { key: `${OPTION_PREFIX}traffic_policy`, value: serialized },
      ])
    ) {
      toast.success(t('Traffic policy saved'))
    }
  }

  return (
    <SettingsSection title={t('Canary and experiments')}>
      <div className='space-y-6'>
        <SettingsPageFormActions
          onSave={() => void handleSave()}
          isSaving={saving}
        />

        <div className='flex items-center justify-between gap-2'>
          <p className='text-muted-foreground text-xs'>
            {t(
              'Priority order: Canary allowlist -> A/B hash experiment -> Active strategy.'
            )}
          </p>
          <Button
            type='button'
            variant='outline'
            size='sm'
            onClick={() => setJsonDialogOpen(true)}
          >
            <FileJson className='mr-1.5 size-4' aria-hidden='true' />
            {t('Import / export JSON')}
          </Button>
        </div>

        {strategies.length === 0 ? (
          <EmptyState
            title={t('No strategy services registered')}
            description={t(
              'Register at least one strategy in Basics and strategies before configuring traffic splitting.'
            )}
            className='min-h-32'
            bordered
          />
        ) : (
          <>
            <div className='grid gap-4 sm:grid-cols-3'>
              <div className='space-y-1.5'>
                <div className='flex items-center gap-1.5'>
                  <Label>{t('Active strategy')}</Label>
                  <LearnMore>
                    {t(
                      'Default live strategy serving requests that do not match an allowlist rule or an experiment bucket.'
                    )}
                  </LearnMore>
                </div>
                <Select
                  items={routingTargetOptions}
                  value={activeStrategy}
                  onValueChange={(val) => setActiveStrategy(val ?? '')}
                >
                  <SelectTrigger
                    className='w-full'
                    aria-label={t('Active strategy')}
                  >
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    {routingTargetOptions.map((opt) => (
                      <SelectItem key={opt.value} value={opt.value}>
                        {opt.label}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              </div>

              <div className='space-y-1.5'>
                <div className='flex items-center gap-1.5'>
                  <Label>{t('Fallback strategy')}</Label>
                  <LearnMore>
                    {t(
                      'Invoked when the primary strategy times out, errors, abstains, or returns no valid candidate. If this one fails too, the built-in strategy routes the request.'
                    )}
                  </LearnMore>
                </div>
                <Select
                  items={fallbackOptions}
                  value={fallbackStrategy}
                  onValueChange={(val) =>
                    setFallbackStrategy(val ?? FALLBACK_DISABLED)
                  }
                >
                  <SelectTrigger className='w-full'>
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    {fallbackOptions.map((opt) => (
                      <SelectItem key={opt.value} value={opt.value}>
                        {opt.label}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              </div>

              <div className='space-y-1.5'>
                <div className='flex items-center gap-1.5'>
                  <Label>{t('Shadow strategy')}</Label>
                  <LearnMore>
                    {t(
                      'Runs asynchronously in the background without blocking live traffic; agreement and latency are recorded in routing logs.'
                    )}
                  </LearnMore>
                </div>
                <MultiSelect
                  options={strategyOptions}
                  selected={shadowStrategies}
                  placeholder={t('Off')}
                  onChange={(next) => {
                    if (next.length > MAX_SHADOW_STRATEGIES) {
                      toast.error(
                        t(
                          'At most {{max}} shadow strategies can be enabled at once',
                          { max: MAX_SHADOW_STRATEGIES }
                        )
                      )
                      return
                    }
                    setShadowStrategies(next)
                  }}
                />
              </div>
            </div>

            <div className='border-border space-y-3 border-t pt-5'>
              <div className='flex items-center justify-between gap-2'>
                <div>
                  <h4 className='text-sm font-medium'>
                    {t('Canary allowlist')}
                  </h4>
                  <p className='text-muted-foreground text-xs'>
                    {t(
                      'Route specific users or tokens directly to a target strategy before percentage bucketing.'
                    )}
                  </p>
                </div>
                <Button
                  type='button'
                  variant='outline'
                  size='sm'
                  onClick={() =>
                    setAllowlist((prev) => [
                      ...prev,
                      {
                        rowId: nanoid(),
                        userTags: [],
                        tokenTags: [],
                        strategyId: strategies[0]?.id ?? '',
                        variant: 'canary',
                      },
                    ])
                  }
                >
                  <Plus className='mr-1 size-3.5' aria-hidden='true' />
                  {t('Add rule')}
                </Button>
              </div>

              {allowlist.length > 0 ? (
                <div className='space-y-3'>
                  {allowlist.map((rule) => (
                    <div
                      key={rule.rowId}
                      className='border-border grid gap-3 rounded-lg border p-3 sm:grid-cols-4'
                    >
                      <div className='space-y-1'>
                        <Label className='text-xs'>{t('User IDs')}</Label>
                        <TagInput
                          value={rule.userTags}
                          onChange={(tags) =>
                            setAllowlist((prev) =>
                              prev.map((item) =>
                                item.rowId === rule.rowId
                                  ? { ...item, userTags: tags }
                                  : item
                              )
                            )
                          }
                          placeholder='e.g. 42'
                        />
                      </div>
                      <div className='space-y-1'>
                        <Label className='text-xs'>{t('Token IDs')}</Label>
                        <TagInput
                          value={rule.tokenTags}
                          onChange={(tags) =>
                            setAllowlist((prev) =>
                              prev.map((item) =>
                                item.rowId === rule.rowId
                                  ? { ...item, tokenTags: tags }
                                  : item
                              )
                            )
                          }
                          placeholder='e.g. 701'
                        />
                      </div>
                      <div className='space-y-1'>
                        <Label className='text-xs'>
                          {t('Target strategy')}
                        </Label>
                        <Select
                          items={routingTargetOptions}
                          value={rule.strategyId}
                          onValueChange={(val) =>
                            setAllowlist((prev) =>
                              prev.map((item) =>
                                item.rowId === rule.rowId
                                  ? { ...item, strategyId: val ?? '' }
                                  : item
                              )
                            )
                          }
                        >
                          <SelectTrigger className='w-full'>
                            <SelectValue />
                          </SelectTrigger>
                          <SelectContent>
                            {routingTargetOptions.map((opt) => (
                              <SelectItem key={opt.value} value={opt.value}>
                                {opt.label}
                              </SelectItem>
                            ))}
                          </SelectContent>
                        </Select>
                      </div>
                      <div className='flex items-end gap-2'>
                        <div className='min-w-0 flex-1 space-y-1'>
                          <Label className='text-xs'>{t('Variant tag')}</Label>
                          <Input
                            value={rule.variant}
                            onChange={(e) =>
                              setAllowlist((prev) =>
                                prev.map((item) =>
                                  item.rowId === rule.rowId
                                    ? { ...item, variant: e.target.value }
                                    : item
                                )
                              )
                            }
                            placeholder='canary'
                          />
                        </div>
                        <Button
                          type='button'
                          variant='outline'
                          size='icon'
                          aria-label={t('Remove rule')}
                          onClick={() =>
                            setAllowlist((prev) =>
                              prev.filter((item) => item.rowId !== rule.rowId)
                            )
                          }
                        >
                          <Trash2 className='size-4' aria-hidden='true' />
                        </Button>
                      </div>
                    </div>
                  ))}
                </div>
              ) : null}
            </div>

            <div className='border-border space-y-4 border-t pt-5'>
              <div className='flex items-center justify-between gap-3'>
                <div>
                  <h4 className='text-sm font-medium'>
                    {t('A/B bucketing experiment')}
                  </h4>
                  <p className='text-muted-foreground text-xs'>
                    {t(
                      'Deterministic FNV-1a consistent hashing across 10,000 basis points (0.01% resolution).'
                    )}
                  </p>
                </div>
                <Switch
                  checked={expEnabled}
                  aria-label={t('Enable A/B bucketing experiment')}
                  onCheckedChange={(checked) => {
                    setExpEnabled(checked)
                    if (checked && buckets.length === 0) {
                      setExpId(expId || 'exp_autorouter_ab')
                      setExpSalt(expSalt || generateRandomSalt())
                      setBuckets([
                        {
                          rowId: nanoid(),
                          variant: 'control',
                          strategyId: activeStrategy || strategies[0]?.id || '',
                          percent: '50',
                        },
                      ])
                    }
                  }}
                />
              </div>

              {expEnabled ? (
                <div className='space-y-4'>
                  <div className='grid gap-4 sm:grid-cols-3'>
                    <div className='space-y-1.5'>
                      <Label htmlFor='autorouter-exp-id'>
                        {t('Experiment ID')}
                      </Label>
                      <Input
                        id='autorouter-exp-id'
                        value={expId}
                        onChange={(e) => setExpId(e.target.value)}
                        placeholder='exp_2026_q4'
                      />
                    </div>
                    <div className='space-y-1.5'>
                      <Label htmlFor='autorouter-exp-salt'>
                        {t('Hash salt')}
                      </Label>
                      <div className='flex gap-1.5'>
                        <Input
                          id='autorouter-exp-salt'
                          value={expSalt}
                          onChange={(e) => setExpSalt(e.target.value)}
                          placeholder='s1'
                        />
                        <Button
                          type='button'
                          variant='outline'
                          size='icon'
                          aria-label={t('Roll random salt')}
                          onClick={() => setExpSalt(generateRandomSalt())}
                        >
                          <Dices className='size-4' aria-hidden='true' />
                        </Button>
                      </div>
                    </div>
                    <div className='space-y-1.5'>
                      <div className='flex items-center gap-1.5'>
                        <Label>{t('Stickiness unit')}</Label>
                        <LearnMore>
                          {t(
                            'Token stickiness keeps multi-turn conversations on the same strategy to preserve upstream Prompt KV-Cache; User stickiness groups all keys of a user; Token + session splits per conversation session.'
                          )}
                        </LearnMore>
                      </div>
                      <Select
                        items={unitOptions}
                        value={expUnit}
                        onValueChange={(val) =>
                          setExpUnit((val as AutoRouterBucketingUnit) ?? 'token')
                        }
                      >
                        <SelectTrigger className='w-full'>
                          <SelectValue />
                        </SelectTrigger>
                        <SelectContent>
                          {unitOptions.map((opt) => (
                            <SelectItem key={opt.value} value={opt.value}>
                              {opt.label}
                            </SelectItem>
                          ))}
                        </SelectContent>
                      </Select>
                    </div>
                  </div>

                  <div className='space-y-1.5'>
                    <div className='flex items-center justify-between text-xs'>
                      <span className='font-medium'>
                        {t('Experiment buckets')}
                      </span>
                      <span
                        className={
                          totalBps > 10000
                            ? 'text-destructive font-medium'
                            : 'text-muted-foreground'
                        }
                      >
                        {totalBps > 10000
                          ? t('Exceeds 100% ({{pct}}%)', {
                              pct: bpsToPercent(totalBps),
                            })
                          : t(
                              'Allocated {{allocated}}% · Remaining {{remaining}}% -> Active strategy ({{active}})',
                              {
                                allocated: bpsToPercent(totalBps),
                                remaining: remainingPercent,
                                active:
                                  activeStrategy === BUILTIN_STRATEGY_ID
                                    ? t('Built-in strategy')
                                    : activeStrategy || '-',
                              }
                            )}
                      </span>
                    </div>
                    <div className='bg-muted flex h-2.5 w-full overflow-hidden rounded-full'>
                      {buckets.map((b, idx) => {
                        const pct = Math.min(
                          100,
                          Math.max(0, Number(b.percent) || 0)
                        )
                        const palette = [
                          'bg-primary',
                          'bg-emerald-500',
                          'bg-amber-500',
                          'bg-violet-500',
                        ]
                        return (
                          <div
                            key={b.rowId}
                            className={palette[idx % palette.length]}
                            style={{ width: `${pct}%` }}
                          />
                        )
                      })}
                    </div>
                  </div>

                  <div className='space-y-2'>
                    {buckets.map((bucket) => (
                      <div
                        key={bucket.rowId}
                        className='grid items-end gap-3 sm:grid-cols-[1fr_1fr_10rem_auto]'
                      >
                        <div className='space-y-1'>
                          <Label className='text-xs'>{t('Variant name')}</Label>
                          <Input
                            aria-label={t('Variant name')}
                            value={bucket.variant}
                            onChange={(e) =>
                              setBuckets((prev) =>
                                prev.map((item) =>
                                  item.rowId === bucket.rowId
                                    ? { ...item, variant: e.target.value }
                                    : item
                                )
                              )
                            }
                            placeholder='treatment'
                          />
                        </div>
                        <div className='space-y-1'>
                          <Label className='text-xs'>
                            {t('Target strategy')}
                          </Label>
                          <Select
                            items={routingTargetOptions}
                            value={bucket.strategyId}
                            onValueChange={(val) =>
                              setBuckets((prev) =>
                                prev.map((item) =>
                                  item.rowId === bucket.rowId
                                    ? { ...item, strategyId: val ?? '' }
                                    : item
                                )
                              )
                            }
                          >
                            <SelectTrigger className='w-full'>
                              <SelectValue />
                            </SelectTrigger>
                            <SelectContent>
                              {routingTargetOptions.map((opt) => (
                                <SelectItem key={opt.value} value={opt.value}>
                                  {opt.label}
                                </SelectItem>
                              ))}
                            </SelectContent>
                          </Select>
                        </div>
                        <div className='space-y-1'>
                          <Label className='text-xs'>
                            {t('Traffic share (%)')}
                          </Label>
                          <Input
                            aria-label={t('Traffic share (%)')}
                            type='number'
                            min={0.01}
                            max={100}
                            step={0.01}
                            value={bucket.percent}
                            onChange={(e) =>
                              setBuckets((prev) =>
                                prev.map((item) =>
                                  item.rowId === bucket.rowId
                                    ? { ...item, percent: e.target.value }
                                    : item
                                )
                              )
                            }
                          />
                        </div>
                        <Button
                          type='button'
                          variant='outline'
                          size='icon'
                          aria-label={t('Remove bucket')}
                          onClick={() =>
                            setBuckets((prev) =>
                              prev.filter((item) => item.rowId !== bucket.rowId)
                            )
                          }
                        >
                          <Trash2 className='size-4' aria-hidden='true' />
                        </Button>
                      </div>
                    ))}
                    <Button
                      type='button'
                      variant='outline'
                      size='sm'
                      onClick={() =>
                        setBuckets((prev) => [
                          ...prev,
                          {
                            rowId: nanoid(),
                            variant: `variant_${prev.length + 1}`,
                            strategyId: strategies[0]?.id ?? '',
                            percent: '10',
                          },
                        ])
                      }
                    >
                      <Plus className='mr-1 size-3.5' aria-hidden='true' />
                      {t('Add bucket')}
                    </Button>
                  </div>
                </div>
              ) : null}
            </div>
          </>
        )}
      </div>

      <JsonTransferDialog
        open={jsonDialogOpen}
        onOpenChange={setJsonDialogOpen}
        strategies={strategies}
        trafficPolicy={initialPolicy}
      />
    </SettingsSection>
  )
}
