<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import {
  Activity,
  AlertTriangle,
  ArrowUpRight,
  ChevronDown,
  Cpu,
  MonitorSmartphone,
  Radio,
  Server,
} from '@lucide/vue'
import AreaChart from '@/components/charts/AreaChart.vue'
import AnalyticsTab from '@/components/dashboard/AnalyticsTab.vue'
import PageHeader from '@/components/ui/PageHeader.vue'
import UiDialog from '@/components/ui/UiDialog.vue'
import {
  dashboardApi,
  edgeApi,
  ispRoutesApi,
  shareApi,
  type AnalyticsNodeTrafficItem,
  type DashboardAnalyticsResponse,
  type DashboardInsights,
  type EdgeNode,
  type ISPRoutesResponse,
  type LiveShareSession,
  type ShareUser,
  type TrafficSnapshot,
  type TrendResponse,
} from '@/api'
import { errorMessage, toast } from '@/stores/toast'
import { formatBpsAsRate, formatBpsText, formatByteRate, formatBytes, relativeTime } from '@/utils/format'

interface DashboardAlert {
  key: string
  tone: 'bad' | 'warn'
  title: string
  detail: string
  actionLabel: string
  to: string
}

interface NodeLoadRow {
  id: number
  name: string
  isMaster: boolean
  online: boolean
  status: string
  streams: number
  bps: number
  trafficUsed: number
  sharePercent: number
  tripped: boolean
}

const router = useRouter()
const snapshot = ref<TrafficSnapshot | null>(null)
const insights = ref<DashboardInsights | null>(null)
const analytics = ref<DashboardAnalyticsResponse | null>(null)
const edgeNodes = ref<EdgeNode[]>([])
const ispRoutes = ref<ISPRoutesResponse | null>(null)
const shares = ref<ShareUser[]>([])
const liveSessions = ref<LiveShareSession[]>([])

const kickingSessionId = ref('')
const confirmKickId = ref('')
const sessionTab = ref<'watching' | 'idle'>('watching')
const deviceModalOpen = ref(false)
const deviceModalFilter = ref<'all' | 'watching' | 'idle'>('all')
const alertsExpanded = ref(false)
const hoveredHour = ref<number | null>(null)

const trend = ref<TrendResponse | null>(null)
const range = ref('realtime')
const siteId = ref('all')
const metric = ref<'speed' | 'volume'>('speed')
const dashTab = ref<'overview' | 'analytics'>('overview')

const RANGES = [
  { key: 'realtime', label: '实时' },
  { key: 'hour', label: '1 小时' },
  { key: 'day', label: '24 小时' },
  { key: '7d', label: '7 天' },
  { key: 'month', label: '30 天' },
]

let snapReqGen = 0
const loadSnapshot = async () => {
  const gen = ++snapReqGen
  const [snap, live] = await Promise.allSettled([dashboardApi.snapshot(), shareApi.liveSessions()])
  if (gen !== snapReqGen) return
  if (snap.status === 'fulfilled') snapshot.value = snap.value
  if (live.status === 'fulfilled') liveSessions.value = live.value
}

async function kickLiveSession(item: LiveShareSession) {
  if (!item.session_id || !item.share_user_id || kickingSessionId.value) return
  kickingSessionId.value = item.session_id
  try {
    await shareApi.kickSession(item.share_user_id, item.session_id)
    toast.success(`已断开 ${item.username} 的「${item.device_name || '该设备'}」`)
    liveSessions.value = liveSessions.value.filter(s => s.session_id !== item.session_id)
    confirmKickId.value = ''
  } catch (error) {
    toast.error(errorMessage(error, '断开失败'))
  } finally {
    kickingSessionId.value = ''
  }
}

let trendReqGen = 0
const loadTrend = async () => {
  const gen = ++trendReqGen
  try {
    const res = await dashboardApi.trends(siteId.value, range.value)
    if (gen !== trendReqGen) return
    trend.value = res
  } catch {
    if (gen === trendReqGen) trend.value = null
  }
}

let sideReqGen = 0
async function loadSide() {
  const gen = ++sideReqGen
  const [i, s, a, e, r] = await Promise.allSettled([
    dashboardApi.insights(),
    shareApi.list(),
    dashboardApi.analytics(),
    edgeApi.list(),
    ispRoutesApi.get(),
  ])
  if (gen !== sideReqGen) return
  if (i.status === 'fulfilled') insights.value = i.value
  if (s.status === 'fulfilled') shares.value = s.value
  if (a.status === 'fulfilled' && a.value) analytics.value = a.value
  if (e.status === 'fulfilled' && Array.isArray(e.value)) edgeNodes.value = e.value
  if (r.status === 'fulfilled' && r.value) ispRoutes.value = r.value
}

let fast: ReturnType<typeof setInterval> | undefined
let slow: ReturnType<typeof setInterval> | undefined
onMounted(() => {
  loadSnapshot()
  loadTrend()
  loadSide()
  fast = setInterval(() => {
    if (document.visibilityState !== 'visible' || dashTab.value !== 'overview') return
    loadSnapshot()
    if (range.value === 'realtime' || range.value === 'hour') loadTrend()
  }, 5000)
  slow = setInterval(() => {
    if (document.visibilityState !== 'visible' || dashTab.value !== 'overview') return
    loadSide()
    if (range.value !== 'realtime') loadTrend()
  }, 60000)
})
onBeforeUnmount(() => {
  clearInterval(fast)
  clearInterval(slow)
})
watch([range, siteId], loadTrend)
watch(dashTab, tab => {
  if (tab === 'overview') {
    loadSnapshot()
    loadTrend()
    loadSide()
  }
})

const rate = (bps: number) => formatBytes(bps) + '/s'

function playbackTime(seconds: number): string {
  const safe = Math.max(0, Math.floor(seconds))
  const hours = Math.floor(safe / 3600)
  const minutes = Math.floor(safe / 60) % 60
  const remainder = safe % 60
  const pad = (value: number) => String(value).padStart(2, '0')
  return hours ? `${hours}:${pad(minutes)}:${pad(remainder)}` : `${pad(minutes)}:${pad(remainder)}`
}

function playbackPercent(s: LiveShareSession): number | null {
  if (s.now_playing_position_seconds == null || !s.now_playing_duration_seconds || s.now_playing_duration_seconds <= 0) {
    return null
  }
  return Math.max(0, Math.min(100, Math.round((s.now_playing_position_seconds / s.now_playing_duration_seconds) * 100)))
}

function uptime(seconds: number) {
  const d = Math.floor(seconds / 86400)
  const h = Math.floor((seconds % 86400) / 3600)
  const m = Math.floor((seconds % 3600) / 60)
  return d ? `${d} 天 ${h} 小时` : h ? `${h} 小时 ${m} 分` : `${m} 分钟`
}

function daysUntilExpiry(raw: string | undefined): number | null {
  const text = (raw || '').trim()
  if (!text) return null
  const normalized = /^\d{4}-\d{2}-\d{2}$/.test(text) ? `${text}T23:59:59` : text
  const ms = Date.parse(normalized)
  if (!Number.isFinite(ms)) return null
  return Math.ceil((ms - Date.now()) / 86400000)
}

const timeFormat = computed(() => {
  const r = range.value
  return (ms: number) => {
    const d = new Date(ms)
    const pad = (n: number) => String(n).padStart(2, '0')
    if (r === '7d' || r === 'month') return `${d.getMonth() + 1}/${d.getDate()}`
    return `${pad(d.getHours())}:${pad(d.getMinutes())}${r === 'realtime' ? ':' + pad(d.getSeconds()) : ''}`
  }
})

