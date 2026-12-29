<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { useRouter } from 'vue-router'
import { RefreshCw } from '@lucide/vue'
import UiButton from '@/components/ui/UiButton.vue'
import UiProgress from '@/components/ui/UiProgress.vue'
import { dashboardApi, type DashboardAnalyticsResponse } from '@/api'
import { errorMessage, toast } from '@/stores/toast'
import { formatBpsAsRate, formatBpsText, formatBytes } from '@/utils/format'

const router = useRouter()
const data = ref<DashboardAnalyticsResponse | null>(null)
const loading = ref(true)
const userFilter = ref<'all' | 'warn'>('all')
const hoveredDayIdx = ref<number | null>(null)

async function load() {
  loading.value = true
  try {
    data.value = await dashboardApi.analytics()
  } catch (err) {
    toast.error(errorMessage(err, '加载统计看板失败'))
  } finally {
    loading.value = false
  }
}

onMounted(load)

const maxDailyBytes = computed(() => {
  const pts = data.value?.daily_activity || []
  return Math.max(1, ...pts.map(p => p.traffic_bytes || 0))
})

const peakDaily = computed(() => {
  const pts = data.value?.daily_activity || []
  if (!pts.length) return null
  return pts.reduce((best, cur) => ((cur.traffic_bytes || 0) > (best.traffic_bytes || 0) ? cur : best), pts[0])
})

const dailyAxisTicks = computed(() => {
  const pts = data.value?.daily_activity || []
  if (!pts.length) return []
  const n = pts.length
  const indices = [0, Math.floor(n / 3), Math.floor((n * 2) / 3), n - 1]
  return [...new Set(indices)].map(i => pts[i].label || pts[i].date)
})

const hoveredDayText = computed(() => {
  const pts = data.value?.daily_activity || []
  if (hoveredDayIdx.value !== null && hoveredDayIdx.value >= 0 && hoveredDayIdx.value < pts.length) {
    const pt = pts[hoveredDayIdx.value]
    return `${pt.date} · ${formatBytes(pt.traffic_bytes)} · ${pt.requests.toLocaleString()} 次`
  }
  if (!pts.length) return '按日累计消耗'
  const avg = pts.reduce((acc, p) => acc + (p.traffic_bytes || 0), 0) / pts.length
  return `日均 ${formatBytes(avg)}`
})

const warnUserCount = computed(() => {
  const users = data.value?.top_share_users || []
  return users.filter(u => u.status !== 'active' || (u.traffic_quota > 0 && u.traffic_used / u.traffic_quota >= 0.85)).length
})

const visibleUsers = computed(() => {
  const users = data.value?.top_share_users || []
  if (userFilter.value === 'all') return users
  return users.filter(u => u.status !== 'active' || (u.traffic_quota > 0 && u.traffic_used / u.traffic_quota >= 0.85))
})

const offloadSegments = computed(() => {
  const nodes = data.value?.node_breakdown || []
  const palette = ['var(--accent)', 'var(--blue)', 'var(--good)', 'var(--warn)', 'var(--text-3)']
  return nodes
    .filter(n => (n.share_percent || 0) > 0)
    .map((n, idx) => ({
      id: n.node_id,
      name: n.name,
      share: Number(n.share_percent || 0),
      color: n.is_master ? 'color-mix(in srgb, var(--text-3) 55%, var(--surface-hover))' : palette[idx % palette.length],
    }))
})

function formatBps(bps: number): string {
  return formatBpsAsRate(bps)
}

function userStatusLabel(status: string): string {
  switch (status) {
    case 'active':
      return '正常'
    case 'disabled':
      return '已停用'
    case 'expired':
      return '已过期'
    case 'quota':
      return '已超额'
    default:
      return status || '—'
  }
}

function userQuotaPercent(used: number, quota: number): number {
  if (!quota || quota <= 0) return 0
  return Math.min(100, Math.max(0, Math.round((used / quota) * 100)))
}
</script>

