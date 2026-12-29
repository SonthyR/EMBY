<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, reactive, ref, watch } from 'vue'
import {
  ArrowUpToLine,
  CheckCircle2,
  Circle,
  Copy,
  Film,
  GripVertical,
  Heart,
  History,
  LogOut,
  MonitorSmartphone,
  Moon,
  RefreshCw,
  Search,
  ShieldBan,
  Sun,
  SunMoon,
  Trash2,
  Wifi,
  X,
} from '@lucide/vue'
import logo from '@/assets/logo.svg'
import UiButton from '@/components/ui/UiButton.vue'
import UiField from '@/components/ui/UiField.vue'
import {
  meApi,
  type MyAccount,
  type MyAccountServer,
  type ShareFavoriteItem,
  type ShareFavoritesResponse,
  type ShareSession,
  type WatchHistoryItem,
  type WatchHistoryResponse,
} from '@/api'
import { logout, session } from '@/stores/session'
import { confirm } from '@/stores/confirm'
import { cycleTheme, themeMode } from '@/stores/theme'
import { errorMessage, toast } from '@/stores/toast'
import { copyText, dateOnly, daysUntil, formatBytes, relativeTime } from '@/utils/format'
import { STATUS_LABEL, STATUS_TONE } from '@/components/share/shareStatus'

type AccountTab = 'servers' | 'history' | 'devices' | 'account'

const HISTORY_PAGE_SIZE = 15

const me = ref<MyAccount | null>(null)
const loadError = ref('')
const activeTab = ref<AccountTab>('servers')
const dmGuideOpen = ref(false)
const pw = reactive({ current: '', next: '', busy: false, error: '' })
const redeem = reactive({ code: '', busy: false, error: '' })

const draggingId = ref<number | null>(null)
const dragOverId = ref<number | null>(null)
const dragOrderBefore = ref<number[]>([])
const savingOrder = ref(false)
const switchedNotice = ref<{ siteName: string; draining: boolean } | null>(null)
const kickingSessionId = ref('')

// Watch history & favorites sub-view state (with search, filters & pagination)
const librarySubTab = ref<'history' | 'favorites'>('history')
const historyData = ref<WatchHistoryResponse | null>(null)
const historyPreview = ref<WatchHistoryItem[]>([])
const historyStatus = ref<'all' | 'watching' | 'played'>('all')
const historySiteId = ref<number>(0)
const historyQuery = ref('')
const historyPage = ref(1)
const historyBusy = ref(false)
const historyLoading = ref(false)

const favoritesData = ref<ShareFavoritesResponse | null>(null)
const favoritesType = ref<'all' | 'movie' | 'series' | 'episode'>('all')
const favoritesSiteId = ref<number>(0)
const favoritesQuery = ref('')
const favoritesPage = ref(1)
const favoritesBusy = ref(false)
const favoritesLoading = ref(false)

let touchDragActive = false
let historyReqGen = 0
let historySearchTimer: ReturnType<typeof setTimeout> | undefined
let favoritesReqGen = 0
let favoritesSearchTimer: ReturnType<typeof setTimeout> | undefined
let meReqGen = 0

async function loadHistory(resetPage = false) {
  if (resetPage) historyPage.value = 1
  const gen = ++historyReqGen
  historyLoading.value = true
  try {
    const res = await meApi.history({
      site_id: historySiteId.value || undefined,
      status: historyStatus.value,
      q: historyQuery.value.trim() || undefined,
      limit: HISTORY_PAGE_SIZE,
      offset: (historyPage.value - 1) * HISTORY_PAGE_SIZE,
    })
    if (gen !== historyReqGen) return
    // If the active site filter no longer has any records, fall back to "全部站点" so the user is never trapped.
    if (historySiteId.value > 0 && (res.total || 0) === 0 && !(res.sites || []).some(s => s.site_id === historySiteId.value)) {
      historySiteId.value = 0
      return await loadHistory(true)
    }
    const maxPage = Math.max(1, Math.ceil((res.total || 0) / HISTORY_PAGE_SIZE))
    if (historyPage.value > maxPage) {
      historyPage.value = maxPage
      return await loadHistory(false)
    }
    historyData.value = res
    if (historyStatus.value === 'all' && !historySiteId.value && !historyQuery.value.trim() && historyPage.value === 1) {
      historyPreview.value = (res.items || []).filter(i => !i.played).slice(0, 3)
    }
  } catch {
    /* ignore transient history fetch errors */
  } finally {
    if (gen === historyReqGen) historyLoading.value = false
  }
}

watch(historyQuery, () => {
  clearTimeout(historySearchTimer)
  historySearchTimer = setTimeout(() => {
    loadHistory(true)
  }, 240)
})

function setHistoryStatus(status: 'all' | 'watching' | 'played') {
  if (historyStatus.value === status) return
  historyStatus.value = status
  loadHistory(true)
}

function setHistorySite(siteId: number) {
  if (historySiteId.value === siteId) return
  historySiteId.value = siteId
  loadHistory(true)
}

const historyTotalPages = computed(() => Math.max(1, Math.ceil((historyData.value?.total || 0) / HISTORY_PAGE_SIZE)))

function stepHistoryPage(delta: number) {
  const next = historyPage.value + delta
  if (next < 1 || next > historyTotalPages.value) return
  historyPage.value = next
  loadHistory(false)
}

async function loadFavorites(resetPage = false) {
  if (typeof meApi.favorites !== 'function') return
  if (resetPage) favoritesPage.value = 1
  const gen = ++favoritesReqGen
  favoritesLoading.value = true
  try {
    const res = await meApi.favorites({
      site_id: favoritesSiteId.value || undefined,
      type: favoritesType.value,
      q: favoritesQuery.value.trim() || undefined,
      limit: HISTORY_PAGE_SIZE,
      offset: (favoritesPage.value - 1) * HISTORY_PAGE_SIZE,
    })
    if (gen !== favoritesReqGen) return
    if (favoritesSiteId.value > 0 && (res.total || 0) === 0 && !(res.sites || []).some(s => s.site_id === favoritesSiteId.value)) {
      favoritesSiteId.value = 0
      return await loadFavorites(true)
    }
    const maxPage = Math.max(1, Math.ceil((res.total || 0) / HISTORY_PAGE_SIZE))
    if (favoritesPage.value > maxPage) {
      favoritesPage.value = maxPage
      return await loadFavorites(false)
    }
    favoritesData.value = res
  } catch {
    /* ignore transient favorites fetch errors */
  } finally {
    if (gen === favoritesReqGen) favoritesLoading.value = false
  }
}

watch(favoritesQuery, () => {
  clearTimeout(favoritesSearchTimer)
  favoritesSearchTimer = setTimeout(() => {
    loadFavorites(true)
  }, 240)
})

function setFavoritesType(next: 'all' | 'movie' | 'series' | 'episode') {
  if (favoritesType.value === next) return
  favoritesType.value = next
  loadFavorites(true)
}

function setFavoritesSite(siteId: number) {
  if (favoritesSiteId.value === siteId) return
  favoritesSiteId.value = siteId
  loadFavorites(true)
}

const favoritesTotalPages = computed(() => Math.max(1, Math.ceil((favoritesData.value?.total || 0) / HISTORY_PAGE_SIZE)))

function stepFavoritesPage(delta: number) {
  const next = favoritesPage.value + delta
  if (next < 1 || next > favoritesTotalPages.value) return
  favoritesPage.value = next
  loadFavorites(false)
}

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

async function deleteFavoriteItem(item: ShareFavoriteItem) {
  if (favoritesBusy.value || typeof meApi.deleteFavorite !== 'function') return
  favoritesBusy.value = true
  try {
    await meApi.deleteFavorite(item.id)
    toast.success('已移出想看收藏')
    await loadFavorites(false)
  } catch (error) {
    toast.error(errorMessage(error, '移除失败'))
  } finally {
    favoritesBusy.value = false
  }
}

async function clearAllFavorites() {
  if (favoritesBusy.value || typeof meApi.clearFavorites !== 'function') return
  const scopeLabel = favoritesSiteId.value ? '当前筛选站点的收藏记录' : '全部想看收藏'
  if (
    !(await confirm({
      title: `清空${scopeLabel}？`,
      message: '清空后会同步移除你在云渡保存的跨服收藏 / 想看清单，此操作无法撤销。',
      confirmText: '清空',
      danger: true,
    }))
  )
    return
  favoritesBusy.value = true
  try {
    await meApi.clearFavorites(favoritesSiteId.value || undefined)
    toast.success('已清空想看收藏')
    if (favoritesSiteId.value > 0) favoritesSiteId.value = 0
    await loadFavorites(true)
  } catch (error) {
    toast.error(errorMessage(error, '清空失败'))
  } finally {
    favoritesBusy.value = false
  }
}

function formatTicksTime(ticks: number): string {
  const totalSec = Math.max(0, Math.floor((ticks || 0) / 10_000_000))
  const h = Math.floor(totalSec / 3600)
  const m = Math.floor((totalSec % 3600) / 60)
  const s = totalSec % 60
  if (h > 0) return `${h}:${String(m).padStart(2, '0')}:${String(s).padStart(2, '0')}`
  return `${String(m).padStart(2, '0')}:${String(s).padStart(2, '0')}`
}

function formatWatchDuration(seconds: number): string {
  if (!seconds || seconds <= 0) return '0 分钟'
  const h = Math.floor(seconds / 3600)
  const m = Math.floor((seconds % 3600) / 60)
  if (h > 0) return m > 0 ? `${h} 小时 ${m} 分钟` : `${h} 小时`
  return `${Math.max(1, m)} 分钟`
}

