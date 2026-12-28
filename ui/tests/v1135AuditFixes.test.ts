import { afterEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { nextTick } from 'vue'

const updateSiteMock = vi.fn().mockResolvedValue({})
const diagSiteMock = vi.fn()
const keepAliveGetMock = vi.fn().mockResolvedValue({
  site_id: 1,
  enabled: false,
  mode: 'stream',
  interval_days: 7,
  play_minutes: 10,
  max_rate_kbps: 512,
  running: false,
  accounts: [],
})
const accountsMock = vi.fn().mockResolvedValue([])

vi.mock('@/api', async importOriginal => {
  const actual = await importOriginal<typeof import('@/api')>()
  return {
    ...actual,
    sitesApi: {
      ...actual.sitesApi,
      update: (...args: any[]) => updateSiteMock(...args),
      diag: (...args: any[]) => diagSiteMock(...args),
      accounts: (...args: any[]) => accountsMock(...args),
      iconUrl: () => '/api/sites/1/icon',
    },
    keepAliveApi: {
      ...actual.keepAliveApi,
      get: (...args: any[]) => keepAliveGetMock(...args),
    },
  }
})

import SiteDetail from '@/components/sites/SiteDetail.vue'

describe('v1.13.5 SiteDetail audit fixes', () => {
  afterEach(() => {
    vi.clearAllMocks()
  })

  it('promoteFailoverLine omits unknown keep_existing field and uses valid playback_mode', async () => {
    const site: any = {
      id: 1,
      name: 'DemoSite',
      target_url: 'https://primary.emby.test',
      primary_line_name: '主线',
      failover_lines: [{ name: '备用 A', url: 'https://backup.emby.test', enabled: true }],
      ingress_mode: 'path',
      path_prefix: '/demo',
      playback_mode: '',
      main_video_stream_mode: 'proxy',
      edge_routing_mode: 'global',
      upstream_headers: [{ name: 'X-Custom-Auth', configured: true }],
      dynamic_discovery_sources: null,
      enabled: true,
      running: true,
    }

    const wrapper = mount(SiteDetail, {
      props: {
        open: true,
        inline: true,
        address: 'https://emby.test/demo',
        site,
        sites: [site],
        edgeNodes: [],
        capabilities: {},
      },
      global: {
        stubs: { teleport: true },
      },
    })
    await flushPromises()
    await nextTick()

    const promoteBtn = wrapper.findAll('button').find(b => b.text().includes('设为主线路'))
    expect(promoteBtn).toBeTruthy()
    await promoteBtn!.trigger('click')
    await flushPromises()

    expect(updateSiteMock).toHaveBeenCalledTimes(1)
    const [siteId, payload] = updateSiteMock.mock.calls[0]
    expect(siteId).toBe(1)
    expect(payload.target_url).toBe('https://backup.emby.test')
    expect(payload.playback_mode).toBe('direct')
    expect(payload.upstream_headers).toEqual([{ name: 'X-Custom-Auth' }])
    expect('keep_existing' in payload.upstream_headers[0]).toBe(false)
    expect('dynamic_discovery_sources' in payload).toBe(false)
    wrapper.unmount()
  })
})
