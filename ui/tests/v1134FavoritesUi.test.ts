import { flushPromises, mount } from '@vue/test-utils'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import MyAccountView from '@/views/MyAccountView.vue'
import ShareUserDetail from '@/components/share/ShareUserDetail.vue'
import { meApi, shareApi, type MyAccount, type ShareFavoritesResponse, type ShareUser, type Site, type WatchHistoryResponse } from '@/api'

vi.mock('@/api', async () => {
  const actual = await vi.importActual<typeof import('@/api')>('@/api')
  return {
    ...actual,
    meApi: {
      ...actual.meApi,
      get: vi.fn(),
      history: vi.fn(),
      favorites: vi.fn(),
      deleteFavorite: vi.fn(),
      clearFavorites: vi.fn(),
    },
    shareApi: {
      ...actual.shareApi,
      get: vi.fn(),
      history: vi.fn(),
      favorites: vi.fn(),
      deleteFavorite: vi.fn(),
      clearFavorites: vi.fn(),
    },
  }
})

const EMPTY_HISTORY: WatchHistoryResponse = {
  items: [],
  total: 0,
  summary: { total_items: 0, watching_count: 0, played_count: 0, total_watched_seconds: 0 },
  sites: [],
  isolate_watch_history: true,
}

const SAMPLE_FAVORITES: ShareFavoritesResponse = {
  items: [
    {
      id: 201,
      media_key: 'movie:tmdb:438631',
      site_id: 1,
      site_name: 'SNTP 公益服',
      item_id: 'a-mv-1',
      item_type: 'Movie',
      title: '沙丘',
      production_year: 2021,
      favorited_at_ms: Date.now() - 60_000,
      favorited_at: new Date(Date.now() - 60_000).toISOString(),
    },
    {
      id: 202,
      media_key: 'series:tmdb:95396',
      site_id: 2,
      site_name: '西瓜 Emby',
      item_id: 'b-ser-88',
      item_type: 'Series',
      title: '人生切割术',
      production_year: 2022,
      favorited_at_ms: Date.now() - 120_000,
      favorited_at: new Date(Date.now() - 120_000).toISOString(),
    },
  ],
  total: 2,
  summary: { total_items: 2, movie_count: 1, series_count: 1, episode_count: 0, other_count: 0 },
  sites: [
    { site_id: 1, site_name: 'SNTP 公益服', count: 1 },
    { site_id: 2, site_name: '西瓜 Emby', count: 1 },
  ],
  isolate_watch_history: true,
}

const SAMPLE_ME: MyAccount = {
  id: 1,
  username: 'ws',
  route_prefix: '/ws',
  route_url: 'https://emby.example.com/ws',
  note: '',
  enabled: true,
  status: 'active',
  isolate_watch_history: true,
  expires_at: '',
  traffic_quota: 0,
  traffic_used: 0,
  session_count: 1,
  active_streams: 0,
  max_devices: 3,
  max_concurrent_streams: 2,
  speed_limit: 0,
  traffic_reset_day: 0,
  sites: [{ site_id: 1, site_name: 'SNTP 公益服', site_account_id: 0 }],
  servers: [{ site_id: 1, name: 'SNTP 公益服', enabled: true, active: true, addresses: ['https://emby.example.com/ws'] }],
  danmaku_sources: [],
  created_at: '2026-12-01T00:00:00Z',
  updated_at: '2026-12-28T00:00:00Z',
}

const SAMPLE_USER: ShareUser = {
  id: 7,
  username: 'dyj',
  route_prefix: '/dyj',
  route_url: 'https://emby.example.com/dyj',
  note: '',
  enabled: true,
  status: 'active',
  isolate_watch_history: true,
  expires_at: '',
  traffic_quota: 0,
  traffic_used: 0,
  session_count: 1,
  max_devices: 3,
  speed_limit: 0,
  traffic_reset_day: 0,
  sites: [{ site_id: 1, site_name: 'SNTP 公益服', site_account_id: 0 }],
  created_at: '2026-12-01T00:00:00Z',
  updated_at: '2026-12-28T00:00:00Z',
}