<template>
  <div class="analytics">
    <div class="an-bar">
      <p class="faint">
        汇总主机与从机分担流量比例、分享用户消耗排行、站点负载分布与近 14 天观影用量。
      </p>
      <UiButton size="sm" :loading="loading" @click="load"><RefreshCw />刷新统计</UiButton>
    </div>

    <div v-if="loading && !data" class="empty">正在加载统计数据...</div>

    <template v-else-if="data">
      <dl class="kpis">
        <div>
          <dt>累计总流量 ({{ data.billing_mode === 'outbound' ? '单向下行' : '双向计费' }})</dt>
          <dd class="num">
            {{ formatBytes(data.summary.total_traffic) }}
            <small>本周期 {{ formatBytes(data.summary.monthly_traffic) }}</small>
          </dd>
        </div>
        <div>
          <dt>从机分担比例</dt>
          <dd class="num accent-val">
            {{ Number(data.summary.offload_percent ?? 0).toFixed(1) }}%
            <small>{{ formatBytes(data.summary.edge_traffic || 0) }} · {{ data.summary.active_edge_nodes ?? 0 }}/{{ data.summary.total_edge_nodes ?? 0 }} 在线</small>
          </dd>
        </div>
        <div>
          <dt>近 14 天峰值单日</dt>
          <dd class="num">
            {{ peakDaily ? formatBytes(peakDaily.traffic_bytes) : '—' }}
            <small v-if="peakDaily">{{ peakDaily.date }} · {{ peakDaily.requests.toLocaleString() }} 请求</small>
          </dd>
        </div>
        <div>
          <dt>实时观影 / 分享账号</dt>
          <dd class="num">
            {{ data.summary.active_streams }} 流
            <small>/ {{ data.summary.online_sessions }} 设备 · {{ data.summary.share_user_count }} 账号</small>
          </dd>
        </div>
      </dl>

      <div class="an-grid">
        <section class="panel">
          <header class="panel-head">
            <h3>主机 vs 从机卸载分布</h3>
            <span class="faint num">主机 {{ formatBytes(data.summary.master_traffic) }} · 从机 {{ formatBytes(data.summary.edge_traffic) }}</span>
          </header>

          <div v-if="offloadSegments.length" class="stacked-bar" aria-label="节点卸载占比条">
            <span
              v-for="seg in offloadSegments"
              :key="seg.id"
              :style="{ width: `${seg.share}%`, background: seg.color }"
              :title="`${seg.name} ${seg.share.toFixed(1)}%`"
            />
          </div>

          <ul class="bar-list">
            <li v-for="node in data.node_breakdown" :key="node.node_id" class="bar-item clickable" @click="router.push('/nodes')">
              <div class="bar-top">
                <span class="bar-title">
                  <strong>{{ node.name }}</strong>
                  <span class="pill" :class="node.online ? 'good' : ''">{{ node.is_master ? '主机' : node.online ? '在线' : '离线' }}</span>
                  <span v-if="node.active_streams" class="faint num">{{ node.active_streams }} 流</span>
                  <span v-if="node.current_bps" class="faint num" :title="formatBpsText(node.current_bps)">{{ formatBps(node.current_bps) }}</span>
                </span>
                <span class="num val">
                  {{ formatBytes(node.traffic_used) }}
                  <small class="faint">({{ Number(node.share_percent ?? 0).toFixed(1) }}%)</small>
                </span>
              </div>
              <UiProgress :value="node.share_percent" :max="100" />
            </li>
          </ul>
        </section>

        <section class="panel">
          <header class="panel-head">
            <h3>站点流量与请求占比</h3>
            <span class="faint num">总请求 {{ data.summary.total_requests.toLocaleString() }} 次</span>
          </header>
          <ul v-if="data.site_breakdown.length" class="bar-list">
            <li
              v-for="site in data.site_breakdown"
              :key="site.id"
              class="bar-item clickable"
              @click="router.push({ path: '/sites', query: { site: String(site.id) } })"
            >
              <div class="bar-top">
                <span class="bar-title">
                  <span class="dot" :class="site.running ? 'good' : ''" />
                  <strong>{{ site.name }}</strong>
                  <span class="faint num">{{ site.requests.toLocaleString() }} 请求</span>
                </span>
                <span class="num val">
                  {{ formatBytes(site.traffic_used) }}
                  <small class="faint">({{ Number(site.share_percent ?? 0).toFixed(1) }}%)</small>
                </span>
              </div>
              <UiProgress :value="site.share_percent" :max="100" />
            </li>
          </ul>
          <p v-else class="faint empty-sm">暂无站点流量数据</p>
        </section>
      </div>

      <div class="an-grid">
        <section class="panel">
          <header class="panel-head">
            <div>
              <h3>分享账号流量 Top 10</h3>
              <span class="faint">点击账号直达详情工作台</span>
            </div>
            <div class="mini-seg" role="tablist" aria-label="账号筛选">
              <button type="button" :class="{ on: userFilter === 'all' }" @click="userFilter = 'all'">全部</button>
              <button type="button" :class="{ on: userFilter === 'warn' }" @click="userFilter = 'warn'">预警 ({{ warnUserCount }})</button>
            </div>
          </header>
          <div v-if="visibleUsers.length" class="table-wrap">
            <table class="an-table">
              <thead>
                <tr>
                  <th>#</th>
                  <th>账号</th>
                  <th>状态</th>
                  <th class="num">播放 / 设备</th>
                  <th class="num">已用流量</th>
                  <th class="num">占比</th>
                </tr>
              </thead>
              <tbody>
                <tr
                  v-for="(u, idx) in visibleUsers"
                  :key="u.id"
                  class="clickable-row"
                  @click="router.push({ path: '/share', query: { user: String(u.id) } })"
                >
                  <td class="num faint">{{ idx + 1 }}</td>
                  <td>
                    <strong>{{ u.username }}</strong>
                    <span v-if="u.note" class="faint note-tag"> · {{ u.note }}</span>
                  </td>
                  <td>
                    <span class="pill" :class="u.status === 'active' ? 'good' : 'warn'">{{ userStatusLabel(u.status) }}</span>
                  </td>
                  <td class="num">{{ u.playing_count }} / {{ u.session_count }}</td>
                  <td class="num quota-cell">
                    <div>
                      {{ formatBytes(u.traffic_used) }}
                      <span v-if="u.traffic_quota > 0" class="faint">/ {{ formatBytes(u.traffic_quota) }}</span>
                    </div>
                    <div v-if="u.traffic_quota > 0" class="quota-track">
                      <span
                        class="quota-fill"
                        :class="{ warn: userQuotaPercent(u.traffic_used, u.traffic_quota) >= 90 }"
                        :style="{ width: `${userQuotaPercent(u.traffic_used, u.traffic_quota)}%` }"
                      />
                    </div>
                  </td>
                  <td class="num">{{ Number(u.share_percent ?? 0).toFixed(1) }}%</td>
                </tr>
              </tbody>
            </table>
          </div>
          <p v-else class="faint empty-sm">{{ userFilter === 'warn' ? '当前没有异常或接近配额的账号' : '还没有分享账号数据' }}</p>
        </section>

        <section class="panel">
          <header class="panel-head">
            <div>
              <h3>近 14 天每日观影流量</h3>
              <span class="faint">含当前未落盘实时增量，悬停或点选查看精确值</span>
            </div>
            <span class="day-readout num">{{ hoveredDayText }}</span>
          </header>
          <div class="daily-wrap" @mouseleave="hoveredDayIdx = null">
            <div class="daily-chart" aria-label="近 14 天每日流量">
              <button
                v-for="(pt, idx) in data.daily_activity"
                :key="pt.date"
                type="button"
                class="day-col"
                :class="{ active: hoveredDayIdx === idx }"
                :title="`${pt.date}: ${formatBytes(pt.traffic_bytes)} · ${pt.requests} 次请求`"
                @mouseenter="hoveredDayIdx = idx"
                @focus="hoveredDayIdx = idx"
                @click="hoveredDayIdx = idx"
              >
                <div class="day-track">
                  <div class="day-fill" :style="{ height: `${pt.traffic_bytes > 0 ? Math.max(5, Math.round((pt.traffic_bytes / maxDailyBytes) * 100)) : 2}%` }" />
                </div>
              </button>
            </div>
            <div class="daily-axis faint num">
              <span v-for="(lbl, idx) in dailyAxisTicks" :key="idx">{{ lbl }}</span>
            </div>
          </div>
        </section>
      </div>
    </template>
  </div>
