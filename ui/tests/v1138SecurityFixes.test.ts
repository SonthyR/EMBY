import { flushPromises, mount } from '@vue/test-utils'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import AccountView from '@/views/AccountView.vue'
import UiDialog from '@/components/ui/UiDialog.vue'
import { session } from '@/stores/session'

vi.mock('vue-router', () => ({
  useRouter: () => ({ push: vi.fn() }),
}))

describe('v1.13.8 security & modal fixes', () => {
  beforeEach(() => {
    session.phase = 'ready'
    session.role = 'admin'
    session.mode = 'single_admin'
    session.username = 'admin'
    document.body.style.overflow = ''
  })

  afterEach(() => {
    vi.restoreAllMocks()
    document.body.style.overflow = ''
  })

  it('AccountView shows Go-only notice on cf-master mode without rendering broken 2FA controls', async () => {
    session.mode = 'cf-master'
    vi.spyOn(globalThis, 'fetch').mockImplementation(async input => {
      const url = typeof input === 'string' ? input : input.toString()
      if (url === '/api/account') return new Response(JSON.stringify({ username: 'admin' }), { status: 200 })
      if (url === '/api/share-users/admin-owner') return new Response(JSON.stringify({ configured: false, user: null }), { status: 200 })
      return new Response('{}', { status: 404 })
    })
    const wrapper = mount(AccountView, { global: { stubs: { 'router-link': { template: '<a><slot /></a>' } } } })
    await flushPromises()
    expect(wrapper.text()).toContain('仅 Go 主控')
    expect(wrapper.text()).not.toContain('开启两步验证')
  })

  it('AccountView sends updated value via UiSwitch update:modelValue', async () => {
    const putBodies: Array<Record<string, unknown>> = []
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = typeof input === 'string' ? input : input.toString()
      if (url === '/api/account') return new Response(JSON.stringify({ username: 'admin' }), { status: 200 })
      if (url === '/api/share-users/admin-owner') return new Response(JSON.stringify({ configured: false, user: null }), { status: 200 })
      if (url === '/api/account/totp') return new Response(JSON.stringify({ enabled: false, enabled_at: '', recovery_codes_remaining: 0 }), { status: 200 })
      if (url === '/api/security/settings' && (!init?.method || init.method === 'GET')) {
        return new Response(
          JSON.stringify({ tg_notify_login: true, tg_notify_login_failed: true, tg_notify_sensitive: true, telegram_configured: true }),
          { status: 200 },
        )
      }
      if (url === '/api/security/settings' && init?.method === 'PUT') {
        const body = JSON.parse(String(init.body || '{}'))
        putBodies.push(body)
        return new Response(JSON.stringify({ ...body, telegram_configured: true }), { status: 200 })
      }
      if (url.startsWith('/api/security/audit-logs')) {
        return new Response(JSON.stringify({ items: [], total: 0, limit: 15, offset: 0 }), { status: 200 })
      }
      return new Response('{}', { status: 200 })
    })

    const wrapper = mount(AccountView, { global: { stubs: { 'router-link': { template: '<a><slot /></a>' } } } })
    await flushPromises()
    const switches = wrapper.findAll('input[role="switch"]')
    expect(switches.length).toBe(3)
    await switches[0].setValue(false)
    await flushPromises()
    expect(putBodies.length).toBe(1)
    expect(putBodies[0].tg_notify_login).toBe(false)
  })

  it('Nested UiDialog Escape closes only the topmost dialog and keeps body overflow locked', async () => {
    const outer = mount(UiDialog, { props: { open: true, title: 'Outer' } })
    const inner = mount(UiDialog, { props: { open: true, title: 'Inner' } })
    await flushPromises()
    expect(document.body.style.overflow).toBe('hidden')

    document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }))
    await flushPromises()
    expect(inner.emitted('close')?.length).toBe(1)
    expect(outer.emitted('close')).toBeUndefined()

    await inner.setProps({ open: false })
    await flushPromises()
    expect(document.body.style.overflow).toBe('hidden')

    await outer.setProps({ open: false })
    await flushPromises()
    expect(document.body.style.overflow).toBe('')
    outer.unmount()
    inner.unmount()
  })
})