const SAMPLE_SITES: Site[] = [
  { id: 1, name: 'SNTP 公益服', enabled: true } as Site,
]

describe('v1.13.4 跨服统一收藏 / 想看清单 UI', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    vi.mocked(meApi.get).mockResolvedValue(SAMPLE_ME)
    vi.mocked(meApi.history).mockResolvedValue(EMPTY_HISTORY)
    vi.mocked(meApi.favorites).mockResolvedValue(SAMPLE_FAVORITES)
    vi.mocked(meApi.deleteFavorite).mockResolvedValue({ deleted: true })

    vi.mocked(shareApi.get).mockResolvedValue(SAMPLE_USER)
    vi.mocked(shareApi.history).mockResolvedValue(EMPTY_HISTORY)
    vi.mocked(shareApi.favorites).mockResolvedValue(SAMPLE_FAVORITES)
    vi.mocked(shareApi.deleteFavorite).mockResolvedValue({ deleted: true })
  })

  it('MyAccountView 在观影记录页签中支持切换到「想看收藏」、按类型筛选与移除', async () => {
    const wrapper = mount(MyAccountView)
    await flushPromises()

    // Switch to Tab 2 (观影记录)
    const historyTab = wrapper.findAll('[role="tab"]').find(b => b.text().includes('观影记录'))
    expect(historyTab).toBeTruthy()
    await historyTab!.trigger('click')
    await flushPromises()

    // Switch sub-tab to 想看收藏
    const favSubTab = wrapper.findAll('button').find(b => b.text().includes('想看收藏'))
    expect(favSubTab).toBeTruthy()
    await favSubTab!.trigger('click')
    await flushPromises()

    expect(wrapper.text()).toContain('我的想看收藏')
    expect(wrapper.text()).toContain('沙丘')
    expect(wrapper.text()).toContain('人生切割术')
    expect(wrapper.text()).toContain('电影')
    expect(wrapper.text()).toContain('剧集')

    // Click '剧集' type filter pill
    const seriesPill = wrapper.findAll('.wh-pill').find(b => b.text() === '剧集')
    expect(seriesPill).toBeTruthy()
    await seriesPill!.trigger('click')
    await flushPromises()
    expect(meApi.favorites).toHaveBeenLastCalledWith(expect.objectContaining({ type: 'series', offset: 0 }))

    // Click remove button on first favorite
    const delBtn = wrapper.find('button[aria-label="移出收藏清单"]')
    expect(delBtn.exists()).toBe(true)
    await delBtn.trigger('click')
    await flushPromises()
    expect(meApi.deleteFavorite).toHaveBeenCalledWith(201)
  })

  it('ShareUserDetail 双栏工作台支持切换查看并移除用户的跨服收藏清单', async () => {
    const wrapper = mount(ShareUserDetail, {
      props: {
        open: true,
        inline: true,
        user: SAMPLE_USER,
        users: [SAMPLE_USER],
        sites: SAMPLE_SITES,
      },
    })
    await flushPromises()

    const favSubBtn = wrapper.findAll('.seg-mini button').find(b => b.text().includes('收藏清单'))
    expect(favSubBtn).toBeTruthy()
    await favSubBtn!.trigger('click')
    await flushPromises()

    expect(wrapper.text()).toContain('沙丘')
    expect(wrapper.text()).toContain('人生切割术')

    const movieBtn = wrapper.findAll('.hist-filter-right .seg-mini button').find(b => b.text() === '电影')
    expect(movieBtn).toBeTruthy()
    await movieBtn!.trigger('click')
    await flushPromises()
    expect(shareApi.favorites).toHaveBeenLastCalledWith(7, expect.objectContaining({ type: 'movie', offset: 0 }))

    const delBtn = wrapper.find('button[aria-label="移除收藏"]')
    expect(delBtn.exists()).toBe(true)
    await delBtn.trigger('click')
    await flushPromises()
    expect(shareApi.deleteFavorite).toHaveBeenCalledWith(7, 201)
  })
})
