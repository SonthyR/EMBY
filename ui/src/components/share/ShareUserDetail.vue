<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import {
  ArrowLeft,
  ArrowUpToLine,
  CheckCircle2,
  Copy,
  Eye,
  EyeOff,
  GripVertical,
  Heart,
  History,
  MonitorSmartphone,
  Pencil,
  Plus,
  Search,
  Trash2,
  X,
} from '@lucide/vue'
import UiDrawer from '@/components/ui/UiDrawer.vue'
import UiButton from '@/components/ui/UiButton.vue'
import UiProgress from '@/components/ui/UiProgress.vue'
import {
  shareApi,
  shareUserToInput,
  type DanmakuSource,
  type ShareFavoriteItem,
  type ShareFavoritesResponse,
  type ShareSession,
  type ShareUser,
  type Site,
  type WatchHistoryItem,
  type WatchHistoryResponse,
} from '@/api'
import { confirm } from '@/stores/confirm'
import { errorMessage, toast } from '@/stores/toast'
import { copyText, dateOnly, daysUntil, formatBytes, relativeTime } from '@/utils/format'
import { STATUS_LABEL, STATUS_TONE } from './shareStatus'

interface DraftSite {
  site_id: number
  site_account_id: number
}

type DetailTab = 'history' | 'sites' | 'devices'

const HISTORY_PAGE_SIZE = 10

const props = withDefaults(
  defineProps<{
    open: boolean
    inline?: boolean
    user: ShareUser | null
    users?: ShareUser[]
    sites?: Site[]
    danmakuSources?: DanmakuSource[]
  }>(),
  { inline: false, users: () => [], sites: () => [], danmakuSources: () => [] },
)
const emit = defineEmits<{
  close: []
  edit: []
  changed: []
  deleted: []
  copyShare: []
  selectUser: [userId: number]
}>()

const detail = ref<ShareUser | null>(null)
const draftSites = ref<DraftSite[]>([])
const baselineAccounts = ref<Record<number, number>>({})
const busy = ref('')
const reveal = ref(false)
const activeTab = ref<DetailTab>(props.inline ? 'history' : 'sites')
const draggingIdx = ref<number | null>(null)
const dragOverIdx = ref<number | null>(null)
const dragListEl = ref<HTMLElement | null>(null)

// Watch history & favorites sub-view state with search, filter & pagination
const historySubTab = ref<'history' | 'favorites'>('history')
const watchHistory = ref<WatchHistoryResponse | null>(null)
const historyLoading = ref(false)
const historyBusy = ref(false)
const historyQuery = ref('')
const historyStatus = ref<'all' | 'watching' | 'played'>('all')
const historySiteId = ref<number>(0)
const historyPage = ref(1)

const userFavorites = ref<ShareFavoritesResponse | null>(null)
const favoritesLoading = ref(false)
const favoritesBusy = ref(false)
const favoritesQuery = ref('')
const favoritesType = ref<'all' | 'movie' | 'series' | 'episode'>('all')
const favoritesSiteId = ref<number>(0)
const favoritesPage = ref(1)

let detailReqGen = 0
let historyReqGen = 0
let historySearchTimer: ReturnType<typeof setTimeout> | undefined
let favoritesReqGen = 0
let favoritesSearchTimer: ReturnType<typeof setTimeout> | undefined
let suppressFilterSearchWatch = false

onBeforeUnmount(() => {
  clearTimeout(historySearchTimer)
  clearTimeout(favoritesSearchTimer)
})

async function loadWatchHistory(userId: number, resetPage = false) {
  if (resetPage) historyPage.value = 1
  const gen = ++historyReqGen
  historyLoading.value = true
  try {
    const res = await shareApi.history(userId, {
      site_id: historySiteId.value || undefined,
      status: historyStatus.value !== 'all' ? historyStatus.value : undefined,
      q: historyQuery.value.trim() || undefined,
      limit: HISTORY_PAGE_SIZE,
      offset: (historyPage.value - 1) * HISTORY_PAGE_SIZE,
    })
    if (gen !== historyReqGen || !props.open || detail.value?.id !== userId) return
    if (historySiteId.value > 0 && (res.total || 0) === 0 && !(res.sites || []).some(s => s.site_id === historySiteId.value)) {
      historySiteId.value = 0
      return await loadWatchHistory(userId, true)
    }
    const maxPage = Math.max(1, Math.ceil((res.total || 0) / HISTORY_PAGE_SIZE))
    if (historyPage.value > maxPage) {
      historyPage.value = maxPage
      return await loadWatchHistory(userId, false)
    }
    watchHistory.value = res
  } catch {
    if (gen === historyReqGen) watchHistory.value = null
  } finally {
    if (gen === historyReqGen) historyLoading.value = false
  }
}

watch(historyQuery, () => {
  if (suppressFilterSearchWatch) return
  clearTimeout(historySearchTimer)
  historySearchTimer = setTimeout(() => {
    if (detail.value) loadWatchHistory(detail.value.id, true)
  }, 240)
})

function setHistoryStatus(next: 'all' | 'watching' | 'played') {
  if (historyStatus.value === next) return
  historyStatus.value = next
  if (detail.value) loadWatchHistory(detail.value.id, true)
}

function onHistorySiteChange(event: Event) {
  historySiteId.value = Number((event.target as HTMLSelectElement).value) || 0
  if (detail.value) loadWatchHistory(detail.value.id, true)
}

function stepHistoryPage(delta: number) {
  const next = historyPage.value + delta
  if (next < 1 || next > historyTotalPages.value) return
  historyPage.value = next
  if (detail.value) loadWatchHistory(detail.value.id, false)
}

const historyTotalPages = computed(() => Math.max(1, Math.ceil((watchHistory.value?.total || 0) / HISTORY_PAGE_SIZE)))

async function loadUserFavorites(userId: number, resetPage = false) {
  if (typeof shareApi.favorites !== 'function') return
  if (resetPage) favoritesPage.value = 1
  const gen = ++favoritesReqGen
  favoritesLoading.value = true
  try {
    const res = await shareApi.favorites(userId, {
      site_id: favoritesSiteId.value || undefined,
      type: favoritesType.value !== 'all' ? favoritesType.value : undefined,
      q: favoritesQuery.value.trim() || undefined,
      limit: HISTORY_PAGE_SIZE,
      offset: (favoritesPage.value - 1) * HISTORY_PAGE_SIZE,
    })
    if (gen !== favoritesReqGen || !props.open || detail.value?.id !== userId) return
    if (favoritesSiteId.value > 0 && (res.total || 0) === 0 && !(res.sites || []).some(s => s.site_id === favoritesSiteId.value)) {
      favoritesSiteId.value = 0
      return await loadUserFavorites(userId, true)
    }
    const maxPage = Math.max(1, Math.ceil((res.total || 0) / HISTORY_PAGE_SIZE))
    if (favoritesPage.value > maxPage) {
      favoritesPage.value = maxPage
      return await loadUserFavorites(userId, false)
    }
    userFavorites.value = res
  } catch {
    if (gen === favoritesReqGen) userFavorites.value = null
  } finally {
    if (gen === favoritesReqGen) favoritesLoading.value = false
  }
}

watch(favoritesQuery, () => {
  if (suppressFilterSearchWatch) return
  clearTimeout(favoritesSearchTimer)
  favoritesSearchTimer = setTimeout(() => {
    if (detail.value) loadUserFavorites(detail.value.id, true)
  }, 240)
})

function setFavoritesType(next: 'all' | 'movie' | 'series' | 'episode') {
  if (favoritesType.value === next) return
  favoritesType.value = next
  if (detail.value) loadUserFavorites(detail.value.id, true)
}

function onFavoritesSiteChange(event: Event) {
  favoritesSiteId.value = Number((event.target as HTMLSelectElement).value) || 0
  if (detail.value) loadUserFavorites(detail.value.id, true)
}

function stepFavoritesPage(delta: number) {
  const next = favoritesPage.value + delta
  if (next < 1 || next > favoritesTotalPages.value) return
  favoritesPage.value = next
  if (detail.value) loadUserFavorites(detail.value.id, false)
}

const favoritesTotalPages = computed(() => Math.max(1, Math.ceil((userFavorites.value?.total || 0) / HISTORY_PAGE_SIZE)))

function formatFavoriteTitle(item: ShareFavoriteItem): string {
  if (item.item_type === 'Episode' && item.series_name) {
    const ep = item.episode_number ? ` S${String(item.season_number || 0).padStart(2, '0')}E${String(item.episode_number).padStart(2, '0')}` : ''
    return item.title && item.title !== item.series_name ? `${item.series_name}${ep} · ${item.title}` : `${item.series_name}${ep}`
  }
  return item.title || item.item_id
}

function favoriteTypeLabel(itemType: string): string {
  switch ((itemType || '').toLowerCase()) {
    case 'movie':
      return '电影'
    case 'series':
      return '剧集'
    case 'episode':
      return '单集'
    case 'season':
      return '季'
    case 'boxset':
      return '合集'
    default:
      return itemType || '影片'
  }
}

async function clearUserFavorites() {
  const u = detail.value
  if (!u || favoritesBusy.value || typeof shareApi.clearFavorites !== 'function') return
  if (
    !(await confirm({
      title: `清空 ${u.username} 的收藏清单？`,
      message: '会清空该账号保存在云渡的跨服收藏 / 想看清单，操作不可撤销。',
      confirmText: '清空',
      danger: true,
    }))
  )
    return
  favoritesBusy.value = true
  try {
    await shareApi.clearFavorites(u.id)
    toast.success('已清空收藏清单')
    await loadUserFavorites(u.id, true)
  } catch (error) {
    toast.error(errorMessage(error))
  } finally {
    favoritesBusy.value = false
  }
}