const chart = computed(() => {
  const points = trend.value?.points || []
  const speed = metric.value === 'speed'
  return {
    labels: points.map(p => p.timestamp_ms),
    format: speed ? rate : (v: number) => formatBytes(v),
    series: [
      { name: '下行', color: 'var(--accent)', values: points.map(p => (speed ? p.download_bps : p.bytes_out) || 0) },
      { name: '上行', color: 'var(--good)', values: points.map(p => (speed ? p.upload_bps : p.bytes_in) || 0) },
    ],
  }
})

const chartStats = computed(() => {
  const down = chart.value.series[0]?.values || []
  if (!down.length) return null
  let peak = 0
  let sum = 0
  for (const v of down) {
    if (v > peak) peak = v
    sum += v
  }
  const avg = sum / down.length
  return {
    peak: chart.value.format(peak),
    avg: chart.value.format(avg),
  }
})

const current = computed(() => {
  const points = trend.value?.points || []
  const last = points[points.length - 1]
  return { down: last?.download_bps || 0, up: last?.upload_bps || 0 }
})

const online = computed(() => liveSessions.value.length || shares.value.reduce((n, u) => n + (u.session_count || 0), 0))
const watchingSessions = computed(() => liveSessions.value.filter(s => s.playing))
const idleSessions = computed(() => liveSessions.value.filter(s => !s.playing))
const pausedCount = computed(() => watchingSessions.value.filter(s => s.now_playing_paused).length)
const playingCount = computed(() => watchingSessions.value.length - pausedCount.value)

const modalSessions = computed(() => {
  if (deviceModalFilter.value === 'watching') return watchingSessions.value
  if (deviceModalFilter.value === 'idle') return idleSessions.value
  return liveSessions.value
})

const billingLabel = computed(() => {
  const mode = snapshot.value?.billing_mode || analytics.value?.billing_mode
  const modeText = mode === 'outbound' ? '单向下行' : mode ? '双向计费' : ''
  const totalText = snapshot.value ? `累计 ${formatBytes(snapshot.value.total_traffic)}` : ''
  return [modeText, totalText].filter(Boolean).join(' · ') || '实时统计'
})

const edgeSummary = computed(() => {
  const sum = analytics.value?.summary
  if (sum && (sum.total_edge_nodes > 0 || edgeNodes.value.length > 0)) {
    const total = sum.total_edge_nodes || edgeNodes.value.filter(n => !n.is_master).length
    const active = sum.active_edge_nodes ?? edgeNodes.value.filter(n => !n.is_master && n.online).length
    return {
      hasEdges: total > 0,
      offloadPercent: Number(sum.offload_percent ?? 0),
      active,
      total,
    }
  }
  const edges = edgeNodes.value.filter(n => !n.is_master)
  return {
    hasEdges: edges.length > 0,
    offloadPercent: 0,
    active: edges.filter(n => n.online).length,
    total: edges.length,
  }
})

const alerts = computed<DashboardAlert[]>(() => {
  const list: DashboardAlert[] = []

  const offlineEdges = edgeNodes.value.filter(n => !n.is_master && n.enabled && n.status === 'offline')
  if (offlineEdges.length) {
    list.push({
      key: 'offline-edges',
      tone: 'bad',
      title: `${offlineEdges.length} 台边缘节点离线`,
      detail: offlineEdges
        .slice(0, 2)
        .map(n => n.name)
        .join('、') + (offlineEdges.length > 2 ? ' 等' : ''),
      actionLabel: '排查节点',
      to: '/nodes',
    })
  }

  const trippedNodes = edgeNodes.value.filter(n => n.any_circuit_tripped)
  if (trippedNodes.length) {
    list.push({
      key: 'tripped-nodes',
      tone: 'warn',
      title: `${trippedNodes.length} 台节点触发三网熔断`,
      detail: trippedNodes
        .slice(0, 2)
        .map(n => n.name)
        .join('、') + (trippedNodes.length > 2 ? ' 等' : ''),
      actionLabel: '查看节点',
      to: '/nodes',
    })
  }

  const degradedCount = ispRoutes.value?.user_adaptive_routing ? Number(ispRoutes.value.adaptive_degraded_count || 0) : 0
  if (degradedCount > 0) {
    list.push({
      key: 'adaptive-degraded',
      tone: 'warn',
      title: `智能选路避让 ${degradedCount} 条卡顿链路`,
      detail: `${ispRoutes.value?.adaptive_bucket_label || '当前时段'}已自动切流优选节点`,
      actionLabel: '看线路',
      to: '/routes',
    })
  }

  if (insights.value && !insights.value.log_healthy) {
    list.push({
      key: 'log-unhealthy',
      tone: 'bad',
      title: '请求日志写入异常',
      detail: insights.value.dropped_logs ? `已丢弃 ${insights.value.dropped_logs} 条日志` : '请检查日志队列与磁盘空间',
      actionLabel: '查日志',
      to: '/logs',
    })
  }

  const expiringUsers = shares.value.filter(u => {
    if (u.status !== 'active' || !u.expires_at) return false
    const days = daysUntilExpiry(u.expires_at)
    return days !== null && days >= 0 && days <= 3
  })
  const issueUsers = shares.value.filter(u => u.status === 'quota' || u.status === 'expired')
  if (expiringUsers.length || issueUsers.length) {
    const parts: string[] = []
    if (expiringUsers.length) parts.push(`${expiringUsers.length} 个 3 天内到期`)
    if (issueUsers.length) parts.push(`${issueUsers.length} 个已过期或超额`)
    list.push({
      key: 'share-users',
      tone: 'warn',
      title: `分享账号提醒（${expiringUsers.length + issueUsers.length}）`,
      detail: parts.join(' · '),
      actionLabel: '去处理',
      to: '/share',
    })
  }

  return list
})

const sites = computed(() => [...(snapshot.value?.live_sites || [])].sort((a, b) => (b.monthly_traffic || 0) - (a.monthly_traffic || 0)))
const totalSiteMonthly = computed(() => Math.max(1, sites.value.reduce((acc, s) => acc + (s.monthly_traffic || 0), 0)))

const nodeLoadRows = computed<NodeLoadRow[]>(() => {
  const edgeById = new Map<number, EdgeNode>()
  for (const n of edgeNodes.value) edgeById.set(n.id, n)

  const breakdown: AnalyticsNodeTrafficItem[] = analytics.value?.node_breakdown || []
  if (breakdown.length) {
    return [...breakdown]
      .map(item => {
        const live = edgeById.get(item.node_id)
        return {
          id: item.node_id,
          name: item.name,
          isMaster: item.is_master,
          online: live ? live.online : item.online,
          status: live ? live.status : item.status,
          streams: live ? live.active_streams : item.active_streams,
          bps: live ? live.current_bps : item.current_bps,
          trafficUsed: item.traffic_used,
          sharePercent: Number(item.share_percent ?? 0),
          tripped: !!live?.any_circuit_tripped,
        }
      })
      .sort((a, b) => (b.streams - a.streams) || (b.bps - a.bps) || (b.trafficUsed - a.trafficUsed))
      .slice(0, 5)
  }

  const totalUsed = Math.max(1, edgeNodes.value.reduce((acc, n) => acc + (n.traffic_used || 0), 0))
  return [...edgeNodes.value]
    .map(n => ({
      id: n.id,
      name: n.name,
      isMaster: !!n.is_master,
      online: n.online,
      status: n.status,
      streams: n.active_streams || 0,
      bps: n.current_bps || 0,
      trafficUsed: n.traffic_used || 0,
      sharePercent: totalUsed > 1 ? ((n.traffic_used || 0) / totalUsed) * 100 : 0,
      tripped: !!n.any_circuit_tripped,
    }))
    .sort((a, b) => (b.streams - a.streams) || (b.bps - a.bps) || (b.trafficUsed - a.trafficUsed))
    .slice(0, 5)
})