function formatHistoryTitle(item: WatchHistoryItem): string {
  if (item.item_type === 'Episode' && item.series_name) {
    const ep = item.episode_number ? ` S${String(item.season_number || 0).padStart(2, '0')}E${String(item.episode_number).padStart(2, '0')}` : ''
    return item.title && item.title !== item.series_name ? `${item.series_name}${ep} · ${item.title}` : `${item.series_name}${ep}`
  }
  return item.title || item.item_id
}

async function refreshHistoryPreview() {
  try {
    const res = await meApi.history({ status: 'all', limit: HISTORY_PAGE_SIZE, offset: 0 })
    historyPreview.value = (res.items || []).filter(i => !i.played).slice(0, 3)
  } catch {
    /* ignore */
  }
}

async function toggleHistoryPlayed(item: WatchHistoryItem) {
  if (historyBusy.value) return
  historyBusy.value = true
  try {
    await meApi.toggleHistoryPlayed(item.id, !item.played)
    toast.success(!item.played ? '已标记为已看' : '已标记为未看')
    await loadHistory(false)
    if (historyStatus.value !== 'all' || historySiteId.value || historyQuery.value.trim() || historyPage.value !== 1) {
      void refreshHistoryPreview()
    }
  } catch (error) {
    toast.error(errorMessage(error, '操作失败'))
  } finally {
    historyBusy.value = false
  }
}

async function deleteHistoryItem(item: WatchHistoryItem) {
  if (historyBusy.value) return
  historyBusy.value = true
  try {
    await meApi.deleteHistory(item.id)
    historyPreview.value = historyPreview.value.filter(i => i.id !== item.id)
    await loadHistory(false)
    if (historyStatus.value !== 'all' || historySiteId.value || historyQuery.value.trim() || historyPage.value !== 1) {
      void refreshHistoryPreview()
    }
  } catch (error) {
    toast.error(errorMessage(error, '删除失败'))
  } finally {
    historyBusy.value = false
  }
}

async function clearAllHistory() {
  if (historyBusy.value) return
  const scopeLabel = historySiteId.value ? '当前筛选站点的观影记录' : '全部观影记录'
  if (
    !(await confirm({
      title: `清空${scopeLabel}？`,
      message: '清空后会同步移除你在云渡保存的观影历史与独立播放进度，此操作无法撤销。',
      confirmText: '清空',
      danger: true,
    }))
  )
    return
  historyBusy.value = true
  try {
    const clearedSiteId = historySiteId.value
    await meApi.clearHistory(clearedSiteId || undefined)
    toast.success('已清空观影记录')
    if (clearedSiteId > 0) {
      historySiteId.value = 0
      historyPreview.value = historyPreview.value.filter(i => i.site_id !== clearedSiteId)
    } else {
      historyPreview.value = []
    }
    await loadHistory(true)
  } catch (error) {
    toast.error(errorMessage(error, '清空失败'))
  } finally {
    historyBusy.value = false
  }
}

const networkLabel = computed(() => {
  const n = me.value?.network
  if (!n) return ''
  return [n.region, n.isp].filter(Boolean).join(' · ') || n.client_ip || ''
})

const fixedAddress = computed(() => {
  const u = me.value
  if (!u?.route_prefix) return ''
  return u.route_url || (typeof window !== 'undefined' ? `${window.location.origin}${u.route_prefix}` : u.route_prefix)
})

const hasPersonalRoute = computed(() => !!fixedAddress.value)
const activeDanmakuSources = computed(() => (me.value?.status === 'active' ? me.value.danmaku_sources || [] : []))
const activeDanmakuUrl = computed(() => {
  if (me.value?.status !== 'active') return ''
  return me.value.danmaku_url || activeDanmakuSources.value[0]?.url || ''
})
const activeDanmakuLabel = computed(() => {
  const count = activeDanmakuSources.value.length
  if (count > 1) return `已聚合 ${count} 个源 · 自动切换`
  return activeDanmakuSources.value[0]?.note || activeDanmakuSources.value[0]?.name || ''
})
const canReorder = computed(() => (me.value?.servers?.length || 0) > 1)
const usagePct = computed(() => {
  const u = me.value
  if (!u || !u.traffic_quota) return 0
  return Math.min(100, Math.max(0, (u.traffic_used / u.traffic_quota) * 100))
})

const currentPreferredServer = computed(() => {
  const list = me.value?.servers || []
  return list.find(s => s.active) || list[0] || null
})

async function load() {
  if (draggingId.value !== null || savingOrder.value) return
  const gen = ++meReqGen
  try {
    const fresh = await meApi.get()
    if (gen !== meReqGen || draggingId.value !== null || savingOrder.value) return
    me.value = fresh
    loadError.value = ''
    loadHistory(false)
    loadFavorites(false)
  } catch (error) {
    if (gen !== meReqGen) return
    loadError.value = errorMessage(error, '读取失败')
  }
}

let timer: ReturnType<typeof setInterval> | undefined
onMounted(() => {
  load()
  timer = setInterval(() => document.visibilityState === 'visible' && load(), 30000)
})
onBeforeUnmount(() => {
  clearInterval(timer)
  clearTimeout(historySearchTimer)
  clearTimeout(favoritesSearchTimer)
})

const headline = computed(() => {
  const u = me.value
  if (!u) return ''
  if (u.status === 'active') return '账号正常，可以随时观看'
  if (u.status === 'expired') return '账号已过期，请联系分享人续期'
  if (u.status === 'quota') return '本期流量已用完'
  return '账号已被停用'
})

const expiry = computed(() => {
  const u = me.value
  if (!u?.expires_at) return { main: '永久有效', sub: '' }
  const days = daysUntil(u.expires_at)
  return { main: dateOnly(u.expires_at), sub: days === null ? '' : days < 0 ? '已过期' : days === 0 ? '今天到期' : `还剩 ${days} 天` }
})

function reorderLocal(sourceId: number, targetId: number) {
  if (!me.value || sourceId === targetId) return
  const list = [...me.value.servers]
  const from = list.findIndex(item => item.site_id === sourceId)
  const to = list.findIndex(item => item.site_id === targetId)
  if (from < 0 || to < 0) return
  const [moved] = list.splice(from, 1)
  list.splice(to, 0, moved)
  me.value = { ...me.value, servers: list }
}

async function commitOrder(previousIds: number[], previousActiveId?: number) {
  if (!me.value) return
  const nextIds = me.value.servers.map(item => item.site_id)
  if (nextIds.length === previousIds.length && nextIds.every((id, idx) => id === previousIds[idx])) return
  meReqGen++
  savingOrder.value = true
  try {
    const res = await meApi.reorderSites(nextIds)
    me.value = res
    const activeName = res.active_site_name || res.servers.find(s => s.active)?.name || ''
    const activeChanged = !!res.active_site_id && res.active_site_id !== previousActiveId
    if (res.draining > 0 && activeName) {
      switchedNotice.value = { siteName: activeName, draining: true }
      toast.success(`已将「${activeName}」设为首选，当前视频播完后回首页下拉刷新即可切换`)
    } else if (hasPersonalRoute.value && (activeChanged || (res.seamless || 0) > 0) && activeName) {
      switchedNotice.value = { siteName: activeName, draining: false }
      toast.success(`已切换为「${activeName}」，回客户端首页下拉刷新即可生效（无需重登）`)
    } else if (res.revoked > 0 && activeName) {
      toast.success(`已切换为「${activeName}」，回客户端重新登录即可`)
    } else {
      toast.success('服务器顺序已更新')
    }
  } catch (error) {
    toast.error(errorMessage(error, '排序保存失败'))
    await load()
  } finally {
    savingOrder.value = false
  }
}

function onDragStart(event: DragEvent, server: MyAccountServer) {
  if (!canReorder.value || savingOrder.value || !me.value) return
  meReqGen++
  draggingId.value = server.site_id
  dragOverId.value = server.site_id
  dragOrderBefore.value = me.value.servers.map(item => item.site_id)
  if (event.dataTransfer) {
    event.dataTransfer.effectAllowed = 'move'
    event.dataTransfer.setData('text/plain', String(server.site_id))
  }
}

function onDragOver(event: DragEvent, target: MyAccountServer) {
  if (draggingId.value === null) return
  event.preventDefault()
  dragOverId.value = target.site_id
  if (event.dataTransfer) event.dataTransfer.dropEffect = 'move'
  if (draggingId.value !== target.site_id) reorderLocal(draggingId.value, target.site_id)
}

function onDrop(event: DragEvent) {
  event.preventDefault()
}

async function onDragEnd() {
  if (draggingId.value === null) return
  const prev = [...dragOrderBefore.value]
  const prevActive = me.value?.active_site_id
  draggingId.value = null
  dragOverId.value = null
  dragOrderBefore.value = []
  await commitOrder(prev, prevActive)
}

function onTouchStart(event: TouchEvent, server: MyAccountServer) {
  if (!canReorder.value || savingOrder.value || !me.value || event.touches.length !== 1) return
  meReqGen++
  touchDragActive = true
  draggingId.value = server.site_id
  dragOverId.value = server.site_id
  dragOrderBefore.value = me.value.servers.map(item => item.site_id)
}

function onTouchMove(event: TouchEvent) {
  if (!touchDragActive || draggingId.value === null || event.touches.length !== 1) return
  event.preventDefault()
  const touch = event.touches[0]
  const element = document.elementFromPoint(touch.clientX, touch.clientY)?.closest<HTMLElement>('[data-site-id]')
  const targetId = element ? Number(element.dataset.siteId) : 0
  if (targetId) {
    dragOverId.value = targetId
    if (targetId !== draggingId.value) reorderLocal(draggingId.value, targetId)
  }
}