async function removeUserFavoriteItem(item: ShareFavoriteItem) {
  const u = detail.value
  if (!u || favoritesBusy.value || typeof shareApi.deleteFavorite !== 'function') return
  favoritesBusy.value = true
  try {
    await shareApi.deleteFavorite(u.id, item.id)
    await loadUserFavorites(u.id, false)
  } catch (error) {
    toast.error(errorMessage(error))
  } finally {
    favoritesBusy.value = false
  }
}

function formatWatchDuration(seconds: number): string {
  if (!seconds || seconds <= 0) return '0 分钟'
  const h = Math.floor(seconds / 3600)
  const m = Math.floor((seconds % 3600) / 60)
  if (h > 0) return m > 0 ? `${h} 小时 ${m} 分钟` : `${h} 小时`
  return `${Math.max(1, m)} 分钟`
}

function formatTicks(ticks: number): string {
  const sec = Math.max(0, Math.floor((ticks || 0) / 10_000_000))
  const h = Math.floor(sec / 3600)
  const m = Math.floor((sec % 3600) / 60)
  const s = sec % 60
  const pad = (v: number) => String(v).padStart(2, '0')
  return h > 0 ? `${pad(h)}:${pad(m)}:${pad(s)}` : `${pad(m)}:${pad(s)}`
}

function formatHistoryTitle(item: WatchHistoryItem): string {
  if (item.item_type === 'Episode' && item.series_name) {
    const ep = item.episode_number ? ` S${String(item.season_number || 0).padStart(2, '0')}E${String(item.episode_number).padStart(2, '0')}` : ''
    return item.title && item.title !== item.series_name ? `${item.series_name}${ep} · ${item.title}` : `${item.series_name}${ep}`
  }
  return item.title || item.item_id
}

async function toggleIsolateWatchHistory() {
  const u = detail.value
  if (!u || busy.value) return
  const next = !u.isolate_watch_history
  const ok = await run(
    'isolate-watch',
    () => shareApi.update(u.id, shareUserToInput(u, { isolate_watch_history: next })),
    next ? '已开启独立观影进度（播放器隔离）' : '已关闭独立观影进度',
  )
  if (ok && detail.value) loadWatchHistory(detail.value.id, false)
}

async function toggleUserHistoryPlayed(item: WatchHistoryItem) {
  const u = detail.value
  if (!u || historyBusy.value) return
  historyBusy.value = true
  try {
    await shareApi.toggleHistoryPlayed(u.id, item.id, !item.played)
    toast.success(item.played ? '已改回在追' : '已标记为已看完')
    await loadWatchHistory(u.id, false)
  } catch (error) {
    toast.error(errorMessage(error))
  } finally {
    historyBusy.value = false
  }
}

async function clearUserHistory() {
  const u = detail.value
  if (!u || historyBusy.value) return
  if (
    !(await confirm({
      title: `清空 ${u.username} 的观影记录？`,
      message: '会清空该账号保存在云渡的观影历史与独立播放进度，操作不可撤销。',
      confirmText: '清空',
      danger: true,
    }))
  )
    return
  historyBusy.value = true
  try {
    await shareApi.clearHistory(u.id)
    toast.success('已清空观影记录')
    await loadWatchHistory(u.id, true)
  } catch (error) {
    toast.error(errorMessage(error))
  } finally {
    historyBusy.value = false
  }
}

async function removeUserHistoryItem(item: WatchHistoryItem) {
  const u = detail.value
  if (!u || historyBusy.value) return
  historyBusy.value = true
  try {
    await shareApi.deleteHistory(u.id, item.id)
    await loadWatchHistory(u.id, false)
  } catch (error) {
    toast.error(errorMessage(error))
  } finally {
    historyBusy.value = false
  }
}

const siteMap = computed(() => new Map(props.sites.map(s => [s.id, s])))

const assignedSites = computed(() =>
  draftSites.value
    .map(d => ({ draft: d, site: siteMap.value.get(d.site_id) }))
    .filter((entry): entry is { draft: DraftSite; site: Site } => !!entry.site),
)

const unassignedSites = computed(() => {
  const assignedSet = new Set(draftSites.value.map(d => d.site_id))
  return props.sites.filter(s => !assignedSet.has(s.id))
})

const assignedDanmakuIds = computed(() => new Set(detail.value?.danmaku_source_ids || []))
const assignedDanmakuList = computed(() =>
  props.danmakuSources
    .map((source, idx) => ({ source, rank: idx + 1 }))
    .filter(row => assignedDanmakuIds.value.has(row.source.id)),
)
const enabledAssignedDanmakuCount = computed(() => assignedDanmakuList.value.filter(r => r.source.enabled).length)
const unifiedDanmakuUrl = computed(() => {
  if (!detail.value || enabledAssignedDanmakuCount.value === 0) return ''
  return detail.value.danmaku_url || detail.value.danmaku_sources?.[0]?.url || ''
})
const unassignedDanmakuList = computed(() => props.danmakuSources.filter(d => !assignedDanmakuIds.value.has(d.id)))
const unassignedEnabledDanmakuList = computed(() => unassignedDanmakuList.value.filter(d => d.enabled))

async function assignDanmaku(dm: DanmakuSource) {
  const u = detail.value
  if (!u || busy.value) return
  const nextIds = [...new Set([...(u.danmaku_source_ids || []), dm.id])]
  await run(`dm-add-${dm.id}`, () => shareApi.update(u.id, shareUserToInput(u, { danmaku_source_ids: nextIds })), `已分配弹幕「${dm.name}」`)
}

async function assignAllDanmaku() {
  const u = detail.value
  if (!u || busy.value || !unassignedEnabledDanmakuList.value.length) return
  const nextIds = [...new Set([...(u.danmaku_source_ids || []), ...unassignedEnabledDanmakuList.value.map(d => d.id)])]
  await run('dm-add-all', () => shareApi.update(u.id, shareUserToInput(u, { danmaku_source_ids: nextIds })), '已分配全部启用弹幕源')
}

async function unassignDanmaku(dm: DanmakuSource) {
  const u = detail.value
  if (!u || busy.value) return
  const nextIds = (u.danmaku_source_ids || []).filter(id => id !== dm.id)
  await run(`dm-rm-${dm.id}`, () => shareApi.update(u.id, shareUserToInput(u, { danmaku_source_ids: nextIds })), `已取消分配「${dm.name}」`)
}

function syncDraftSites(u: ShareUser | null) {
  const next: DraftSite[] = []
  const accountsMap: Record<number, number> = {}
  for (const s of u?.sites || []) {
    const acct = s.site_account_id || 0
    accountsMap[s.site_id] = acct
    next.push({ site_id: s.site_id, site_account_id: acct })
  }
  baselineAccounts.value = accountsMap
  draftSites.value = next
}

const sitesDirty = computed(() => {
  const orig = detail.value?.sites || []
  if (draftSites.value.length !== orig.length) return true
  return draftSites.value.some(
    (d, i) => d.site_id !== orig[i].site_id || (d.site_account_id || 0) !== (orig[i].site_account_id || 0),
  )
})

watch(
  () => [props.open, props.user] as const,
  async ([open, user], prev) => {
    const gen = ++detailReqGen
    if (!open || !user) return
    const userChanged = !prev?.[0] || detail.value?.id !== user.id
    if (detail.value?.id !== user.id) {
      clearTimeout(historySearchTimer)
      clearTimeout(favoritesSearchTimer)
      suppressFilterSearchWatch = true
      reveal.value = false
      historySubTab.value = 'history'
      watchHistory.value = null
      historyQuery.value = ''
      historyStatus.value = 'all'
      historySiteId.value = 0
      historyPage.value = 1
      userFavorites.value = null
      favoritesQuery.value = ''
      favoritesType.value = 'all'
      favoritesSiteId.value = 0
      favoritesPage.value = 1
      queueMicrotask(() => {
        suppressFilterSearchWatch = false
      })
      if (!props.inline) activeTab.value = 'sites'
    }
    const prevDetail = detail.value?.id === user.id ? detail.value : null
    detail.value = {
      ...user,
      password: user.password ?? prevDetail?.password,
      sessions: prevDetail?.sessions,
    }
    if (userChanged || !sitesDirty.value) syncDraftSites(detail.value)
    loadWatchHistory(user.id, false)
    loadUserFavorites(user.id, false)
    try {
      const fresh = await shareApi.get(user.id)
      if (gen !== detailReqGen || !props.open || detail.value?.id !== user.id) return
      detail.value = fresh
      if (userChanged || !sitesDirty.value) syncDraftSites(fresh)
    } catch {
      /* list data is enough */
    }
  },
  { immediate: true },
)

const expiry = computed(() => {
  const u = detail.value
  if (!u?.expires_at) return { text: '永久有效', sub: '' }
  const days = daysUntil(u.expires_at)
  return { text: dateOnly(u.expires_at), sub: days === null ? '' : days < 0 ? '已过期' : days === 0 ? '今天到期' : `还剩 ${days} 天` }
})

async function run(key: string, action: () => Promise<unknown>, success: string): Promise<boolean> {
  const gen = ++detailReqGen
  const targetUserId = detail.value?.id
  busy.value = key
  try {
    await action()
    toast.success(success)
    emit('changed')
    if (targetUserId) {
      const fresh = await shareApi.get(targetUserId)
      if (gen === detailReqGen && props.open && detail.value?.id === targetUserId) {
        detail.value = fresh
      }
    }
    return true
  } catch (error) {
    toast.error(errorMessage(error))
    return false
  } finally {
    if (busy.value === key) busy.value = ''
  }
}