const hourlyList = computed(() => insights.value?.hourly_requests || [])
const maxRequests = computed(() => Math.max(1, ...hourlyList.value, 1))
const totalHourlyRequests = computed(() => hourlyList.value.reduce((acc, v) => acc + (v || 0), 0))

function hourLabelForIndex(idx: number, total: number): string {
  if (total <= 0) return ''
  const offset = total - 1 - idx
  if (offset === 0) return '当前小时'
  const d = new Date(Date.now() - offset * 3600_000)
  return `${String(d.getHours()).padStart(2, '0')}:00`
}

const hourlyTicks = computed(() => {
  const n = hourlyList.value.length
  if (!n) return []
  const indices = [0, Math.floor(n / 4), Math.floor(n / 2), Math.floor((n * 3) / 4), n - 1]
  return [...new Set(indices)].map(i => (i === n - 1 ? '现在' : hourLabelForIndex(i, n)))
})

const hoveredHourText = computed(() => {
  const n = hourlyList.value.length
  if (hoveredHour.value === null || hoveredHour.value < 0 || hoveredHour.value >= n) {
    return `${totalHourlyRequests.value.toLocaleString()} 次 / 24h`
  }
  const idx = hoveredHour.value
  return `${hourLabelForIndex(idx, n)} · ${(hourlyList.value[idx] || 0).toLocaleString()} 次`
})

function openDeviceModal() {
  deviceModalFilter.value = 'all'
  confirmKickId.value = ''
  deviceModalOpen.value = true
}

function closeDeviceModal() {
  deviceModalOpen.value = false
  confirmKickId.value = ''
}

function openSite(id: number) {
  void router.push({ path: '/sites', query: { site: String(id) } })
}

function openShareUser(userId: number) {
  closeDeviceModal()
  void router.push({ path: '/share', query: { user: String(userId) } })
}
</script>

