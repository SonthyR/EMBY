import { describe, it, expect, vi, beforeEach } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import SiteDetail from '@/components/sites/SiteDetail.vue'
import SiteEditor from '@/components/sites/SiteEditor.vue'
import { keepAliveApi, sitesApi } from '@/api'

describe('v1.12.3 SiteDetail keepalive client selector & SiteEditor home metadata cache', () => {
  beforeEach(() => {
    vi.restoreAllMocks()
  })

  it('saves selected keepalive client profile and displays resolved identity', async () => {
    vi.spyOn(keepAliveApi, 'get').mockResolvedValue({
      site_id: 12,
      site_name: 'ChilledMelon',
      site_enabled: true,
      enabled: true,
      mode: 'stream',
      interval_days: 7,
      play_minutes: 10,
      max_rate_kbps: 512,
      client_profile: 'auto',
      resolved_client: 'Hills Windows / DESKTOP-TEST（自动复用最近登录）',
      next_run_at: '',
      last_run_at: '',
      last_status: 'ok',
      last_message: '',
      running: false,
      eligible_accounts: 1,
      accounts: [],
    })
    const updateSpy = vi.spyOn(keepAliveApi, 'update').mockImplementation(async (_id, payload) => ({
      site_id: 12,
      site_name: 'ChilledMelon',
      site_enabled: true,
      enabled: !!payload.enabled,
      mode: String(payload.mode || 'stream'),
      interval_days: Number(payload.interval_days || 7),
      play_minutes: Number(payload.play_minutes || 10),
      max_rate_kbps: Number(payload.max_rate_kbps || 512),
      client_profile: payload.client_profile || 'auto',
      resolved_client: 'Hills / Windows',
      next_run_at: '',
      last_run_at: '',
      last_status: 'ok',
      last_message: '',
      running: false,
      eligible_accounts: 1,
      accounts: [],
    }))

    const wrapper = mount(SiteDetail, {
      props: {
        open: true,
        site: {
          id: 12,
          name: 'ChilledMelon',
          enabled: true,
          running: true,
          target_url: 'https://us.chilledmelon.com/',
          ingress_mode: 'path',
          listen_port: 0,
          public_host: '',
          path_prefix: '/chilledmelon',
          home_metadata_cache_sec: 180,
          ua_mode: 'passthrough',
        },
        address: 'https://emby.example.com/chilledmelon',
      },
      global: {
        stubs: {
          teleport: true,
        },
      },
    })

    await flushPromises()
    expect(wrapper.text()).toContain('Hills Windows / DESKTOP-TEST（自动复用最近登录）')
    expect(wrapper.text()).toContain('180 秒内存短缓存')

    const selects = wrapper.findAll('select')
    expect(selects.length).toBeGreaterThanOrEqual(2)
    await selects[1].setValue('hills')
    const saveBtn = wrapper.findAll('button').find(b => b.text().includes('保存保活设置'))
    expect(saveBtn).toBeTruthy()
    await saveBtn!.trigger('click')
    await flushPromises()

    expect(updateSpy).toHaveBeenCalledTimes(1)
    expect(updateSpy.mock.calls[0][1].client_profile).toBe('hills')
  })

  it('submits home_metadata_cache_sec from SiteEditor advanced cache settings', async () => {
    vi.spyOn(sitesApi, 'accounts').mockResolvedValue([])
    vi.spyOn(sitesApi, 'iconMeta').mockResolvedValue({ source: 'default', hasIcon: false })
    vi.spyOn(sitesApi, 'dynamicProfiles').mockResolvedValue({ available: true } as any)
    const updateSpy = vi.spyOn(sitesApi, 'update').mockResolvedValue({} as any)

    const wrapper = mount(SiteEditor, {
      props: {
        open: false,
        site: {
          id: 11,
          name: 'Roseveil',
          enabled: true,
          target_url: 'https://cfroseveilemby.xiaov8.com/',
          ingress_mode: 'path',
          listen_port: 0,
          public_host: '',
          path_prefix: '/roseveil',
          main_video_stream_mode: 'direct',
          home_metadata_cache_sec: 180,
        },
        capabilities: { route_domain: '', host_only_available: false, domain_prefix_available: false },
      },
      global: {
        stubs: {
          teleport: true,
        },
      },
    })

    await wrapper.setProps({ open: true })
    await flushPromises()

    const saveBtn = wrapper.findAll('button').find(b => b.text().trim() === '保存')
    expect(saveBtn).toBeTruthy()
    await saveBtn!.trigger('click')
    await flushPromises()

    expect(updateSpy).toHaveBeenCalledTimes(1)
    expect(updateSpy.mock.calls[0][1].home_metadata_cache_sec).toBe(180)
  })
})
