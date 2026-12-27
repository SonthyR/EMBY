import { describe, expect, it, vi, beforeEach, afterEach } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import SiteDetail from '../src/components/sites/SiteDetail.vue'
import MyAccountView from '../src/views/MyAccountView.vue'
import { keepAliveApi, meApi, type Site, type SiteKeepAliveStatus, type WatchHistoryResponse } from '../src/api'

vi.mock('../src/api', async importOriginal => {
  const actual = await importOriginal<typeof import('../src/api')>()
  return {
    ...actual,
    keepAliveApi: {
      ...actual.keepAliveApi,
      get: vi.fn(),
      update: vi.fn(),
      run: vi.fn(),
      stop: vi.fn(),
    },
    meApi: {
      ...actual.meApi,
      get: vi.fn(),
      history: vi.fn(),
    },
  }
})

function makeSite(id: number, name: string): Site {
  return {
    id,
    name,
    enabled: true,
    running: true,
    target_url: `https://emby-${id}.example.com`,
    ingress_mode: 'path',
    listen_port: 0,
    public_host: '',
    path_prefix: `/s${id}`,
  }
}

function makeKeepAlive(siteId: number, running: boolean): SiteKeepAliveStatus {
  return {
    site_id: siteId,
    site_name: `Site ${siteId}`,
    site_enabled: true,
    enabled: true,
    mode: 'stream',
    interval_days: 7,
    play_minutes: 10,
    max_rate_kbps: 512,
    next_run_at: '',
    last_run_at: '',
    last_status: running ? '' : 'ok',
    last_message: `msg-from-${siteId}`,
    running,
    eligible_accounts: 1,
    accounts: [],
  }
}

describe('v1.13.2 Vue async race & timer guards', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    vi.useFakeTimers()
  })
  afterEach(() => {
    vi.useRealTimers()
  })

  it('SiteDetail ignores stale keepAliveApi.get after drawer closes and does not leak poll timer', async () => {
    let resolveSlow!: (v: SiteKeepAliveStatus) => void
    vi.mocked(keepAliveApi.get).mockImplementation(
      () => new Promise<SiteKeepAliveStatus>(resolve => { resolveSlow = resolve }),
    )

    const wrapper = mount(SiteDetail, {
      props: { open: true, site: makeSite(1, 'Alpha'), address: 'https://emby.example/s1' },
      global: { stubs: { UiDrawer: { template: '<div><slot name="title" /><slot /></div>' } } },
    })

    // Close drawer while keepAliveApi.get(1) is still in flight
    await wrapper.setProps({ open: false })
    resolveSlow(makeKeepAlive(1, true))
    await flushPromises()

    // Advance past 5s polling interval — must NOT issue any further keepAliveApi.get calls!
    vi.advanceTimersByTime(15_000)
    await flushPromises()
    expect(keepAliveApi.get).toHaveBeenCalledTimes(1)
    wrapper.unmount()
  })

  it('MyAccountView ignores out-of-order watch history responses when switching filters quickly', async () => {
    vi.mocked(meApi.get).mockResolvedValue({
      id: 2,
      username: 'WS',
      route_prefix: '/ws',
      route_url: 'https://emby.example.com/ws',
      note: '',
      enabled: true,
      isolate_watch_history: true,
      expires_at: '',
      traffic_quota: 0,
      traffic_used: 0,
      status: 'active',
      session_count: 1,
      max_devices: 0,
      speed_limit: 0,
      traffic_reset_day: 0,
      sites: [],
      servers: [{ site_id: 5, name: 'RFC-UHD', enabled: true, active: true, addresses: [] }],
      created_at: '',
      updated_at: '',
    })

    const resolvers: Array<(res: WatchHistoryResponse) => void> = []
    vi.mocked(meApi.history).mockImplementation(
      () => new Promise<WatchHistoryResponse>(resolve => { resolvers.push(resolve) }),
    )

    const mkHist = (title: string): WatchHistoryResponse => ({
      items: [{
        id: 1,
        site_id: 5,
        site_name: 'RFC-UHD',
        item_id: 'm1',
        item_type: 'Movie',
        title,
        position_ticks: 0,
        runtime_ticks: 100,
        progress_percent: 100,
        played: true,
        play_count: 1,
        watched_seconds: 60,
        last_played_at_ms: Date.now(),
      }],
      total: 1,
      summary: { total_items: 1, watching_count: 1, played_count: 1, total_watched_seconds: 60 },
      sites: [],
      isolate_watch_history: true,
    })

    const wrapper = mount(MyAccountView)
    await flushPromises()
    expect(resolvers.length).toBe(1)
    resolvers[0](mkHist('InitialMovie'))
    await flushPromises()

    const historyTab = wrapper.findAll('[role="tab"]').find(b => b.text().includes('观影记录'))
    expect(historyTab).toBeTruthy()
    await historyTab!.trigger('click')
    await flushPromises()

    // Rapidly click "在追" then "已看完" before "在追" resolves
    const watchingTab = wrapper.findAll('button').find(b => b.text().trim() === '在追')
    const playedTab = wrapper.findAll('button').find(b => b.text().trim() === '已看完')
    expect(watchingTab).toBeTruthy()
    expect(playedTab).toBeTruthy()
    await watchingTab!.trigger('click')
    await playedTab!.trigger('click')
    expect(resolvers.length).toBe(3)

    // Newer "已看完" resolves first, stale "在追" resolves later
    resolvers[2](mkHist('NewerPlayedMovie'))
    await flushPromises()
    expect(wrapper.text()).toContain('NewerPlayedMovie')

    resolvers[1](mkHist('StaleWatchingMovie'))
    await flushPromises()
    expect(wrapper.text()).toContain('NewerPlayedMovie')
    expect(wrapper.text()).not.toContain('StaleWatchingMovie')
    wrapper.unmount()
  })
})