<template>
  <div>
    <PageHeader title="仪表盘" :description="snapshot ? `稳定运行 ${uptime(snapshot.uptime_seconds)} · 实时带宽调度与播放监控` : '实时带宽调度与播放监控'">
      <nav class="seg" role="tablist" aria-label="仪表盘视图">
        <button type="button" role="tab" :aria-selected="dashTab === 'overview'" :class="{ on: dashTab === 'overview' }" @click="dashTab = 'overview'">
          实时概览
        </button>
        <button type="button" role="tab" :aria-selected="dashTab === 'analytics'" :class="{ on: dashTab === 'analytics' }" @click="dashTab = 'analytics'">
          深度统计
        </button>
      </nav>
    </PageHeader>

    <template v-if="dashTab === 'overview'">
      <!-- 1. Obsidian Command Hero Bar -->
      <section class="command-hero">
        <div class="hero-live">
          <div class="hero-live-tags">
            <span class="hero-live-title">
              <span class="hero-dot" :class="playingCount > 0 ? 'live' : pausedCount > 0 ? 'warn' : ''" />
              实时出口速率
            </span>
            <span class="hero-chip num">上行 {{ rate(current.up) }}</span>
            <span class="hero-chip num">
              <template v-if="watchingSessions.length">{{ playingCount }} 播 · {{ pausedCount }} 停</template>
              <template v-else>当前待机</template>
            </span>
          </div>
          <div class="hero-speed-row">
            <strong class="hero-speed num">{{ rate(current.down) }}</strong>
            <span class="hero-sub">
              {{ online }} 台设备在线
              <template v-if="snapshot"> · 稳定运行 {{ uptime(snapshot.uptime_seconds) }}</template>
            </span>
          </div>
        </div>

        <dl class="hero-kpis">
          <div>
            <dt>本周期流量</dt>
            <dd class="num">{{ snapshot ? formatBytes(snapshot.monthly_traffic) : '—' }}</dd>
            <span class="hero-kpi-sub">{{ billingLabel }}</span>
          </div>
          <div>
            <dt>从机卸载分担</dt>
            <dd v-if="edgeSummary.hasEdges" class="num">{{ edgeSummary.offloadPercent.toFixed(1) }}%</dd>
            <dd v-else>主机直出</dd>
            <span class="hero-kpi-sub">
              <template v-if="edgeSummary.hasEdges">{{ edgeSummary.active }} / {{ edgeSummary.total }} 从机在线</template>
              <template v-else>仅主控运行</template>
            </span>
          </div>
          <div>
            <dt>运行中站点</dt>
            <dd class="num">
              {{ snapshot ? snapshot.running_sites : '—' }}
              <small>/ {{ snapshot?.total_sites ?? '—' }}</small>
            </dd>
            <span class="hero-kpi-sub">{{ shares.length ? `${shares.length} 个分享账号` : '源站运行正常' }}</span>
          </div>
        </dl>
      </section>

      <!-- 2. Collapsible Operational Alert Strip (auto-hidden when healthy) -->
      <section v-if="alerts.length" class="alert-strip" role="region" aria-label="运行提醒">
        <div class="alert-bar">
          <div class="alert-summary">
            <AlertTriangle class="alert-ico" />
            <strong>{{ alerts.length }} 项运行提醒：</strong>
            <span class="alert-summary-text">{{ alerts.map(a => a.title).join(' · ') }}</span>
          </div>
          <button type="button" class="alert-toggle" :class="{ open: alertsExpanded }" @click="alertsExpanded = !alertsExpanded">
            <span>{{ alertsExpanded ? '收起明细' : '展开处置' }}</span>
            <ChevronDown />
          </button>
        </div>

        <div v-if="alertsExpanded" class="alert-grid">
          <div v-for="item in alerts" :key="item.key" class="alert-item">
            <div class="alert-item-text">
              <strong :class="item.tone">{{ item.title }}</strong>
              <span class="faint">{{ item.detail }}</span>
            </div>
            <button type="button" class="alert-act" @click="router.push(item.to)">{{ item.actionLabel }}</button>
          </div>
        </div>
      </section>

      <!-- 3. 7:5 Main Operations Area (Strict desktop height parity) -->
      <div class="bento-main">
        <!-- Left 7 cols: Bandwidth & Traffic Chart -->
        <section class="card chart-card">
          <div class="card-head">
            <div class="card-title-group">
              <h2>带宽与流量趋势</h2>
              <p v-if="chartStats" class="faint chart-stats num">
                窗口峰值 <strong>{{ chartStats.peak }}</strong> · 均值 <strong>{{ chartStats.avg }}</strong>
              </p>
              <p v-else class="faint chart-stats">实时采样监控上下行吞吐</p>
            </div>
            <div class="controls">
              <div class="seg compact" role="tablist" aria-label="指标切换">
                <button type="button" :class="{ on: metric === 'speed' }" @click="metric = 'speed'">速度</button>
                <button type="button" :class="{ on: metric === 'volume' }" @click="metric = 'volume'">流量</button>
              </div>
              <select v-model="siteId" class="select mini" aria-label="站点">
                <option value="all">全部站点</option>
                <option v-for="s in snapshot?.live_sites || []" :key="s.id" :value="String(s.id)">{{ s.name }}</option>
              </select>
            </div>
          </div>

          <div class="chart-toolbar">
            <div class="range-bar" role="tablist" aria-label="时间范围">
              <button
                v-for="r in RANGES"
                :key="r.key"
                type="button"
                role="tab"
                :aria-selected="range === r.key"
                :class="{ on: range === r.key }"
                @click="range = r.key"
              >
                {{ r.label }}
              </button>
            </div>
            <span class="legend">
              <span><i class="sw down" />下行</span>
              <span><i class="sw up" />上行</span>
            </span>
          </div>

          <div class="chart-body">
            <AreaChart
              v-if="trend && trend.points.length"
              :labels="chart.labels"
              :series="chart.series"
              :format="chart.format"
              :time-format="timeFormat"
              :height="236"
            />
            <p v-else class="faint none">暂无趋势采样数据</p>
          </div>
        </section>

        <!-- Right 5 cols: Height-locked Live Sessions Card -->
        <section class="card live-card">
          <div class="live-head">
            <h2>
              <Radio class="h-ico" />
              <span>正在观影</span>
              <span v-if="playingCount" class="pill good">{{ playingCount }} 播放中</span>
              <span v-if="pausedCount" class="pill warn">{{ pausedCount }} 已暂停</span>
            </h2>
            <div class="seg compact" role="tablist" aria-label="在线设备视图">
              <button type="button" role="tab" :aria-selected="sessionTab === 'watching'" :class="{ on: sessionTab === 'watching' }" @click="sessionTab = 'watching'; confirmKickId = ''">
                观影 {{ watchingSessions.length }}
              </button>
              <button type="button" role="tab" :aria-selected="sessionTab === 'idle'" :class="{ on: sessionTab === 'idle' }" @click="sessionTab = 'idle'; confirmKickId = ''">
                待机 {{ idleSessions.length }}
              </button>
            </div>
          </div>

          <div class="live-scroll">
            <!-- Watching Tab -->
            <template v-if="sessionTab === 'watching'">
              <ul v-if="watchingSessions.length" class="live-list">
                <li
                  v-for="s in watchingSessions"
                  :key="s.session_id"
                  class="watch-item"
                  :class="{ paused: s.now_playing_paused, draining: s.draining }"
                >
                  <div class="watch-top">
                    <div class="watch-identity">
                      <RouterLink class="live-user" :to="{ path: '/share', query: { user: String(s.share_user_id) } }">
                        {{ s.username }}
                      </RouterLink>
                      <span v-if="s.client_region || s.device_name" class="faint watch-sub">
                        {{ s.client_region || s.device_name }}
                      </span>
                      <span v-if="s.draining" class="pill warn">观影后切换</span>
                      <span v-else-if="s.now_playing_paused" class="pill warn">已暂停</span>
                      <span
                        v-if="(s.current_bytes_per_sec || 0) > 0"
                        class="pill rate num"
                        :title="formatBpsText((s.current_bytes_per_sec || 0) * 8)"
                      >{{ formatByteRate(s.current_bytes_per_sec) }}</span>
                    </div>

                    <div v-if="confirmKickId === s.session_id" class="kick-confirm">
                      <button
                        type="button"
                        class="kick-yes"
                        :disabled="kickingSessionId === s.session_id"
                        @click="kickLiveSession(s)"
                      >
                        确认
                      </button>
                      <button type="button" class="kick-no" @click="confirmKickId = ''">取消</button>
                    </div>
                    <button
                      v-else
                      type="button"
                      class="kick-link"
                      :disabled="kickingSessionId === s.session_id"
                      title="断开该设备"
                      aria-label="断开该设备"
                      @click="confirmKickId = s.session_id"
                    >
                      踢出
                    </button>
                  </div>

                  <div v-if="s.now_playing_title" class="live-media">
                    <span class="live-media-title" :title="s.now_playing_title">{{ s.now_playing_title }}</span>
                  </div>

                  <div v-if="playbackPercent(s) !== null" class="watch-progress" :aria-label="`播放进度 ${playbackPercent(s)}%`">
                    <div
                      class="watch-progress-fill"
                      :class="{ paused: s.now_playing_paused }"
                      :style="{ width: `${playbackPercent(s)}%` }"
                    />
                  </div>

                  <div class="watch-foot">
                    <span class="faint live-meta" :title="[s.node_name, s.site_name, s.device_name, s.client_ip].filter(Boolean).join(' · ')">
                      {{ [s.node_name, s.site_name, s.device_name].filter(Boolean).join(' · ') || '在线播放' }}
                    </span>
                    <span v-if="s.now_playing_position_seconds != null" class="live-media-time num">
                      {{ playbackTime(s.now_playing_position_seconds) }}{{ s.now_playing_duration_seconds ? ` / ${playbackTime(s.now_playing_duration_seconds)}` : '' }}
                    </span>
                    <span v-else class="faint live-time">{{ relativeTime(s.last_seen_at) }}</span>
                  </div>
                </li>
              </ul>

              <div v-else class="live-empty">
                <MonitorSmartphone class="empty-ico" />
                <p>{{ liveSessions.length ? '当前暂无正在播放的会话' : '暂无在线观影设备' }}</p>
                <button v-if="idleSessions.length" type="button" class="text-btn accent" @click="sessionTab = 'idle'">
                  查看 {{ idleSessions.length }} 台待机设备
                </button>
              </div>
            </template>

            <!-- Idle Devices Tab (Compact Grouped List) -->
            <template v-else>
              <ul v-if="idleSessions.length" class="idle-list">
                <li v-for="s in idleSessions" :key="s.session_id" class="idle-row">
                  <div class="idle-main">
                    <div class="idle-top">
                      <span class="dot" />
                      <RouterLink class="live-user" :to="{ path: '/share', query: { user: String(s.share_user_id) } }">
                        {{ s.username }}
                      </RouterLink>
                      <span class="live-device">{{ s.device_name || s.client || '未知设备' }}</span>
                    </div>
                    <div class="idle-meta faint" :title="s.client_ip">
                      {{ [s.client_region || s.client_ip, s.site_name, s.node_name, relativeTime(s.last_seen_at)].filter(Boolean).join(' · ') }}
                    </div>
                  </div>
                  <div v-if="confirmKickId === s.session_id" class="kick-confirm">
                    <button
                      type="button"
                      class="kick-yes"
                      :disabled="kickingSessionId === s.session_id"
                      @click="kickLiveSession(s)"
                    >
                      确认
                    </button>
                    <button type="button" class="kick-no" @click="confirmKickId = ''">取消</button>
                  </div>
                  <button
                    v-else
                    type="button"
                    class="kick-link"
                    :disabled="kickingSessionId === s.session_id"
                    title="断开该设备"
                    aria-label="断开该设备"
                    @click="confirmKickId = s.session_id"
                  >
                    踢出
                  </button>
                </li>
              </ul>

              <div v-else class="live-empty">
                <MonitorSmartphone class="empty-ico" />
                <p>当前没有待机在线设备</p>
              </div>
            </template>
          </div>

          <div class="live-foot">
            <span class="faint num">共 {{ liveSessions.length }} 台设备在线</span>
            <button v-if="liveSessions.length" type="button" class="text-btn accent" @click="openDeviceModal">
              <span>全部设备明细 ({{ liveSessions.length }})</span>
              <ArrowUpRight class="mini-ico" />
            </button>
          </div>
        </section>
      </div>

      <!-- 4. Bottom 3-Column Operations Strip -->
      <div class="bento-sub-grid">
        <!-- Col 1: Node Real-Time Load -->
        <section class="card">
          <div class="sub-head">
            <h2><Cpu class="h-ico" />节点实时负载</h2>
            <button type="button" class="text-btn" @click="router.push('/nodes')">管理节点 →</button>
          </div>
          <ul v-if="nodeLoadRows.length" class="rank-list">
            <li v-for="n in nodeLoadRows" :key="n.id" class="rank-item" @click="router.push('/nodes')">
              <div class="rank-top">
                <span class="rank-title">
                  <span class="dot" :class="n.online ? 'good' : 'bad'" />
                  <strong class="name">{{ n.name }}</strong>
                  <span v-if="n.tripped" class="pill warn">熔断</span>
                  <span v-else-if="n.isMaster" class="pill">主机</span>
                </span>
                <span class="num rank-val">
                  {{ n.bps > 0 ? formatBpsAsRate(n.bps) : n.online ? '空闲' : '离线' }}
                </span>
              </div>
              <div class="mini-bar">
                <div class="mini-bar-fill" :class="{ muted: !n.online }" :style="{ width: `${Math.min(100, Math.max(n.trafficUsed > 0 ? 4 : 0, n.sharePercent))}%` }" />
              </div>
              <div class="rank-meta faint num">
                <span>{{ n.streams }} 流 · {{ n.online ? '在线' : '离线' }}</span>
                <span>{{ formatBytes(n.trafficUsed) }} ({{ n.sharePercent.toFixed(1) }}%)</span>
              </div>
            </li>
          </ul>
          <p v-else class="faint empty-box">暂未读取到节点负载数据</p>
        </section>

        <!-- Col 2: Site Traffic Ranking -->
        <section class="card">
          <div class="sub-head">
            <h2><Server class="h-ico" />站点流量排行</h2>
            <button type="button" class="text-btn" @click="router.push('/sites')">管理站点 →</button>
          </div>
          <ul v-if="sites.length" class="rank-list">
            <li v-for="s in sites.slice(0, 5)" :key="s.id" class="rank-item" @click="openSite(s.id)">
              <div class="rank-top">
                <span class="rank-title">
                  <span class="dot" :class="s.running ? 'good' : ''" />
                  <strong class="name">{{ s.name }}</strong>
                </span>
                <span class="num rank-val">{{ formatBytes(s.monthly_traffic) }}</span>
              </div>
              <div class="mini-bar">
                <div
                  class="mini-bar-fill blue"
                  :style="{
                    width: `${Math.min(
                      100,
                      s.traffic_quota > 0
                        ? Math.round((s.traffic_used / s.traffic_quota) * 100)
                        : Math.max(s.monthly_traffic > 0 ? 4 : 0, Math.round((s.monthly_traffic / totalSiteMonthly) * 100)),
                    )}%`,
                  }"
                />
              </div>
              <div class="rank-meta faint num">
                <span>{{ s.requests.toLocaleString() }} 次请求</span>
                <span v-if="s.traffic_quota > 0">配额 {{ formatBytes(s.traffic_used) }} / {{ formatBytes(s.traffic_quota) }}</span>
                <span v-else>占比 {{ ((s.monthly_traffic / totalSiteMonthly) * 100).toFixed(1) }}%</span>
              </div>
            </li>
          </ul>
          <p v-else class="faint empty-box">还没有配置源站</p>
        </section>

        <!-- Col 3: System Pulse & 24h Request Rhythm -->
        <section class="card pulse-card">
          <div class="sub-head">
            <h2><Activity class="h-ico" />系统脉搏与 24h 请求</h2>
            <span class="faint num pulse-readout">{{ hoveredHourText }}</span>
          </div>

          <dl class="pulse-grid">
            <div>
              <dt>日志写入</dt>
              <dd>
                <span class="dot" :class="insights?.log_healthy ? 'good' : insights ? 'warn' : ''" />
                {{ insights ? (insights.log_healthy ? '正常' : '异常') : '—' }}
              </dd>
            </div>
            <div>
              <dt>今日日志</dt>
              <dd class="num">{{ insights ? insights.log_count_today.toLocaleString() : '—' }}</dd>
            </div>
            <div>
              <dt>推送日报</dt>
              <dd class="truncate-dd">{{ insights ? (insights.schedule_enabled ? insights.schedule_label || '已开启' : '未开启') : '—' }}</dd>
            </div>
          </dl>

          <div v-if="hourlyList.length" class="bars-wrap" @mouseleave="hoveredHour = null">
            <div class="bars" aria-label="最近 24 小时请求量">
              <button
                v-for="(v, i) in hourlyList"
                :key="i"
                type="button"
                class="bar-col"
                :class="{ active: hoveredHour === i }"
                :aria-label="`${hourLabelForIndex(i, hourlyList.length)} ${v} 次请求`"
                @mouseenter="hoveredHour = i"
                @focus="hoveredHour = i"
                @click="hoveredHour = i"
              >
                <span :style="{ height: Math.max(8, (v / maxRequests) * 100) + '%' }" />
              </button>
            </div>
            <div class="bars-axis faint num">
              <span v-for="(tick, idx) in hourlyTicks" :key="idx">{{ tick }}</span>
            </div>
          </div>
          <p v-else class="faint empty-box">暂无 24 小时请求采样</p>
        </section>
      </div>
    </template>

    <AnalyticsTab v-else />

    <!-- Full Online Devices Wide Modal -->
    <UiDialog :open="deviceModalOpen" title="全部在线设备明细" :width="820" @close="closeDeviceModal">
      <div class="modal-top">
        <p class="faint">集中查看全部观影与待机设备，支持直达账号详情或安全断开会话。</p>
        <div class="seg compact" role="tablist" aria-label="筛选在线设备">
          <button type="button" :class="{ on: deviceModalFilter === 'all' }" @click="deviceModalFilter = 'all'">
            全部 {{ liveSessions.length }}
          </button>
          <button type="button" :class="{ on: deviceModalFilter === 'watching' }" @click="deviceModalFilter = 'watching'">
            观影 {{ watchingSessions.length }}
          </button>
          <button type="button" :class="{ on: deviceModalFilter === 'idle' }" @click="deviceModalFilter = 'idle'">
            待机 {{ idleSessions.length }}
          </button>
        </div>
      </div>

      <div v-if="modalSessions.length" class="modal-table-wrap">
        <table class="modal-table">
          <thead>
            <tr>
              <th>账号 / 地区</th>
              <th>状态 / 正在播放</th>
              <th>节点 / 客户端</th>
              <th class="right">操作</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="s in modalSessions" :key="s.session_id">
              <td>
                <button type="button" class="user-link-btn" @click="openShareUser(s.share_user_id)">
                  {{ s.username }}
                </button>
                <div class="faint cell-sub">{{ s.client_region || s.client_ip || '未知地区' }}</div>
              </td>
              <td>
                <template v-if="s.playing">
                  <div class="modal-play-top">
                    <span v-if="s.now_playing_paused" class="pill warn">已暂停</span>
                    <span v-else-if="s.draining" class="pill warn">观影后切换</span>
                    <span v-else class="pill good">播放中</span>
                    <span v-if="(s.current_bytes_per_sec || 0) > 0" class="pill rate num">{{ formatByteRate(s.current_bytes_per_sec) }}</span>
                    <strong class="modal-title" :title="s.now_playing_title">{{ s.now_playing_title || '正在播放' }}</strong>
                  </div>
                  <div v-if="playbackPercent(s) !== null || s.now_playing_position_seconds != null" class="modal-progress-row">
                    <div v-if="playbackPercent(s) !== null" class="watch-progress narrow">
                      <div class="watch-progress-fill" :class="{ paused: s.now_playing_paused }" :style="{ width: `${playbackPercent(s)}%` }" />
                    </div>
                    <span v-if="s.now_playing_position_seconds != null" class="faint num cell-sub">
                      {{ playbackTime(s.now_playing_position_seconds) }}{{ s.now_playing_duration_seconds ? ` / ${playbackTime(s.now_playing_duration_seconds)}` : '' }}
                    </span>
                  </div>
                </template>
                <template v-else>
                  <span class="pill">待机</span>
                  <span class="faint cell-sub ml-sm">{{ relativeTime(s.last_seen_at) }}活跃</span>
                </template>
              </td>
              <td>
                <div>{{ s.node_name || '主控直出' }}</div>
                <div class="faint cell-sub">{{ [s.site_name, s.device_name || s.client].filter(Boolean).join(' · ') }}</div>
              </td>
              <td class="right">
                <div v-if="confirmKickId === s.session_id" class="kick-confirm right">
                  <button type="button" class="kick-yes" :disabled="kickingSessionId === s.session_id" @click="kickLiveSession(s)">确认踢出</button>
                  <button type="button" class="kick-no" @click="confirmKickId = ''">取消</button>
                </div>
                <button v-else type="button" class="kick-link" :disabled="kickingSessionId === s.session_id" @click="confirmKickId = s.session_id">
                  踢出
                </button>
              </td>
            </tr>
          </tbody>
        </table>
      </div>
      <p v-else class="faint empty-box">当前筛选条件下没有在线设备</p>
    </UiDialog>
  </div>