async function onTouchEnd() {
  if (!touchDragActive) return
  touchDragActive = false
  await onDragEnd()
}

async function promoteToTop(server: MyAccountServer) {
  if (!me.value || savingOrder.value) return
  const prev = me.value.servers.map(item => item.site_id)
  const prevActive = me.value.active_site_id
  if (prev[0] === server.site_id) return
  const list = [server, ...me.value.servers.filter(item => item.site_id !== server.site_id)]
  me.value = { ...me.value, servers: list }
  await commitOrder(prev, prevActive)
}

async function copy(value: string, label = '已复制') {
  if (await copyText(value)) toast.success(label)
}

async function kick() {
  if (!(await confirm({ title: '断开所有设备？', message: '所有设备上的 Emby 都会退出登录，需要重新输入账号密码。', confirmText: '断开' }))) return
  try {
    await meApi.kick()
    toast.success('已断开')
    load()
  } catch (error) {
    toast.error(errorMessage(error))
  }
}

async function kickOne(sessionItem: ShareSession) {
  if (!sessionItem.session_id || kickingSessionId.value) return
  kickingSessionId.value = sessionItem.session_id
  try {
    await meApi.kickSession(sessionItem.session_id)
    toast.success(`已断开「${sessionItem.device_name || '该设备'}」`)
    await load()
  } catch (error) {
    toast.error(errorMessage(error))
  } finally {
    kickingSessionId.value = ''
  }
}

async function submitRedeem() {
  redeem.error = ''
  const code = redeem.code.trim()
  if (!code) return (redeem.error = '请输入续期兑换码')
  meReqGen++
  redeem.busy = true
  try {
    const res = await meApi.redeem(code)
    me.value = res
    redeem.code = ''
    toast.success(res.redeem_summary || '兑换成功')
  } catch (error) {
    redeem.error = errorMessage(error, '兑换失败')
  } finally {
    redeem.busy = false
  }
}

async function changePassword() {
  pw.error = ''
  if (!pw.current) return (pw.error = '请输入当前密码')
  if ([...pw.next].length < 4 || new TextEncoder().encode(pw.next).length > 72) return (pw.error = '新密码需要 4–72 个字节')
  pw.busy = true
  try {
    await meApi.password(pw.current, pw.next)
    toast.success('密码已修改，请在 Emby 客户端用新密码重新登录')
    Object.assign(pw, { current: '', next: '' })
    load()
  } catch (error) {
    pw.error = errorMessage(error)
  } finally {
    pw.busy = false
  }
}
</script>

