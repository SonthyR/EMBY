<script setup lang="ts">
import { computed, onBeforeUnmount, reactive, ref, watch } from 'vue'
import {
  Activity,
  ArrowLeft,
  ArrowUpToLine,
  ChevronRight,
  Copy,
  HeartPulse,
  Pencil,
  Play,
  Square,
  Zap,
} from '@lucide/vue'
import UiDrawer from '@/components/ui/UiDrawer.vue'
import UiButton from '@/components/ui/UiButton.vue'
import UiProgress from '@/components/ui/UiProgress.vue'
import UiSwitch from '@/components/ui/UiSwitch.vue'
import SiteAccounts from '@/components/sites/SiteAccounts.vue'
import { keepAliveApi, sitesApi, type EdgeNode, type Site, type SiteAccount, type SiteKeepAliveStatus } from '@/api'
import { errorMessage, toast } from '@/stores/toast'
import { formatBytes } from '@/utils/format'
import { INGRESS_LABEL, UA_LABEL, normalizedIngressMode } from './siteLogic'

type SiteTab = 'routing' | 'accounts' | 'keepalive' | 'diag'

interface FailoverLine {
  name: string
  url: string
  enabled: boolean
}

const props = withDefaults(
  defineProps<{
    open: boolean
    inline?: boolean
    site: Site | null
    sites?: Site[]
    address: string
    edgeNodes?: EdgeNode[]
    latency?: { busy?: boolean; ok?: boolean; ms?: number; error?: string }
  }>(),
  { inline: false, sites: () => [], edgeNodes: () => [] },
)
const emit = defineEmits<{
  close: []
  edit: []
  toggle: []
  remove: []
  test: []
  copy: []
  changed: []
  selectSite: [siteId: number]
}>()

const activeTab = ref<SiteTab>('routing')
const mode = computed(() => (props.site ? normalizedIngressMode(props.site) : 'unset'))
const edgeRoutingText = computed(() => {
  const s = props.site
  if (!s) return ''
  if (s.edge_routing_mode === 'master') return '仅走主机'
  if (s.edge_routing_mode === 'edge_full') {
    const pinnedId = Number(s.edge_pinned_node_id) || 0
    if (pinnedId > 0) {
      const node = props.edgeNodes?.find(n => n.id === pinnedId)
      return `同源单 IP 全链路（固定：${node?.name || `节点 #${pinnedId}`}）`
    }
    return '同源单 IP 全链路（按运营商自动选最佳）'
  }
  return '跟随全局三网分流'
})
const quota = computed(() => Number(props.site?.traffic_quota) || 0)
const state = computed(() => {
  const s = props.site
  if (!s) return { text: '', tone: '' }
  if (s.running) return { text: '运行中', tone: 'good' }
  return s.enabled ? { text: '启动失败', tone: 'bad' } : { text: '已停用', tone: '' }
})

const primaryLineName = computed(() => String(props.site?.primary_line_name || '').trim() || '主线路')
const failoverLines = computed<FailoverLine[]>(() => {
  const raw = props.site?.failover_lines
  if (!Array.isArray(raw)) return []
  return raw
    .map((l: any, i: number) => ({
      name: String(l?.name || '').trim() || `线路 ${i + 2}`,
      url: String(l?.url || '').trim(),
      enabled: l?.enabled !== false,
    }))
    .filter(l => !!l.url)
})

const iconBroken = ref(false)
const iconSrc = computed(() => (props.site ? sitesApi.iconUrl(props.site.id) : ''))

// Site accounts (loaded when inline workspace opens)
const accounts = ref<SiteAccount[]>([])
const accountsLoading = ref(false)
let accountsReqGen = 0

async function loadAccounts(siteId: number) {
  if (!props.inline) return
  const gen = ++accountsReqGen
  accountsLoading.value = true
  try {
    const list = await sitesApi.accounts(siteId)
    if (gen !== accountsReqGen || !props.open || props.site?.id !== siteId) return
    accounts.value = list
  } catch {
    if (gen === accountsReqGen) accounts.value = []
  } finally {
    if (gen === accountsReqGen) accountsLoading.value = false
  }
}

function onAccountsUpdated(next: SiteAccount[]) {
  accounts.value = next
  emit('changed')
  loadKeepAlive(false)
}

// Inline failover promote to primary
const promotingIdx = ref<number | null>(null)
async function promoteFailoverLine(index: number) {
  const s = props.site
  const line = failoverLines.value[index]
  if (!s || !line || promotingIdx.value !== null) return
  promotingIdx.value = index
  try {
    const prevPrimaryURL = String(s.target_url || '').trim()
    const prevPrimaryLabel = primaryLineName.value
    const nextFailovers = failoverLines.value.map((item, i) =>
      i === index ? { name: prevPrimaryLabel, url: prevPrimaryURL, enabled: true } : { ...item },
    )
    const rawHeaders = Array.isArray((s as any).upstream_headers) ? (s as any).upstream_headers : []
    const payload: Record<string, unknown> = {
      name: s.name,
      target_url: line.url,
      primary_line_name: line.name,
      failover_lines: nextFailovers,
      failover_targets: nextFailovers.filter(l => l.enabled).map(l => l.url),
      ingress_mode: normalizedIngressMode(s),
      listen_port: Number(s.listen_port) || 0,
      public_host: s.public_host || '',
      path_prefix: s.path_prefix || '',
      playback_target_url: s.playback_target_url || '',
      playback_mode: s.playback_mode === 'redirect' ? 'redirect' : 'direct',
      main_video_stream_mode: s.main_video_stream_mode || 'proxy',
      edge_routing_mode: s.edge_routing_mode || 'global',
      edge_pinned_node_id: Number(s.edge_pinned_node_id) || 0,
      stream_hosts: Array.isArray(s.stream_hosts) ? s.stream_hosts : [],
      ua_mode: s.ua_mode || 'passthrough',
      custom_user_agent: s.custom_user_agent || '',
      custom_client: s.custom_client || '',
      custom_version: s.custom_version || '',
      client_ip_mode: s.client_ip_mode || 'none',
      upstream_headers: rawHeaders.map((h: any) => ({ name: h.name })),
      dynamic_discovery_enabled: !!s.dynamic_discovery_enabled,
      dynamic_profile: s.dynamic_profile || 'compatible',
      ...(Array.isArray(s.dynamic_discovery_sources) ? { dynamic_discovery_sources: s.dynamic_discovery_sources } : {}),
      dynamic_domain_rules: Array.isArray(s.dynamic_domain_rules) ? s.dynamic_domain_rules : [],
      dynamic_allow_https_downgrade: !!s.dynamic_allow_https_downgrade,
      ping_cache_enabled: !!s.ping_cache_enabled,
      image_cache_enabled: !!s.image_cache_enabled,
      progress_coalescing_enabled: !!s.progress_coalescing_enabled,
      asset_cache_enabled: !!s.asset_cache_enabled,
      asset_cache_ttl_sec: Number(s.asset_cache_ttl_sec) || 86400,
      asset_cache_max_bytes: Number(s.asset_cache_max_bytes) || 512 * 1024 * 1024,
      asset_cache_rules: s.asset_cache_rules || '',
      traffic_quota: Number(s.traffic_quota) || 0,
      speed_limit: Number(s.speed_limit) || 0,
      max_concurrent_streams: Number(s.max_concurrent_streams) || 0,
      block_download: !!s.block_download,
      direct_redirect_cache_sec: Number(s.direct_redirect_cache_sec) || 0,
      home_metadata_cache_sec: Number(s.home_metadata_cache_sec) || 0,
    }
    await sitesApi.update(s.id, payload)
    toast.success(`已将「${line.name}」设为主线路`)
    emit('changed')
  } catch (error) {
    toast.error(errorMessage(error, '切换主线路失败'))
  } finally {
    promotingIdx.value = null
  }
}

