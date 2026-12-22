import { useQueryClient } from '@tanstack/react-query'
import { isAxiosError } from 'axios'
import { useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'

import { Button } from '@/components/ui/button'
import {
  ADMIN_PERMISSION_ACTIONS as actions,
  ADMIN_PERMISSION_RESOURCES as resources,
  hasPermission,
} from '@/lib/admin-permissions'
import { api } from '@/lib/http-client'
import { useAuthStore } from '@/stores/auth-store'

import { channelsQueryKeys } from '../lib/channel-actions'

const providers = ['OpenRouter', 'Cerebras'] as const

export function ChannelSync() {
  const { t } = useTranslation()
  const client = useQueryClient()
  const user = useAuthStore((s) => s.auth.user)
  const busy = useRef(false)
  const [pending, setPending] = useState<number>()
  if (
    !user ||
    ![actions.READ, actions.OPERATE, actions.WRITE].every((action) =>
      hasPermission(user, resources.CHANNEL, action)
    )
  ) {
    return null
  }

  async function sync(id: number): Promise<void> {
    if (busy.current) return
    busy.current = true
    setPending(id)
    try {
      const response = await api.post<{ success: boolean }>(
        `/_verse/channel-sync/${id}`,
        '',
        {
          headers: { 'Content-Type': 'application/json', 'X-Verse-Sync': '1' },
          // Axios would otherwise encode the empty string as two JSON quotes.
          transformRequest: () => '',
          singleUseAuthorization: true,
          skipErrorHandler: true,
          timeout: 210000,
        }
      )
      if (response.status !== 200 || response.data?.success !== true) {
        toast.error(t('Operation failed'))
        return
      }
      toast.success(t('Operation successful'))
      await client.invalidateQueries({ queryKey: channelsQueryKeys.lists() })
    } catch (error) {
      const status = isAxiosError(error) ? error.response?.status : undefined
      if (status === 403 || status === 401) {
        toast.error(t('No permission to perform this action'))
      } else if (
        status === 504 ||
        (isAxiosError(error) && error.code === 'ECONNABORTED')
      ) {
        toast.error(t('Task timed out'))
      } else if (
        status === 503 ||
        !status ||
        (status === 502 &&
          isAxiosError(error) &&
          error.response?.data?.success !== false)
      ) {
        toast.error(t('Network connection failed or server not responding'))
      } else if (status === 409 || status === 429) {
        toast.error(t('Please wait a moment before trying again.'))
      } else toast.error(t('Operation failed'))
    } finally {
      busy.current = false
      setPending(undefined)
    }
  }

  return (
    <>
      {providers.map((provider, i) => (
        <Button
          key={provider}
          type='button'
          variant='outline'
          size='sm'
          disabled={pending !== undefined}
          aria-busy={pending === i + 1}
          onClick={() => void sync(i + 1)}
        >
          {provider} · {pending === i + 1 ? t('Syncing...') : t('Sync Now')}
        </Button>
      ))}
    </>
  )
}