<template>
  <div class="me">
    <header class="bar">
      <div class="bar-inner">
        <div class="brand">
          <span class="brand-mark"><img :src="logo" alt="" /></span>
          <span>云渡</span>
        </div>
        <div class="right">
          <span class="who">{{ session.username || me?.username }}</span>
          <button type="button" class="icon" aria-label="切换主题" @click="cycleTheme">
            <SunMoon v-if="themeMode === 'system'" /><Sun v-else-if="themeMode === 'light'" /><Moon v-else />
          </button>
          <button type="button" class="icon" aria-label="退出登录" title="退出登录" @click="logout"><LogOut /></button>
        </div>
      </div>
    </header>

    <main class="content">
      <p v-if="loadError && !me" class="faint">{{ loadError }}</p>
      <template v-if="me">
        <!-- Wide Flagship Hero Pass Card -->
        <section class="pass-card">
          <div class="pass-top">
            <div class="pass-top-left">
              <span class="pass-state"><span class="dot" :class="STATUS_TONE[me.status]" />{{ STATUS_LABEL[me.status] }}</span>
              <span class="pass-greet">你好，{{ me.username }}</span>
            </div>
            <span v-if="me.network && !me.network.blocked && (networkLabel || me.network.node_name)" class="pass-net">
              <Wifi />
              <span>{{ networkLabel || '已识别' }}<template v-if="me.network.node_name"> · {{ me.network.node_name }}</template></span>
            </span>
          </div>

          <div class="pass-grid">
            <!-- Left 5 Cols: Quota & Account Facts -->
            <div class="pass-left">
              <div class="pass-usage">
                <div class="usage-label">
                  {{ headline }}<template v-if="currentPreferredServer"> · 首选「{{ currentPreferredServer.name }}」</template>
                </div>
                <div class="big num">
                  {{ formatBytes(me.traffic_used) }}<span class="of">{{ me.traffic_quota ? ` / ${formatBytes(me.traffic_quota)}` : ' · 流量不限' }}</span>
                </div>
                <div v-if="me.traffic_quota" class="pass-bar"><span :style="{ width: usagePct + '%' }" /></div>
                <p class="pass-sub">
                  {{ me.traffic_quota ? (me.next_reset_at ? `${me.next_reset_at} 自动清零` : '流量额度不会自动清零') : '畅享无限制观影' }}
                  <template v-if="me.servers?.some(s => (s.active || false) && s.direct_stream)"> · 当前服直连免流</template>
                </p>
              </div>

              <dl class="pass-facts">
                <div><dt>有效期</dt><dd>{{ expiry.main }}<small v-if="expiry.sub">{{ expiry.sub }}</small></dd></div>
                <div><dt>登录设备</dt><dd class="num">{{ me.session_count }}<small>{{ me.max_devices ? `最多 ${me.max_devices} 台` : '不限台数' }}</small></dd></div>
                <div><dt>同时播放</dt><dd class="num">{{ me.active_streams || 0 }}<small>{{ me.max_concurrent_streams ? `最多 ${me.max_concurrent_streams} 路` : '不限路数' }}</small></dd></div>
                <div><dt>速率限制</dt><dd>{{ me.speed_limit ? `${me.speed_limit} Mbps` : '不限速' }}</dd></div>
              </dl>
            </div>

            <!-- Right 7 Cols: Focal Connection Area (Emby Fixed Address + Conditional Danmaku Row) -->
            <div class="pass-right">
              <div class="conn-head">
                <span class="conn-label">客户端接入地址</span>
                <span class="conn-tip">{{ hasPersonalRoute ? '填一次即可切服，无需重新登录' : '复制到 Emby 客户端登录' }}</span>
              </div>

              <div class="conn-box">
                <template v-if="hasPersonalRoute">
                  <div class="conn-row">
                    <div class="conn-info">
                      <div class="conn-title">
                        <span>Emby 固定地址</span>
                        <span class="conn-tag">主入口</span>
                      </div>
                      <div class="conn-url mono" :title="fixedAddress">{{ fixedAddress }}</div>
                    </div>
                    <button type="button" class="hero-copy-primary" @click="copy(fixedAddress, '固定地址已复制')">
                      <Copy />复制地址
                    </button>
                  </div>
                </template>
                <template v-else>
                  <template v-for="server in me.servers.filter(s => s.enabled)" :key="server.site_id">
                    <div v-for="addr in server.addresses" :key="addr" class="conn-row">
                      <div class="conn-info">
                        <div class="conn-title"><span>{{ server.name }}</span></div>
                        <div class="conn-url mono" :title="addr">{{ addr }}</div>
                      </div>
                      <button type="button" class="hero-copy-primary" @click="copy(addr, '地址已复制')">
                        <Copy />复制地址
                      </button>
                    </div>
                  </template>
                  <div v-if="!me.servers?.some(s => s.enabled)" class="conn-row">
                    <div class="conn-info"><span class="conn-tip">暂无可用服务器地址</span></div>
                  </div>
                </template>

                <!-- Conditional single unified Danmaku Row directly below fixed address; hidden completely when unassigned -->
                <div v-if="activeDanmakuUrl" class="conn-row dm-row">
                  <div class="conn-info">
                    <div class="conn-title">
                      <span>专属聚合弹幕</span>
                      <span v-if="activeDanmakuLabel" class="conn-sub">{{ activeDanmakuLabel }}</span>
                      <button
                        type="button"
                        class="conn-guide-btn"
                        @click="dmGuideOpen = !dmGuideOpen"
                      >
                        {{ dmGuideOpen ? '收起指引' : '怎么填?' }}
                      </button>
                    </div>
                    <div class="conn-url mono" :title="activeDanmakuUrl">{{ activeDanmakuUrl }}</div>
                  </div>
                  <button type="button" class="hero-copy-sub" @click="copy(activeDanmakuUrl, '专属聚合弹幕地址已复制')">
                    <Copy />复制弹幕
                  </button>
                </div>

                <div v-if="activeDanmakuUrl && dmGuideOpen" class="conn-guide">
                  <div><strong>SenPlayer / Forward</strong>：设置 → 弹幕 → 自定义弹幕 API，粘贴上方唯一地址即可自动容灾与多源搜索。</div>
                  <div><strong>Hills / Yamby</strong>：设置 → 弹幕 → 弹幕 API 地址粘贴并开启（随账号有效期联动，请勿外传）。</div>
                </div>
              </div>

              <p v-if="!activeDanmakuUrl && hasPersonalRoute" class="conn-foot-tip">
                将上方固定地址填入 Infuse / SenPlayer / Emby 客户端即可；切换首选服务器后在播放器首页下拉刷新即可生效，无需重新登录。
              </p>
            </div>
          </div>
        </section>

        <!-- Network & Edge IP Alerts -->
        <div v-if="me.network?.blocked" class="net-alert">
          <ShieldBan class="net-ico" />
          <div>
            <strong>当前网络已被禁止连接 Emby</strong>
            <p v-if="me.network.block_reason === 'non_mainland'">
              检测到当前访问来源为「{{ networkLabel }}」（非中国大陆 IP）。如果你开启了海外代理或 VPN，请先关闭全局代理，并将本站点{{ me.servers?.some(s => s.direct_stream) ? '及网盘域名（如 115.com）' : '' }}加入直连规则后再播放。
            </p>
            <p v-else>
              检测到当前运营商线路「{{ me.network.isp_label || networkLabel }}」已被管理员禁止接入，请联系分享人处理。
            </p>
          </div>
        </div>

        <div v-if="me.edge_ip_alert" class="net-alert">
          <ShieldBan class="net-ico" />
          <div class="alert-body">
            <strong>从机因客户端 IP 不一致拦截了播放</strong>
            <p>
              {{ relativeTime(me.edge_ip_alert.occurred_at) }}在「{{ me.edge_ip_alert.node_name }}」节点拉流时，视频连接来源为「{{ [me.edge_ip_alert.actual_region, me.edge_ip_alert.actual_isp, me.edge_ip_alert.actual_ip].filter(Boolean).join(' · ') }}」，与主控签发播放链接时看到的 IP（{{ me.edge_ip_alert.expected_ip }}）不一致。如果正在使用代理，请将主控和从机的播放域名都设为直连后重试。
            </p>
            <div v-if="me.edge_ip_alert.direct_rule" class="direct-rule-row">
              <code class="mono">DOMAIN-SUFFIX,{{ me.edge_ip_alert.direct_rule }},DIRECT</code>
              <UiButton variant="secondary" size="sm" @click="copy(`DOMAIN-SUFFIX,${me.edge_ip_alert.direct_rule},DIRECT`)"><Copy />复制规则</UiButton>
            </div>
          </div>
        </div>

        <!-- Wide 4-Tab Workspace Card -->
        <section class="workspace-card">
          <div class="ws-tabs no-scrollbar" role="tablist" aria-label="自助页导航">
            <button type="button" role="tab" :aria-selected="activeTab === 'servers'" :class="{ on: activeTab === 'servers' }" @click="activeTab = 'servers'">
              <span class="lbl-full">我的服务器</span>
              <span class="lbl-short">服务器</span>
            </button>
            <button type="button" role="tab" :aria-selected="activeTab === 'history'" :class="{ on: activeTab === 'history' }" @click="activeTab = 'history'">
              <span class="lbl-full">观影记录</span>
              <span class="lbl-short">观影</span>
              <span v-if="historyData?.summary?.total_items" class="tab-badge num">{{ historyData.summary.total_items }}</span>
            </button>
            <button type="button" role="tab" :aria-selected="activeTab === 'devices'" :class="{ on: activeTab === 'devices' }" @click="activeTab = 'devices'">
              <span>设备</span>
              <span v-if="me.sessions?.length || me.session_count" class="tab-badge num">{{ me.sessions?.length ?? me.session_count }}</span>
            </button>
            <button type="button" role="tab" :aria-selected="activeTab === 'account'" :class="{ on: activeTab === 'account' }" @click="activeTab = 'account'">
              <span class="lbl-full">续期与安全</span>
              <span class="lbl-short">续期安全</span>
            </button>
          </div>

          <div class="ws-body">
            <!-- Tab 1: Servers (7:5 Asymmetric Split on Desktop) -->
            <div v-if="activeTab === 'servers'" class="tab-pane">
              <div v-if="switchedNotice" class="switch-guide" role="status">
                <RefreshCw class="switch-ico" />
                <div class="switch-body">
                  <strong>
                    {{ switchedNotice.draining ? `已预约切换至「${switchedNotice.siteName}」` : `已将「${switchedNotice.siteName}」设为首选` }}
                  </strong>
                  <p>
                    <template v-if="switchedNotice.draining">
                      当前正在播放的视频不会中断；播完退出后回到播放器首页下拉刷新，即可自动进入新片库（无需重新登录）。
                    </template>
                    <template v-else>
                      直接切回播放器，退回首页下拉刷新即可看到新片库，无需重新登录。若当前停留在旧片详情页，请先返回首页再刷新。
                    </template>
                  </p>
                </div>
                <button type="button" class="switch-close" aria-label="关闭提示" @click="switchedNotice = null"><X /></button>
              </div>
              <p v-else-if="me.draining_sessions" class="drain-note">
                有设备正在播放视频，不会立即切断；关闭视频后回首页下拉刷新即可自动切换为「{{ me.active_site_name || '新服务器' }}」，无需重新登录。
              </p>

              <div class="servers-split">
                <!-- Left 7 Cols: Server Switcher (Primary) -->
                <div class="split-primary">
                  <div class="block-head">
                    <div>
                      <h2>我的 Emby 服务器</h2>
                      <p class="faint sub-desc">{{ hasPersonalRoute ? '拖拽排序或点「设为首选」，第 1 位免重登无感生效' : '当前可用 Emby 服务器列表' }}</p>
                    </div>
                    <span v-if="me.servers?.length" class="count-pill num">共 {{ me.servers.length }} 个</span>
                  </div>

                  <p v-if="!me.servers?.length" class="faint none">暂无可用服务器</p>
                  <TransitionGroup v-else-if="hasPersonalRoute" name="list" tag="ul" class="sortable-servers">
                    <li
                      v-for="(server, index) in me.servers"
                      :key="server.site_id"
                      :data-site-id="server.site_id"
                      class="server-card"
                      :class="{
                        current: server.active || index === 0,
                        disabled: !server.enabled,
                        dragging: draggingId === server.site_id,
                        over: dragOverId === server.site_id && draggingId !== null && draggingId !== server.site_id,
                        movable: canReorder,
                      }"
                      :draggable="canReorder && !savingOrder"
                      @dragstart="onDragStart($event, server)"
                      @dragover="onDragOver($event, server)"
                      @drop="onDrop"
                      @dragend="onDragEnd"
                    >
                      <span
                        v-if="canReorder"
                        class="grip"
                        aria-label="拖动排序"
                        title="按住拖动排序"
                        @touchstart="onTouchStart($event, server)"
                        @touchmove="onTouchMove"
                        @touchend="onTouchEnd"
                        @touchcancel="onTouchEnd"
                      >
                        <GripVertical />
                      </span>
                      <span class="rank num" :class="{ primary: index === 0 }">{{ index === 0 ? '首选' : `#${index + 1}` }}</span>
                      <div class="server-info">
                        <span class="server-name">{{ server.name }}<span v-if="server.direct_stream" class="direct-pill">直连免流</span></span>
                        <small v-if="server.active" class="server-state good"><span class="dot good" />当前生效中</small>
                        <small v-else-if="!server.enabled" class="faint">暂不可用</small>
                        <small v-else class="faint">拖到第 1 位或点击右侧按钮无感切换</small>
                      </div>
                      <UiButton
                        v-if="index > 0 && server.enabled"
                        variant="secondary"
                        size="sm"
                        :disabled="savingOrder"
                        @click="promoteToTop(server)"
                      >
                        <ArrowUpToLine />设为首选
                      </UiButton>
                    </li>
                  </TransitionGroup>
                  <ul v-else class="servers">
                    <li v-for="server in me.servers.filter(s => s.enabled)" :key="server.site_id">
                      <span class="name">{{ server.name }}<span v-if="server.direct_stream" class="direct-pill">直连免流</span></span>
                      <div v-for="addr in server.addresses" :key="addr" class="addr">
                        <span class="mono">{{ addr }}</span>
                        <UiButton variant="ghost" size="sm" icon aria-label="复制地址" @click="copy(addr)"><Copy /></UiButton>
                      </div>
                    </li>
                  </ul>
                </div>

                <!-- Right 5 Cols: Recent Watching Preview (Secondary) -->
                <aside class="split-secondary">
                  <div class="block-head">
                    <div>
                      <h2>最近在追</h2>
                      <p class="faint sub-desc">
                        {{ me.isolate_watch_history || historyData?.isolate_watch_history ? '跨服统一进度，换服接着看' : '近期观看记录速览' }}
                      </p>
                    </div>
                    <button type="button" class="link-btn" @click="activeTab = 'history'">
                      全部{{ historyData?.summary?.total_items ? ` ${historyData.summary.total_items} 条` : '' }} →
                    </button>
                  </div>

                  <div v-if="historyPreview.length" class="recent-list">
                    <div v-for="item in historyPreview" :key="item.id" class="recent-card">
                      <div class="recent-top">
                        <span class="recent-title" :title="formatHistoryTitle(item)">{{ formatHistoryTitle(item) }}</span>
                        <span class="recent-pct num">{{ item.progress_percent > 0 ? `${item.progress_percent}%` : '已开' }}</span>
                      </div>
                      <div class="recent-meta faint">
                        {{ item.site_name }}
                        <template v-if="item.position_ticks > 0"> · {{ formatTicksTime(item.position_ticks) }}</template>
                        <template v-if="item.last_played_at"> · {{ relativeTime(item.last_played_at) }}</template>
                      </div>
                      <div v-if="item.progress_percent > 0" class="wh-bar"><span :style="{ width: Math.min(100, item.progress_percent) + '%' }" /></div>
                    </div>
                  </div>
                  <div v-else class="recent-empty faint">
                    在 Emby 客户端开始播放后，这里会展示你的近期在追进度。
                  </div>
                </aside>
              </div>
            </div>

            <!-- Tab 2: Personal Watch History & Cross-Server Favorites -->
            <div v-else-if="activeTab === 'history'" class="tab-pane watch-history-section">
              <div class="sub-switch-bar">
                <div class="sub-seg" role="tablist" aria-label="观影记录与收藏切换">
                  <button
                    type="button"
                    role="tab"
                    :aria-selected="librarySubTab === 'history'"
                    :class="{ on: librarySubTab === 'history' }"
                    @click="librarySubTab = 'history'"
                  >
                    <History />
                    <span>观影记录</span>
                    <span v-if="historyData?.summary?.total_items" class="sub-cnt num">{{ historyData.summary.total_items }}</span>
                  </button>
                  <button
                    type="button"
                    role="tab"
                    :aria-selected="librarySubTab === 'favorites'"
                    :class="{ on: librarySubTab === 'favorites' }"
                    @click="librarySubTab = 'favorites'"
                  >
                    <Heart />
                    <span>想看收藏</span>
                    <span v-if="favoritesData?.summary?.total_items" class="sub-cnt num">{{ favoritesData.summary.total_items }}</span>
                  </button>
                </div>
                <div class="wh-head-right">
                  <span v-if="me.isolate_watch_history || historyData?.isolate_watch_history" class="dm-badge">{{ librarySubTab === 'favorites' ? '跨服统一 · 收藏独立' : '跨服统一 · 进度独立' }}</span>
                  <UiButton
                    v-if="librarySubTab === 'history' && historyData?.summary?.total_items"
                    variant="ghost"
                    size="sm"
                    :disabled="historyBusy"
                    @click="clearAllHistory"
                  >清空</UiButton>
                  <UiButton
                    v-else-if="librarySubTab === 'favorites' && favoritesData?.summary?.total_items"
                    variant="ghost"
                    size="sm"
                    :disabled="favoritesBusy"
                    @click="clearAllFavorites"
                  >清空</UiButton>
                </div>
              </div>

              <template v-if="librarySubTab === 'history'">
              <div class="block-head">
                <h2 class="dm-heading"><History />我的观影记录</h2>
              </div>
              <p class="faint hint">
                {{
                  me.isolate_watch_history || historyData?.isolate_watch_history
                    ? '已开启个人统一观影进度：不管换服、切服还是新分配服务器，始终沿用你自己的同一套「继续观看 / 接下来 / 已看状态」，且与共用源站账号彻底隔离。'
                    : '你的个人统一观影历史，不受换服、切服或站点变动影响。'
                }}
              </p>

              <div v-if="historyData?.summary?.total_items" class="wh-stats">
                <div><span class="wh-stat-label">累计观看</span><strong class="num">{{ historyData.summary.total_items }} 部/集</strong></div>
                <div><span class="wh-stat-label">正在追</span><strong class="num accent">{{ historyData.summary.watching_count }}</strong></div>
                <div><span class="wh-stat-label">已看完</span><strong class="num good">{{ historyData.summary.played_count }}</strong></div>
                <div><span class="wh-stat-label">累计时长</span><strong>{{ formatWatchDuration(historyData.summary.total_watched_seconds) }}</strong></div>
              </div>

              <div v-if="historyData?.summary?.total_items" class="wh-filters">
                <label class="wh-search">
                  <Search />
                  <input v-model="historyQuery" type="search" placeholder="搜索我看过的片名或剧集…" aria-label="搜索观影记录" />
                </label>
                <div class="wh-filter-right">
                  <div class="wh-pills">
                    <button type="button" class="wh-pill" :class="{ active: historyStatus === 'all' }" @click="setHistoryStatus('all')">全部</button>
                    <button type="button" class="wh-pill" :class="{ active: historyStatus === 'watching' }" @click="setHistoryStatus('watching')">在追</button>
                    <button type="button" class="wh-pill" :class="{ active: historyStatus === 'played' }" @click="setHistoryStatus('played')">已看完</button>
                  </div>
                  <select
                    v-if="(historyData.sites?.length || 0) > 1"
                    class="wh-site-select"
                    :value="historySiteId"
                    aria-label="按站点筛选"
                    @change="setHistorySite(Number(($event.target as HTMLSelectElement).value))"
                  >
                    <option :value="0">全部站点</option>
                    <option v-for="s in historyData.sites" :key="s.site_id" :value="s.site_id">{{ s.site_name }} ({{ s.count }})</option>
                  </select>
                </div>
              </div>

              <ul v-if="historyData?.items?.length" class="wh-list">
                <li v-for="item in historyData.items" :key="item.id" class="wh-item">
                  <Film class="wh-ico" />
                  <div class="wh-main">
                    <div class="wh-title-row">
                      <span class="wh-title" :title="formatHistoryTitle(item)">{{ formatHistoryTitle(item) }}</span>
                      <span class="wh-site-tag">{{ item.site_name }}</span>
                    </div>
                    <div class="wh-meta">
                      <span v-if="item.played" class="wh-done">已看完</span>
                      <span v-else-if="item.position_ticks > 0 && item.runtime_ticks > 0" class="num">
                        {{ formatTicksTime(item.position_ticks) }} / {{ formatTicksTime(item.runtime_ticks) }}（{{ item.progress_percent }}%）
                      </span>
                      <span v-else-if="item.position_ticks > 0" class="num">看到 {{ formatTicksTime(item.position_ticks) }}</span>
                      <span v-else>已打开</span>
                      <span v-if="item.last_played_at" class="faint"> · {{ relativeTime(item.last_played_at) }}</span>
                    </div>
                    <div v-if="!item.played && item.progress_percent > 0" class="wh-bar"><span :style="{ width: Math.min(100, item.progress_percent) + '%' }" /></div>
                  </div>
                  <div class="wh-actions">
                    <button
                      type="button"
                      class="wh-act-btn"
                      :class="{ done: item.played }"
                      :disabled="historyBusy"
                      :title="item.played ? '标记为未看' : '标记为已看'"
                      :aria-label="item.played ? '标记为未看' : '标记为已看'"
                      @click="toggleHistoryPlayed(item)"
                    >
                      <CheckCircle2 v-if="item.played" />
                      <Circle v-else />
                    </button>
                    <button
                      type="button"
                      class="wh-act-btn del"
                      :disabled="historyBusy"
                      title="删除此条记录"
                      aria-label="删除此条记录"
                      @click="deleteHistoryItem(item)"
                    >
                      <Trash2 />
                    </button>
                  </div>
                </li>
              </ul>
              <p v-else class="faint none">
                {{ historyQuery || historyStatus !== 'all' || historySiteId ? '没有符合条件的观影记录' : '暂无观影记录，在 Emby 客户端开始播放后会自动记录。' }}
              </p>

              <div v-if="historyData && historyData.total > HISTORY_PAGE_SIZE" class="wh-pager">
                <span class="faint num">共 {{ historyData.total }} 条 · 第 {{ historyPage }} / {{ historyTotalPages }} 页</span>
                <div class="pager-btns">
                  <UiButton size="sm" variant="secondary" :disabled="historyPage <= 1 || historyLoading" @click="stepHistoryPage(-1)">上一页</UiButton>
                  <UiButton size="sm" variant="secondary" :disabled="historyPage >= historyTotalPages || historyLoading" @click="stepHistoryPage(1)">下一页</UiButton>
                </div>
              </div>
              </template>

              <template v-else>
                <div class="block-head">
                  <h2 class="dm-heading"><Heart class="fav-heart-ico" />我的想看收藏</h2>
                </div>
                <p class="faint hint">
                  {{
                    me.isolate_watch_history || favoritesData?.isolate_watch_history
                      ? '跨服统一收藏 / 想看清单：在任意服务器点击 ❤️ 收藏影片或剧集，切到其他服后在客户端「收藏」栏自动同步显示，不与共用账号互相干扰。'
                      : '你在各服务器点击收藏的影片与剧集清单，换服或删站后依然保留。'
                  }}
                </p>

                <div v-if="favoritesData?.summary?.total_items" class="wh-stats">
                  <div><span class="wh-stat-label">累计收藏</span><strong class="num">{{ favoritesData.summary.total_items }} 项</strong></div>
                  <div><span class="wh-stat-label">电影</span><strong class="num accent">{{ favoritesData.summary.movie_count }}</strong></div>
                  <div><span class="wh-stat-label">剧集</span><strong class="num good">{{ favoritesData.summary.series_count }}</strong></div>
                  <div><span class="wh-stat-label">单集 / 其他</span><strong class="num">{{ favoritesData.summary.episode_count + favoritesData.summary.other_count }}</strong></div>
                </div>

                <div v-if="favoritesData?.summary?.total_items" class="wh-filters">
                  <label class="wh-search">
                    <Search />
                    <input v-model="favoritesQuery" type="search" placeholder="搜索我收藏的片名或剧集…" aria-label="搜索想看收藏" />
                  </label>
                  <div class="wh-filter-right">
                    <div class="wh-pills">
                      <button type="button" class="wh-pill" :class="{ active: favoritesType === 'all' }" @click="setFavoritesType('all')">全部</button>
                      <button type="button" class="wh-pill" :class="{ active: favoritesType === 'movie' }" @click="setFavoritesType('movie')">电影</button>
                      <button type="button" class="wh-pill" :class="{ active: favoritesType === 'series' }" @click="setFavoritesType('series')">剧集</button>
                      <button type="button" class="wh-pill" :class="{ active: favoritesType === 'episode' }" @click="setFavoritesType('episode')">单集</button>
                    </div>
                    <select
                      v-if="(favoritesData.sites?.length || 0) > 1"
                      class="wh-site-select"
                      :value="favoritesSiteId"
                      aria-label="按来源站点筛选收藏"
                      @change="setFavoritesSite(Number(($event.target as HTMLSelectElement).value))"
                    >
                      <option :value="0">全部站点</option>
                      <option v-for="s in favoritesData.sites" :key="s.site_id" :value="s.site_id">{{ s.site_name }} ({{ s.count }})</option>
                    </select>
                  </div>
                </div>

                <ul v-if="favoritesData?.items?.length" class="wh-list">
                  <li v-for="item in favoritesData.items" :key="item.id" class="wh-item">
                    <Heart class="wh-ico fav-heart-ico" />
                    <div class="wh-main">
                      <div class="wh-title-row">
                        <span class="wh-title" :title="formatFavoriteTitle(item)">{{ formatFavoriteTitle(item) }}</span>
                        <span class="wh-type-tag">{{ favoriteTypeLabel(item.item_type) }}</span>
                        <span class="wh-site-tag">{{ item.site_name }}</span>
                      </div>
                      <div class="wh-meta">
                        <span v-if="item.production_year">{{ item.production_year }} 年</span>
                        <span v-if="item.favorited_at" class="faint">{{ item.production_year ? ' · ' : '' }}收藏于 {{ relativeTime(item.favorited_at) }}</span>
                      </div>
                    </div>
                    <div class="wh-actions">
                      <button
                        type="button"
                        class="wh-act-btn del"
                        :disabled="favoritesBusy"
                        title="移出收藏清单"
                        aria-label="移出收藏清单"
                        @click="deleteFavoriteItem(item)"
                      >
                        <Trash2 />
                      </button>
                    </div>
                  </li>
                </ul>
                <p v-else class="faint none">
                  {{ favoritesQuery || favoritesType !== 'all' || favoritesSiteId ? '没有符合条件的收藏项' : '暂无收藏内容，在 Emby 客户端点击 ❤️ 收藏后会自动跨服同步到这里。' }}
                </p>

                <div v-if="favoritesData && favoritesData.total > HISTORY_PAGE_SIZE" class="wh-pager">
                  <span class="faint num">共 {{ favoritesData.total }} 项 · 第 {{ favoritesPage }} / {{ favoritesTotalPages }} 页</span>
                  <div class="pager-btns">
                    <UiButton size="sm" variant="secondary" :disabled="favoritesPage <= 1 || favoritesLoading" @click="stepFavoritesPage(-1)">上一页</UiButton>
                    <UiButton size="sm" variant="secondary" :disabled="favoritesPage >= favoritesTotalPages || favoritesLoading" @click="stepFavoritesPage(1)">下一页</UiButton>
                  </div>
                </div>
              </template>
            </div>

            <!-- Tab 3: Devices -->
            <div v-else-if="activeTab === 'devices'" class="tab-pane">
              <div class="block-head">
                <div>
                  <h2>已登录设备（{{ me.sessions?.length ?? me.session_count }}{{ me.max_devices ? ` / ${me.max_devices}` : '' }} 台）</h2>
                  <p class="faint sub-desc">发现陌生设备或达到上限时，可随时在此踢下线。</p>
                </div>
                <UiButton v-if="me.sessions?.length" variant="ghost" size="sm" @click="kick">全部断开</UiButton>
              </div>
              <ul v-if="me.sessions?.length" class="devices">
                <li v-for="(s, i) in me.sessions" :key="s.session_id || i">
                  <MonitorSmartphone />
                  <div>
                    <span>
                      {{ s.device_name || '未知设备' }}
                      <small v-if="s.draining" class="tag warn">观影后切换</small>
                      <small v-else-if="s.playing" class="tag good">播放中{{ s.node_name ? ` · ${s.node_name}` : '' }}</small>
                      <small v-else-if="s.node_name" class="tag">{{ s.node_name }}</small>
                    </span>
                    <small class="faint">{{ [s.client, s.site_name, s.client_region].filter(Boolean).join(' · ') }}</small>
                  </div>
                  <small class="faint">{{ relativeTime(s.last_seen_at) }}</small>
                  <button
                    v-if="s.session_id"
                    type="button"
                    class="kick-one"
                    :disabled="kickingSessionId === s.session_id"
                    title="断开该设备"
                    aria-label="断开该设备"
                    @click="kickOne(s)"
                  >
                    <X />
                  </button>
                </li>
              </ul>
              <p v-else class="faint none">当前没有已登录设备</p>
            </div>

            <!-- Tab 4: Redeem & Password -->
            <div v-else class="tab-pane">
              <div class="account-grid">
                <div class="account-card">
                  <h2>兑换码续期</h2>
                  <p class="faint hint">输入分享人发放的续期码，可立即为当前账号续期或更新流量额度。</p>
                  <form class="redeem-form" @submit.prevent="submitRedeem">
                    <input
                      v-model="redeem.code"
                      class="input mono"
                      maxlength="64"
                      autocapitalize="characters"
                      spellcheck="false"
                      placeholder="例如 YD-XXXX-XXXX-XXXX"
                    />
                    <UiButton variant="primary" type="submit" :loading="redeem.busy">立即兑换</UiButton>
                  </form>
                  <p v-if="redeem.error" class="err redeem-err">{{ redeem.error }}</p>
                </div>

                <div class="account-card">
                  <h2>修改登录密码</h2>
                  <p class="faint hint">Emby 客户端和本自助页使用同一套密码；修改后旧设备需要用新密码重新登录。</p>
                  <form class="pw" @submit.prevent="changePassword">
                    <div class="pw-grid">
                      <UiField label="当前密码" for="me-cur"><input id="me-cur" v-model="pw.current" class="input" type="password" autocomplete="current-password" /></UiField>
                      <UiField label="新密码（至少 4 位）" for="me-new"><input id="me-new" v-model="pw.next" class="input" type="password" autocomplete="new-password" /></UiField>
                    </div>
                    <p v-if="pw.error" class="err">{{ pw.error }}</p>
                    <div class="pw-actions">
                      <UiButton variant="primary" type="submit" :loading="pw.busy">保存新密码</UiButton>
                    </div>
                  </form>
                </div>
              </div>
            </div>
          </div>
        </section>
      </template>
    </main>
  </div>
