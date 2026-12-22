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
import { createFileRoute, useNavigate, useSearch } from '@tanstack/react-router'
import { useEffect, useRef } from 'react'

import { OAuthCallbackScreen } from '@/features/auth/components/oauth-callback-screen'
import { resolveAuthentication } from '@/lib/auth-session'

export const Route = createFileRoute('/(auth)/sso-callback')({
  validateSearch: (search: Record<string, unknown>) => ({
    access_token: (search.access_token as string) ?? '',
    redirect: (search.redirect as string) ?? '/model-square',
  }),
  component: SsoCallback,
})

function SsoCallback() {
  const { redirect } = useSearch({ from: '/(auth)/sso-callback' })
  const navigate = useNavigate()
  const handled = useRef(false)

  useEffect(() => {
    if (handled.current) return
    handled.current = true

    resolveAuthentication()
      .then(() => {
        navigate({ to: redirect || '/model-square', replace: true })
      })
      .catch(() => {
        navigate({ to: '/sign-in', replace: true })
      })
  }, [navigate, redirect])

  return <OAuthCallbackScreen provider='sso' mode='login' />
}
