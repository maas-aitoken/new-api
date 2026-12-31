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
import { ChevronDown } from 'lucide-react'
import { Fragment } from 'react'
import { useTranslation } from 'react-i18next'

import { Button } from '@/components/ui/button'
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuGroup,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'

import {
  CHANNEL_ERROR_ALERT_RULE_PRESET_GROUPS,
  type ChannelErrorAlertRulePreset,
} from './channel-error-alert-rule-presets'

type ChannelErrorAlertRulePresetMenuProps = {
  disabled: boolean
  onSelect: (preset: ChannelErrorAlertRulePreset) => void
}

export function ChannelErrorAlertRulePresetMenu(
  props: ChannelErrorAlertRulePresetMenuProps
) {
  const { t } = useTranslation()

  return (
    <DropdownMenu>
      <DropdownMenuTrigger
        render={
          <Button
            type='button'
            variant='outline'
            size='sm'
            disabled={props.disabled}
          />
        }
      >
        {t('Add from preset')}
        <ChevronDown data-icon='inline-end' aria-hidden='true' />
      </DropdownMenuTrigger>
      <DropdownMenuContent align='end' className='w-80'>
        {CHANNEL_ERROR_ALERT_RULE_PRESET_GROUPS.map((group, groupIndex) => (
          <Fragment key={group.upstream}>
            {groupIndex > 0 && <DropdownMenuSeparator />}
            <DropdownMenuGroup>
              <DropdownMenuLabel>{group.upstream}</DropdownMenuLabel>
              {group.presets.map((preset) => (
                <DropdownMenuItem
                  key={preset.name}
                  onClick={() => props.onSelect(preset)}
                >
                  <div className='flex min-w-0 flex-col'>
                    <span>{t(preset.title)}</span>
                    <span className='text-muted-foreground truncate text-xs'>
                      {preset.status_codes} · {preset.keywords.join(' | ')}
                    </span>
                  </div>
                </DropdownMenuItem>
              ))}
            </DropdownMenuGroup>
          </Fragment>
        ))}
      </DropdownMenuContent>
    </DropdownMenu>
  )
}
