import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { render, screen, waitFor, cleanup } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, expect, it, vi } from 'vitest'

import * as session from '@/lib/auth-session'
import { api } from '@/lib/http-client'
import { useAuthStore } from '@/stores/auth-store'

import { channelsQueryKeys } from '../../lib/channel-actions'
import { ChannelSync } from '../channel-sync'

vi.mock('react-i18next', () => ({
  useTranslation: () => ({ t: (s: string) => s }),
}))
const initial = useAuthStore.getState()
afterEach(() => {
  cleanup()
  useAuthStore.setState(initial)
  vi.restoreAllMocks()
})

function mount(role: number) {
  useAuthStore.setState({
    auth: {
      ...initial.auth,
      user: { role } as NonNullable<typeof initial.auth.user>,
    },
  })
  const client = new QueryClient()
  const refresh = vi.spyOn(client, 'invalidateQueries')
  render(
    <QueryClientProvider client={client}>
      <ChannelSync />
    </QueryClientProvider>
  )
  return refresh
}

it('hides both operations without channel privileges', () => {
  mount(1)
  expect(screen.queryAllByRole('button')).toHaveLength(0)
})
it('disables both buttons until a confirmed completion and refreshes the list once', async () => {
  const user = userEvent.setup()
  let resolve!: (response: {
    status: number
    data: { success: boolean }
  }) => void
  const pending = new Promise<{
    status: number
    data: { success: boolean }
  }>((done) => {
    resolve = done
  })
  const post = vi.spyOn(api, 'post').mockReturnValue(pending)
  const refresh = mount(100)
  await user.click(screen.getByRole('button', { name: /OpenRouter/ }))
  const other = screen.getByRole('button', { name: /Cerebras/ })
  expect(other).toBeDisabled()
  expect(screen.getByRole('button', { name: /Syncing/ })).toBeDisabled()
  await user.click(other)
  expect(post).toHaveBeenCalledTimes(1)
  expect(post).toHaveBeenCalledWith(
    '/_verse/channel-sync/1',
    '',
    expect.objectContaining({ singleUseAuthorization: true })
  )
  expect(refresh).not.toHaveBeenCalled()
  resolve({ status: 200, data: { success: true } })
  await waitFor(() => expect(other).toBeEnabled())
  expect(refresh).toHaveBeenCalledWith({ queryKey: channelsQueryKeys.lists() })
  expect(refresh).toHaveBeenCalledTimes(1)
})
it('does not repeat or refresh an unconfirmed job', async () => {
  const post = vi
    .spyOn(api, 'post')
    .mockResolvedValue({ status: 200, data: { success: false } })
  const refresh = mount(100)
  const button = screen.getByRole('button', { name: /Cerebras/ })
  await userEvent.click(button)
  await waitFor(() => expect(button).toBeEnabled())
  expect(post).toHaveBeenCalledTimes(1)
  expect(refresh).not.toHaveBeenCalled()
})

it.each([401, 403, 409, 429, 502, 503, 504])(
  'sends one empty authenticated request without replay on HTTP %i',
  async (status) => {
    const auth = vi
      .spyOn(session, 'getFreshAuthHeaders')
      .mockResolvedValue({ Authorization: 'Bearer fresh' })
    const repeat = vi.spyOn(session, 'refreshAuthentication')
    const previous = api.defaults.adapter
    const send = vi.fn(async (config) => {
      throw { config, response: { status } }
    })
    api.defaults.adapter = send
    try {
      const refresh = mount(100)
      const btn = screen.getByRole('button', { name: /OpenRouter/ })
      await userEvent.click(btn)
      await waitFor(() => expect(btn).toBeEnabled())
      expect(auth).toHaveBeenCalledOnce()
      expect(send).toHaveBeenCalledOnce()
      const [config] = send.mock.calls[0]
      expect(config.headers.get('Authorization')).toBe('Bearer fresh')
      expect(config.headers.get('X-Verse-Sync')).toBe('1')
      expect(config.data).toBe('')
      expect(repeat).not.toHaveBeenCalled()
      expect(refresh).not.toHaveBeenCalled()
    } finally {
      api.defaults.adapter = previous
    }
  }
)
it('does not send if acquiring a fresh session fails', async () => {
  vi.spyOn(session, 'getFreshAuthHeaders').mockRejectedValue(
    new Error('expired')
  )
  const previous = api.defaults.adapter
  const send = vi.fn()
  api.defaults.adapter = send
  try {
    const refresh = mount(100)
    const button = screen.getByRole('button', { name: /Cerebras/ })
    await userEvent.click(button)
    await waitFor(() => expect(button).toBeEnabled())
    expect(send).not.toHaveBeenCalled()
    expect(refresh).not.toHaveBeenCalled()
  } finally {
    api.defaults.adapter = previous
  }
})