</template>

<style scoped>
.seg {
  display: inline-flex;
  align-items: center;
  gap: 2px;
  padding: 3px;
  border-radius: 999px;
  background: var(--surface-2);
  border: 1px solid var(--border);
}
.seg button {
  height: 30px;
  padding: 0 14px;
  border: 0;
  border-radius: 999px;
  background: transparent;
  color: var(--text-2);
  font-size: 13px;
  font-weight: 500;
  white-space: nowrap;
  cursor: pointer;
  transition: background var(--dur) var(--ease), color var(--dur) var(--ease), box-shadow var(--dur) var(--ease);
}
.seg button:hover { color: var(--text); }
.seg button.on {
  background: var(--surface);
  color: var(--text);
  font-weight: 600;
  box-shadow: 0 1px 3px rgba(15, 23, 42, 0.08);
}
.seg.compact button { height: 26px; padding: 0 10px; font-size: 12px; }

/* 1. Obsidian Command Hero Bar */
.command-hero {
  display: grid;
  grid-template-columns: minmax(0, 5fr) minmax(0, 7fr);
  gap: 20px;
  align-items: center;
  padding: 20px 24px;
  margin-bottom: 14px;
  border-radius: var(--radius-lg);
  background: var(--hero-gradient);
  color: #ffffff;
  box-shadow: 0 18px 40px -20px rgba(24, 14, 10, 0.45);
}
.hero-live {
  display: flex;
  flex-direction: column;
  gap: 10px;
  min-width: 0;
}
.hero-live-tags {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
  font-size: 12px;
}
.hero-live-title {
  display: inline-flex;
  align-items: center;
  gap: 7px;
  font-weight: 600;
  color: rgba(255, 255, 255, 0.92);
}
.hero-dot {
  width: 8px;
  height: 8px;
  border-radius: 50%;
  background: rgba(255, 255, 255, 0.45);
}
.hero-dot.live {
  background: #34d399;
  box-shadow: 0 0 0 4px rgba(52, 211, 153, 0.24);
}
.hero-dot.warn {
  background: #fbbf24;
  box-shadow: 0 0 0 4px rgba(251, 191, 36, 0.24);
}
.hero-chip {
  padding: 2px 9px;
  border-radius: 999px;
  background: rgba(255, 255, 255, 0.13);
  border: 1px solid rgba(255, 255, 255, 0.15);
  color: rgba(255, 255, 255, 0.9);
  font-size: 12px;
}
.hero-speed-row {
  display: flex;
  align-items: baseline;
  gap: 12px;
  flex-wrap: wrap;
}
.hero-speed {
  font-size: 34px;
  font-weight: 700;
  letter-spacing: -0.03em;
  line-height: 1.08;
}
.hero-sub {
  font-size: 12.5px;
  color: rgba(255, 255, 255, 0.72);
}
.hero-kpis {
  margin: 0;
  padding-left: 22px;
  border-left: 1px solid rgba(255, 255, 255, 0.15);
  display: grid;
  grid-template-columns: repeat(3, minmax(0, 1fr));
  gap: 16px;
}
.hero-kpis > div {
  display: flex;
  flex-direction: column;
  gap: 3px;
  min-width: 0;
}
.hero-kpis dt {
  font-size: 12px;
  color: rgba(255, 255, 255, 0.7);
}
.hero-kpis dd {
  margin: 0;
  font-size: 22px;
  font-weight: 700;
  letter-spacing: -0.025em;
  line-height: 1.2;
}
.hero-kpis dd small {
  font-size: 13px;
  font-weight: 500;
  color: rgba(255, 255, 255, 0.65);
}
.hero-kpi-sub {
  font-size: 12px;
  color: rgba(255, 255, 255, 0.68);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

/* 2. Collapsible Operational Alert Strip */
.alert-strip {
  margin-bottom: 14px;
  padding: 11px 16px;
  border-radius: var(--radius);
  background: color-mix(in srgb, var(--warn) 10%, var(--surface));
  border: 1px solid color-mix(in srgb, var(--warn) 32%, var(--border));
}
.alert-bar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
}
.alert-summary {
  display: flex;
  align-items: center;
  gap: 8px;
  min-width: 0;
  font-size: 13px;
}
.alert-ico {
  width: 15px;
  height: 15px;
  color: var(--warn);
  flex-shrink: 0;
}
.alert-summary strong { flex-shrink: 0; }
.alert-summary-text {
  color: var(--text-2);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.alert-toggle {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  padding: 0;
  border: 0;
  background: transparent;
  color: var(--warn);
  font-size: 12.5px;
  font-weight: 600;
  white-space: nowrap;
  cursor: pointer;
}
.alert-toggle svg { width: 14px; height: 14px; transition: transform 180ms var(--ease); }
.alert-toggle.open svg { transform: rotate(180deg); }
.alert-grid {
  margin-top: 12px;
  padding-top: 12px;
  border-top: 1px solid color-mix(in srgb, var(--warn) 22%, transparent);
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(220px, 1fr));
  gap: 10px;
}
.alert-item {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  padding: 9px 12px;
  border-radius: var(--radius-sm);
  background: var(--surface);
  border: 1px solid var(--border);
}
.alert-item-text {
  display: flex;
  flex-direction: column;
  gap: 2px;
  min-width: 0;
  font-size: 12.5px;
}
.alert-item-text strong.bad { color: var(--bad); }
.alert-item-text strong.warn { color: var(--warn); }
.alert-item-text span {
  font-size: 12px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.alert-act {
  flex-shrink: 0;
  height: 28px;
  padding: 0 11px;
  border: 1px solid var(--border);
  border-radius: 8px;
  background: var(--surface-2);
  color: var(--text);
  font-size: 12px;
  font-weight: 600;
  cursor: pointer;
  transition: border-color var(--dur) var(--ease), color var(--dur) var(--ease);
}
.alert-act:hover {
  border-color: var(--accent-border);
  color: var(--accent);
}

/* 3. 7:5 Main Operations Row (Strict Desktop Height Parity) */
.bento-main {
  display: grid;
  grid-template-columns: minmax(0, 7fr) minmax(0, 5fr);
  gap: 16px;
  margin-bottom: 16px;
  align-items: stretch;
}
.chart-card,
.live-card {
  height: 396px;
}

.bento-sub-grid {
  display: grid;
  grid-template-columns: repeat(3, minmax(0, 1fr));
  gap: 16px;
}

.card {
  padding: 18px 20px;
  border-radius: var(--radius-lg);
  background: var(--surface);
  border: 1px solid var(--border);
  box-shadow: var(--shadow-card);
  min-width: 0;
  display: flex;
  flex-direction: column;
}

.card-head {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: 12px;
  flex-wrap: wrap;
  margin-bottom: 10px;
  flex-shrink: 0;
}
.card-title-group { display: flex; flex-direction: column; gap: 3px; }
.chart-stats { margin: 0; font-size: 12px; }
.chart-stats strong { color: var(--text); font-weight: 600; }

.controls { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
.select.mini { width: auto; min-width: 112px; height: 30px; padding-left: 10px; font-size: 12.5px; border-radius: 999px; }

.chart-toolbar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  flex-wrap: wrap;
  margin-bottom: 8px;
  flex-shrink: 0;
}
.range-bar {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  overflow-x: auto;
  scrollbar-width: none;
}
.range-bar::-webkit-scrollbar { display: none; }
.range-bar button {
  height: 26px;
  padding: 0 10px;
  border: 1px solid transparent;
  border-radius: 999px;
  background: transparent;
  color: var(--text-3);
  font-size: 12px;
  font-weight: 500;
  white-space: nowrap;
  cursor: pointer;
  transition: all var(--dur) var(--ease);
}
.range-bar button:hover { color: var(--text); background: var(--surface-2); }
.range-bar button.on {
  background: var(--accent-soft);
  border-color: var(--accent-border);
  color: var(--accent);
  font-weight: 600;
}
.legend { display: inline-flex; gap: 12px; font-size: 12px; color: var(--text-2); }
.legend span { display: inline-flex; align-items: center; gap: 5px; }
.sw { width: 8px; height: 8px; border-radius: 50%; }
.sw.down { background: var(--accent); }
.sw.up { background: var(--good); }

.chart-body {
  flex: 1;
  min-height: 0;
  display: flex;
  align-items: center;
}
.none { width: 100%; padding: 64px 0; text-align: center; font-size: 13px; margin: 0; }

/* Live Sessions Card */
.live-head,
.sub-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  margin-bottom: 12px;
  flex-shrink: 0;
}
h2 {
  margin: 0;
  font-size: 15px;
  font-weight: 700;
  letter-spacing: -0.015em;
  display: inline-flex;
  align-items: center;
  gap: 7px;
  flex-wrap: wrap;
}
.h-ico { width: 16px; height: 16px; color: var(--accent); stroke-width: 2; flex-shrink: 0; }
.text-btn {
  display: inline-flex;
  align-items: center;
  gap: 3px;
  padding: 0;
  border: 0;
  background: transparent;
  color: var(--text-3);
  font-size: 12.5px;
  font-weight: 500;
  white-space: nowrap;
  cursor: pointer;
  transition: color var(--dur) var(--ease);
}
.text-btn:hover,
.text-btn.accent { color: var(--accent); font-weight: 600; }
.mini-ico { width: 13px; height: 13px; }