</template>

<style scoped>
.me { min-height: 100vh; }
.bar {
  position: sticky;
  top: 0;
  z-index: 20;
  background: var(--surface-glass);
  backdrop-filter: saturate(1.7) blur(20px);
  -webkit-backdrop-filter: saturate(1.7) blur(20px);
  border-bottom: 1px solid var(--border);
}
.bar-inner {
  max-width: 1120px;
  margin: 0 auto;
  height: 58px;
  padding: env(safe-area-inset-top) 24px 0;
  display: flex;
  align-items: center;
  justify-content: space-between;
}
.brand { display: flex; align-items: center; gap: 10px; font-weight: 700; font-size: 16px; letter-spacing: -0.02em; }
.brand-mark { display: grid; place-items: center; width: 28px; height: 28px; border-radius: 9px; background: var(--hero-gradient); }
.brand-mark img { width: 16px; height: 16px; filter: brightness(0) invert(1); }
.right { display: flex; align-items: center; gap: 6px; }
.who { margin-right: 4px; font-size: 13px; font-weight: 500; color: var(--text-2); }
.icon { display: grid; place-items: center; width: 32px; height: 32px; border: 1px solid var(--border); border-radius: 50%; background: var(--surface-2); color: var(--text-2); cursor: pointer; }
.icon:hover { background: var(--surface); color: var(--text); }
.icon svg { width: 15px; height: 15px; }