</template>

<style scoped>
.analytics { display: flex; flex-direction: column; gap: 18px; }
.an-bar { display: flex; align-items: center; justify-content: space-between; gap: 14px; flex-wrap: wrap; }
.an-bar p { margin: 0; font-size: 13px; }
.faint { color: var(--text-3); }

.kpis { display: grid; grid-template-columns: repeat(4, minmax(0, 1fr)); gap: 14px; margin: 0; }
.kpis div { display: flex; flex-direction: column; gap: 6px; min-width: 0; padding: 18px 20px; border: 1px solid var(--border); border-radius: var(--radius-lg); background: var(--surface); box-shadow: var(--shadow-card); }
.kpis dt { font-size: 12.5px; font-weight: 500; color: var(--text-2); }
.kpis dd { margin: 0; font-size: 22px; font-weight: 700; letter-spacing: -0.025em; }
.kpis dd.accent-val { color: var(--accent); }
.kpis small { display: block; margin-top: 3px; font-size: 12px; font-weight: 400; color: var(--text-3); }

.an-grid { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 16px; }
.panel { display: flex; flex-direction: column; gap: 14px; padding: 20px 22px; border: 1px solid var(--border); border-radius: var(--radius-lg); background: var(--surface); box-shadow: var(--shadow-card); min-width: 0; }
.panel-head { display: flex; align-items: center; justify-content: space-between; gap: 10px; border-bottom: 1px solid var(--border); padding-bottom: 12px; flex-wrap: wrap; }
.panel-head h3 { margin: 0; font-size: 15px; font-weight: 700; letter-spacing: -0.015em; }
.panel-head span { font-size: 12px; }

