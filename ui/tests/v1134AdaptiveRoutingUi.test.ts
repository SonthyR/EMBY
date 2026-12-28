import { flushPromises, mount } from '@vue/test-utils'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import IspRoutesView from '@/views/IspRoutesView.vue'
import { ip2regionApi, ispRoutesApi, type AdaptiveRouteScoresResponse, type ISPRoutesResponse } from '@/api'

vi.mock('@/api', async () => {
  const actual = await vi.importActual<typeof import('@/api')>('@/api')
  return {
    ...actual,
    ispRoutesApi: {
      ...actual.ispRoutesApi,
      get: vi.fn(),
      setAdaptiveRouting: vi.fn(),
      adaptiveScores: vi.fn(),
      resetAdaptiveScores: vi.fn(),
    },
    ip2regionApi: {
      ...actual.ip2regionApi,
      status: vi.fn(),
    },
  }
})

const BASE_ROUTES: ISPRoutesResponse = {
  block_non_mainland: false,
  edge_bind_client_ip: true,
  edge_bind_client_ip_mode: 'compatible',
  user_adaptive_routing: true,
  adaptive_peak_start: '19:30',
  adaptive_peak_end: '00:30',
  adaptive_current_bucket: 'peak',
  adaptive_bucket_label: '晚高峰',
  adaptive_degraded_count: 1,
  groups: [
    {
      group: 'cm',
      label: '中国移动',
      strategy: 'priority',
      block_connect: false,
      nodes: [
        { node_id: 1, name: '白天龙A', is_master: false, enabled: true, online: true, status: 'online', active: true, max_balance_streams: 2, active_sessions: 0 },
      ],
    },
  ],
}

const SAMPLE_SCORES: AdaptiveRouteScoresResponse = {
  enabled: true,
  peak_start: '19:30',
  peak_end: '00:30',
  current_bucket: 'peak',
  bucket_label: '晚高峰',
  items: [
    {
      share_user_id: 1,
      username: 'dyj',
      isp_group: 'cm',
      isp_label: '中国移动',
      node_id: 1,
      node_name: '白天龙A',
      time_bucket: 'peak',
      bucket_label: '晚高峰',
      effective_score: 40,
      health_tier: 'severe',
      avg_rtt_ms: 230,
      retrans_percent: 11.2,
      avg_mbps: 1.4,
      good_samples: 0,
      bad_samples: 1,
      last_reason: '起播高重传 11.2%',
      last_event_at: '2026-12-28T13:00:00Z',
    },
  ],
}

describe('v1.13.4 IspRoutesView 按用户网络质量自动选节点 UI', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    vi.mocked(ispRoutesApi.get).mockResolvedValue(BASE_ROUTES)
    vi.mocked(ispRoutesApi.setAdaptiveRouting).mockResolvedValue({ ...BASE_ROUTES, adaptive_peak_start: '20:00', adaptive_peak_end: '23:30' })
    vi.mocked(ispRoutesApi.adaptiveScores).mockResolvedValue(SAMPLE_SCORES)
    vi.mocked(ispRoutesApi.resetAdaptiveScores).mockResolvedValue({ deleted: 1 })
    vi.mocked(ip2regionApi.status).mockResolvedValue({
      v4: { version: 'v4', downloaded: true, size_bytes: 1024 },
      v6: { version: 'v6', downloaded: false, size_bytes: 0 },
      mirrors: [],
    })
  })

  it('在三网分流页展示智能防卡顿状态条，切至防护与校验页可保存晚高峰时段并查看学习记录', async () => {
    const wrapper = mount(IspRoutesView, {
      global: { stubs: { SpeedtestDrawer: true, IspProbeDrawer: true, RouteScheduleDialog: true } },
    })
    await flushPromises()

    expect(wrapper.text()).toContain('智能防卡顿已开 · 晚高峰')

    const guardTab = wrapper.findAll('[role="tab"]').find(b => b.text().includes('防护与校验'))
    expect(guardTab).toBeTruthy()
    await guardTab!.trigger('click')
    await flushPromises()

    expect(wrapper.text()).toContain('按用户网络质量自动选节点（稳健型）')
    expect(wrapper.text()).toContain('dyj')
    expect(wrapper.text()).toContain('白天龙A')
    expect(wrapper.text()).toContain('避让')
    expect(wrapper.text()).toContain('起播高重传 11.2%')

    await wrapper.find('input[aria-label="晚高峰开始时间"]').setValue('20:00')
    await wrapper.find('input[aria-label="晚高峰结束时间"]').setValue('23:30')
    await wrapper.find('form.adaptive-time-form').trigger('submit')
    await flushPromises()

    expect(ispRoutesApi.setAdaptiveRouting).toHaveBeenCalledWith({
      adaptive_peak_start: '20:00',
      adaptive_peak_end: '23:30',
    })
  })
})