.content { max-width: 1120px; margin: 0 auto; padding: 26px 24px 76px; display: flex; flex-direction: column; gap: 20px; }

/* Flagship Wide Hero Pass Card */
.pass-card {
  padding: 24px 28px;
  border-radius: 22px;
  background: var(--hero-gradient);
  color: #ffffff;
  box-shadow: 0 20px 46px -18px rgba(24, 14, 10, 0.45);
}
.pass-top { display: flex; align-items: center; justify-content: space-between; gap: 10px; flex-wrap: wrap; margin-bottom: 18px; }
.pass-top-left { display: flex; align-items: center; gap: 10px; flex-wrap: wrap; }
.pass-state {
  display: inline-flex;
  align-items: center;
  gap: 7px;
  padding: 4px 11px;
  border-radius: 999px;
  background: rgba(255, 255, 255, 0.15);
  font-size: 12px;
  font-weight: 600;
}
.pass-greet { font-size: 13px; color: rgba(255, 255, 255, 0.8); font-weight: 500; }
.pass-net {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  padding: 4px 11px;
  border-radius: 999px;
  background: rgba(255, 255, 255, 0.12);
  font-size: 12px;
  color: rgba(255, 255, 255, 0.9);
}
.pass-net svg { width: 13px; height: 13px; color: #34d399; }

.pass-grid {
  display: grid;
  grid-template-columns: minmax(0, 5fr) minmax(0, 7fr);
  gap: 28px;
  align-items: center;
}
.pass-left { padding-right: 24px; border-right: 1px solid rgba(255, 255, 255, 0.14); display: flex; flex-direction: column; gap: 16px; }
.usage-label { font-size: 12.5px; color: rgba(255, 255, 255, 0.76); }
.big { margin-top: 4px; font-size: 34px; font-weight: 700; letter-spacing: -0.03em; line-height: 1.15; }
.of { font-size: 14px; font-weight: 500; color: rgba(255, 255, 255, 0.72); }
.pass-bar { height: 7px; margin-top: 10px; border-radius: 999px; background: rgba(255, 255, 255, 0.18); overflow: hidden; }
.pass-bar span { display: block; height: 100%; border-radius: inherit; background: linear-gradient(90deg, #ff966b 0%, #ffffff 100%); transition: width 400ms var(--ease); }
.pass-sub { margin: 7px 0 0; font-size: 12px; color: rgba(255, 255, 255, 0.72); }

.pass-facts {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 8px;
  margin: 0;
}
.pass-facts > div { padding: 9px 11px; border-radius: 12px; background: rgba(255, 255, 255, 0.1); }
.pass-facts dt { font-size: 11px; color: rgba(255, 255, 255, 0.7); }
.pass-facts dd { margin: 2px 0 0; font-size: 13.5px; font-weight: 600; display: flex; align-items: baseline; gap: 5px; flex-wrap: wrap; }
.pass-facts small { font-size: 11px; font-weight: 400; color: rgba(255, 255, 255, 0.72); }

/* Right Focal Connection Area inside Hero Card */
.pass-right { display: flex; flex-direction: column; gap: 10px; min-width: 0; }
.conn-head { display: flex; align-items: center; justify-content: space-between; gap: 10px; flex-wrap: wrap; }
.conn-label { font-size: 12px; font-weight: 700; letter-spacing: 0.04em; color: rgba(255, 255, 255, 0.85); }
.conn-tip { font-size: 12px; color: rgba(255, 255, 255, 0.68); }
.conn-box {
  border-radius: 16px;
  background: rgba(0, 0, 0, 0.28);
  border: 1px solid rgba(255, 255, 255, 0.14);
  overflow: hidden;
  backdrop-filter: blur(8px);
}
.conn-row {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 14px;
  padding: 14px 16px;
}
.conn-row + .conn-row { border-top: 1px solid rgba(255, 255, 255, 0.11); }
.conn-row.dm-row { background: rgba(255, 255, 255, 0.035); }
.conn-info { min-width: 0; flex: 1; display: flex; flex-direction: column; gap: 4px; }
.conn-title { display: flex; align-items: center; gap: 7px; flex-wrap: wrap; font-size: 12px; font-weight: 600; color: rgba(255, 255, 255, 0.86); }
.conn-tag { padding: 1px 7px; border-radius: 6px; background: rgba(255, 255, 255, 0.16); font-size: 11px; font-weight: 600; color: #ffffff; }
.conn-sub { font-size: 11.5px; font-weight: 400; color: rgba(255, 255, 255, 0.64); }
.conn-guide-btn {
  padding: 1px 7px;
  border: 0;
  border-radius: 6px;
  background: rgba(255, 255, 255, 0.14);
  color: #ffffff;
  font-size: 11px;
  font-weight: 600;
  cursor: pointer;
}
.conn-guide-btn:hover { background: rgba(255, 255, 255, 0.24); }
.conn-url { font-size: 13.5px; font-weight: 500; color: #ffffff; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; user-select: all; }
.hero-copy-primary,
.hero-copy-sub {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  height: 34px;
  padding: 0 14px;
  border-radius: 10px;
  font-size: 12.5px;
  font-weight: 700;
  cursor: pointer;
  flex: 0 0 auto;
  white-space: nowrap;
  transition: opacity var(--dur) var(--ease), background var(--dur) var(--ease);
}
.hero-copy-primary { border: 0; background: #ffffff; color: #141416; }
.hero-copy-primary:hover { opacity: 0.92; }
.hero-copy-sub { border: 1px solid rgba(255, 255, 255, 0.22); background: rgba(255, 255, 255, 0.15); color: #ffffff; }
.hero-copy-sub:hover { background: rgba(255, 255, 255, 0.25); }
.hero-copy-primary svg, .hero-copy-sub svg { width: 13.5px; height: 13.5px; }
.conn-guide {
  padding: 11px 16px;
  border-top: 1px solid rgba(255, 255, 255, 0.11);
  background: rgba(0, 0, 0, 0.22);
  font-size: 12px;
  color: rgba(255, 255, 255, 0.86);
  display: flex;
  flex-direction: column;
  gap: 4px;
  line-height: 1.5;
}
.conn-foot-tip { margin: 0; padding: 0 2px; font-size: 12px; color: rgba(255, 255, 255, 0.68); }

/* Alerts */
.net-alert { display: flex; align-items: flex-start; gap: 10px; padding: 14px 16px; border-radius: var(--radius-lg); border: 1px solid color-mix(in srgb, var(--bad) 36%, var(--border)); background: var(--bad-soft); font-size: 13px; line-height: 1.55; }
.net-alert .net-ico { width: 17px; height: 17px; color: var(--bad); flex: 0 0 17px; margin-top: 2px; }
.net-alert strong { display: block; color: var(--bad); margin-bottom: 2px; }
.net-alert p { margin: 0; color: var(--text-2); }
.alert-body { flex: 1; min-width: 0; }
.direct-rule-row { display: flex; align-items: center; justify-content: space-between; gap: 10px; flex-wrap: wrap; margin-top: 8px; padding: 7px 10px; border-radius: var(--radius-sm); background: var(--surface); border: 1px solid var(--border); }
.direct-rule-row code { font-size: 12px; color: var(--text); overflow-wrap: anywhere; }

/* Workspace Card + Zero-Scrollbar Tabs */
.workspace-card {
  border-radius: var(--radius-lg);
  background: var(--surface);
  border: 1px solid var(--border);
  box-shadow: var(--shadow-card);
  overflow: hidden;
}
.ws-tabs {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 6px 20px 0;
  border-bottom: 1px solid var(--border);
}
.ws-tabs button {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  gap: 6px;
  padding: 12px 14px;
  border: 0;
  border-bottom: 2px solid transparent;
  background: transparent;
  color: var(--text-2);
  font-size: 14px;
  font-weight: 600;
  white-space: nowrap;
  cursor: pointer;
  transition: color var(--dur) var(--ease), border-color var(--dur) var(--ease);
}
.ws-tabs button:hover { color: var(--text); }
.ws-tabs button.on { color: var(--accent); border-bottom-color: var(--accent); }
.lbl-short { display: none; }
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
.ws-body { padding: 24px; }
.tab-pane { display: flex; flex-direction: column; gap: 16px; }

.block-head { display: flex; align-items: flex-start; justify-content: space-between; gap: 12px; }
h2 { margin: 0; font-size: 15.5px; font-weight: 700; letter-spacing: -0.015em; }
.sub-desc { margin: 3px 0 0; font-size: 12.5px; }
.hint { margin: 0; font-size: 13px; }
.count-pill { padding: 3px 10px; border-radius: 999px; background: var(--surface-2); color: var(--text-2); font-size: 12px; font-weight: 600; flex: 0 0 auto; }
.link-btn { border: 0; background: transparent; color: var(--accent); font-size: 12.5px; font-weight: 700; cursor: pointer; flex: 0 0 auto; padding: 2px 0; }
.link-btn:hover { text-decoration: underline; }

/* Asymmetric 7:5 Servers Split */
.servers-split { display: grid; grid-template-columns: minmax(0, 7fr) minmax(0, 5fr); gap: 24px; align-items: start; }
.split-primary { display: flex; flex-direction: column; gap: 12px; }
.split-secondary { display: flex; flex-direction: column; gap: 12px; padding-left: 24px; border-left: 1px solid var(--border); }

.recent-list { display: flex; flex-direction: column; gap: 10px; }
.recent-card { padding: 12px 14px; border-radius: var(--radius-sm); border: 1px solid var(--border); background: var(--surface-2); display: flex; flex-direction: column; gap: 5px; }
.recent-top { display: flex; align-items: center; justify-content: space-between; gap: 8px; }
.recent-title { font-size: 13.5px; font-weight: 600; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.recent-pct { font-size: 12px; font-weight: 700; color: var(--accent); flex: 0 0 auto; }
.recent-meta { font-size: 12px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.recent-empty { padding: 24px 16px; border-radius: var(--radius-sm); border: 1px dashed var(--border-strong); text-align: center; font-size: 12.5px; }

.switch-guide { display: flex; align-items: flex-start; gap: 10px; padding: 12px 14px; border-radius: var(--radius-sm); border: 1px solid color-mix(in srgb, var(--good) 36%, var(--border)); background: var(--good-soft); font-size: 12.5px; line-height: 1.55; }
.switch-ico { width: 15px; height: 15px; color: var(--good); flex: 0 0 15px; margin-top: 2px; }
.switch-body { flex: 1; min-width: 0; }
.switch-body strong { display: block; color: var(--good); font-size: 13px; margin-bottom: 2px; }
.switch-body p { margin: 0; color: var(--text-2); }
.switch-close { display: grid; place-items: center; width: 22px; height: 22px; border: 0; border-radius: 50%; background: transparent; color: var(--text-3); cursor: pointer; flex: 0 0 22px; }
.switch-close svg { width: 13px; height: 13px; }
.drain-note { margin: 0; padding: 10px 13px; border-radius: var(--radius-sm); background: var(--warn-soft); color: var(--warn); font-size: 12.5px; }

.sortable-servers { position: relative; display: flex; flex-direction: column; gap: 9px; margin: 0; padding: 0; list-style: none; }
.server-card {
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 13px 15px;
  border: 1px solid var(--border);
  border-radius: var(--radius-sm);
  background: var(--surface-2);
  transition: transform 160ms var(--ease), border-color 160ms var(--ease), background 160ms var(--ease), box-shadow 160ms var(--ease), opacity 160ms var(--ease);
}
.server-card.movable { cursor: grab; user-select: none; }
.server-card.movable:active { cursor: grabbing; }
.server-card.current { border-color: var(--accent-border); background: linear-gradient(90deg, var(--accent-soft) 0%, var(--surface) 75%); }
.server-card.disabled { opacity: 0.6; }
.server-card.dragging { opacity: 0.52; transform: scale(0.985); border-style: dashed; border-color: var(--accent); }
.server-card.over { border-color: var(--accent); box-shadow: 0 0 0 3px var(--accent-soft); }
.grip { display: grid; place-items: center; width: 24px; height: 28px; color: var(--text-3); touch-action: none; flex: 0 0 24px; }
.grip svg { width: 16px; height: 16px; }
.rank { display: inline-flex; align-items: center; justify-content: center; min-width: 38px; height: 23px; padding: 0 8px; border-radius: 999px; background: var(--surface); border: 1px solid var(--border); color: var(--text-2); font-size: 11px; font-weight: 700; flex: 0 0 auto; }
.rank.primary { background: var(--accent); border-color: var(--accent); color: #ffffff; }
.server-info { flex: 1; min-width: 0; display: flex; flex-direction: column; gap: 2px; }
.server-name { font-size: 14px; font-weight: 600; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.server-state { display: inline-flex; align-items: center; gap: 6px; font-size: 12px; color: var(--good); font-weight: 500; }
.direct-pill { display: inline-flex; align-items: center; margin-left: 6px; padding: 1px 7px; border-radius: 999px; background: var(--good-soft); color: var(--good); font-size: 11px; font-weight: 600; vertical-align: middle; }

.servers { margin: 0; padding: 0; list-style: none; display: flex; flex-direction: column; gap: 8px; }
.servers li { padding: 12px 14px; border-radius: var(--radius-sm); background: var(--surface-2); }
.servers .name { font-size: 13.5px; font-weight: 600; }
.addr { display: flex; align-items: center; justify-content: space-between; gap: 8px; margin-top: 4px; }
.addr .mono { overflow-wrap: anywhere; }

/* Watch History & Favorites Tab */
.sub-switch-bar { display: flex; align-items: center; justify-content: space-between; gap: 10px; flex-wrap: wrap; }
.sub-seg {
  display: inline-flex;
  padding: 3px;
  border-radius: 11px;
  background: var(--surface-2);
  border: 1px solid var(--border);
  gap: 2px;
}
.sub-seg button {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  height: 31px;
  padding: 0 12px;
  border: 0;
  border-radius: 8px;
  background: transparent;
  color: var(--text-2);
  font-size: 12.5px;
  font-weight: 600;
  cursor: pointer;
  transition: background var(--dur) var(--ease), color var(--dur) var(--ease);
}
.sub-seg button svg { width: 13.5px; height: 13.5px; }
.sub-seg button.on { background: var(--surface); color: var(--text); box-shadow: 0 1px 3px rgba(15, 23, 42, 0.08); }
.sub-cnt {
  padding: 0 6px;
  height: 17px;
  border-radius: 999px;
  background: var(--accent-soft);
  color: var(--accent);
  font-size: 11px;
  display: inline-flex;
  align-items: center;
}
.fav-heart-ico { color: #e11d48 !important; }
.wh-type-tag { flex: 0 0 auto; padding: 1px 7px; border-radius: 999px; background: var(--accent-soft); color: var(--accent); font-size: 11px; font-weight: 600; }
.dm-heading { display: inline-flex; align-items: center; gap: 7px; }
.dm-heading svg { width: 17px; height: 17px; color: var(--accent); }
.dm-badge { padding: 3px 10px; border-radius: 999px; background: var(--good-soft); color: var(--good); font-size: 11.5px; font-weight: 600; }
.wh-head-right { display: flex; align-items: center; gap: 8px; }
.wh-stats { display: grid; grid-template-columns: repeat(4, minmax(0, 1fr)); gap: 10px; }
.wh-stats div { padding: 11px 14px; border-radius: var(--radius-sm); background: var(--surface-2); display: flex; flex-direction: column; gap: 3px; min-width: 0; }
.wh-stat-label { font-size: 11.5px; color: var(--text-3); }
.wh-stats strong { font-size: 15px; font-weight: 700; color: var(--text); }
.wh-stats strong.accent { color: var(--accent); }
.wh-stats strong.good { color: var(--good); }
.wh-filters { display: flex; align-items: center; justify-content: space-between; gap: 10px; flex-wrap: wrap; }
.wh-search {
  flex: 1 1 220px;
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
.wh-search:focus-within { background: var(--surface); border-color: var(--accent); box-shadow: 0 0 0 3px var(--accent-soft); }
.wh-search svg { width: 14px; height: 14px; flex: 0 0 auto; }
.wh-search input { flex: 1; min-width: 0; border: 0; background: transparent; outline: none; font-size: 13px; color: var(--text); }
.wh-filter-right { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
.wh-pills { display: flex; gap: 6px; }
.wh-pill { height: 32px; padding: 0 12px; border-radius: 999px; border: 1px solid var(--border); background: var(--surface-2); color: var(--text-2); font-size: 12px; font-weight: 600; cursor: pointer; }
.wh-pill.active { background: var(--accent); border-color: var(--accent); color: #fff; }
.wh-site-select { height: 32px; padding: 0 12px; border-radius: 999px; border: 1px solid var(--border); background: var(--surface-2); color: var(--text); font-size: 12px; }
.wh-list { margin: 0; padding: 0; list-style: none; display: flex; flex-direction: column; gap: 8px; }
.wh-item { display: flex; align-items: center; gap: 12px; padding: 12px 14px; border-radius: var(--radius-sm); border: 1px solid var(--border); background: var(--surface-2); }
.wh-ico { width: 16px; height: 16px; color: var(--text-3); flex: 0 0 16px; }
.wh-main { flex: 1; min-width: 0; display: flex; flex-direction: column; gap: 4px; }
.wh-title-row { display: flex; align-items: center; gap: 8px; min-width: 0; }
.wh-title { font-size: 13.5px; font-weight: 600; color: var(--text); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.wh-site-tag { flex: 0 0 auto; padding: 1px 8px; border-radius: 999px; background: var(--surface); border: 1px solid var(--border); color: var(--text-2); font-size: 11px; font-weight: 500; }
.wh-meta { font-size: 12px; color: var(--text-2); }
.wh-done { color: var(--good); font-weight: 600; }
.wh-bar { height: 4px; border-radius: 999px; background: var(--border-strong); overflow: hidden; margin-top: 2px; max-width: 300px; }
.wh-bar span { display: block; height: 100%; border-radius: inherit; background: var(--accent); }
.wh-actions { display: flex; align-items: center; gap: 2px; flex: 0 0 auto; }
.wh-act-btn { display: grid; place-items: center; width: 30px; height: 30px; border: 0; border-radius: 50%; background: transparent; color: var(--text-3); cursor: pointer; }
.wh-act-btn svg { width: 15px; height: 15px; }
.wh-act-btn:hover:not(:disabled) { background: var(--surface); color: var(--text); }
.wh-act-btn.done { color: var(--good); }
.wh-act-btn.del:hover:not(:disabled) { background: var(--bad-soft); color: var(--bad); }
.wh-pager { display: flex; align-items: center; justify-content: space-between; gap: 10px; padding-top: 8px; border-top: 1px solid var(--border); font-size: 12.5px; }
.pager-btns { display: flex; gap: 8px; }

/* Devices Tab */
.devices { margin: 0; padding: 0; list-style: none; display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 10px; }
.devices li { display: flex; align-items: center; gap: 12px; padding: 13px 15px; border-radius: var(--radius-sm); border: 1px solid var(--border); background: var(--surface-2); font-size: 13.5px; }
.devices svg { width: 16px; height: 16px; color: var(--text-3); flex: 0 0 16px; }
.devices div { flex: 1; min-width: 0; display: flex; flex-direction: column; gap: 3px; }
.devices small { font-size: 12px; }
.tag { display: inline-block; margin-left: 6px; padding: 1px 7px; border-radius: 999px; font-size: 10.5px; font-weight: 600; background: var(--surface); color: var(--text-2); }
.tag.warn { background: var(--warn-soft); color: var(--warn); }
.tag.good { background: var(--good-soft); color: var(--good); }
.kick-one { display: grid; place-items: center; width: 28px; height: 28px; border: 0; border-radius: 50%; background: transparent; color: var(--text-3); cursor: pointer; flex: 0 0 28px; }
.kick-one:hover:not(:disabled) { background: var(--bad-soft); color: var(--bad); }
.kick-one svg { width: 14px; height: 14px; color: inherit; }

/* Account Tab */
.account-grid { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 18px; }
.account-card { padding: 18px 20px; border-radius: var(--radius); border: 1px solid var(--border); background: var(--surface-2); display: flex; flex-direction: column; gap: 12px; }
.redeem-form { display: flex; gap: 8px; }
.redeem-form .input { flex: 1; background: var(--surface); }
.pw { display: flex; flex-direction: column; gap: 12px; }
.pw-grid { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 12px; }
.pw-grid .input { background: var(--surface); }
.pw-actions { display: flex; justify-content: flex-end; }
.err { margin: 0; color: var(--bad); font-size: 13px; }
.none { font-size: 13px; margin: 0; padding: 24px 0; text-align: center; }

@media (max-width: 920px) {
  .pass-grid { grid-template-columns: 1fr; gap: 18px; }
  .pass-left { padding-right: 0; border-right: 0; }
  .servers-split { grid-template-columns: 1fr; gap: 20px; }
  .split-secondary { padding-left: 0; border-left: 0; padding-top: 18px; border-top: 1px solid var(--border); }
  .devices, .account-grid { grid-template-columns: 1fr; }
}
@media (max-width: 600px) {
  .bar-inner { padding: env(safe-area-inset-top) 14px 0; }
  .content { padding: 16px 14px 64px; gap: 14px; }
  .pass-card { padding: 18px; border-radius: 18px; }
  .big { font-size: 28px; }
  .conn-row { padding: 12px; gap: 10px; }
  .hero-copy-primary, .hero-copy-sub { padding: 0 10px; height: 32px; font-size: 12px; }
  .ws-tabs { display: grid; grid-template-columns: repeat(4, minmax(0, 1fr)); padding: 4px 4px 0; gap: 0; }
  .ws-tabs button { padding: 10px 2px; font-size: 12.5px; gap: 4px; }
  .lbl-full { display: none; }
  .lbl-short { display: inline; }
  .ws-body { padding: 16px 14px; }
  .wh-stats { grid-template-columns: repeat(2, minmax(0, 1fr)); }
  .pw-grid { grid-template-columns: 1fr; }
}
</style>
