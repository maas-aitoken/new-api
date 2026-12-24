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
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { useForm } from 'react-hook-form'
import { beforeEach, describe, expect, test } from 'vitest'

import { Form } from '@/components/ui/form'

import { getApiKeyFormDefaultValues } from '../../lib/api-key-form'
import { ApiKeyAutoPreferenceSection } from '../api-key-auto-preference-section'

const { createInstance } = await import('i18next')
const { I18nextProvider, initReactI18next } = await import('react-i18next')

const i18n = createInstance()
await i18n.use(initReactI18next).init({
  lng: 'en',
  resources: { en: { translation: {} } },
})

const FEEDBACK_SWITCH = { name: 'Allow routing feedback' } as const

let submittedValues: Record<string, unknown> | null = null

function PreferenceSectionHarness(props: { autoFeedbackEnabled: boolean }) {
  const form = useForm({
    defaultValues: {
      ...getApiKeyFormDefaultValues(false),
      auto_feedback_enabled: props.autoFeedbackEnabled,
    },
  })
  const recordSubmit = form.handleSubmit((values) => {
    submittedValues = values
  })

  return (
    <I18nextProvider i18n={i18n}>
      {/* The section reads the form through context, as it does inside the drawer. */}
      <Form {...form}>
        <ApiKeyAutoPreferenceSection form={form} />
        <button type='button' onClick={recordSubmit}>
          submit
        </button>
      </Form>
    </I18nextProvider>
  )
}

describe('ApiKeyAutoPreferenceSection routing feedback switch', () => {
  beforeEach(() => {
    submittedValues = null
  })

  test('shows the setting stored on the key when the section opens', () => {
    render(<PreferenceSectionHarness autoFeedbackEnabled={false} />)

    expect(screen.getByRole('switch', FEEDBACK_SWITCH)).not.toBeChecked()
  })

  test('turning the switch off submits a key without feedback links', async () => {
    const user = userEvent.setup()
    render(<PreferenceSectionHarness autoFeedbackEnabled />)
    expect(screen.getByRole('switch', FEEDBACK_SWITCH)).toBeChecked()

    await user.click(screen.getByRole('switch', FEEDBACK_SWITCH))
    await user.click(screen.getByRole('button', { name: 'submit' }))

    await waitFor(() => {
      expect(submittedValues?.auto_feedback_enabled).toBe(false)
    })
  })
})