.stacked-bar {
  display: flex;
  height: 8px;
  border-radius: 999px;
  overflow: hidden;
  background: var(--surface-2);
  gap: 2px;
}
.stacked-bar span { height: 100%; border-radius: 2px; }

.bar-list { list-style: none; margin: 0; padding: 0; display: flex; flex-direction: column; gap: 10px; }
.bar-item { display: flex; flex-direction: column; gap: 7px; padding: 10px 12px; border-radius: var(--radius-sm); background: var(--surface-2); border: 1px solid transparent; transition: border-color var(--dur) var(--ease), background var(--dur) var(--ease); }
.bar-item.clickable { cursor: pointer; }
.bar-item.clickable:hover { border-color: var(--border-strong); background: var(--surface-hover); }
.bar-top { display: flex; align-items: center; justify-content: space-between; gap: 10px; font-size: 13px; }
.bar-title { display: inline-flex; align-items: center; gap: 7px; min-width: 0; flex-wrap: wrap; }
.val { font-weight: 600; white-space: nowrap; }

.dot { width: 7px; height: 7px; border-radius: 50%; background: var(--text-3); }
.dot.good { background: var(--good); }
.pill { display: inline-flex; align-items: center; height: 20px; padding: 0 8px; border-radius: 999px; font-size: 11px; font-weight: 600; background: var(--surface); border: 1px solid var(--border); color: var(--text-2); }
.pill.good { background: var(--good-soft); border-color: transparent; color: var(--good); }
.pill.warn { background: var(--warn-soft); border-color: transparent; color: var(--warn); }

.mini-seg {
  display: inline-flex;
  padding: 2px;
  border-radius: 999px;
  background: var(--surface-2);
  border: 1px solid var(--border);
}
.mini-seg button {
  height: 24px;
  padding: 0 10px;
  border: 0;
  border-radius: 999px;
  background: transparent;
  color: var(--text-3);
  font-size: 12px;
  font-weight: 500;
  cursor: pointer;
}
.mini-seg button.on {
  background: var(--surface);
  color: var(--text);
  font-weight: 600;
  box-shadow: 0 1px 2px rgba(15, 23, 42, 0.08);
}

.table-wrap { overflow-x: auto; }
.an-table { width: 100%; border-collapse: collapse; font-size: 12.5px; }
.an-table th, .an-table td { padding: 10px 8px; text-align: left; border-bottom: 1px solid var(--border); white-space: nowrap; }
.an-table th { font-weight: 600; color: var(--text-3); font-size: 12px; }
.an-table th.num, .an-table td.num { text-align: right; font-variant-numeric: tabular-nums; }
.an-table tr:last-child td { border-bottom: 0; }
.clickable-row { cursor: pointer; transition: background var(--dur) var(--ease); }
.clickable-row:hover { background: var(--surface-2); }
.note-tag { font-size: 11.5px; }
.quota-cell { min-width: 118px; }
.quota-track {
  height: 4px;
  margin-top: 5px;
  border-radius: 999px;
  background: color-mix(in srgb, var(--border-strong) 75%, transparent);
  overflow: hidden;
}
.quota-fill { display: block; height: 100%; border-radius: inherit; background: var(--accent); }
.quota-fill.warn { background: var(--bad); }

.day-readout {
  padding: 4px 10px;
  border-radius: 999px;
  background: var(--surface-2);
  color: var(--text-2);
  font-size: 12px;
  font-weight: 600;
}
.daily-wrap { display: flex; flex-direction: column; gap: 8px; flex: 1; justify-content: flex-end; }
.daily-chart { display: grid; grid-template-columns: repeat(14, minmax(0, 1fr)); gap: 6px; align-items: end; height: 196px; padding: 14px 10px 4px; border-radius: var(--radius-sm); background: var(--surface-2); }
.day-col { display: flex; flex-direction: column; align-items: center; height: 100%; padding: 0; border: 0; background: transparent; cursor: pointer; }
.day-track { flex: 1; width: 100%; display: flex; align-items: flex-end; }
.day-fill { width: 100%; border-radius: 5px 5px 2px 2px; background: color-mix(in srgb, var(--accent) 62%, var(--surface-hover)); transition: background var(--dur) var(--ease), height 300ms var(--ease); }
.day-col:hover .day-fill,
.day-col.active .day-fill { background: var(--accent); }
.daily-axis { display: flex; align-items: center; justify-content: space-between; font-size: 12px; padding: 0 4px; }

.empty, .empty-sm { padding: 32px 12px; text-align: center; font-size: 13px; color: var(--text-3); }

@media (max-width: 960px) {
  .kpis { grid-template-columns: repeat(2, minmax(0, 1fr)); }
  .an-grid { grid-template-columns: 1fr; }
}
</style>
