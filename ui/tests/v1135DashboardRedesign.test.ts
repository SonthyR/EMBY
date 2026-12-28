import { afterEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createMemoryHistory, createRouter } from 'vue-router'

const mocks = vi.hoisted(() => ({
  snapshot: vi.fn(),
  insights: vi.fn(),
  trends: vi.fn(),
  analytics: vi.fn(),
  shareList: vi.fn(),
  liveSessions: vi.fn(),
  kickSession: vi.fn(),
  edgeList: vi.fn(),
  ispRoutesGet: vi.fn(),
}))

vi.mock('@/api', async importOriginal => {
  const api = await importOriginal<typeof import('@/api')>()
  return {
    ...api,
    dashboardApi: {
      ...api.dashboardApi,
      snapshot: (...args: any[]) => mocks.snapshot(...args),
      insights: (...args: any[]) => mocks.insights(...args),
      trends: (...args: any[]) => mocks.trends(...args),
      analytics: (...args: any[]) => mocks.analytics(...args),
    },
    shareApi: {
      ...api.shareApi,
      list: (...args: any[]) => mocks.shareList(...args),
      liveSessions: (...args: any[]) => mocks.liveSessions(...args),
      kickSession: (...args: any[]) => mocks.kickSession(...args),
    },
    edgeApi: {
      ...api.edgeApi,
      list: (...args: any[]) => mocks.edgeList(...args),
    },
    ispRoutesApi: {
      ...api.ispRoutesApi,
      get: (...args: any[]) => mocks.ispRoutesGet(...args),
    },
  }
})

import DashboardView from '@/views/DashboardView.vue'

function makeRouter() {
  return createRouter({
    history: createMemoryHistory(),
    routes: [
      { path: '/dashboard', component: DashboardView },
      { path: '/sites', component: { template: '<div />' } },
      { path: '/share', component: { template: '<div />' } },
      { path: '/nodes', component: { template: '<div />' } },
      { path: '/routes', component: { template: '<div />' } },
      { path: '/logs', component: { template: '<div />' } },
    ],
  })
}