const toggle = () => {
  const u = detail.value!
  return run('toggle', () => shareApi.update(u.id, shareUserToInput(u, { enabled: !u.enabled })), u.enabled ? '已停用，在线设备已断开' : '已启用')
}
const renew = (days: number) => run('renew', () => shareApi.renew(detail.value!.id, days), days === 365 ? '已续期 1 年' : `已续期 ${days} 天`)
async function resetTraffic() {
  if (await confirm({ title: '清零已用流量？', message: '本周期的已用流量会归零，额度重新计算。', confirmText: '清零' }))
    run('reset', () => shareApi.resetTraffic(detail.value!.id), '已清零')
}
async function resetDanmakuToken() {
  const u = detail.value
  if (!u) return
  if (
    await confirm({
      title: `重置 ${u.username} 的弹幕链接？`,
      message: '旧的专属弹幕地址会立即失效，需在播放器中重新粘贴新地址；其他分享账号不受影响。',
      confirmText: '重置链接',
    })
  ) {
    await run('reset-danmaku', () => shareApi.resetDanmakuToken(u.id), '专属弹幕链接已重置')
  }
}
async function copyDanmakuURL(url: string) {
  if (url && (await copyText(url))) toast.success('专属弹幕地址已复制')
}
const kick = () => run('kick', () => shareApi.kick(detail.value!.id), '已断开所有设备')
async function kickOne(session: ShareSession) {
  if (!detail.value || !session.session_id) return
  await run(`kick-${session.session_id}`, () => shareApi.kickSession(detail.value!.id, session.session_id!), `已断开「${session.device_name || '该设备'}」`)
}
async function remove() {
  const u = detail.value!
  if (u.is_admin) {
    toast.error('管理员自用账号受保护，请先取消管理员标记后再删除')
    return
  }
  if (!(await confirm({ title: `删除 ${u.username}？`, message: '在线设备会立刻断开。这个操作无法撤销。', confirmText: '删除', danger: true }))) return
  busy.value = 'delete'
  try {
    await shareApi.remove(u.id)
    toast.success('已删除')
    emit('deleted')
  } catch (error) {
    toast.error(errorMessage(error))
  } finally {
    busy.value = ''
  }
}
async function toggleAdminOwner() {
  const u = detail.value
  if (!u || busy.value) return
  if (u.is_admin) {
    if (
      !(await confirm({
        title: `取消 ${u.username} 的管理员自用标记？`,
        message: '取消后该账号恢复为普通分享账号（保留当前密码与站点配置），可正常删除。',
        confirmText: '取消标记',
      }))
    ) {
      return
    }
    await run('admin-owner', () => shareApi.setAdminOwner(u.id, { is_admin: false }), '已取消管理员自用标记')
    return
  }
  if (
    !(await confirm({
      title: `将 ${u.username} 设为管理员自用账号？`,
      message: '会保留当前用户名、独立观影密码、历史流量与已登录设备，并自动开启「全部站点跟随」、永久有效、不限流不限设备且置顶保护。',
      confirmText: '设为管理员自用',
    }))
  ) {
    return
  }
  const ok = await run('admin-owner', () => shareApi.setAdminOwner(u.id, { is_admin: true, all_sites: true }), '已设为管理员自用账号')
  if (ok && detail.value?.id === u.id) {
    syncDraftSites(detail.value)
  }
}
async function copyPassword() {
  if (detail.value?.password && (await copyText(detail.value.password))) toast.success('密码已复制')
}
async function copyRouteURL() {
  const url = detail.value?.route_url || detail.value?.route_prefix
  if (url && (await copyText(url))) toast.success('专属地址已复制')
}

function addDraftSite(site: Site) {
  if (busy.value) return
  if (draftSites.value.some(d => d.site_id === site.id)) return
  const acct = baselineAccounts.value[site.id] || 0
  draftSites.value = [...draftSites.value, { site_id: site.id, site_account_id: acct }]
}

function removeDraftSite(site: Site) {
  if (busy.value) return
  if (detail.value?.all_sites) {
    toast.error('已开启「自动跟随全部站点」，如需单独移出请先在编辑中关闭该开关')
    return
  }
  const remaining = draftSites.value.filter(s => s.site_id !== site.id)
  if (!remaining.length) {
    toast.error('至少保留一个源站')
    return
  }
  if (detail.value?.route_prefix && site.enabled && !remaining.some(item => siteMap.value.get(item.site_id)?.enabled)) {
    toast.error('专属入口账号至少保留一个已启用源站')
    return
  }
  draftSites.value = remaining
}

function reorderDraft(fromIndex: number, toIndex: number) {
  if (fromIndex === toIndex || fromIndex < 0 || toIndex < 0) return
  if (fromIndex >= draftSites.value.length || toIndex >= draftSites.value.length) return
  const next = [...draftSites.value]
  const [moved] = next.splice(fromIndex, 1)
  next.splice(toIndex, 0, moved)
  draftSites.value = next
}

function promoteDraftSite(siteId: number) {
  if (!siteMap.value.get(siteId)?.enabled) {
    toast.error('已停用的源站无法设为首选生效站')
    return
  }
  const idx = draftSites.value.findIndex(s => s.site_id === siteId)
  if (idx > 0) reorderDraft(idx, 0)
}

function onDragStart(index: number, event: DragEvent) {
  if (busy.value || draftSites.value.length < 2) return
  draggingIdx.value = index
  dragOverIdx.value = index
  if (event.dataTransfer) {
    event.dataTransfer.effectAllowed = 'move'
    event.dataTransfer.setData('text/plain', String(index))
  }
}

function onDragOver(index: number, event: DragEvent) {
  event.preventDefault()
  if (draggingIdx.value === null) return
  dragOverIdx.value = index
  if (draggingIdx.value !== index) {
    reorderDraft(draggingIdx.value, index)
    draggingIdx.value = index
  }
}

function onDragEnd() {
  draggingIdx.value = null
  dragOverIdx.value = null
}

function onTouchStart(index: number) {
  if (busy.value || draftSites.value.length < 2) return
  draggingIdx.value = index
  dragOverIdx.value = index
}

function onTouchMove(event: TouchEvent) {
  if (draggingIdx.value === null || !dragListEl.value) return
  if (event.cancelable) event.preventDefault()
  const touch = event.touches[0]
  if (!touch) return
  const rows = Array.from(dragListEl.value.querySelectorAll<HTMLElement>('[data-drag-row]'))
  for (let i = 0; i < rows.length; i++) {
    const rect = rows[i].getBoundingClientRect()
    if (touch.clientY >= rect.top && touch.clientY <= rect.bottom) {
      dragOverIdx.value = i
      if (i !== draggingIdx.value) {
        reorderDraft(draggingIdx.value, i)
        draggingIdx.value = i
      }
      break
    }
  }
}

function onTouchEnd() {
  draggingIdx.value = null
  dragOverIdx.value = null
}

function resetDraftSites() {
  syncDraftSites(detail.value)
}

async function saveSites() {
  const u = detail.value
  if (!u || !draftSites.value.length) return
  if (u.route_prefix && draftSites.value.length > 0 && !siteMap.value.get(draftSites.value[0].site_id)?.enabled) {
    toast.error('首选生效 Emby 源站必须为已启用状态，请拖入已启用的源站到首位')
    return
  }
  const msg = u.route_prefix ? '首选 Emby 服已保存（客户端回首页下拉刷新即可无感切换）' : '首选 Emby 服与源站分配已保存'
  const ok = await run('sites', () => shareApi.update(u.id, shareUserToInput(u, { sites: draftSites.value })), msg)
  if (ok && detail.value?.id === u.id) {
    syncDraftSites(detail.value)
  }
}

function onSwitchUser(event: Event) {
  const nextId = Number((event.target as HTMLSelectElement).value)
  if (nextId && nextId !== detail.value?.id) emit('selectUser', nextId)
}
</script>

