import { describe, expect, it, vi, beforeEach } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import MyAccountView from '../src/views/MyAccountView.vue'
import { meApi } from '../src/api'

vi.mock('../src/api', async importOriginal => {
  const actual = await importOriginal<typeof import('../src/api')>()
  return {
    ...actual,
    meApi: {
      ...actual.meApi,
      get: vi.fn(),
      history: vi.fn(),
      toggleHistoryPlayed: vi.fn(),
      deleteHistory: vi.fn(),
      clearHistory: vi.fn(),
    },
  }
})

describe('v1.13.0 MyAccountView watch history', () => {
  beforeEach(() => {
    vi.clearAllMocks()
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
    vi.mocked(meApi.history).mockResolvedValue({
      items: [
        {
          id: 101,
          site_id: 5,
          site_name: 'RFC-UHD',
          item_id: 'ep-1',
          item_type: 'Episode',
          title: 'Pilot',
          series_id: 's-1',
          series_name: 'Severance',
          season_number: 1,
          episode_number: 1,
          position_ticks: 1200 * 10_000_000,
          runtime_ticks: 2400 * 10_000_000,
          progress_percent: 50,
          played: false,
          play_count: 0,
          watched_seconds: 1200,
          last_played_at_ms: Date.now() - 60_000,
          last_played_at: new Date(Date.now() - 60_000).toISOString(),
        },
      ],
      total: 1,
      summary: { total_items: 1, watching_count: 1, played_count: 0, total_watched_seconds: 1200 },
      sites: [{ site_id: 5, site_name: 'RFC-UHD', count: 1 }],
      isolate_watch_history: true,
    })
    vi.mocked(meApi.toggleHistoryPlayed).mockResolvedValue({ updated: true, played: true })
  })

  it('renders personal watch history, isolation badge, and toggles played state', async () => {
    const wrapper = mount(MyAccountView)
    await flushPromises()

    const historyTab = wrapper.findAll('[role="tab"]').find(b => b.text().includes('观影记录'))
    expect(historyTab).toBeTruthy()
    await historyTab!.trigger('click')
    await flushPromises()

    expect(wrapper.text()).toContain('我的观影记录')
    expect(wrapper.text()).toContain('跨服统一 · 进度独立')
    expect(wrapper.text()).toContain('Severance S01E01 · Pilot')
    expect(wrapper.text()).toContain('RFC-UHD')
    expect(wrapper.text()).toContain('20 分钟')

    const toggleBtn = wrapper.find('button[aria-label="标记为已看"]')
    expect(toggleBtn.exists()).toBe(true)
    await toggleBtn.trigger('click')
    await flushPromises()
    expect(meApi.toggleHistoryPlayed).toHaveBeenCalledWith(101, true)
  })
})
