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

import { Dialog } from '@/components/dialog'
import { Button } from '@/components/ui/button'
import { Checkbox } from '@/components/ui/checkbox'
import { Input } from '@/components/ui/input'
import { Skeleton } from '@/components/ui/skeleton'
import { getChannels } from '@/features/channels/api'
import { CHANNEL_TYPES } from '@/features/channels/constants'
import { requireServerSuccess } from '@/lib/server-error-message'

const CHANNEL_PAGE_SIZE = 100
const MAX_CHANNEL_PAGES = 50

type ChannelSummary = { id: number; name: string; type: number }

type VendorGroup = { type: number; label: string; channels: ChannelSummary[] }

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
      channels.push({ id: item.id, name: item.name, type: item.type })
    }
    const total = response.data?.total ?? 0
    if (items.length < CHANNEL_PAGE_SIZE || channels.length >= total) break
  }
  return channels
}

function groupChannelsByVendor(channels: ChannelSummary[]): VendorGroup[] {
  const groups = new Map<number, VendorGroup>()
  for (const channel of channels) {
    let group = groups.get(channel.type)
    if (!group) {
      const label =
        CHANNEL_TYPES[channel.type as keyof typeof CHANNEL_TYPES] ??
        `Type ${channel.type}`
      group = { type: channel.type, label, channels: [] }
      groups.set(channel.type, group)
    }
    group.channels.push(channel)
  }
  return [...groups.values()].sort((left, right) =>
    left.label.localeCompare(right.label)
  )
}

// Mount this dialog only while it is open so the draft starts from the
// rule's current selection every time.
type ChannelErrorAlertRuleChannelsDialogProps = {
  open: boolean
  onOpenChange: (open: boolean) => void
  ruleName: string
  selected: number[]
  onConfirm: (channelIds: number[]) => void
}

export function ChannelErrorAlertRuleChannelsDialog(
  props: ChannelErrorAlertRuleChannelsDialogProps
) {
  const { t } = useTranslation()
  const channelsQuery = useQuery({
    queryKey: ['system-settings', 'channel-error-alert-rules', 'channels'],
    queryFn: fetchAllChannelSummaries,
    staleTime: 60_000,
  })
  const [draft, setDraft] = useState<Set<number>>(() => new Set(props.selected))
  const [search, setSearch] = useState('')

  const groups = useMemo(() => {
    const keyword = search.trim().toLowerCase()
    const channels = (channelsQuery.data ?? []).filter(
      (channel) =>
        keyword === '' ||
        channel.name.toLowerCase().includes(keyword) ||
        String(channel.id) === keyword
    )
    return groupChannelsByVendor(channels)
  }, [channelsQuery.data, search])

  const toggleChannels = (ids: number[], checked: boolean) => {
    setDraft((current) => {
      const next = new Set(current)
      for (const id of ids) {
        if (checked) next.add(id)
        else next.delete(id)
      }
      return next
    })
  }

  const confirm = () => {
    props.onConfirm([...draft].sort((left, right) => left - right))
    props.onOpenChange(false)
  }

  let content
  if (channelsQuery.isLoading) {
    content = (
      <div className='space-y-2'>
        {['first', 'second', 'third'].map((key) => (
          <Skeleton key={key} className='h-10 w-full' />
        ))}
      </div>
    )
  } else if (channelsQuery.isError) {
    content = (
      <p className='text-destructive text-sm'>{t('Failed to load channels')}</p>
    )
  } else if (groups.length === 0) {
    content = (
      <p className='text-muted-foreground text-sm'>
        {t('No matching channels')}
      </p>
    )
  } else {
    content = (
      <div className='space-y-3'>
        {groups.map((group) => {
          const ids = group.channels.map((channel) => channel.id)
          const selectedCount = ids.filter((id) => draft.has(id)).length
          return (
            <fieldset key={group.type} className='rounded-md border p-3'>
              <legend className='flex items-center gap-2 px-1'>
                <label className='flex items-center gap-2 text-sm font-medium'>
                  <Checkbox
                    checked={selectedCount === ids.length}
                    indeterminate={
                      selectedCount > 0 && selectedCount < ids.length
                    }
                    onCheckedChange={(value) => toggleChannels(ids, !!value)}
                  />
                  {group.label}
                </label>
                <span className='text-muted-foreground text-xs'>
                  {selectedCount}/{ids.length}
                </span>
              </legend>
              <div className='grid gap-2 sm:grid-cols-2'>
                {group.channels.map((channel) => (
                  <label
                    key={channel.id}
                    className='flex min-w-0 items-center gap-2 text-sm'
                  >
                    <Checkbox
                      checked={draft.has(channel.id)}
                      onCheckedChange={(value) =>
                        toggleChannels([channel.id], !!value)
                      }
                    />
                    <span className='truncate' title={channel.name}>
                      #{channel.id} {channel.name}
                    </span>
                  </label>
                ))}
              </div>
            </fieldset>
          )
        })}
      </div>
    )
  }

  return (
    <Dialog
      open={props.open}
      onOpenChange={props.onOpenChange}
      title={t('Channels for rule {{name}}', { name: props.ruleName })}
      description={t(
        'Select whole vendors or single channels. Leave empty to monitor all channels.'
      )}
      contentClassName='sm:max-w-2xl'
      bodyClassName='space-y-3'
      footer={
        <>
          <Button
            type='button'
            variant='outline'
            onClick={() => setDraft(new Set())}
          >
            {t('Clear')}
          </Button>
          <Button type='button' onClick={confirm}>
            {t('Confirm ({{count}})', { count: draft.size })}
          </Button>
        </>
      }
    >
      <Input
        value={search}
        onChange={(event) => setSearch(event.target.value)}
        placeholder={t('Search channel name or ID')}
        aria-label={t('Search channel name or ID')}
      />
      <div className='max-h-[55vh] overflow-y-auto pr-1'>{content}</div>
    </Dialog>
  )
}