<template>
  <!-- Mode A: Full Dual-Column Workspace (inline) -->
  <div v-if="inline && open && detail" class="ws">
    <div class="ws-topbar">
      <div class="ws-crumb">
        <UiButton size="sm" variant="secondary" @click="emit('close')"><ArrowLeft />账号列表</UiButton>
        <span class="crumb-sep">/</span>
        <select
          v-if="users.length > 1"
          class="select ws-switcher"
          :value="detail.id"
          aria-label="快捷切换分享账号"
          @change="onSwitchUser"
        >
          <option v-for="u in users" :key="u.id" :value="u.id">
            {{ u.username }}{{ u.is_admin ? '（管理员）' : '' }} · {{ STATUS_LABEL[u.status] }}
          </option>
        </select>
        <strong v-else class="ws-title-inline">{{ detail.username }}</strong>
      </div>
      <div class="ws-top-acts">
        <UiButton size="sm" variant="primary" @click="emit('copyShare')"><Copy />复制分享信息</UiButton>
        <UiButton size="sm" variant="secondary" :disabled="!!busy" @click="emit('edit')"><Pencil />编辑资料</UiButton>
      </div>
    </div>

    <div class="ws-grid">
      <!-- Left Fixed Profile Card -->
      <aside class="ws-side">
        <div class="ws-card profile-card">
          <div class="profile-head">
            <div class="profile-title-wrap">
              <h2>{{ detail.username }}</h2>
              <div class="profile-badges">
                <span v-if="detail.is_admin" class="admin-pill">管理员自用</span>
                <span class="status-pill" :class="STATUS_TONE[detail.status]">
                  <span class="dot" :class="STATUS_TONE[detail.status]" />
                  {{ STATUS_LABEL[detail.status] }}
                </span>
              </div>
            </div>
          </div>

          <section class="usage-card">
            <div class="usage-row">
              <span class="faint">本周期已用流量</span>
              <span class="big num">{{ formatBytes(detail.traffic_used) }}</span>
            </div>
            <div class="faint">
              {{ detail.traffic_quota ? `总额度 ${formatBytes(detail.traffic_quota)}` : '流量不限' }}
              <template v-if="detail.next_reset_at"> · {{ detail.next_reset_at }} 重置</template>
            </div>
            <UiProgress v-if="detail.traffic_quota" :value="detail.traffic_used" :max="detail.traffic_quota" />
          </section>

          <dl class="props">
            <div v-if="detail.route_prefix">
              <dt>专属地址</dt>
              <dd class="secret">
                <span class="mono">{{ detail.route_url || detail.route_prefix }}</span>
                <button type="button" aria-label="复制专属地址" @click="copyRouteURL"><Copy /></button>
              </dd>
            </div>
            <div v-if="detail.route_prefix && detail.active_site_name">
              <dt>当前生效</dt>
              <dd><span class="active-chip">{{ detail.active_site_name }}</span></dd>
            </div>
            <div>
              <dt>到期时间</dt>
              <dd>{{ expiry.text }}<span v-if="expiry.sub" class="faint"> · {{ expiry.sub }}</span></dd>
            </div>
            <div>
              <dt>设备 / 并发</dt>
              <dd class="num">
                {{ detail.session_count }}{{ detail.max_devices ? `/${detail.max_devices}` : '' }} 台 ·
                {{ detail.active_streams || 0 }}{{ detail.max_concurrent_streams ? `/${detail.max_concurrent_streams}` : '' }} 路播
              </dd>
            </div>
            <div><dt>全局限速</dt><dd>{{ detail.speed_limit ? `${detail.speed_limit} Mbps` : '不限' }}</dd></div>
            <div><dt>独立进度</dt><dd>{{ detail.isolate_watch_history ? '跨服统一（进度+收藏）' : '共用源站进度' }}</dd></div>
            <div>
              <dt>登录密码</dt>
              <dd class="secret">
                <span class="mono">{{ reveal ? detail.password || '无法读取' : '••••••••' }}</span>
                <button type="button" :aria-label="reveal ? '隐藏' : '显示'" @click="reveal = !reveal">
                  <EyeOff v-if="reveal" /><Eye v-else />
                </button>
                <button v-if="detail.password" type="button" aria-label="复制密码" @click="copyPassword"><Copy /></button>
              </dd>
            </div>
            <div v-if="detail.danmaku_sources?.length">
              <dt>专属弹幕</dt>
              <dd class="dm-links">
                <div v-for="dm in detail.danmaku_sources" :key="dm.id" class="secret">
                  <span class="mono" :title="dm.url">{{ dm.name }}：{{ dm.url }}</span>
                  <button type="button" aria-label="复制弹幕地址" @click="copyDanmakuURL(dm.url)"><Copy /></button>
                </div>
              </dd>
            </div>
            <div v-if="detail.note"><dt>备注信息</dt><dd>{{ detail.note }}</dd></div>
          </dl>

          <!-- Compact 2x4 Quick Operations -->
          <div class="ops-section">
            <h3>快捷操作</h3>
            <div class="ops-grid">
              <button type="button" :disabled="!!busy" @click="renew(30)">续期 +30 天</button>
              <button type="button" :disabled="!!busy" @click="renew(365)">续期 +1 年</button>
              <button type="button" :disabled="!!busy" @click="resetTraffic">清零流量</button>
              <button type="button" :disabled="!!busy || !detail.session_count" @click="kick">断开全部设备</button>
              <button type="button" :disabled="!!busy" @click="toggleIsolateWatchHistory">
                {{ detail.isolate_watch_history ? '关闭独立进度' : '开启独立进度' }}
              </button>
              <button type="button" :disabled="!!busy" @click="resetDanmakuToken">重置弹幕链接</button>
              <button type="button" :disabled="!!busy" @click="toggleAdminOwner">
                {{ detail.is_admin ? '取消管理员标记' : '设为管理员自用' }}
              </button>
              <button type="button" :disabled="!!busy" @click="toggle">{{ detail.enabled ? '停用账号' : '启用账号' }}</button>
            </div>
            <button v-if="!detail.is_admin" type="button" class="ops-danger" :disabled="!!busy" @click="remove">删除该分享账号</button>
          </div>
        </div>
      </aside>

      <!-- Right Tabbed Workspace -->
      <section class="ws-card ws-main">
        <div class="ws-tabs no-scrollbar" role="tablist" aria-label="账号详情工作区">
          <button
            type="button"
            role="tab"
            :aria-selected="activeTab === 'history'"
            :class="{ on: activeTab === 'history' }"
            @click="activeTab = 'history'"
          >
            <span>观影记录</span>
            <span v-if="watchHistory?.summary?.total_items" class="tab-badge num">{{ watchHistory.summary.total_items }}</span>
          </button>
          <button
            type="button"
            role="tab"
            :aria-selected="activeTab === 'sites'"
            :class="{ on: activeTab === 'sites' }"
            @click="activeTab = 'sites'"
          >
            <span>源站与弹幕</span>
            <span class="tab-badge num">{{ assignedSites.length }}</span>
          </button>
          <button
            type="button"
            role="tab"
            :aria-selected="activeTab === 'devices'"
            :class="{ on: activeTab === 'devices' }"
            @click="activeTab = 'devices'"
          >
            <span>在线设备</span>
            <span class="tab-badge num">{{ detail.sessions?.length ?? detail.session_count }}</span>
          </button>
        </div>

        <div class="ws-body">
          <!-- Tab 1: Watch History & Unified Favorites -->
          <div v-if="activeTab === 'history'" class="tab-pane">
            <div class="pane-head">
              <div class="pane-title-row">
                <div class="seg-mini" role="tablist" aria-label="观影记录与收藏清单">
                  <button type="button" :class="{ on: historySubTab === 'history' }" @click="historySubTab = 'history'">
                    观影记录<template v-if="watchHistory?.summary?.total_items"> ({{ watchHistory.summary.total_items }})</template>
                  </button>
                  <button type="button" :class="{ on: historySubTab === 'favorites' }" @click="historySubTab = 'favorites'">
                    收藏清单<template v-if="userFavorites?.summary?.total_items"> ({{ userFavorites.summary.total_items }})</template>
                  </button>
                </div>
                <span class="all-sites-badge">
                  {{ detail.isolate_watch_history ? '跨服统一 · 进度与收藏独立' : '已记录观看与收藏行为' }}
                </span>
              </div>
              <UiButton
                v-if="historySubTab === 'history' && watchHistory?.summary?.total_items"
                size="sm"
                variant="ghost"
                :disabled="historyBusy"
                @click="clearUserHistory"
              >
                清空记录
              </UiButton>
              <UiButton
                v-else-if="historySubTab === 'favorites' && userFavorites?.summary?.total_items"
                size="sm"
                variant="ghost"
                :disabled="favoritesBusy"
                @click="clearUserFavorites"
              >
                清空收藏
              </UiButton>
            </div>

            <template v-if="historySubTab === 'history'">

            <div v-if="watchHistory?.summary" class="hist-stats">
              <div class="stat-box">
                <span class="faint">累计观看</span>
                <strong class="num">{{ watchHistory.summary.total_items }} 条</strong>
              </div>
              <div class="stat-box">
                <span class="faint">正在追</span>
                <strong class="num accent">{{ watchHistory.summary.watching_count }}</strong>
              </div>
              <div class="stat-box">
                <span class="faint">已看完</span>
                <strong class="num good">{{ watchHistory.summary.played_count }}</strong>
              </div>
              <div class="stat-box">
                <span class="faint">累计时长</span>
                <strong class="num">{{ formatWatchDuration(watchHistory.summary.total_watched_seconds) }}</strong>
              </div>
            </div>

            <div class="hist-filters">
              <label class="hist-search">
                <Search />
                <input
                  v-model="historyQuery"
                  type="search"
                  placeholder="搜索片名或剧集…"
                  aria-label="搜索观影记录"
                />
              </label>
              <div class="hist-filter-right">
                <div class="seg-mini" role="tablist" aria-label="按观看状态筛选">
                  <button type="button" :class="{ on: historyStatus === 'all' }" @click="setHistoryStatus('all')">全部</button>
                  <button type="button" :class="{ on: historyStatus === 'watching' }" @click="setHistoryStatus('watching')">在追</button>
                  <button type="button" :class="{ on: historyStatus === 'played' }" @click="setHistoryStatus('played')">已看完</button>
                </div>
                <select
                  v-if="watchHistory?.sites?.length"
                  class="select hist-site-sel"
                  :value="historySiteId"
                  aria-label="按站点筛选"
                  @change="onHistorySiteChange"
                >
                  <option :value="0">全部站点</option>
                  <option v-for="s in watchHistory.sites" :key="s.site_id" :value="s.site_id">
                    {{ s.site_name }} ({{ s.count }})
                  </option>
                </select>
              </div>
            </div>

            <p v-if="historyLoading && !watchHistory" class="faint none">正在加载观影记录…</p>
            <ul v-else-if="watchHistory?.items?.length" class="history-list">
              <li v-for="item in watchHistory.items" :key="item.id" class="history-row">
                <span class="hist-pct num" :class="{ done: item.played }">
                  <CheckCircle2 v-if="item.played" />
                  <template v-else>{{ item.progress_percent > 0 ? `${item.progress_percent}%` : '打开' }}</template>
                </span>
                <div class="history-main">
                  <span class="history-title" :title="formatHistoryTitle(item)">{{ formatHistoryTitle(item) }}</span>
                  <small class="faint">
                    {{ item.site_name }}
                    <template v-if="!item.played && item.position_ticks > 0">
                      · {{ formatTicks(item.position_ticks) }}<template v-if="item.runtime_ticks > 0"> / {{ formatTicks(item.runtime_ticks) }}</template>
                    </template>
                    <template v-else-if="item.played"> · 已看完</template>
                    <template v-if="item.last_played_at"> · {{ relativeTime(item.last_played_at) }}</template>
                  </small>
                  <div v-if="!item.played && item.progress_percent > 0" class="hist-bar">
                    <span :style="{ width: `${Math.min(100, item.progress_percent)}%` }" />
                  </div>
                </div>
                <div class="hist-acts">
                  <button
                    type="button"
                    class="hist-pill-btn"
                    :disabled="historyBusy"
                    :aria-label="item.played ? '改回在追' : '标记为已看'"
                    @click="toggleUserHistoryPlayed(item)"
                  >
                    {{ item.played ? '改未看' : '标已看' }}
                  </button>
                  <button
                    type="button"
                    class="kick-one"
                    :disabled="historyBusy"
                    title="删除记录"
                    aria-label="删除记录"
                    @click="removeUserHistoryItem(item)"
                  >
                    <Trash2 />
                  </button>
                </div>
              </li>
            </ul>
            <p v-else class="faint none">
              {{ historyQuery || historyStatus !== 'all' || historySiteId ? '没有匹配的观影记录' : '暂无观影记录' }}
            </p>

            <div v-if="watchHistory && watchHistory.total > HISTORY_PAGE_SIZE" class="hist-pager">
              <span class="faint num">共 {{ watchHistory.total }} 条 · 第 {{ historyPage }} / {{ historyTotalPages }} 页</span>
              <div class="pager-btns">
                <UiButton size="sm" variant="secondary" :disabled="historyPage <= 1 || historyLoading" @click="stepHistoryPage(-1)">上一页</UiButton>
                <UiButton size="sm" variant="secondary" :disabled="historyPage >= historyTotalPages || historyLoading" @click="stepHistoryPage(1)">下一页</UiButton>
              </div>
            </div>
            </template>

            <template v-else>
              <div v-if="userFavorites?.summary" class="hist-stats">
                <div class="stat-box">
                  <span class="faint">累计收藏</span>
                  <strong class="num">{{ userFavorites.summary.total_items }} 项</strong>
                </div>
                <div class="stat-box">
                  <span class="faint">电影</span>
                  <strong class="num accent">{{ userFavorites.summary.movie_count }}</strong>
                </div>
                <div class="stat-box">
                  <span class="faint">剧集</span>
                  <strong class="num good">{{ userFavorites.summary.series_count }}</strong>
                </div>
                <div class="stat-box">
                  <span class="faint">单集 / 其他</span>
                  <strong class="num">{{ userFavorites.summary.episode_count + userFavorites.summary.other_count }}</strong>
                </div>
              </div>

              <div class="hist-filters">
                <label class="hist-search">
                  <Search />
                  <input
                    v-model="favoritesQuery"
                    type="search"
                    placeholder="搜索收藏的片名或剧集…"
                    aria-label="搜索收藏清单"
                  />
                </label>
                <div class="hist-filter-right">
                  <div class="seg-mini" role="tablist" aria-label="按收藏类型筛选">
                    <button type="button" :class="{ on: favoritesType === 'all' }" @click="setFavoritesType('all')">全部</button>
                    <button type="button" :class="{ on: favoritesType === 'movie' }" @click="setFavoritesType('movie')">电影</button>
                    <button type="button" :class="{ on: favoritesType === 'series' }" @click="setFavoritesType('series')">剧集</button>
                    <button type="button" :class="{ on: favoritesType === 'episode' }" @click="setFavoritesType('episode')">单集</button>
                  </div>
                  <select
                    v-if="userFavorites?.sites?.length"
                    class="select hist-site-sel"
                    :value="favoritesSiteId"
                    aria-label="按站点筛选收藏"
                    @change="onFavoritesSiteChange"
                  >
                    <option :value="0">全部站点</option>
                    <option v-for="s in userFavorites.sites" :key="s.site_id" :value="s.site_id">
                      {{ s.site_name }} ({{ s.count }})
                    </option>
                  </select>
                </div>
              </div>

              <p v-if="favoritesLoading && !userFavorites" class="faint none">正在加载收藏清单…</p>
              <ul v-else-if="userFavorites?.items?.length" class="history-list">
                <li v-for="item in userFavorites.items" :key="item.id" class="history-row">
                  <span class="hist-pct fav-badge"><Heart /></span>
                  <div class="history-main">
                    <span class="history-title" :title="formatFavoriteTitle(item)">{{ formatFavoriteTitle(item) }}</span>
                    <small class="faint">
                      {{ favoriteTypeLabel(item.item_type) }} · {{ item.site_name }}
                      <template v-if="item.production_year"> · {{ item.production_year }}</template>
                      <template v-if="item.favorited_at"> · {{ relativeTime(item.favorited_at) }}</template>
                    </small>
                  </div>
                  <div class="hist-acts">
                    <button
                      type="button"
                      class="kick-one"
                      :disabled="favoritesBusy"
                      title="移除收藏"
                      aria-label="移除收藏"
                      @click="removeUserFavoriteItem(item)"
                    >
                      <Trash2 />
                    </button>
                  </div>
                </li>
              </ul>
              <p v-else class="faint none">
                {{ favoritesQuery || favoritesType !== 'all' || favoritesSiteId ? '没有匹配的收藏项' : '暂无跨服收藏记录' }}
              </p>

              <div v-if="userFavorites && userFavorites.total > HISTORY_PAGE_SIZE" class="hist-pager">
                <span class="faint num">共 {{ userFavorites.total }} 项 · 第 {{ favoritesPage }} / {{ favoritesTotalPages }} 页</span>
                <div class="pager-btns">
                  <UiButton size="sm" variant="secondary" :disabled="favoritesPage <= 1 || favoritesLoading" @click="stepFavoritesPage(-1)">上一页</UiButton>
                  <UiButton size="sm" variant="secondary" :disabled="favoritesPage >= favoritesTotalPages || favoritesLoading" @click="stepFavoritesPage(1)">下一页</UiButton>
                </div>
              </div>
            </template>
          </div>

          <!-- Tab 2: Sites & Danmaku -->
          <div v-else-if="activeTab === 'sites'" class="tab-pane">
            <section class="sub-block">
              <div class="block-head">
                <h3>首选 Emby 服与源站优先级<span v-if="detail.all_sites" class="all-sites-badge">全站点自动跟随</span></h3>
                <span class="faint hint">{{ assignedSites.length > 1 ? '按住拖拽排序 · 第 1 位为首选' : '点击下方可继续添加' }}</span>
              </div>

              <div
                v-if="assignedSites.length"
                ref="dragListEl"
                class="drag-list"
                @touchmove="onTouchMove"
                @touchend="onTouchEnd"
                @touchcancel="onTouchEnd"
              >
                <div
                  v-for="({ site }, index) in assignedSites"
                  :key="site.id"
                  data-drag-row
                  class="drag-row"
                  :class="{
                    first: index === 0,
                    off: !site.enabled,
                    draggable: assignedSites.length > 1 && !busy,
                    dragging: draggingIdx === index,
                    over: dragOverIdx === index && draggingIdx !== null && draggingIdx !== index,
                  }"
                  :draggable="assignedSites.length > 1 && !busy"
                  @dragstart="onDragStart(index, $event)"
                  @dragover="onDragOver(index, $event)"
                  @dragend="onDragEnd"
                >
                  <span class="grip" :title="assignedSites.length > 1 ? '按住拖拽调整顺序' : ''" @touchstart.stop="onTouchStart(index)">
                    <GripVertical />
                  </span>
                  <span class="rank-pill num" :class="{ primary: index === 0 }">
                    {{ index === 0 ? '首选' : `#${index + 1}` }}
                  </span>
                  <div class="site-info">
                    <span class="site-name" :title="site.name">{{ site.name }}</span>
                    <span v-if="!site.enabled" class="off-tag">停用</span>
                    <span v-else-if="detail.route_prefix && detail.active_site_id === site.id && !sitesDirty" class="active-tag">生效中</span>
                  </div>
                  <div class="row-tools">
                    <button
                      v-if="index > 0 && site.enabled"
                      type="button"
                      class="tool-btn"
                      :disabled="!!busy"
                      title="一键置顶为首选"
                      aria-label="置顶为首选"
                      @click="promoteDraftSite(site.id)"
                    >
                      <ArrowUpToLine />
                    </button>
                    <button
                      type="button"
                      class="tool-btn remove"
                      :disabled="!!busy"
                      title="移出该源站"
                      aria-label="移出该源站"
                      @click="removeDraftSite(site)"
                    >
                      <X />
                    </button>
                  </div>
                </div>
              </div>
              <p v-else class="faint none">{{ detail.sites.map(s => s.site_name).join('、') || '暂无可用源站' }}</p>

              <div v-if="unassignedSites.length" class="unassigned-wrap">
                <span class="unassigned-label">可添加其他 Emby 源站</span>
                <div class="unassigned-chips">
                  <button
                    v-for="site in unassignedSites"
                    :key="site.id"
                    type="button"
                    class="add-chip"
                    :class="{ off: !site.enabled }"
                    :disabled="!!busy"
                    @click="addDraftSite(site)"
                  >
                    <Plus />
                    <span>{{ site.name }}</span>
                    <small v-if="!site.enabled">停用</small>
                  </button>
                </div>
              </div>

              <div v-if="sitesDirty" class="site-save-bar">
                <UiButton size="sm" variant="accent" :loading="busy === 'sites'" :disabled="!!busy && busy !== 'sites'" @click="saveSites">保存源站顺序</UiButton>
                <UiButton size="sm" variant="ghost" :disabled="!!busy" @click="resetDraftSites">取消更改</UiButton>
              </div>
            </section>

            <section v-if="danmakuSources.length" class="sub-block divider-top">
              <div class="block-head">
                <h3>专属聚合弹幕</h3>
                <span class="faint hint">跨站通用 · 按全局优先级自动容灾</span>
              </div>

              <div v-if="unifiedDanmakuUrl" class="dm-unified-box">
                <div class="dm-unified-meta">
                  <span class="active-chip">已聚合 {{ enabledAssignedDanmakuCount }} 个启用源 · 自动容灾</span>
                  <div class="dm-unified-actions">
                    <button type="button" class="dm-action-btn primary" :disabled="!!busy" @click="copyDanmakuURL(unifiedDanmakuUrl)">
                      <Copy />复制地址
                    </button>
                    <button type="button" class="dm-action-btn" :disabled="!!busy" @click="resetDanmakuToken">
                      重置凭证
                    </button>
                  </div>
                </div>
                <div class="dm-unified-url mono" :title="unifiedDanmakuUrl">{{ unifiedDanmakuUrl }}</div>
              </div>

              <div v-if="assignedDanmakuList.length" class="drag-list">
                <div v-for="({ source, rank }) in assignedDanmakuList" :key="source.id" class="drag-row" :class="{ off: !source.enabled }">
                  <span class="rank-pill">#{{ rank }}</span>
                  <div class="site-info">
                    <span class="site-name" :title="source.name">{{ source.name }}</span>
                    <span class="active-tag">{{ source.egress_name || (source.egress_node_id > 0 ? `节点 #${source.egress_node_id}` : '主机直出') }}</span>
                    <span v-if="!source.enabled" class="off-tag">停用</span>
                  </div>
                  <div class="row-tools">
                    <button
                      type="button"
                      class="tool-btn remove"
                      :disabled="!!busy"
                      title="移出聚合池"
                      aria-label="取消分配弹幕源"
                      @click="unassignDanmaku(source)"
                    >
                      <X />
                    </button>
                  </div>
                </div>
              </div>
              <p v-else class="faint none">暂未分配弹幕服务</p>

              <div v-if="unassignedDanmakuList.length" class="unassigned-wrap">
                <div class="unassigned-head">
                  <span class="unassigned-label">点击加入该用户聚合池</span>
                  <button
                    v-if="unassignedEnabledDanmakuList.length > 1"
                    type="button"
                    class="assign-all-btn"
                    :disabled="!!busy"
                    @click="assignAllDanmaku"
                  >
                    全部分配
                  </button>
                </div>
                <div class="unassigned-chips">
                  <button
                    v-for="dm in unassignedDanmakuList"
                    :key="dm.id"
                    type="button"
                    class="add-chip"
                    :class="{ off: !dm.enabled }"
                    :disabled="!!busy"
                    @click="assignDanmaku(dm)"
                  >
                    <Plus />
                    <span>{{ dm.name }}</span>
                    <small v-if="!dm.enabled">停用</small>
                  </button>
                </div>
              </div>
            </section>
          </div>

          <!-- Tab 3: Online Devices -->
          <div v-else class="tab-pane">
            <div class="pane-head">
              <h3>已登录设备（{{ detail.sessions?.length ?? detail.session_count }}{{ detail.max_devices ? ` / ${detail.max_devices}` : '' }} 台）</h3>
              <UiButton v-if="detail.sessions?.length" size="sm" variant="ghost" :disabled="!!busy" @click="kick">全部断开</UiButton>
            </div>
            <ul v-if="detail.sessions?.length" class="devices">
              <li v-for="(s, i) in detail.sessions" :key="s.session_id || i">
                <MonitorSmartphone />
                <div>
                  <span>
                    {{ s.device_name || '未知设备' }}
                    <small v-if="s.draining" class="tag warn">观影后切换</small>
                    <small v-else-if="s.playing" class="tag good">播放中{{ s.node_name ? ` · ${s.node_name}` : '' }}</small>
                    <small v-else-if="s.node_name" class="tag">{{ s.node_name }}</small>
                  </span>
                  <small class="faint" :title="s.client_ip">{{ [s.client, s.site_name, s.client_region || s.client_ip].filter(Boolean).join(' · ') }}</small>
                </div>
                <small class="faint">{{ relativeTime(s.last_seen_at) }}</small>
                <button
                  v-if="s.session_id"
                  type="button"
                  class="kick-one"
                  :disabled="!!busy"
                  title="断开该设备"
                  aria-label="断开该设备"
                  @click="kickOne(s)"
                >
                  <X />
                </button>
              </li>
            </ul>
            <p v-else class="faint none">当前没有在线设备</p>
          </div>
        </div>
      </section>
    </div>
  </div>

  <!-- Mode B: Drawer Fallback (Preserves standalone component usage & tests) -->
  <UiDrawer v-else :open="open" :width="500" @close="emit('close')">
    <template #title>
      <div v-if="detail" class="title">
        <h2>{{ detail.username }}</h2>
        <span v-if="detail.is_admin" class="admin-pill">管理员自用</span>
        <span class="status-pill" :class="STATUS_TONE[detail.status]">
          <span class="dot" :class="STATUS_TONE[detail.status]" />
          {{ STATUS_LABEL[detail.status] }}
        </span>
      </div>
    </template>

    <template v-if="detail">
      <div class="primary-actions">
        <UiButton variant="primary" @click="emit('copyShare')"><Copy />复制分享信息</UiButton>
        <UiButton icon aria-label="编辑" title="编辑" :disabled="!!busy" @click="emit('edit')"><Pencil /></UiButton>
      </div>

      <section class="block sites-block">
        <div class="block-head">
          <h3>首选 Emby 服与源站优先级<span v-if="detail.all_sites" class="all-sites-badge">全站点自动跟随</span></h3>
          <span class="faint hint">{{ assignedSites.length > 1 ? '按住拖拽排序 · 第 1 位为首选' : '点击下方可继续添加' }}</span>
        </div>

        <div
          v-if="assignedSites.length"
          ref="dragListEl"
          class="drag-list"
          @touchmove="onTouchMove"
          @touchend="onTouchEnd"
          @touchcancel="onTouchEnd"
        >
          <div
            v-for="({ site }, index) in assignedSites"
            :key="site.id"
            data-drag-row
            class="drag-row"
            :class="{
              first: index === 0,
              off: !site.enabled,
              draggable: assignedSites.length > 1 && !busy,
              dragging: draggingIdx === index,
              over: dragOverIdx === index && draggingIdx !== null && draggingIdx !== index,
            }"
            :draggable="assignedSites.length > 1 && !busy"
            @dragstart="onDragStart(index, $event)"
            @dragover="onDragOver(index, $event)"
            @dragend="onDragEnd"
          >
            <span class="grip" :title="assignedSites.length > 1 ? '按住拖拽调整顺序' : ''" @touchstart.stop="onTouchStart(index)">
              <GripVertical />
            </span>
            <span class="rank-pill num" :class="{ primary: index === 0 }">
              {{ index === 0 ? '首选' : `#${index + 1}` }}
            </span>
            <div class="site-info">
              <span class="site-name" :title="site.name">{{ site.name }}</span>
              <span v-if="!site.enabled" class="off-tag">停用</span>
              <span v-else-if="detail.route_prefix && detail.active_site_id === site.id && !sitesDirty" class="active-tag">生效中</span>
            </div>
            <div class="row-tools">
              <button
                v-if="index > 0 && site.enabled"
                type="button"
                class="tool-btn"
                :disabled="!!busy"
                title="一键置顶为首选"
                aria-label="置顶为首选"
                @click="promoteDraftSite(site.id)"
              >
                <ArrowUpToLine />
              </button>
              <button
                type="button"
                class="tool-btn remove"
                :disabled="!!busy"
                title="移出该源站"
                aria-label="移出该源站"
                @click="removeDraftSite(site)"
              >
                <X />
              </button>
            </div>
          </div>
        </div>
        <div v-if="sitesDirty" class="site-save-bar">
          <UiButton size="sm" variant="accent" :loading="busy === 'sites'" :disabled="!!busy && busy !== 'sites'" @click="saveSites">保存源站顺序</UiButton>
          <UiButton size="sm" variant="ghost" :disabled="!!busy" @click="resetDraftSites">取消更改</UiButton>
        </div>
      </section>

      <section class="block">
        <div class="block-head">
          <h3>个人观影记录<span v-if="watchHistory?.summary?.total_items" class="all-sites-badge">{{ watchHistory.summary.total_items }} 条</span></h3>
        </div>
        <ul v-if="watchHistory?.items?.length" class="history-list">
          <li v-for="item in watchHistory.items" :key="item.id" class="history-row">
            <History class="history-ico" />
            <div class="history-main">
              <span class="history-title">{{ formatHistoryTitle(item) }}</span>
              <small class="faint">{{ item.site_name }}</small>
            </div>
          </li>
        </ul>
        <p v-else class="faint none">暂无观影记录</p>
      </section>
    </template>
  </UiDrawer>