// Inline single-site diagnostics
const diagRunning = ref(false)
const diagResult = ref<any>(null)
let diagReqGen = 0

async function runInlineDiag() {
  const sid = props.site?.id
  if (!sid || diagRunning.value) return
  const gen = ++diagReqGen
  diagRunning.value = true
  try {
    const res = await sitesApi.diag(sid)
    if (gen === diagReqGen && props.site?.id === sid) diagResult.value = res
  } catch (error) {
    toast.error(errorMessage(error, '诊断失败'))
  } finally {
    if (gen === diagReqGen) diagRunning.value = false
  }
}

const diagUpstreams = computed(() => {
  const u = diagResult.value?.upstreams || {}
  const list: { label: string; data: any }[] = []
  if (u.primary) list.push({ label: '主回源', data: u.primary })
  else if (diagResult.value?.health) list.push({ label: '主回源', data: { health: diagResult.value.health, effective_url: '' } })
  if (u.playback && u.playback.show_health !== false && u.playback.health) list.push({ label: '播放回源', data: u.playback })
  ;(Array.isArray(u.failovers) ? u.failovers : []).forEach((f: any, i: number) => list.push({ label: `备用线路 ${i + 1}`, data: f }))
  return list
})

// KeepAlive logic (identical race-safe polling)
const ka = ref<SiteKeepAliveStatus | null>(null)
const kaBusy = ref<'save' | 'run' | 'stop' | ''>('')
const kaForm = reactive({
  enabled: false,
  mode: 'stream' as 'stream' | 'login',
  interval_days: 7,
  play_minutes: 10,
  max_rate_kbps: 512,
  client_profile: 'auto',
  custom_user_agent: '',
  custom_client: '',
  custom_device: '',
  custom_version: '',
})
let kaPollTimer: ReturnType<typeof setInterval> | undefined
let kaReqGen = 0

function stopKaPoll() {
  if (kaPollTimer) {
    clearInterval(kaPollTimer)
    kaPollTimer = undefined
  }
}

function syncKaForm(status: SiteKeepAliveStatus) {
  kaForm.enabled = !!status.enabled
  kaForm.mode = status.mode === 'login' ? 'login' : 'stream'
  kaForm.interval_days = Number(status.interval_days) || 7
  kaForm.play_minutes = Number(status.play_minutes) || 10
  kaForm.max_rate_kbps = Number(status.max_rate_kbps) || 512
  kaForm.client_profile = status.client_profile || 'auto'
  kaForm.custom_user_agent = status.custom_user_agent || ''
  kaForm.custom_client = status.custom_client || ''
  kaForm.custom_device = status.custom_device || ''
  kaForm.custom_version = status.custom_version || ''
}

async function loadKeepAlive(syncForm = true) {
  const sid = props.site?.id
  if (!props.open || !sid) return
  const gen = ++kaReqGen
  try {
    const data = await keepAliveApi.get(sid)
    if (!props.open || props.site?.id !== sid || gen !== kaReqGen) return
    ka.value = data
    if (syncForm) syncKaForm(data)
    if (data.running && !kaPollTimer) {
      kaPollTimer = setInterval(() => loadKeepAlive(false), 5000)
    } else if (!data.running) {
      stopKaPoll()
    }
  } catch {
    /* ignore transient load errors */
  }
}

watch(
  () => [props.open, props.site?.id] as const,
  ([open, sid]) => {
    kaReqGen++
    diagReqGen++
    accountsReqGen++
    stopKaPoll()
    iconBroken.value = false
    diagRunning.value = false
    diagResult.value = null
    if (open && sid) {
      loadKeepAlive(true)
      loadAccounts(sid)
    } else {
      ka.value = null
      accounts.value = []
    }
  },
  { immediate: true },
)
onBeforeUnmount(() => {
  kaReqGen++
  diagReqGen++
  accountsReqGen++
  stopKaPoll()
})

async function saveKeepAlive() {
  const sid = props.site?.id
  if (!sid) return
  if (kaForm.client_profile === 'custom' && (!kaForm.custom_user_agent.trim() || !kaForm.custom_client.trim())) {
    toast.error('自定义保活客户端需要填写 User-Agent 和客户端名称')
    return
  }
  const gen = ++kaReqGen
  kaBusy.value = 'save'
  try {
    const data = await keepAliveApi.update(sid, {
      enabled: kaForm.enabled,
      mode: kaForm.mode,
      interval_days: Math.min(60, Math.max(1, Math.round(Number(kaForm.interval_days) || 7))),
      play_minutes: Math.min(30, Math.max(1, Math.round(Number(kaForm.play_minutes) || 10))),
      max_rate_kbps: Math.min(4096, Math.max(64, Math.round(Number(kaForm.max_rate_kbps) || 512))),
      client_profile: kaForm.client_profile,
      custom_user_agent: kaForm.client_profile === 'custom' ? kaForm.custom_user_agent.trim() : '',
      custom_client: kaForm.client_profile === 'custom' ? kaForm.custom_client.trim() : '',
      custom_device: kaForm.client_profile === 'custom' ? kaForm.custom_device.trim() : '',
      custom_version: kaForm.client_profile === 'custom' ? kaForm.custom_version.trim() : '',
    })
    if (props.open && props.site?.id === sid && gen === kaReqGen) {
      ka.value = data
      syncKaForm(data)
    }
    toast.success('保活配置已保存')
  } catch (error) {
    toast.error(errorMessage(error, '保存保活配置失败'))
  } finally {
    if (kaBusy.value === 'save') kaBusy.value = ''
  }
}