.live-scroll {
  flex: 1;
  min-height: 0;
  overflow-y: auto;
  padding-right: 2px;
  scrollbar-width: thin;
  scrollbar-color: color-mix(in srgb, var(--text-3) 35%, transparent) transparent;
}
.live-scroll::-webkit-scrollbar { width: 5px; }
.live-scroll::-webkit-scrollbar-thumb {
  background: color-mix(in srgb, var(--text-3) 32%, transparent);
  border-radius: 999px;
}

.live-list {
  margin: 0;
  padding: 0;
  list-style: none;
  display: flex;
  flex-direction: column;
  gap: 8px;
}
.watch-item {
  padding: 10px 12px;
  border-radius: var(--radius-sm);
  background: var(--surface-2);
  border: 1px solid var(--border);
  border-left: 3px solid var(--accent);
  display: flex;
  flex-direction: column;
  gap: 6px;
}
.watch-item.paused { border-left-color: var(--warn); }
.watch-item.draining { border-left-color: var(--blue); }

.watch-top {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}
.watch-identity {
  display: flex;
  align-items: center;
  gap: 6px;
  min-width: 0;
  flex-wrap: wrap;
}
.live-user {
  color: var(--text);
  font-size: 13px;
  font-weight: 600;
  white-space: nowrap;
  text-decoration: none;
}
.live-user:hover,
.live-user:focus-visible { color: var(--accent); text-decoration: underline; }
.watch-sub {
  font-size: 12px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.live-media {
  display: flex;
  align-items: baseline;
  min-width: 0;
  font-size: 13px;
  font-weight: 500;
}
.live-media-title {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.watch-progress {
  height: 5px;
  width: 100%;
  border-radius: 999px;
  background: color-mix(in srgb, var(--border-strong) 85%, transparent);
  overflow: hidden;
}
.watch-progress.narrow { width: 96px; flex-shrink: 0; }
.watch-progress-fill {
  height: 100%;
  border-radius: inherit;
  background: var(--accent);
  transition: width 350ms var(--ease);
}
.watch-progress-fill.paused { background: var(--warn); }

.watch-foot {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}
.live-meta {
  font-size: 11.5px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.live-media-time,
.live-time {
  font-size: 11.5px;
  color: var(--text-2);
  white-space: nowrap;
  flex-shrink: 0;
}

/* Compact Idle Group */
.idle-list {
  margin: 0;
  padding: 0;
  list-style: none;
  border-radius: var(--radius-sm);
  border: 1px solid var(--border);
  background: var(--surface-2);
  overflow: hidden;
}
.idle-row {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  padding: 9px 12px;
  border-bottom: 1px solid var(--border);
}
.idle-row:last-child { border-bottom: 0; }
.idle-main { min-width: 0; flex: 1; display: flex; flex-direction: column; gap: 2px; }
.idle-top { display: flex; align-items: center; gap: 7px; min-width: 0; }
.live-device { color: var(--text-2); font-size: 12px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.idle-meta { padding-left: 14px; font-size: 11.5px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }

.live-foot {
  margin-top: 10px;
  padding-top: 10px;
  border-top: 1px solid var(--border);
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  font-size: 12px;
  flex-shrink: 0;
}

.live-empty {
  height: 100%;
  min-height: 210px;
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: 8px;
  border-radius: var(--radius-sm);
  border: 1px dashed var(--border-strong);
  color: var(--text-3);
  font-size: 13px;
  text-align: center;
  padding: 16px;
}
.empty-ico { width: 26px; height: 26px; opacity: 0.45; }
.live-empty p { margin: 0; }

/* Safe 2-Step Kick Controls */
.kick-link {
  flex-shrink: 0;
  padding: 2px 7px;
  border: 0;
  border-radius: 6px;
  background: transparent;
  color: var(--text-3);
  font-size: 12px;
  cursor: pointer;
}
.kick-link:hover:not(:disabled) { background: var(--bad-soft); color: var(--bad); }
.kick-link:disabled { opacity: 0.4; cursor: default; }
.kick-confirm { display: inline-flex; align-items: center; gap: 4px; flex-shrink: 0; }
.kick-confirm.right { justify-content: flex-end; }
.kick-yes,
.kick-no {
  padding: 2px 8px;
  border-radius: 6px;
  font-size: 11.5px;
  font-weight: 600;
  cursor: pointer;
}
.kick-yes { border: 0; background: var(--bad); color: #ffffff; }
.kick-yes:disabled { opacity: 0.5; cursor: default; }
.kick-no { border: 1px solid var(--border-strong); background: var(--surface); color: var(--text-2); }

.pill {
  display: inline-flex;
  align-items: center;
  height: 20px;
  padding: 0 7px;
  border-radius: 999px;
  font-size: 11px;
  font-weight: 600;
  background: var(--surface);
  border: 1px solid var(--border);
  color: var(--text-2);
  white-space: nowrap;
}
.pill.good { background: var(--good-soft); border-color: transparent; color: var(--good); }
.pill.warn { background: var(--warn-soft); border-color: transparent; color: var(--warn); }
.pill.rate {
  color: var(--accent);
  background: var(--accent-soft);
  border-color: transparent;
}

/* 4. Bottom 3-Column Strip */
.rank-list {
  margin: 0;
  padding: 0;
  list-style: none;
  display: flex;
  flex-direction: column;
  gap: 8px;
}
.rank-item {
  padding: 10px 12px;
  border-radius: var(--radius-sm);
  background: var(--surface-2);
  border: 1px solid transparent;
  display: flex;
  flex-direction: column;
  gap: 6px;
  cursor: pointer;
  transition: border-color var(--dur) var(--ease), background var(--dur) var(--ease);
}
.rank-item:hover {
  border-color: var(--border-strong);
  background: var(--surface-hover);
}
.rank-top {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  font-size: 13px;
}
.rank-title {
  display: inline-flex;
  align-items: center;
  gap: 7px;
  min-width: 0;
}
.rank-title .name {
  font-weight: 600;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.rank-val { font-weight: 600; white-space: nowrap; flex-shrink: 0; }
.mini-bar {
  height: 5px;
  width: 100%;
  border-radius: 999px;
  background: color-mix(in srgb, var(--border-strong) 75%, transparent);
  overflow: hidden;
}
.mini-bar-fill {
  height: 100%;
  border-radius: inherit;
  background: var(--accent);
}
.mini-bar-fill.blue { background: var(--blue); }
.mini-bar-fill.muted { background: var(--text-3); }
.rank-meta {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  font-size: 11.5px;
}

.pulse-card { justify-content: space-between; }
.pulse-readout { font-size: 12px; white-space: nowrap; }
.pulse-grid {
  margin: 0 0 12px;
  display: grid;
  grid-template-columns: repeat(3, minmax(0, 1fr));
  gap: 8px;
}
.pulse-grid > div {
  padding: 9px 10px;
  border-radius: var(--radius-sm);
  background: var(--surface-2);
  min-width: 0;
}
.pulse-grid dt { font-size: 11.5px; color: var(--text-3); margin-bottom: 3px; }
.pulse-grid dd {
  margin: 0;
  font-size: 13px;
  font-weight: 600;
  display: inline-flex;
  align-items: center;
  gap: 6px;
  max-width: 100%;
}
.truncate-dd {
  display: block !important;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.bars-wrap {
  display: flex;
  flex-direction: column;
  gap: 6px;
  margin-top: auto;
}
.bars {
  display: flex;
  align-items: flex-end;
  gap: 3px;
  height: 110px;
  padding: 10px 8px 0;
  border-radius: var(--radius-sm);
  background: var(--surface-2);
}
.bar-col {
  flex: 1;
  height: 100%;
  padding: 0;
  border: 0;
  background: transparent;
  display: flex;
  align-items: flex-end;
  cursor: pointer;
}
.bar-col span {
  width: 100%;
  border-radius: 3px 3px 0 0;
  background: color-mix(in srgb, var(--accent) 55%, var(--surface-hover));
  transition: height 320ms var(--ease), background var(--dur) var(--ease);
}
.bar-col:hover span,
.bar-col.active span { background: var(--accent); }
.bars-axis {
  display: flex;
  align-items: center;
  justify-content: space-between;
  font-size: 11.5px;
  padding: 0 2px;
}

.empty-box {
  margin: 0;
  padding: 36px 12px;
  text-align: center;
  font-size: 13px;
}

/* Full Device Modal */
.modal-top {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  flex-wrap: wrap;
  margin-bottom: 12px;
}
.modal-top p { margin: 0; font-size: 12.5px; }
.modal-table-wrap { overflow-x: auto; }
.modal-table {
  width: 100%;
  border-collapse: collapse;
  font-size: 12.5px;
}
.modal-table th,
.modal-table td {
  padding: 10px 8px;
  text-align: left;
  border-bottom: 1px solid var(--border);
  vertical-align: middle;
}
.modal-table th {
  font-size: 12px;
  font-weight: 600;
  color: var(--text-3);
  white-space: nowrap;
}
.modal-table th.right,
.modal-table td.right { text-align: right; white-space: nowrap; }
.modal-table tbody tr:last-child td { border-bottom: 0; }
.user-link-btn {
  padding: 0;
  border: 0;
  background: transparent;
  color: var(--text);
  font-weight: 600;
  cursor: pointer;
}
.user-link-btn:hover { color: var(--accent); text-decoration: underline; }
.cell-sub { font-size: 11.5px; margin-top: 2px; }
.ml-sm { margin-left: 6px; }
.modal-play-top { display: flex; align-items: center; gap: 6px; flex-wrap: wrap; }
.modal-title { max-width: 240px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.modal-progress-row { display: flex; align-items: center; gap: 8px; margin-top: 5px; }

@media (max-width: 1120px) {
  .command-hero {
    grid-template-columns: minmax(0, 1fr);
    gap: 16px;
  }
  .hero-kpis {
    padding-left: 0;
    padding-top: 14px;
    border-left: 0;
    border-top: 1px solid rgba(255, 255, 255, 0.14);
  }
  .bento-main {
    grid-template-columns: minmax(0, 1fr);
  }
  .chart-card,
  .live-card {
    height: auto;
  }
  .live-scroll {
    max-height: 360px;
  }
  .bento-sub-grid {
    grid-template-columns: minmax(0, 1fr);
  }
}

@media (max-width: 640px) {
  .command-hero { padding: 16px 18px; }
  .hero-speed { font-size: 28px; }
  .hero-kpis { grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 12px; }
  .hero-kpis dd { font-size: 19px; }
  .card { padding: 16px; }
  .pulse-grid { grid-template-columns: repeat(3, minmax(0, 1fr)); }
}
</style>
