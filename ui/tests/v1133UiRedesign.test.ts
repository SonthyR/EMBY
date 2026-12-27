import { describe, expect, it, vi, beforeEach, afterEach } from 'vitest'
import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import { createMemoryHistory, createRouter } from 'vue-router'
import ShareUserDetail from '@/components/share/ShareUserDetail.vue'
import SiteDetail from '@/components/sites/SiteDetail.vue'
import MyAccountView from '@/views/MyAccountView.vue'
import EdgeNodesView from '@/views/EdgeNodesView.vue'
import IspRoutesView from '@/views/IspRoutesView.vue'
import DiagnosticsView from '@/views/DiagnosticsView.vue'
import {
  edgeApi,
  edgeAutoHttpsApi,
  ip2regionApi,
  ispRoutesApi,
  keepAliveApi,
  masterNodeApi,
  meApi,
  shareApi,
  sitesApi,
  type EdgeNode,
  type ShareUser,
  type Site,
} from '@/api'

enableAutoUnmount(afterEach)

describe('v1.13.3 核心页面交互重构回归验证', () => {
  beforeEach(() => {
    vi.restoreAllMocks()
  })

  it('ShareUserDetail 双栏工作台支持快捷切人、观影记录搜索/筛选/分页与标已看', async () => {
    const userA: ShareUser = {
      id: 1,
      username: 'alice',
      route_prefix: '/alice',
      route_url: 'https://emby.example/alice',
      note: '',
      enabled: true,
      isolate_watch_history: true,
      status: 'active',
      traffic_used: 1024,
      traffic_quota: 0,
      traffic_reset_day: 0,
      max_devices: 3,
      speed_limit: 0,
      session_count: 1,
      sites: [{ site_id: 10, site_name: 'SNTP', site_account_id: 0 }],
    } as ShareUser
    const userB: ShareUser = { ...userA, id: 2, username: 'bob' }

    vi.spyOn(shareApi, 'get').mockResolvedValue(userA)
    const histSpy = vi.spyOn(shareApi, 'history').mockResolvedValue({
      items: [
        {
          id: 501,
          site_id: 10,
          site_name: 'SNTP',
          item_id: 'm1',
          item_type: 'Movie',
          title: '流浪地球2',
          position_ticks: 600 * 10_000_000,
          runtime_ticks: 1200 * 10_000_000,
          progress_percent: 50,
          played: false,
          play_count: 0,
          watched_seconds: 600,
          last_played_at_ms: Date.now(),
        },
      ],
      total: 12,
      summary: { total_items: 12, watching_count: 5, played_count: 7, total_watched_seconds: 7200 },
      sites: [{ site_id: 10, site_name: 'SNTP', count: 12 }],
      isolate_watch_history: true,
    })
    const toggleSpy = vi.spyOn(shareApi, 'toggleHistoryPlayed').mockResolvedValue({ updated: true, played: true })

    const wrapper = mount(ShareUserDetail, {
      props: { open: true, inline: true, user: userA, users: [userA, userB], sites: [] },
    })
    await flushPromises()

    expect(wrapper.text()).toContain('流浪地球2')
    expect(wrapper.text()).toContain('第 1 / 2 页')

    await wrapper.get('select[aria-label="快捷切换分享账号"]').setValue('2')
    expect(wrapper.emitted('selectUser')?.[0]).toEqual([2])

    await wrapper.get('button[aria-label="标记为已看"]').trigger('click')
    await flushPromises()
    expect(toggleSpy).toHaveBeenCalledWith(1, 501, true)

    const nextPageBtn = wrapper.findAll('button').find(b => b.text().trim() === '下一页')
    await nextPageBtn!.trigger('click')
    await flushPromises()
    expect(histSpy).toHaveBeenLastCalledWith(1, expect.objectContaining({ offset: 10, limit: 10 }))
  })

  it('SiteDetail 双栏工作台支持切换源站账号与一键将备用线设为主线路', async () => {
    const site: Site = {
      id: 9,
      name: 'Roseveil',
      enabled: true,
      running: true,
      target_url: 'https://primary.example',
      primary_line_name: '三网直连',
      failover_lines: [{ name: 'CF 线路', url: 'https://cf.example', enabled: true }],
      ingress_mode: 'path',
      listen_port: 0,
      public_host: '',
      path_prefix: '/rose',
      main_video_stream_mode: 'direct',
      home_metadata_cache_sec: 180,
      ua_mode: 'passthrough',
    }
    vi.spyOn(keepAliveApi, 'get').mockResolvedValue({
      site_id: 9,
      site_name: 'Roseveil',
      site_enabled: true,
      enabled: false,
      mode: 'stream',
      interval_days: 7,
      play_minutes: 10,
      max_rate_kbps: 512,
      next_run_at: '',
      last_run_at: '',
      last_status: '',
      last_message: '',
      running: false,
      eligible_accounts: 1,
      accounts: [],
    })
    vi.spyOn(sitesApi, 'accounts').mockResolvedValue([
      { id: 31, site_id: 9, account_name: '主号', username: 'u1', expires_at: '', password_configured: true },
    ])
    const updateSpy = vi.spyOn(sitesApi, 'update').mockResolvedValue(site)

    const wrapper = mount(SiteDetail, {
      props: { open: true, inline: true, site, sites: [site], address: 'https://emby.example/rose/' },
    })
    await flushPromises()

    expect(wrapper.text()).toContain('CF 线路')
    const promoteBtn = wrapper.findAll('button').find(b => b.text().includes('设为主线路'))
    expect(promoteBtn).toBeTruthy()
    await promoteBtn!.trigger('click')
    await flushPromises()
    expect(updateSpy).toHaveBeenCalledWith(
      9,
      expect.objectContaining({
        target_url: 'https://cf.example',
        primary_line_name: 'CF 线路',
      }),
    )

    const accTab = wrapper.findAll('[role="tab"]').find(b => b.text().includes('源站账号'))
    await accTab!.trigger('click')
    await flushPromises()
    expect(wrapper.text()).toContain('主号')
  })

  it('MyAccountView 未分配弹幕时不显示弹幕行，已分配时紧贴固定地址下方显示', async () => {
    vi.spyOn(meApi, 'history').mockResolvedValue({
      items: [],
      total: 0,
      summary: { total_items: 0, watching_count: 0, played_count: 0, total_watched_seconds: 0 },
      sites: [],
      isolate_watch_history: true,
    })
    const getSpy = vi.spyOn(meApi, 'get').mockResolvedValueOnce({
      id: 3,
      username: 'nodm',
      route_prefix: '/nodm',
      route_url: 'https://emby.example/nodm',
      note: '',
      enabled: true,
      expires_at: '',
      traffic_quota: 0,
      traffic_used: 0,
      status: 'active',
      session_count: 0,
      max_devices: 0,
      speed_limit: 0,
      traffic_reset_day: 0,
      sites: [],
      servers: [],
      danmaku_sources: [],
      created_at: '',
      updated_at: '',
    })

    const w1 = mount(MyAccountView)
    await flushPromises()
    expect(w1.find('.conn-box').text()).toContain('https://emby.example/nodm')
    expect(w1.find('.dm-row').exists()).toBe(false)
    w1.unmount()

    getSpy.mockResolvedValueOnce({
      id: 3,
      username: 'hasdm',
      route_prefix: '/hasdm',
      route_url: 'https://emby.example/hasdm',
      note: '',
      enabled: true,
      expires_at: '',
      traffic_quota: 0,
      traffic_used: 0,
      status: 'active',
      session_count: 0,
      max_devices: 0,
      speed_limit: 0,
      traffic_reset_day: 0,
      sites: [],
      servers: [],
      danmaku_sources: [{ id: 1, name: '专属源', url: 'https://emby.example/dm/1/abc', note: '' }],
      created_at: '',
      updated_at: '',
    })

    const w2 = mount(MyAccountView)
    await flushPromises()
    expect(w2.find('.conn-box .dm-row').exists()).toBe(true)
    expect(w2.find('.conn-box .dm-row').text()).toContain('https://emby.example/dm/1/abc')
    w2.unmount()
  })

  it('EdgeNodesView 点击节点卡片进入双栏节点工作台并展开三网探活矩阵', async () => {
    const edge: EdgeNode = {
      id: 18,
      name: '云悠洛杉矶',
      public_port: 19090,
      listen_port: 19090,
      public_host: '',
      public_ip: '',
      detected_ip: '1.2.3.4',
      tls_mode: 'http',
      enabled: true,
      traffic_quota: 0,
      traffic_used: 0,
      traffic_reset_day: 0,
      note: '',
      agent_version: 'v1.13.3',
      master_version: 'v1.13.3',
      upgrade_available: false,
      upgrade_status: '',
      last_seen_at: new Date().toISOString(),
      online: true,
      tls_active: false,
      active_streams: 2,
      current_bps: 0,
      memory_bytes: 20 * 1024 * 1024,
      uptime_sec: 3600,
      public_url: 'http://1.2.3.4:19090',
      status: 'online',
      isp_health: [
        {
          isp_group: 'cu',
          isp_label: '联通',
          latency_ms: 140,
          reachable_count: 1,
          total_count: 1,
          consec_fails: 0,
          tripped: false,
          targets: [{ label: '上海联通', target: 'sh-cu', reachable: true, latency_ms: 138 }],
        },
      ],
      created_at: '',
      updated_at: '',
    }
    vi.spyOn(edgeApi, 'list').mockResolvedValue([edge])
    vi.spyOn(masterNodeApi, 'get').mockResolvedValue(null as any)
    vi.spyOn(edgeAutoHttpsApi, 'get').mockResolvedValue(null as any)

    const wrapper = mount(EdgeNodesView, { global: { stubs: { Teleport: true, SpeedtestDrawer: true, IspProbeDrawer: true, RouterLink: true } } })
    await flushPromises()

    await wrapper.get('article.card').trigger('click')
    await flushPromises()
    expect(wrapper.text()).toContain('三网北上广探活明细')
    expect(wrapper.text()).toContain('上海联通')
    expect(wrapper.text()).toContain('138 ms')
  })

  it('IspRoutesView 默认展示三网分流与一行防护摘要，并可切换至 IP 测试与地区库标签', async () => {
    vi.spyOn(ispRoutesApi, 'get').mockResolvedValue({ block_non_mainland: true, edge_bind_client_ip: true, edge_bind_client_ip_mode: 'compatible', groups: [] })
    vi.spyOn(ip2regionApi, 'status').mockResolvedValue({
      v4: { version: 'v4', downloaded: true, size_bytes: 1024 },
      v6: { version: 'v6', downloaded: false, size_bytes: 0 },
      mirrors: [],
    })

    const wrapper = mount(IspRoutesView, { global: { stubs: { SpeedtestDrawer: true, IspProbeDrawer: true, RouteScheduleDialog: true } } })
    await flushPromises()

    expect(wrapper.find('.guard-strip').text()).toContain('海外拦截已开启')
    const toolsTab = wrapper.findAll('[role="tab"]').find(b => b.text().includes('IP 测试与地区库'))
    await toolsTab!.trigger('click')
    await flushPromises()
    expect(wrapper.text()).toContain('IP 路由测试')
    expect(wrapper.text()).toContain('IPv4 地区库')
  })

  it('DiagnosticsView 支持一键全站并发巡检并将故障站点置顶展开', async () => {
    const s1: Site = { id: 1, name: '健康站', enabled: true, running: true, target_url: 'https://ok.example', ingress_mode: 'path', listen_port: 0, public_host: '', path_prefix: '/ok' }
    const s2: Site = { id: 2, name: '故障站', enabled: true, running: true, target_url: 'https://bad.example', ingress_mode: 'path', listen_port: 0, public_host: '', path_prefix: '/bad' }
    vi.spyOn(sitesApi, 'list').mockResolvedValue([s1, s2])
    vi.spyOn(sitesApi, 'diag').mockImplementation(async id =>
      id === 1
        ? { upstreams: { primary: { effective_url: 'https://ok.example', health: { status: 'online', latency_ms: 35 } } }, proxy: { running: true } }
        : { upstreams: { primary: { effective_url: 'https://bad.example', health: { status: 'offline', error: 'timeout' } } }, proxy: { running: true } },
    )

    const router = createRouter({ history: createMemoryHistory(), routes: [{ path: '/diagnostics', component: DiagnosticsView }, { path: '/sites', component: { template: '<div />' } }] })
    await router.push('/diagnostics')
    await router.isReady()

    const wrapper = mount(DiagnosticsView, { global: { plugins: [router] } })
    await flushPromises()

    const scanBtn = wrapper.findAll('button').find(b => b.text().includes('一键全站巡检'))
    await scanBtn!.trigger('click')
    await flushPromises()

    const titles = wrapper.findAll('.diag-item h3').map(h => h.text())
    expect(titles).toEqual(['故障站', '健康站'])
    expect(wrapper.findAll('.diag-item')[0].text()).toContain('排查建议')
  })
})