async function runKeepAliveNow() {
  const sid = props.site?.id
  if (!sid) return
  const gen = ++kaReqGen
  kaBusy.value = 'run'
  try {
    const data = await keepAliveApi.run(sid)
    toast.success('已启动站点保活任务')
    if (props.open && props.site?.id === sid && gen === kaReqGen) {
      ka.value = data
      if (!kaPollTimer) {
        kaPollTimer = setInterval(() => loadKeepAlive(false), 5000)
      }
    }
  } catch (error) {
    toast.error(errorMessage(error, '启动保活失败'))
  } finally {
    if (kaBusy.value === 'run') kaBusy.value = ''
  }
}

async function stopKeepAliveNow() {
  const sid = props.site?.id
  if (!sid) return
  const gen = ++kaReqGen
  kaBusy.value = 'stop'
  try {
    const res = await keepAliveApi.stop(sid)
    if (props.open && props.site?.id === sid && gen === kaReqGen) {
      if (res.status) ka.value = res.status
      stopKaPoll()
    }
    toast.success(res.stopped ? '已停止保活任务' : '当前无运行中的保活任务')
  } catch (error) {
    toast.error(errorMessage(error, '停止保活失败'))
  } finally {
    if (kaBusy.value === 'stop') kaBusy.value = ''
  }
}

function kaStatusLabel(status: string, running?: boolean): { text: string; tone: string } {
  if (running) return { text: '保活中', tone: 'warn' }
  switch (status) {
    case 'ok':
      return { text: '正常', tone: 'good' }
    case 'failed':
      return { text: '失败', tone: 'bad' }
    case 'preempted':
      return { text: '真人让路', tone: 'warn' }
    case 'stopped':
      return { text: '已手动停止', tone: '' }
    default:
      return { text: '未执行', tone: '' }
  }
}