describe('v1.13.5 Dashboard Plan 1 redesign', () => {
  afterEach(() => {
    vi.clearAllMocks()
  })

  it('renders command hero, collapsible alerts, watching/idle tabs, 2-step kick, and site deep-link', async () => {
    mocks.snapshot.mockResolvedValue({
      total_sites: 2,
      running_sites: 2,
      total_traffic: 3 * 1024 ** 3,
      monthly_traffic: 1024 ** 3,
      billing_mode: 'outbound',
      traffic_reset_day: 1,
      total_requests: 5000,
      uptime_seconds: 90000,
      live_sites: [
        { id: 12, name: 'SNTP Lite', running: true, traffic_quota: 0, traffic_used: 500 * 1024 ** 2, monthly_traffic: 500 * 1024 ** 2, requests: 3200 },
      ],
    })
    mocks.insights.mockResolvedValue({
      log_healthy: true,
      latest_log_ms: Date.now(),
      log_count_today: 420,
      dropped_logs: 0,
      schedule_enabled: true,
      schedule_label: '每天 09:00',
      hourly_requests: Array.from({ length: 24 }, (_, i) => (i + 1) * 10),
    })
    mocks.trends.mockResolvedValue({
      range: 'realtime',
      bucket_seconds: 5,
      points: [
        { timestamp_ms: Date.now() - 5000, traffic_bytes: 1000, bytes_in: 100, bytes_out: 900, requests: 2, download_bps: 10 * 1024 ** 2, upload_bps: 1024 ** 2 },
        { timestamp_ms: Date.now(), traffic_bytes: 2000, bytes_in: 200, bytes_out: 1800, requests: 4, download_bps: 20 * 1024 ** 2, upload_bps: 2 * 1024 ** 2 },
      ],
    })
    mocks.analytics.mockResolvedValue({
      generated_at: new Date().toISOString(),
      billing_mode: 'outbound',
      summary: {
        total_traffic: 3 * 1024 ** 3,
        monthly_traffic: 1024 ** 3,
        master_traffic: 200 * 1024 ** 2,
        edge_traffic: 800 * 1024 ** 2,
        offload_percent: 80.0,
        total_requests: 5000,
        active_streams: 1,
        online_sessions: 2,
        share_user_count: 2,
        active_edge_nodes: 1,
        total_edge_nodes: 2,
      },
      node_breakdown: [
        { node_id: 18, name: '云悠洛杉矶', is_master: false, online: true, status: 'online', active_streams: 1, current_bps: 80_000_000, traffic_used: 800 * 1024 ** 2, traffic_quota: 0, share_percent: 80 },
      ],
      top_share_users: [],
      site_breakdown: [],
      daily_activity: [],
    })
    mocks.edgeList.mockResolvedValue([
      { id: 18, name: '云悠洛杉矶', is_master: false, enabled: true, online: true, status: 'online', active_streams: 1, current_bps: 80_000_000, traffic_used: 800 * 1024 ** 2 },
      { id: 9, name: '日本优化', is_master: false, enabled: true, online: false, status: 'offline', active_streams: 0, current_bps: 0, traffic_used: 0 },
    ])
    mocks.ispRoutesGet.mockResolvedValue({
      block_non_mainland: false,
      user_adaptive_routing: true,
      adaptive_degraded_count: 2,
      adaptive_bucket_label: '晚高峰',
      groups: [],
    })
    mocks.shareList.mockResolvedValue([
      { id: 2, username: 'WS', status: 'active', expires_at: '', session_count: 1, sites: [] },
      { id: 3, username: 'kiki', status: 'quota', expires_at: '', session_count: 1, sites: [] },
    ])
    mocks.liveSessions.mockResolvedValue([
      {
        session_id: 'watch-1',
        share_user_id: 2,
        username: 'WS',
        site_id: 12,
        site_name: 'SNTP Lite',
        device_name: 'Apple TV',
        client: 'Infuse',
        client_ip: '1.2.3.4',
        client_region: '广东 · 联通',
        node_name: '云悠洛杉矶',
        playing: true,
        now_playing_title: '流浪地球2',
        now_playing_position_seconds: 1800,
        now_playing_duration_seconds: 3600,
        now_playing_paused: false,
        current_bytes_per_sec: 12 * 1024 ** 2,
        last_seen_at: new Date().toISOString(),
      },
      {
        session_id: 'idle-1',
        share_user_id: 3,
        username: 'kiki',
        site_id: 12,
        site_name: 'SNTP Lite',
        device_name: 'Web',
        client: 'Chrome',
        client_ip: '5.6.7.8',
        client_region: '北京 · 联通',
        playing: false,
        last_seen_at: new Date().toISOString(),
      },
    ])
    mocks.kickSession.mockResolvedValue({ revoked: true })

    const router = makeRouter()
    await router.push('/dashboard')
    await router.isReady()
    const wrapper = mount(DashboardView, {
      global: {
        plugins: [router],
        stubs: {
          teleport: true,
          AreaChart: { template: '<div data-test="area-chart" />' },
        },
      },
    })

    try {
      await flushPromises()

      // Command hero shows offload %
      expect(wrapper.get('.command-hero').text()).toContain('80.0%')
      expect(wrapper.get('.command-hero').text()).toContain('1 / 2 从机在线')

      // Alert strip shows 3 alerts (offline node + adaptive degraded + quota user) and expands cleanly
      expect(wrapper.get('.alert-strip').text()).toContain('3 项运行提醒')
      await wrapper.get('.alert-toggle').trigger('click')
      expect(wrapper.get('.alert-grid').text()).toContain('日本优化')
      expect(wrapper.get('.alert-grid').text()).toContain('智能选路避让 2 条卡顿链路')

      // Watching tab shows progress bar at 50%
      expect(wrapper.get('.watch-progress-fill').attributes('style')).toContain('width: 50%')

      // Safe 2-step kick: clicking 踢出 asks for confirmation first
      await wrapper.get('.kick-link').trigger('click')
      expect(mocks.kickSession).not.toHaveBeenCalled()
      await wrapper.get('.kick-yes').trigger('click')
      await flushPromises()
      expect(mocks.kickSession).toHaveBeenCalledWith(2, 'watch-1')

      // Switch to idle tab shows compact idle row
      const idleBtn = wrapper.findAll('button[role="tab"]').find(b => b.text().includes('待机'))
      expect(idleBtn).toBeTruthy()
      await idleBtn!.trigger('click')
      expect(wrapper.get('.idle-list').text()).toContain('kiki')

      // Clicking site row deep-links to /sites?site=12
      const siteItem = wrapper.findAll('.rank-item').find(el => el.text().includes('SNTP Lite'))
      expect(siteItem).toBeTruthy()
      await siteItem!.trigger('click')
      await flushPromises()
      expect(router.currentRoute.value.fullPath).toBe('/sites?site=12')
    } finally {
      wrapper.unmount()
    }
  })

  it('hides alert strip when cluster is completely healthy', async () => {
    mocks.snapshot.mockResolvedValue({
      total_sites: 1,
      running_sites: 1,
      total_traffic: 0,
      monthly_traffic: 0,
      billing_mode: 'outbound',
      traffic_reset_day: 1,
      total_requests: 0,
      uptime_seconds: 120,
      live_sites: [],
    })
    mocks.insights.mockResolvedValue({
      log_healthy: true,
      latest_log_ms: Date.now(),
      log_count_today: 0,
      dropped_logs: 0,
      schedule_enabled: false,
      schedule_label: '',
      hourly_requests: [],
    })
    mocks.trends.mockResolvedValue({ range: 'realtime', bucket_seconds: 5, points: [] })
    mocks.analytics.mockResolvedValue(null)
    mocks.edgeList.mockResolvedValue([])
    mocks.ispRoutesGet.mockResolvedValue({ block_non_mainland: false, user_adaptive_routing: false, adaptive_degraded_count: 0, groups: [] })
    mocks.shareList.mockResolvedValue([])
    mocks.liveSessions.mockResolvedValue([])

    const router = makeRouter()
    await router.push('/dashboard')
    await router.isReady()
    const wrapper = mount(DashboardView, { global: { plugins: [router], stubs: { teleport: true } } })
    try {
      await flushPromises()
      expect(wrapper.find('.alert-strip').exists()).toBe(false)
      expect(wrapper.get('.command-hero').text()).toContain('主机直出')
    } finally {
      wrapper.unmount()
    }
  })
})
