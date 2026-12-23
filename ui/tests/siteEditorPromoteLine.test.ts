import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import SiteEditor from '@/components/sites/SiteEditor.vue'

const mockSitesApi = vi.hoisted(() => ({
  accounts: vi.fn(),
  iconMeta: vi.fn(),
  iconUrl: vi.fn((siteId: number, rev = 0) => `/api/sites/${siteId}/icon?v=${rev}`),
  dynamicProfiles: vi.fn(),
  uploadIcon: vi.fn(),
  fetchIcon: vi.fn(),
  deleteIcon: vi.fn(),
  update: vi.fn(),
  create: vi.fn(),
  testUpstream: vi.fn(),
  parseMessage: vi.fn(),
}))

const mockEdgeApi = vi.hoisted(() => ({
  list: vi.fn(),
}))

const mockToast = vi.hoisted(() => ({
  success: vi.fn(),
  error: vi.fn(),
  info: vi.fn(),
}))

vi.mock('@/api', () => ({
  sitesApi: mockSitesApi,
  edgeApi: mockEdgeApi,
}))

vi.mock('@/stores/toast', () => ({
  toast: mockToast,
  errorMessage: (err: unknown, fallback = 'error') => (err instanceof Error ? err.message : fallback),
}))

describe('SiteEditor 备用线路一键设为主线路 (v1.12.2)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    mockSitesApi.accounts.mockResolvedValue([])
    mockSitesApi.iconMeta.mockResolvedValue({ hasIcon: false, source: 'default' })
    mockSitesApi.dynamicProfiles.mockResolvedValue({ available: true })
    mockEdgeApi.list.mockResolvedValue([])
    mockSitesApi.update.mockResolvedValue({ id: 11 })
  })

  it('swaps failover line with primary target and persists updated primary/failover payload', async () => {
    const site: any = {
      id: 11,
      name: 'Roseveil',
      target_url: 'https://roseveil.emby.xiaov8.com/',
      primary_line_name: '主线路',
      failover_lines: [
        { name: 'CF线路', url: 'https://cfroseveilemby.xiaov8.com/', enabled: true },
        { name: '备用3', url: 'https://bak3.xiaov8.com/', enabled: false },
      ],
      ingress_mode: 'path',
      path_prefix: '/roseveil',
      main_video_stream_mode: 'direct',
      enabled: true,
    }

    const wrapper = mount(SiteEditor, {
      props: { open: false, site, capabilities: {}, edgeNodes: [] },
      global: { stubs: { teleport: true, SiteAccounts: true } },
    })
    await wrapper.setProps({ open: true })
    await flushPromises()

    const promoteBtns = wrapper.findAll('button[aria-label="设为主线路"]')
    expect(promoteBtns.length).toBe(2)

    await promoteBtns[0].trigger('click')
    await flushPromises()

    const targetInput = wrapper.find<HTMLInputElement>('#se-target')
    const primaryNameInput = wrapper.find<HTMLInputElement>('input[aria-label="主线路名称"]')
    expect(targetInput.element.value).toBe('https://cfroseveilemby.xiaov8.com/')
    expect(primaryNameInput.element.value).toBe('CF线路')
    expect(mockToast.success).toHaveBeenCalledWith(expect.stringContaining('CF线路'))

    const saveBtn = wrapper.findAll('button').find(b => b.text().trim() === '保存')
    expect(saveBtn).toBeTruthy()
    await saveBtn!.trigger('click')
    await flushPromises()

    expect(mockSitesApi.update).toHaveBeenCalledTimes(1)
    const [siteId, payload] = mockSitesApi.update.mock.calls[0]
    expect(siteId).toBe(11)
    expect(payload.target_url).toBe('https://cfroseveilemby.xiaov8.com/')
    expect(payload.primary_line_name).toBe('CF线路')
    expect(payload.failover_lines).toEqual([
      { name: '主线路', url: 'https://roseveil.emby.xiaov8.com/', enabled: true },
      { name: '备用3', url: 'https://bak3.xiaov8.com/', enabled: false },
    ])
    expect(payload.failover_targets).toEqual(['https://roseveil.emby.xiaov8.com/'])

    wrapper.unmount()
  })
})