function formatShortTime(iso: string): string {
  if (!iso) return '—'
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return iso
  return d.toLocaleString('zh-CN', { month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit', hour12: false })
}

function onSwitchSite(event: Event) {
  const nextId = Number((event.target as HTMLSelectElement).value)
  if (nextId && nextId !== props.site?.id) emit('selectSite', nextId)
}
</script>

<template>
  <!-- Mode A: Full Dual-Column Site Workspace (inline) -->
  <div v-if="inline && open && site" class="ws">
    <div class="ws-topbar">
      <div class="ws-crumb">
        <UiButton size="sm" variant="secondary" @click="emit('close')"><ArrowLeft />站点列表</UiButton>
        <span class="crumb-sep">/</span>
        <select
          v-if="sites.length > 1"
          class="select ws-switcher"
          :value="site.id"
          aria-label="快捷切换站点"
          @change="onSwitchSite"
        >
          <option v-for="s in sites" :key="s.id" :value="s.id">
            {{ s.name }} · {{ s.running ? '运行中' : s.enabled ? '启动失败' : '已停用' }}
          </option>
        </select>
        <strong v-else class="ws-title-inline">{{ site.name }}</strong>
      </div>
      <div class="ws-top-acts">
        <UiButton size="sm" variant="primary" :disabled="!address" @click="emit('copy')"><Copy />复制访问地址</UiButton>
        <UiButton size="sm" variant="secondary" :loading="latency?.busy" @click="emit('test')"><Zap />测速</UiButton>
        <UiButton size="sm" variant="secondary" @click="emit('edit')"><Pencil />完整编辑</UiButton>
      </div>
    </div>

    <div class="ws-grid">
      <!-- Left Fixed Overview Card -->
      <aside class="ws-side">
        <div class="ws-card side-card">
          <div class="site-hero">
            <div class="site-avatar">
              <img v-if="!iconBroken" :src="iconSrc" :alt="site.name" @error="iconBroken = true" />
              <span v-else>{{ site.name.slice(0, 1).toUpperCase() }}</span>
            </div>
            <div class="site-hero-meta">
              <h2>{{ site.name }}</h2>
              <span class="status-pill" :class="state.tone">
                <span class="dot" :class="state.tone" />{{ state.text }}
              </span>
            </div>
          </div>

          <section class="usage">
            <div class="usage-row">
              <span class="faint">累计已用流量</span>
              <span class="big num">{{ formatBytes(Number(site.traffic_used) || 0) }}</span>
            </div>
            <div class="faint">{{ quota ? `总额度 ${formatBytes(quota)}` : '流量不限' }}</div>
            <UiProgress v-if="quota" :value="Number(site.traffic_used) || 0" :max="quota" />
          </section>

          <dl class="props">
            <div><dt>访问地址</dt><dd class="mono">{{ address || '入口未配置' }}</dd></div>
            <div><dt>接入模式</dt><dd>{{ INGRESS_LABEL[mode] }}</dd></div>
            <div>
              <dt>源站延迟</dt>
              <dd>
                <template v-if="latency?.busy">测速中…</template>
                <template v-else-if="latency?.ok">
                  <span class="dot" :class="(latency.ms || 0) < 200 ? 'good' : (latency.ms || 0) < 800 ? 'warn' : 'bad'" />
                  <span class="num">{{ latency.ms }} ms</span>
                </template>
                <template v-else-if="latency"><span class="bad-text">连接失败</span></template>
                <template v-else><span class="faint">未测速</span></template>
              </dd>
            </div>
            <div><dt>播放模式</dt><dd>{{ site.main_video_stream_mode === 'direct' ? '302 直连源站' : edgeRoutingText }}</dd></div>
            <div><dt>客户端身份</dt><dd>{{ UA_LABEL[String(site.ua_mode)] || site.ua_mode }}</dd></div>
          </dl>

          <div class="side-ops">
            <UiButton size="sm" variant="secondary" @click="emit('edit')"><Pencil />完整站点编辑器</UiButton>
            <div class="side-ops-row">
              <UiButton size="sm" variant="secondary" :disabled="mode === 'unset'" @click="emit('toggle')">
                {{ mode === 'unset' ? '先配入口' : site.enabled ? '停用站点' : '启用站点' }}
              </UiButton>
              <UiButton size="sm" variant="danger" @click="emit('remove')">删除站点</UiButton>
            </div>
          </div>
        </div>
      </aside>

      <!-- Right 4-Tab Workspace -->
      <section class="ws-card ws-main">
        <div class="ws-tabs no-scrollbar" role="tablist" aria-label="站点工作台标签">
          <button type="button" role="tab" :aria-selected="activeTab === 'routing'" :class="{ on: activeTab === 'routing' }" @click="activeTab = 'routing'">
            <span>线路与缓存</span>
            <span v-if="failoverLines.length" class="tab-badge num">+{{ failoverLines.length }}</span>
          </button>
          <button type="button" role="tab" :aria-selected="activeTab === 'accounts'" :class="{ on: activeTab === 'accounts' }" @click="activeTab = 'accounts'">
            <span>源站账号</span>
            <span class="tab-badge num">{{ accounts.length }}</span>
          </button>
          <button type="button" role="tab" :aria-selected="activeTab === 'keepalive'" :class="{ on: activeTab === 'keepalive' }" @click="activeTab = 'keepalive'">
            <span>账号保活</span>
            <span v-if="ka?.running" class="tab-badge warn">运行</span>
            <span v-else-if="ka?.enabled" class="tab-badge good">已开</span>
          </button>
          <button type="button" role="tab" :aria-selected="activeTab === 'diag'" :class="{ on: activeTab === 'diag' }" @click="activeTab = 'diag'">
            <span>策略与诊断</span>
          </button>
        </div>

        <div class="ws-body">
          <!-- Tab 1: Routing & Cache -->
          <div v-if="activeTab === 'routing'" class="tab-pane">
            <div class="pane-head">
              <h3>上游线路（主线路与备用线路）</h3>
              <UiButton size="sm" variant="ghost" @click="emit('edit')">增删线路 →</UiButton>
            </div>

            <div class="line-list">
              <div class="line-row primary">
                <div class="line-main">
                  <div class="line-title">
                    <span class="rank-pill">主线路</span>
                    <strong>{{ primaryLineName }}</strong>
                    <span v-if="latency?.ok" class="chip good num">{{ latency.ms }} ms</span>
                    <span v-else-if="latency && !latency.busy" class="chip bad">连接异常</span>
                  </div>
                  <div class="mono faint line-url">{{ site.target_url }}</div>
                </div>
                <UiButton size="sm" variant="secondary" :loading="latency?.busy" @click="emit('test')"><Zap />测速</UiButton>
              </div>

              <div v-for="(line, idx) in failoverLines" :key="`${line.url}-${idx}`" class="line-row" :class="{ off: !line.enabled }">
                <div class="line-main">
                  <div class="line-title">
                    <span class="rank-pill sub">备用 {{ idx + 1 }}</span>
                    <strong>{{ line.name }}</strong>
                    <span v-if="!line.enabled" class="chip off">已停用</span>
                  </div>
                  <div class="mono faint line-url">{{ line.url }}</div>
                </div>
                <UiButton
                  size="sm"
                  variant="secondary"
                  :loading="promotingIdx === idx"
                  :disabled="promotingIdx !== null"
                  @click="promoteFailoverLine(idx)"
                >
                  <ArrowUpToLine />设为主线路
                </UiButton>
              </div>
            </div>

            <div class="policy-grid">
              <div class="policy-box">
                <span class="faint">播放与分流</span>
                <strong>
                  {{
                    site.main_video_stream_mode === 'direct'
                      ? `302 直连${Number(site.direct_redirect_cache_sec) > 0 ? ` · 缓存 ${site.direct_redirect_cache_sec}s` : ''}`
                      : edgeRoutingText
                  }}
                </strong>
              </div>
              <div class="policy-box">
                <span class="faint">首页元数据短缓存</span>
                <strong>{{ Number(site.home_metadata_cache_sec) > 0 ? `已开启（${site.home_metadata_cache_sec} 秒）` : '未开启' }}</strong>
              </div>
              <div class="policy-box">
                <span class="faint">全站并发上限</span>
                <strong>{{ Number(site.max_concurrent_streams) > 0 ? `最多 ${site.max_concurrent_streams} 路` : '不限制' }}</strong>
              </div>
              <div class="policy-box">
                <span class="faint">离线下载限制</span>
                <strong>{{ site.block_download ? '已禁止下载' : '允许下载' }}</strong>
              </div>
            </div>
          </div>

          <!-- Tab 2: Source Accounts -->
          <div v-else-if="activeTab === 'accounts'" class="tab-pane">
            <div class="pane-head">
              <div>
                <h3>源站账号（共 {{ accounts.length }} 个）</h3>
                <p class="faint pane-sub">直接在此增删改源站账号并立即生效，无需打开完整编辑器。</p>
              </div>
            </div>
            <p v-if="accountsLoading" class="faint none">正在读取源站账号…</p>
            <SiteAccounts v-else :site-id="site.id" :model-value="accounts" @update:model-value="onAccountsUpdated" />
          </div>

          <!-- Tab 3: KeepAlive -->
          <div v-else-if="activeTab === 'keepalive'" class="tab-pane">
            <template v-if="ka">
              <div class="ka-head">
                <h3><HeartPulse />源站账号自动保活</h3>
                <span class="state">
                  <span class="dot" :class="kaStatusLabel(ka.last_status, ka.running).tone" />
                  {{ kaStatusLabel(ka.last_status, ka.running).text }}
                </span>
              </div>
              <div class="ka-card">
                <UiSwitch
                  v-model="kaForm.enabled"
                  label="固定周期自动保活"
                  description="按固定天数定时执行，真人开始播放时自动中断让路并在 1 小时后重试。"
                />
                <div class="ka-grid">
                  <label class="ka-field">
                    <span>保活方式</span>
                    <select v-model="kaForm.mode" class="select">
                      <option value="stream">真实拉流播放（推荐）</option>
                      <option value="login">轻量登录</option>
                    </select>
                  </label>
                  <label class="ka-field">
                    <span>固定周期（天）</span>
                    <input v-model.number="kaForm.interval_days" class="input num" type="number" min="1" max="60" />
                  </label>
                  <label v-if="kaForm.mode === 'stream'" class="ka-field">
                    <span>播放时长（分钟）</span>
                    <input v-model.number="kaForm.play_minutes" class="input num" type="number" min="1" max="30" />
                  </label>
                  <label v-if="kaForm.mode === 'stream'" class="ka-field">
                    <span>拉流限速（KB/s）</span>
                    <input v-model.number="kaForm.max_rate_kbps" class="input num" type="number" min="64" max="4096" step="64" />
                  </label>
                  <label class="ka-field ka-span">
                    <span>保活模拟客户端</span>
                    <select v-model="kaForm.client_profile" class="select">
                      <option value="auto">自动（优先复用最近真人登录 / 默认 Infuse，推荐）</option>
                      <option value="infuse">Infuse（Apple TV）</option>
                      <option value="hills">Hills（Windows）</option>
                      <option value="senplayer">SenPlayer（iOS）</option>
                      <option value="yamby">Yamby（Android）</option>
                      <option value="client">Emby 官方客户端</option>
                      <option value="web">Emby Web（部分严查服可能 403）</option>
                      <option value="custom">自定义客户端身份</option>
                    </select>
                  </label>
                  <template v-if="kaForm.client_profile === 'custom'">
                    <label class="ka-field ka-span">
                      <span>自定义 User-Agent</span>
                      <input v-model="kaForm.custom_user_agent" class="input mono" placeholder="例如 Hills/1.7.3" />
                    </label>
                    <label class="ka-field">
                      <span>客户端名称（Client）</span>
                      <input v-model="kaForm.custom_client" class="input" placeholder="例如 Hills" />
                    </label>
                    <label class="ka-field">
                      <span>设备名称（Device）</span>
                      <input v-model="kaForm.custom_device" class="input" placeholder="例如 Windows" />
                    </label>
                    <label class="ka-field ka-span">
                      <span>版本号（Version）</span>
                      <input v-model="kaForm.custom_version" class="input mono" placeholder="例如 1.7.3" />
                    </label>
                  </template>
                </div>
                <p v-if="ka.resolved_client" class="faint ka-hint">当前生效身份：<span class="mono">{{ ka.resolved_client }}</span></p>
                <div class="ka-actions">
                  <UiButton variant="primary" :loading="kaBusy === 'save'" @click="saveKeepAlive">保存保活设置</UiButton>
                  <UiButton v-if="ka.running" variant="danger" :loading="kaBusy === 'stop'" @click="stopKeepAliveNow"><Square />停止保活</UiButton>
                  <UiButton v-else :disabled="ka.eligible_accounts === 0" :loading="kaBusy === 'run'" @click="runKeepAliveNow"><Play />立即保活</UiButton>
                </div>
                <p v-if="ka.eligible_accounts === 0" class="faint ka-hint">请先在「源站账号」标签保存至少一个带密码的源站账号。</p>
                <div class="ka-meta">
                  <div v-if="ka.running">正在保活：<strong>{{ ka.running_account || '准备中' }}</strong></div>
                  <div v-if="ka.next_run_at">下次执行：<span class="mono">{{ formatShortTime(ka.next_run_at) }}</span></div>
                  <div v-if="ka.last_run_at">上次执行：<span class="mono">{{ formatShortTime(ka.last_run_at) }}</span></div>
                  <div v-if="ka.last_message" class="ka-msg">{{ ka.last_message }}</div>
                </div>
                <div v-if="ka.accounts.length" class="ka-accounts">
                  <div v-for="acc in ka.accounts" :key="acc.account_id" class="ka-acc-row">
                    <div class="ka-acc-main">
                      <span class="ka-acc-name">{{ acc.account_name || acc.username }}</span>
                      <span v-if="!acc.password_configured" class="faint">未填密码</span>
                      <span v-else class="state">
                        <span class="dot" :class="kaStatusLabel(acc.last_status).tone" />
                        {{ kaStatusLabel(acc.last_status).text }}
                      </span>
                    </div>
                    <div v-if="acc.last_item_name || acc.last_message" class="ka-acc-sub faint">
                      {{ acc.last_item_name ? `${acc.last_item_name}${acc.last_bytes > 0 ? ` · ${formatBytes(acc.last_bytes)}` : ''}` : acc.last_message }}
                    </div>
                  </div>
                </div>
              </div>
            </template>
            <p v-else class="faint none">正在读取保活配置…</p>
          </div>

          <!-- Tab 4: Policy & Inline Diagnostics -->
          <div v-else class="tab-pane">
            <div class="pane-head">
              <div>
                <h3>实时连通与证书诊断</h3>
                <p class="faint pane-sub">检查当前站点主回源、备用线路、TLS 证书与代理运行状态。</p>
              </div>
              <UiButton size="sm" variant="primary" :loading="diagRunning" @click="runInlineDiag"><Activity />立即诊断</UiButton>
            </div>

            <div v-if="diagResult" class="diag-blocks">
              <div v-for="u in diagUpstreams" :key="u.label" class="diag-card">
                <div class="diag-head">
                  <span class="dot" :class="u.data.health?.status === 'online' ? (u.data.health?.warning ? 'warn' : 'good') : 'bad'" />
                  <strong>{{ u.label }}</strong>
                  <span class="faint">{{ u.data.health?.status === 'online' ? '可连接' : '无法连接' }}</span>
                  <span v-if="u.data.health?.latency_ms !== undefined" class="num diag-ms">{{ u.data.health.latency_ms }} ms</span>
                </div>
                <div v-if="u.data.effective_url" class="mono faint diag-sub">{{ u.data.effective_url }}</div>
                <div v-if="u.data.health?.error" class="bad-text diag-sub">{{ u.data.health.error }}</div>
                <div v-if="u.data.tls?.enabled" class="diag-sub">
                  TLS 证书：{{ u.data.tls.valid ? '有效' : '无效' }}
                  <template v-if="u.data.tls.days_left !== undefined"> · 剩 {{ u.data.tls.days_left }} 天</template>
                  <template v-if="u.data.tls.issuer"> · {{ u.data.tls.issuer }}</template>
                </div>
              </div>
              <div v-if="diagResult.proxy" class="diag-card">
                <div class="diag-head">
                  <span class="dot" :class="diagResult.proxy.running ? 'good' : 'bad'" />
                  <strong>代理状态</strong>
                  <span class="faint">{{ diagResult.proxy.running ? '运行中' : '未运行' }} · 累计 {{ diagResult.proxy.total_requests ?? 0 }} 次请求</span>
                </div>
                <div v-if="diagResult.headers" class="faint diag-sub">
                  客户端身份：{{ diagResult.headers.passthrough ? '透传真实客户端身份' : `改写固定身份（${diagResult.headers.current_ua || diagResult.headers.client_field || '已配置'}）` }}
                </div>
              </div>
            </div>
            <p v-else class="faint none">点击右上角「立即诊断」获取实时连通性、证书与回源报告。</p>
          </div>
        </div>
      </section>
    </div>
  </div>

  <!-- Mode B: Drawer Fallback (Preserves standalone component usage & tests) -->
  <UiDrawer v-else :open="open" :width="460" @close="emit('close')">
    <template #title>
      <div v-if="site" class="title">
        <h2>{{ site.name }}</h2>
        <span class="state"><span class="dot" :class="state.tone" />{{ state.text }}</span>
      </div>
    </template>
    <template v-if="site">
      <div class="primary">
        <UiButton variant="primary" :disabled="!address" @click="emit('copy')"><Copy />复制访问地址</UiButton>
        <UiButton :loading="latency?.busy" @click="emit('test')"><Zap />测速</UiButton>
        <UiButton icon aria-label="编辑" title="编辑" @click="emit('edit')"><Pencil /></UiButton>
      </div>

      <section class="usage">
        <div class="big num">{{ formatBytes(Number(site.traffic_used) || 0) }}</div>
        <div class="faint">{{ quota ? `额度 ${formatBytes(quota)}` : '流量不限' }}</div>
        <UiProgress v-if="quota" :value="Number(site.traffic_used) || 0" :max="quota" />
      </section>

      <dl class="props">
        <div><dt>访问地址</dt><dd class="mono">{{ address || '入口未配置' }}</dd></div>
        <div><dt>回源</dt><dd class="mono">{{ site.target_url }}</dd></div>
        <div><dt>入口</dt><dd>{{ INGRESS_LABEL[mode] }}</dd></div>
        <div v-if="site.main_video_stream_mode === 'direct'">
          <dt>播放模式</dt>
          <dd>直连（视频直连源站{{ Number(site.direct_redirect_cache_sec) > 0 ? ` · 302 缓存 ${site.direct_redirect_cache_sec}s` : '' }}）</dd>
        </div>
        <div v-else><dt>从机分流</dt><dd>{{ edgeRoutingText }}</dd></div>
        <div v-if="Number(site.max_concurrent_streams) > 0"><dt>全站并发</dt><dd>最多 {{ site.max_concurrent_streams }} 路（暂停自动释放）</dd></div>
        <div v-if="site.block_download"><dt>离线下载</dt><dd>已禁止</dd></div>
        <div v-if="Number(site.home_metadata_cache_sec) > 0"><dt>首页缓存</dt><dd>已开启（{{ site.home_metadata_cache_sec }} 秒内存短缓存）</dd></div>
        <div><dt>客户端身份</dt><dd>{{ UA_LABEL[String(site.ua_mode)] || site.ua_mode }}</dd></div>
        <div>
          <dt>延迟</dt>
          <dd>
            <template v-if="latency?.busy">测速中…</template>
            <template v-else-if="latency?.ok"><span class="dot" :class="(latency.ms || 0) < 200 ? 'good' : (latency.ms || 0) < 800 ? 'warn' : 'bad'" /> {{ latency.ms }} ms</template>
            <template v-else-if="latency"><span class="bad-text">失败</span> <span class="faint">{{ latency.error }}</span></template>
            <template v-else><span class="faint">未测试</span></template>
          </dd>
        </div>
      </dl>

      <section v-if="ka" class="block ka-box">
        <div class="ka-head">
          <h3><HeartPulse />源站账号保活</h3>
          <span class="state">
            <span class="dot" :class="kaStatusLabel(ka.last_status, ka.running).tone" />
            {{ kaStatusLabel(ka.last_status, ka.running).text }}
          </span>
        </div>
        <div class="ka-card">
          <UiSwitch
            v-model="kaForm.enabled"
            label="固定周期自动保活"
            description="按固定天数定时执行，真人开始播放时自动中断让路并在 1 小时后重试。"
          />
          <div class="ka-grid">
            <label class="ka-field">
              <span>保活方式</span>
              <select v-model="kaForm.mode" class="select">
                <option value="stream">真实拉流播放（推荐）</option>
                <option value="login">轻量登录</option>
              </select>
            </label>
            <label class="ka-field">
              <span>固定周期（天）</span>
              <input v-model.number="kaForm.interval_days" class="input num" type="number" min="1" max="60" />
            </label>
            <label v-if="kaForm.mode === 'stream'" class="ka-field">
              <span>播放时长（分钟）</span>
              <input v-model.number="kaForm.play_minutes" class="input num" type="number" min="1" max="30" />
            </label>
            <label v-if="kaForm.mode === 'stream'" class="ka-field">
              <span>拉流限速（KB/s）</span>
              <input v-model.number="kaForm.max_rate_kbps" class="input num" type="number" min="64" max="4096" step="64" />
            </label>
            <label class="ka-field ka-span">
              <span>保活模拟客户端</span>
              <select v-model="kaForm.client_profile" class="select">
                <option value="auto">自动（优先复用最近真人登录 / 默认 Infuse，推荐）</option>
                <option value="infuse">Infuse（Apple TV）</option>
                <option value="hills">Hills（Windows）</option>
                <option value="senplayer">SenPlayer（iOS）</option>
                <option value="yamby">Yamby（Android）</option>
                <option value="client">Emby 官方客户端</option>
                <option value="web">Emby Web（部分严查服可能 403）</option>
                <option value="custom">自定义客户端身份</option>
              </select>
            </label>
            <template v-if="kaForm.client_profile === 'custom'">
              <label class="ka-field ka-span">
                <span>自定义 User-Agent</span>
                <input v-model="kaForm.custom_user_agent" class="input mono" placeholder="例如 Hills/1.7.3" />
              </label>
              <label class="ka-field">
                <span>客户端名称（Client）</span>
                <input v-model="kaForm.custom_client" class="input" placeholder="例如 Hills" />
              </label>
              <label class="ka-field">
                <span>设备名称（Device）</span>
                <input v-model="kaForm.custom_device" class="input" placeholder="例如 Windows" />
              </label>
              <label class="ka-field ka-span">
                <span>版本号（Version）</span>
                <input v-model="kaForm.custom_version" class="input mono" placeholder="例如 1.7.3" />
              </label>
            </template>
          </div>
          <p v-if="ka.resolved_client" class="faint ka-hint">当前生效身份：<span class="mono">{{ ka.resolved_client }}</span></p>
          <div class="ka-actions">
            <UiButton variant="primary" :loading="kaBusy === 'save'" @click="saveKeepAlive">保存保活设置</UiButton>
            <UiButton v-if="ka.running" variant="danger" :loading="kaBusy === 'stop'" @click="stopKeepAliveNow"><Square />停止保活</UiButton>
            <UiButton v-else :disabled="ka.eligible_accounts === 0" :loading="kaBusy === 'run'" @click="runKeepAliveNow"><Play />立即保活</UiButton>
          </div>
          <p v-if="ka.eligible_accounts === 0" class="faint ka-hint">请先在「站点账号」中保存至少一个带密码的源站账号。</p>
          <div class="ka-meta">
            <div v-if="ka.running">正在保活：<strong>{{ ka.running_account || '准备中' }}</strong></div>
            <div v-if="ka.next_run_at">下次执行：<span class="mono">{{ formatShortTime(ka.next_run_at) }}</span></div>
            <div v-if="ka.last_run_at">上次执行：<span class="mono">{{ formatShortTime(ka.last_run_at) }}</span></div>
            <div v-if="ka.last_message" class="ka-msg">{{ ka.last_message }}</div>
          </div>
          <div v-if="ka.accounts.length" class="ka-accounts">
            <div v-for="acc in ka.accounts" :key="acc.account_id" class="ka-acc-row">
              <div class="ka-acc-main">
                <span class="ka-acc-name">{{ acc.account_name || acc.username }}</span>
                <span v-if="!acc.password_configured" class="faint">未填密码</span>
                <span v-else class="state">
                  <span class="dot" :class="kaStatusLabel(acc.last_status).tone" />
                  {{ kaStatusLabel(acc.last_status).text }}
                </span>
              </div>
              <div v-if="acc.last_item_name || acc.last_message" class="ka-acc-sub faint">
                {{ acc.last_item_name ? `${acc.last_item_name}${acc.last_bytes > 0 ? ` · ${formatBytes(acc.last_bytes)}` : ''}` : acc.last_message }}
              </div>
            </div>
          </div>
        </div>
      </section>

      <section class="block">
        <h3>管理</h3>
        <div class="menu">
          <button type="button" @click="emit('edit')">编辑站点设置<ChevronRight /></button>
          <button type="button" :disabled="mode === 'unset'" @click="emit('toggle')">{{ mode === 'unset' ? '请先配置入口' : site.enabled ? '停用站点' : '启用站点' }}<ChevronRight /></button>
          <button type="button" class="danger" @click="emit('remove')">删除站点<ChevronRight /></button>
        </div>
      </section>
    </template>
  </UiDrawer>
</template>

<style scoped>
.ws { display: flex; flex-direction: column; gap: 18px; }
.ws-topbar { display: flex; align-items: center; justify-content: space-between; gap: 12px; flex-wrap: wrap; }
.ws-crumb { display: flex; align-items: center; gap: 10px; min-width: 0; flex-wrap: wrap; }
.crumb-sep { color: var(--text-3); font-size: 13px; }
.ws-switcher { width: auto; min-width: 210px; max-width: 300px; height: 34px; font-weight: 600; background-color: var(--surface); }
.ws-title-inline { font-size: 16px; font-weight: 700; }
.ws-top-acts { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }

.ws-grid { display: grid; grid-template-columns: 348px minmax(0, 1fr); gap: 20px; align-items: start; }
.ws-side { position: sticky; top: 82px; }
.ws-card { border-radius: var(--radius-lg); background: var(--surface); border: 1px solid var(--border); box-shadow: var(--shadow-card); }
.side-card { padding: 20px; display: flex; flex-direction: column; gap: 16px; }
.site-hero { display: flex; align-items: center; gap: 12px; }
.site-avatar {
  width: 44px;
  height: 44px;
  border-radius: 12px;
  background: var(--surface-2);
  border: 1px solid var(--border);
  overflow: hidden;
  display: grid;
  place-items: center;
  font-size: 17px;
  font-weight: 700;
  color: var(--accent);
  flex: 0 0 44px;
}
.site-avatar img { width: 100%; height: 100%; object-fit: cover; }
.site-hero-meta { min-width: 0; display: flex; flex-direction: column; gap: 6px; }
.site-hero-meta h2 { margin: 0; font-size: 18px; font-weight: 700; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.status-pill {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  align-self: flex-start;
  height: 22px;
  padding: 0 9px;
  border-radius: 999px;
  font-size: 11.5px;
  font-weight: 600;
  background: var(--surface-2);
  color: var(--text-2);
}
.status-pill.good { background: var(--good-soft); color: var(--good); }
.status-pill.bad { background: var(--bad-soft); color: var(--bad); }

.side-ops { display: flex; flex-direction: column; gap: 8px; padding-top: 12px; border-top: 1px solid var(--border); }
.side-ops > :first-child { width: 100%; }
.side-ops-row { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 8px; }

.ws-main { overflow: hidden; }
.ws-tabs { display: flex; align-items: center; gap: 6px; padding: 6px 18px 0; border-bottom: 1px solid var(--border); overflow-x: auto; }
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
.tab-badge.good { background: var(--good-soft); color: var(--good); }
.tab-badge.warn { background: var(--warn-soft); color: var(--warn); }
.ws-tabs button.on .tab-badge { background: var(--accent-soft); color: var(--accent); }
.ws-body { padding: 20px; }
.tab-pane { display: flex; flex-direction: column; gap: 16px; }
.pane-head { display: flex; align-items: center; justify-content: space-between; gap: 10px; flex-wrap: wrap; }
.pane-head h3 { margin: 0; font-size: 14.5px; font-weight: 700; color: var(--text); }
.pane-sub { margin: 3px 0 0; font-size: 12.5px; }

.line-list { display: flex; flex-direction: column; gap: 10px; }
.line-row {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  padding: 13px 15px;
  border-radius: var(--radius-sm);
  border: 1px solid var(--border);
  background: var(--surface-2);
}
.line-row.primary { border-color: var(--accent-border); background: linear-gradient(90deg, var(--accent-soft) 0%, var(--surface) 75%); }
.line-row.off { opacity: 0.62; }
.line-main { min-width: 0; flex: 1; display: flex; flex-direction: column; gap: 4px; }
.line-title { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; font-size: 13.5px; }
.line-url { font-size: 12px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.rank-pill {
  display: inline-flex;
  align-items: center;
  height: 20px;
  padding: 0 8px;
  border-radius: 999px;
  background: var(--accent);
  color: #ffffff;
  font-size: 11px;
  font-weight: 700;
}
.rank-pill.sub { background: var(--surface); border: 1px solid var(--border); color: var(--text-2); }
.chip { display: inline-flex; align-items: center; height: 20px; padding: 0 8px; border-radius: 999px; font-size: 11px; font-weight: 600; }
.chip.good { background: var(--good-soft); color: var(--good); }
.chip.bad { background: var(--bad-soft); color: var(--bad); }
.chip.off { background: var(--surface); color: var(--text-3); }

.policy-grid { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 10px; }
.policy-box {
  padding: 12px 14px;
  border-radius: var(--radius-sm);
  border: 1px solid var(--border);
  background: var(--surface-2);
  display: flex;
  flex-direction: column;
  gap: 4px;
  font-size: 13px;
}
.policy-box span { font-size: 11.5px; }

.diag-blocks { display: flex; flex-direction: column; gap: 10px; }
.diag-card { padding: 13px 15px; border-radius: var(--radius-sm); border: 1px solid var(--border); background: var(--surface-2); display: flex; flex-direction: column; gap: 5px; font-size: 13px; }
.diag-head { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
.diag-ms { margin-left: auto; font-weight: 700; color: var(--good); }
.diag-sub { font-size: 12px; word-break: break-all; }

.title { display: flex; align-items: center; gap: 12px; min-width: 0; }
.title h2 { margin: 0; font-size: 16px; font-weight: 600; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.state { display: inline-flex; align-items: center; gap: 6px; font-size: 12.5px; color: var(--text-2); white-space: nowrap; }
.primary { display: flex; gap: 8px; margin-bottom: 24px; }
.primary > :first-child { flex: 1; }
.usage { display: flex; flex-direction: column; gap: 6px; padding: 14px 16px; border-radius: var(--radius); background: var(--surface-2); border: 1px solid var(--border); }
.usage-row { display: flex; align-items: baseline; justify-content: space-between; gap: 8px; }
.big { font-size: 22px; font-weight: 700; letter-spacing: -0.025em; }
.usage .faint { font-size: 12px; }
.props { margin: 0; }
.props div { display: flex; gap: 12px; padding: 8px 0; border-bottom: 1px solid var(--border); font-size: 13px; }
.props div:last-child { border-bottom: 0; }
.props dt { flex: 0 0 74px; color: var(--text-3); font-size: 12px; }
.props dd { flex: 1; margin: 0; min-width: 0; overflow-wrap: anywhere; display: flex; align-items: center; gap: 6px; flex-wrap: wrap; }
.bad-text { color: var(--bad); }
.block { padding-top: 20px; }
h3 { margin: 0 0 10px; font-size: 12.5px; font-weight: 600; color: var(--text-2); display: inline-flex; align-items: center; gap: 6px; }
h3 svg { width: 14px; height: 14px; color: var(--accent); }
.ka-head { display: flex; align-items: center; justify-content: space-between; margin-bottom: 4px; }
.ka-head h3 { margin: 0; font-size: 14.5px; color: var(--text); }
.ka-card { display: flex; flex-direction: column; gap: 12px; padding: 15px; border-radius: var(--radius); background: var(--surface-2); border: 1px solid var(--border); }
.ka-grid { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 10px; }
.ka-field { display: flex; flex-direction: column; gap: 5px; font-size: 12px; color: var(--text-2); }
.ka-span { grid-column: 1 / -1; }
.ka-actions { display: flex; gap: 8px; }
.ka-actions > :first-child { flex: 1; }
.ka-hint { margin: 0; font-size: 12px; }
.ka-meta { display: flex; flex-direction: column; gap: 4px; font-size: 12px; color: var(--text-2); padding-top: 6px; border-top: 1px solid var(--border); }
.ka-msg { color: var(--text-2); line-height: 1.45; word-break: break-word; }
.ka-accounts { display: flex; flex-direction: column; gap: 6px; padding-top: 6px; border-top: 1px solid var(--border); }
.ka-acc-row { display: flex; flex-direction: column; gap: 2px; font-size: 12.5px; }
.ka-acc-main { display: flex; align-items: center; justify-content: space-between; gap: 8px; }
.ka-acc-name { font-weight: 500; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.ka-acc-sub { font-size: 11.5px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.menu { display: flex; flex-direction: column; gap: 4px; }
.menu button { display: flex; align-items: center; justify-content: space-between; height: 40px; padding: 0 12px; border: 0; border-radius: var(--radius-sm); background: var(--surface-2); font-size: 13.5px; font-weight: 500; text-align: left; cursor: pointer; }
.menu button:hover:not(:disabled) { background: var(--surface-hover); }
.menu button:disabled { opacity: 0.4; cursor: default; }
.menu svg { width: 15px; height: 15px; color: var(--text-3); }
.menu .danger { color: var(--bad); }
.menu .danger:hover:not(:disabled) { background: var(--bad-soft); }
.none { margin: 0; padding: 24px 0; text-align: center; font-size: 13px; }

@media (max-width: 960px) {
  .ws-grid { grid-template-columns: 1fr; }
  .ws-side { position: static; }
}
@media (max-width: 600px) {
  .ws-tabs { display: grid; grid-template-columns: repeat(4, minmax(0, 1fr)); padding: 4px 4px 0; gap: 0; }
  .ws-tabs button { padding: 10px 2px; font-size: 12px; gap: 3px; }
  .ws-body { padding: 14px; }
  .ws-switcher { min-width: 0; flex: 1; }
  .policy-grid, .ka-grid { grid-template-columns: 1fr; }
  .line-row { flex-direction: column; align-items: stretch; }
}
</style>
