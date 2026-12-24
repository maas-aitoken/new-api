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
import { useQuery } from '@tanstack/react-query'
import { useMemo, useState } from 'react'
import { useTranslation } from 'react-i18next'

import { MultiSelect, type Option } from '@/components/multi-select'
import {
  Select,
  SelectContent,
  SelectGroup,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select'
import { getChannels } from '@/features/channels/api'
import { requireServerSuccess } from '@/lib/server-error-message'

import {
  parseChannelErrorAlertRules,
  setChannelErrorAlertRuleChannelIds,
} from './channel-error-alert-rules'

const CHANNEL_PAGE_SIZE = 100
const MAX_CHANNEL_PAGES = 50

type ChannelSummary = { id: number; name: string }

async function fetchAllChannelSummaries(): Promise<ChannelSummary[]> {
  const channels: ChannelSummary[] = []
  for (let page = 1; page <= MAX_CHANNEL_PAGES; page++) {
    const response = requireServerSuccess(
      await getChannels({
        p: page,
        page_size: CHANNEL_PAGE_SIZE,
        id_sort: true,
      })
    )
    const items = response.data?.items ?? []
    for (const item of items) {
      channels.push({ id: item.id, name: item.name })
    }
    const total = response.data?.total ?? 0
    if (items.length < CHANNEL_PAGE_SIZE || channels.length >= total) break
  }
  return channels
}

type ChannelErrorAlertRuleChannelPickerProps = {
  value: string
  onChange: (value: string) => void
  disabled?: boolean
}

export function ChannelErrorAlertRuleChannelPicker(
  props: ChannelErrorAlertRuleChannelPickerProps
) {
  const { t } = useTranslation()
  const [selectedRuleName, setSelectedRuleName] = useState('')
  const parsed = useMemo(
    () => parseChannelErrorAlertRules(props.value),
    [props.value]
  )
  const rules = parsed.ok ? parsed.rules : []
  const activeRule =
    rules.find((rule) => rule.name === selectedRuleName) ?? rules[0]

  const channelsQuery = useQuery({
    queryKey: ['system-settings', 'channel-error-alert-rules', 'channels'],
    queryFn: fetchAllChannelSummaries,
    enabled: !props.disabled && rules.length > 0,
    staleTime: 60_000,
  })

  const options = useMemo<Option[]>(() => {
    const known = new Map<number, string>()
    for (const channel of channelsQuery.data ?? []) {
      known.set(channel.id, channel.name)
    }
    for (const id of activeRule?.channel_ids ?? []) {
      if (!known.has(id)) known.set(id, '')
    }
    return [...known.entries()].map(([id, name]) => ({
      value: String(id),
      label: name ? `#${id} ${name}` : `#${id}`,
    }))
  }, [channelsQuery.data, activeRule])

  if (!parsed.ok || rules.length === 0 || !activeRule) {
    return (
      <p className='text-muted-foreground text-xs'>
        {t('Add a valid rule to the JSON above to pick its channels.')}
      </p>
    )
  }

  const handleChannelsChange = (values: string[]) => {
    const next = setChannelErrorAlertRuleChannelIds(
      props.value,
      activeRule.name,
      values.map(Number)
    )
    if (next !== null) props.onChange(next)
  }

  return (
    <div className='grid gap-3 sm:grid-cols-[minmax(0,14rem)_minmax(0,1fr)]'>
      <Select
        items={rules.map((rule) => ({ value: rule.name, label: rule.name }))}
        value={activeRule.name}
        onValueChange={(value) => value !== null && setSelectedRuleName(value)}
        disabled={props.disabled}
      >
        <SelectTrigger aria-label={t('Alert rule')}>
          <SelectValue />
        </SelectTrigger>
        <SelectContent alignItemWithTrigger={false}>
          <SelectGroup>
            {rules.map((rule) => (
              <SelectItem key={rule.name} value={rule.name}>
                {rule.name}
              </SelectItem>
            ))}
          </SelectGroup>
        </SelectContent>
      </Select>
      <MultiSelect
        options={options}
        selected={activeRule.channel_ids.map(String)}
        onChange={handleChannelsChange}
        placeholder={t('All channels')}
        disabled={props.disabled}
        maxVisibleChips={8}
      />
    </div>
  )
}