</template>

<style scoped>
.ws { display: flex; flex-direction: column; gap: 18px; }
.ws-topbar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  flex-wrap: wrap;
}
.ws-crumb { display: flex; align-items: center; gap: 10px; min-width: 0; flex-wrap: wrap; }
.crumb-sep { color: var(--text-3); font-size: 13px; }
.ws-switcher { width: auto; min-width: 210px; max-width: 300px; height: 34px; font-weight: 600; background-color: var(--surface); }
.ws-title-inline { font-size: 16px; font-weight: 700; }
.ws-top-acts { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }

.ws-grid {
  display: grid;
  grid-template-columns: 360px minmax(0, 1fr);
  gap: 20px;
  align-items: start;
}
.ws-side { position: sticky; top: 82px; }
.ws-card {
  border-radius: var(--radius-lg);
  background: var(--surface);
  border: 1px solid var(--border);
  box-shadow: var(--shadow-card);
}
.profile-card { padding: 20px; display: flex; flex-direction: column; gap: 16px; }
.profile-title-wrap { display: flex; flex-direction: column; gap: 8px; min-width: 0; }
.profile-title-wrap h2 { margin: 0; font-size: 20px; font-weight: 700; letter-spacing: -0.02em; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.profile-badges { display: flex; align-items: center; gap: 7px; flex-wrap: wrap; }

.ws-main { overflow: hidden; }
.ws-tabs {
  display: flex;
  align-items: center;
  gap: 6px;
  padding: 6px 18px 0;
  border-bottom: 1px solid var(--border);
  overflow-x: auto;
}
.ws-tabs button {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  gap: 6px;
  padding: 11px 14px;
  border: 0;
  border-bottom: 2px solid transparent;
  background: transparent;
  color: var(--text-2);
  font-size: 13.5px;
  font-weight: 600;
  white-space: nowrap;
  cursor: pointer;
  transition: color var(--dur) var(--ease), border-color var(--dur) var(--ease);
}
.ws-tabs button:hover { color: var(--text); }
.ws-tabs button.on { color: var(--accent); border-bottom-color: var(--accent); }
.tab-badge {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  min-width: 20px;
  height: 18px;
  padding: 0 6px;
  border-radius: 999px;
  background: var(--surface-2);
  color: var(--text-2);
  font-size: 11px;
  font-weight: 600;
}
.ws-tabs button.on .tab-badge { background: var(--accent-soft); color: var(--accent); }
.ws-body { padding: 20px; }
.tab-pane { display: flex; flex-direction: column; gap: 16px; }
.pane-head { display: flex; align-items: center; justify-content: space-between; gap: 10px; flex-wrap: wrap; }
.pane-head h3 { margin: 0; font-size: 14.5px; font-weight: 700; color: var(--text); }
.pane-title-row { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }

.hist-stats { display: grid; grid-template-columns: repeat(4, minmax(0, 1fr)); gap: 10px; }
.stat-box {
  padding: 11px 14px;
  border-radius: var(--radius-sm);
  background: var(--surface-2);
  display: flex;
  flex-direction: column;
  gap: 3px;
}
.stat-box span { font-size: 11.5px; }
.stat-box strong { font-size: 15px; font-weight: 700; }
.stat-box strong.accent { color: var(--accent); }
.stat-box strong.good { color: var(--good); }

.hist-filters { display: flex; align-items: center; justify-content: space-between; gap: 10px; flex-wrap: wrap; }
.hist-search {
  flex: 1 1 200px;
  display: flex;
  align-items: center;
  gap: 8px;
  height: 36px;
  padding: 0 12px;
  border-radius: var(--radius-sm);
  border: 1px solid var(--border-strong);
  background: var(--surface-2);
  color: var(--text-3);
}
.hist-search:focus-within { background: var(--surface); border-color: var(--accent); box-shadow: 0 0 0 3px var(--accent-soft); }
.hist-search svg { width: 14px; height: 14px; flex: 0 0 auto; }
.hist-search input { flex: 1; min-width: 0; border: 0; background: transparent; outline: none; font-size: 13px; color: var(--text); }
.hist-filter-right { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
.seg-mini {
  display: inline-flex;
  padding: 3px;
  border-radius: 10px;
  background: var(--surface-2);
  border: 1px solid var(--border);
}
.seg-mini button {
  height: 28px;
  padding: 0 11px;
  border: 0;
  border-radius: 7px;
  background: transparent;
  color: var(--text-2);
  font-size: 12px;
  font-weight: 600;
  cursor: pointer;
}
.seg-mini button.on { background: var(--surface); color: var(--text); box-shadow: 0 1px 2px rgba(15, 23, 42, 0.08); }
.hist-site-sel { width: auto; min-width: 136px; height: 34px; font-size: 12.5px; }

.history-list { margin: 0; padding: 0; list-style: none; display: flex; flex-direction: column; gap: 8px; }
.history-row {
  display: flex;
  align-items: center;
  gap: 12px;
  padding: 11px 13px;
  border-radius: var(--radius-sm);
  border: 1px solid var(--border);
  background: var(--surface-2);
  font-size: 13px;
}
.hist-pct {
  width: 40px;
  height: 36px;
  border-radius: 10px;
  display: inline-grid;
  place-items: center;
  flex: 0 0 40px;
  font-size: 11.5px;
  font-weight: 700;
  background: var(--accent-soft);
  color: var(--accent);
}
.hist-pct.done { background: var(--good-soft); color: var(--good); }
.hist-pct.fav-badge { background: color-mix(in srgb, #e11d48 12%, transparent); color: #e11d48; }
.hist-pct svg { width: 16px; height: 16px; }
.history-ico { width: 15px; height: 15px; color: var(--text-3); flex: 0 0 15px; }
.history-main { flex: 1; min-width: 0; display: flex; flex-direction: column; gap: 3px; }
.history-title { font-weight: 600; color: var(--text); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.hist-bar { width: 100%; max-width: 240px; height: 4px; border-radius: 999px; background: var(--border-strong); overflow: hidden; margin-top: 3px; }
.hist-bar span { display: block; height: 100%; border-radius: 999px; background: var(--accent); }
.hist-acts { display: flex; align-items: center; gap: 4px; flex: 0 0 auto; }
.hist-pill-btn {
  height: 28px;
  padding: 0 10px;
  border-radius: 8px;
  border: 1px solid var(--border-strong);
  background: var(--surface);
  color: var(--text-2);
  font-size: 12px;
  font-weight: 500;
  cursor: pointer;
}
.hist-pill-btn:hover:not(:disabled) { border-color: var(--accent); color: var(--accent); }
.hist-pill-btn:disabled { opacity: 0.45; cursor: default; }

.hist-pager {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  padding-top: 6px;
  border-top: 1px solid var(--border);
  font-size: 12.5px;
}
.pager-btns { display: flex; gap: 8px; }

.ops-section { display: flex; flex-direction: column; gap: 10px; padding-top: 12px; border-top: 1px solid var(--border); }
.ops-section h3 { margin: 0; font-size: 12px; font-weight: 600; color: var(--text-3); }
.ops-grid { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 7px; }
.ops-grid button {
  height: 35px;
  padding: 0 10px;
  border: 1px solid var(--border);
  border-radius: var(--radius-xs);
  background: var(--surface-2);
  color: var(--text);
  font-size: 12.5px;
  font-weight: 500;
  cursor: pointer;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
  transition: border-color var(--dur) var(--ease), background var(--dur) var(--ease);
}
.ops-grid button:hover:not(:disabled) { border-color: var(--border-strong); background: var(--surface-hover); }
.ops-grid button:disabled { opacity: 0.42; cursor: default; }
.ops-danger {
  height: 36px;
  border: 1px solid color-mix(in srgb, var(--bad) 26%, transparent);
  border-radius: var(--radius-xs);
  background: var(--bad-soft);
  color: var(--bad);
  font-size: 12.5px;
  font-weight: 600;
  cursor: pointer;
}
.ops-danger:hover:not(:disabled) { border-color: var(--bad); }

.sub-block { display: flex; flex-direction: column; }
.divider-top { padding-top: 20px; border-top: 1px solid var(--border); }

.title { display: flex; align-items: center; gap: 10px; min-width: 0; }
.title h2 { margin: 0; font-size: 17px; font-weight: 700; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.admin-pill {
  display: inline-flex;
  align-items: center;
  height: 22px;
  padding: 0 9px;
  border-radius: 999px;
  font-size: 11.5px;
  font-weight: 600;
  white-space: nowrap;
  background: var(--accent-soft);
  color: var(--accent);
}
.all-sites-badge {
  display: inline-flex;
  align-items: center;
  margin-left: 6px;
  padding: 2px 8px;
  border-radius: 999px;
  background: var(--accent-soft);
  color: var(--accent);
  font-size: 11px;
  font-weight: 600;
}
.status-pill {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  height: 22px;
  padding: 0 9px;
  border-radius: 999px;
  font-size: 11.5px;
  font-weight: 600;
  white-space: nowrap;
  background: var(--surface-2);
  color: var(--text-2);
}
.status-pill.good { background: var(--good-soft); color: var(--good); }
.status-pill.warn { background: var(--warn-soft); color: var(--warn); }
.status-pill.bad { background: var(--bad-soft); color: var(--bad); }

.primary-actions { display: flex; gap: 8px; margin-bottom: 18px; }
.primary-actions > :first-child { flex: 1; }

.usage-card {
  display: flex;
  flex-direction: column;
  gap: 6px;
  padding: 14px 16px;
  border-radius: var(--radius);
  background: var(--surface-2);
  border: 1px solid var(--border);
}
.usage-row { display: flex; align-items: baseline; justify-content: space-between; gap: 8px; }
.big { font-size: 22px; font-weight: 700; letter-spacing: -0.025em; }
.usage-card .faint { font-size: 12px; }

.props { margin: 0; }
.props div { display: flex; align-items: center; gap: 12px; padding: 7px 0; border-bottom: 1px solid var(--border); font-size: 13px; }
.props div:last-child { border-bottom: 0; }
.props dt { flex: 0 0 68px; color: var(--text-3); font-size: 12px; }
.props dd { flex: 1; margin: 0; min-width: 0; overflow-wrap: anywhere; }
.active-chip {
  display: inline-flex;
  align-items: center;
  padding: 2px 9px;
  border-radius: 999px;
  background: var(--accent-soft);
  color: var(--accent);
  font-size: 12px;
  font-weight: 600;
}
.secret { display: flex; align-items: center; gap: 4px; }
.dm-links { display: flex; flex-direction: column; gap: 4px; }
.dm-unified-box {
  display: flex;
  flex-direction: column;
  gap: 8px;
  padding: 12px;
  margin-bottom: 10px;
  border-radius: var(--radius-sm);
  border: 1px solid var(--accent-border);
  background: var(--accent-soft);
}
.dm-unified-meta { display: flex; align-items: center; justify-content: space-between; gap: 8px; flex-wrap: wrap; }
.dm-unified-actions { display: flex; align-items: center; gap: 6px; }
.dm-action-btn {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  height: 26px;
  padding: 0 10px;
  border-radius: 7px;
  border: 1px solid var(--border);
  background: var(--surface);
  color: var(--text-2);
  font-size: 12px;
  font-weight: 600;
  cursor: pointer;
}
.dm-action-btn svg { width: 13px; height: 13px; }
.dm-action-btn.primary { border-color: var(--accent-border); color: var(--accent); }
.dm-action-btn:disabled { opacity: 0.55; cursor: not-allowed; }
.dm-unified-url {
  font-size: 12px;
  color: var(--text);
  overflow-wrap: anywhere;
  padding: 6px 8px;
  border-radius: 6px;
  background: var(--surface);
  border: 1px solid var(--border);
}
.unassigned-head { display: flex; align-items: center; justify-content: space-between; gap: 8px; }
.assign-all-btn {
  border: 0;
  padding: 0;
  background: transparent;
  color: var(--accent);
  font-size: 12px;
  font-weight: 600;
  cursor: pointer;
}
.assign-all-btn:hover { text-decoration: underline; }
.assign-all-btn:disabled { opacity: 0.5; cursor: not-allowed; }
.secret .mono { flex: 1; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.secret button { display: grid; place-items: center; width: 26px; height: 26px; border: 0; border-radius: 50%; background: transparent; color: var(--text-3); cursor: pointer; flex: 0 0 26px; }
.secret button:hover { background: var(--surface-hover); color: var(--text); }
.secret svg { width: 14px; height: 14px; }

.block { padding-top: 18px; }
.block-head { display: flex; align-items: center; justify-content: space-between; gap: 8px; margin-bottom: 10px; flex-wrap: wrap; }
.block-head h3 { margin: 0; font-size: 13.5px; font-weight: 700; color: var(--text); }
.hint { font-size: 12px; }

.sites-block { padding-bottom: 18px; border-bottom: 1px solid var(--border); }
.drag-list { display: flex; flex-direction: column; gap: 8px; }
.drag-row {
  display: flex;
  align-items: center;
  gap: 9px;
  padding: 10px 12px;
  border: 1px solid var(--border);
  border-radius: var(--radius-sm);
  background: var(--surface-2);
  user-select: none;
  transition: transform 160ms var(--ease), border-color 160ms var(--ease), background 160ms var(--ease), box-shadow 160ms var(--ease), opacity 160ms var(--ease);
}
.drag-row.draggable { cursor: grab; }
.drag-row.draggable:active { cursor: grabbing; }
.drag-row.first {
  background: linear-gradient(90deg, var(--accent-soft) 0%, var(--surface) 75%);
  border-color: var(--accent-border);
}
.drag-row.off { opacity: 0.62; }
.drag-row.dragging { opacity: 0.55; transform: scale(0.985); border-style: dashed; border-color: var(--accent); }
.drag-row.over { border-color: var(--accent); box-shadow: 0 0 0 3px var(--accent-soft); }
.grip { display: grid; place-items: center; color: var(--text-3); touch-action: none; flex: 0 0 auto; }
.grip svg { width: 15px; height: 15px; }
.rank-pill {
  flex: 0 0 auto;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  min-width: 34px;
  height: 22px;
  padding: 0 7px;
  border-radius: 999px;
  background: var(--surface);
  border: 1px solid var(--border);
  font-size: 11px;
  font-weight: 700;
  color: var(--text-2);
}
.rank-pill.primary { background: var(--accent); border-color: var(--accent); color: #ffffff; }
.site-info { flex: 1; min-width: 0; display: flex; align-items: center; gap: 6px; }
.site-name { font-size: 13.5px; font-weight: 600; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.active-tag { flex: 0 0 auto; font-size: 10.5px; padding: 1px 7px; border-radius: 999px; background: var(--good-soft); color: var(--good); font-weight: 600; }
.off-tag { flex: 0 0 auto; font-size: 10.5px; padding: 1px 7px; border-radius: 999px; background: var(--bad-soft); color: var(--bad); font-weight: 600; }

.row-tools { display: flex; align-items: center; gap: 3px; flex: 0 0 auto; }
.tool-btn { display: grid; place-items: center; width: 26px; height: 26px; border: 0; border-radius: 50%; background: transparent; color: var(--text-3); cursor: pointer; }
.tool-btn:hover:not(:disabled) { background: var(--surface); color: var(--accent); }
.tool-btn.remove:hover:not(:disabled) { background: var(--bad-soft); color: var(--bad); }
.tool-btn:disabled { opacity: 0.4; cursor: default; }
.tool-btn svg { width: 14px; height: 14px; }

.unassigned-wrap { margin-top: 12px; display: flex; flex-direction: column; gap: 7px; }
.unassigned-label { font-size: 12px; color: var(--text-3); }
.unassigned-chips { display: flex; flex-wrap: wrap; gap: 6px; }
.add-chip {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  height: 28px;
  padding: 0 11px;
  border: 1px dashed var(--border-strong);
  border-radius: 999px;
  background: transparent;
  color: var(--text-2);
  font-size: 12px;
  font-weight: 500;
  cursor: pointer;
}
.add-chip:hover:not(:disabled) { border-style: solid; border-color: var(--accent); background: var(--accent-soft); color: var(--accent); }
.add-chip.off { opacity: 0.6; }
.add-chip svg { width: 13px; height: 13px; }
.add-chip small { font-size: 10.5px; color: var(--bad); }

.site-save-bar {
  display: flex;
  align-items: center;
  gap: 8px;
  margin-top: 14px;
  padding: 10px 12px;
  border-radius: var(--radius-sm);
  background: var(--accent-soft);
  border: 1px solid var(--accent-border);
}

.devices { margin: 0; padding: 0; list-style: none; display: flex; flex-direction: column; gap: 8px; }
.devices li {
  display: flex;
  align-items: center;
  gap: 11px;
  padding: 11px 13px;
  border-radius: var(--radius-sm);
  border: 1px solid var(--border);
  background: var(--surface-2);
  font-size: 13px;
}
.devices svg { width: 16px; height: 16px; color: var(--text-3); flex: 0 0 16px; }
.devices div { flex: 1; min-width: 0; display: flex; flex-direction: column; gap: 2px; }
.devices small { font-size: 12px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.tag { display: inline-block; margin-left: 6px; padding: 1px 7px; border-radius: 999px; font-size: 11px; font-weight: 600; background: var(--surface); color: var(--text-2); }
.tag.warn { background: var(--warn-soft); color: var(--warn); }
.tag.good { background: var(--good-soft); color: var(--good); }
.kick-one { display: grid; place-items: center; width: 28px; height: 28px; border: 0; border-radius: 50%; background: transparent; color: var(--text-3); cursor: pointer; flex: 0 0 28px; }
.kick-one:hover:not(:disabled) { background: var(--bad-soft); color: var(--bad); }
.kick-one:disabled { opacity: 0.4; cursor: default; }
.kick-one svg { width: 14px; height: 14px; color: inherit; }
.none { margin: 0; padding: 24px 0; text-align: center; font-size: 13px; }

@media (max-width: 960px) {
  .ws-grid { grid-template-columns: 1fr; }
  .ws-side { position: static; }
  .hist-stats { grid-template-columns: repeat(2, minmax(0, 1fr)); }
}
@media (max-width: 600px) {
  .ws-tabs { display: grid; grid-template-columns: repeat(3, minmax(0, 1fr)); padding: 4px 6px 0; gap: 0; }
  .ws-tabs button { padding: 10px 4px; font-size: 12.5px; }
  .ws-body { padding: 14px; }
  .ws-switcher { min-width: 0; flex: 1; }
  .hist-filter-right { width: 100%; }
  .hist-site-sel { flex: 1; }
}
</style>
