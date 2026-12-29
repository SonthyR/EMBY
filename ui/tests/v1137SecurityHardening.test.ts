import { flushPromises, mount } from '@vue/test-utils'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import AuthView from '@/views/AuthView.vue'
import AccountView from '@/views/AccountView.vue'
import { session } from '@/stores/session'

const pushMock = vi.fn()
vi.mock('vue-router', () => ({
  useRouter: () => ({ push: pushMock }),
}))

describe('v1.13.7 security hardening UI', () => {
  beforeEach(() => {
    pushMock.mockReset()
    session.phase = 'login'
    session.role = 'admin'
    session.username = ''
  })

  afterEach(() => {
    vi.restoreAllMocks()
  })

  it('AuthView handles two-step 2FA login and recovery code toggle', async () => {
    const fetchMock = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = typeof input === 'string' ? input : input.toString()
      if (url === '/api/me/login') {
        return new Response(JSON.stringify({ error: 'not found' }), { status: 404, headers: { 'Content-Type': 'application/json' } })
      }
      if (url === '/api/auth/login') {
        return new Response(JSON.stringify({ mfa_required: true, mfa_token: 'tok-mfa-1', username: 'admin' }), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
      }
      if (url === '/api/auth/login/2fa') {
        const body = JSON.parse(String(init?.body || '{}'))
        expect(body.mfa_token).toBe('tok-mfa-1')
        expect(body.recovery_code).toBe('ABCD-EFGH')
        return new Response(JSON.stringify({ username: 'admin', used_recovery_code: true, recovery_codes_remaining: 7 }), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
      }
      return new Response('{}', { status: 200, headers: { 'Content-Type': 'application/json' } })
    })

    const wrapper = mount(AuthView)
    await wrapper.get('#auth-user').setValue('admin')
    await wrapper.get('#auth-pass').setValue('StrongPass123!')
    await wrapper.get('form').trigger('submit')
    await flushPromises()

    expect(wrapper.text()).toContain('两步验证')
    expect(wrapper.find('#auth-totp').exists()).toBe(true)

    // Switch to recovery code mode
    const toggleBtn = wrapper.findAll('button').find(b => b.text().includes('改用一次性恢复码'))
    expect(toggleBtn).toBeTruthy()
    await toggleBtn!.trigger('click')
    expect(wrapper.find('#auth-recovery').exists()).toBe(true)

    await wrapper.get('#auth-recovery').setValue('ABCD-EFGH')
    await wrapper.get('form').trigger('submit')
    await flushPromises()

    expect(session.phase).toBe('ready')
    expect(session.role).toBe('admin')
    expect(session.username).toBe('admin')
    expect(fetchMock).toHaveBeenCalledTimes(3)
  })

  it('AccountView renders 2FA status, Telegram security switches, and audit logs', async () => {
    vi.spyOn(globalThis, 'fetch').mockImplementation(async input => {
      const url = typeof input === 'string' ? input : input.toString()
      if (url === '/api/account') {
        return new Response(JSON.stringify({ username: 'admin', created_at: '2026-12-01T00:00:00Z' }), { status: 200 })
      }
      if (url === '/api/share-users/admin-owner') {
        return new Response(JSON.stringify({ configured: false, user: null }), { status: 200 })
      }
      if (url === '/api/account/totp') {
        return new Response(JSON.stringify({ enabled: true, enabled_at: '2026-12-29T10:00:00Z', recovery_codes_remaining: 6 }), { status: 200 })
      }
      if (url === '/api/security/settings') {
        return new Response(
          JSON.stringify({ tg_notify_login: true, tg_notify_login_failed: true, tg_notify_sensitive: true, telegram_configured: true }),
          { status: 200 },
        )
      }
      if (url.startsWith('/api/security/audit-logs')) {
        return new Response(
          JSON.stringify({
            total: 1,
            limit: 15,
            offset: 0,
            items: [
              {
                id: 1,
                actor: 'admin',
                action: 'admin_totp_enabled',
                category: 'security',
                target: 'admin',
                detail: '管理员已开启 TOTP 两步验证',
                status: 'success',
                client_ip: '203.0.113.10',
                client_region: '广东·电信',
                user_agent: 'Vitest',
                created_at_ms: 1798500000000,
              },
            ],
          }),
          { status: 200 },
        )
      }
      return new Response('{}', { status: 200 })
    })

    const wrapper = mount(AccountView, {
      global: {
        stubs: {
          'router-link': { template: '<a><slot /></a>' },
        },
      },
    })
    await flushPromises()

    expect(wrapper.text()).toContain('两步验证（TOTP 2FA）')
    expect(wrapper.text()).toContain('已开启')
    expect(wrapper.text()).toContain('剩余恢复码 6 个')
    expect(wrapper.text()).toContain('TG 已连接')
    expect(wrapper.text()).toContain('管理安全审计日志')
    expect(wrapper.text()).toContain('开启两步验证 (2FA)')
    expect(wrapper.text()).toContain('203.0.113.10')
  })
})
