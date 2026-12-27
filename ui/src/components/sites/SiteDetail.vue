<script setup lang="ts">
import { computed, onBeforeUnmount, reactive, ref, watch } from 'vue'
import { Copy, Pencil, Zap, ChevronRight, HeartPulse, Play, Square } from '@lucide/vue'
import UiDrawer from '@/components/ui/UiDrawer.vue'
import UiButton from '@/components/ui/UiButton.vue'
import UiProgress from '@/components/ui/UiProgress.vue'
import UiSwitch from '@/components/ui/UiSwitch.vue'
import { keepAliveApi, type EdgeNode, type Site, type SiteKeepAliveStatus } from '@/api'
import { errorMessage, toast } from '@/stores/toast'
import { formatBytes } from '@/utils/format'
import { INGRESS_LABEL, UA_LABEL, normalizedIngressMode } from './siteLogic'

const props = defineProps<{ open: boolean; site: Site | null; address: string; edgeNodes?: EdgeNode[]; latency?: { busy?: boolean; ok?: boolean; ms?: number; error?: string } }>()
const emit = defineEmits<{ close: []; edit: []; toggle: []; remove: []; test: []; copy: [] }>()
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
    stopKaPoll()
    if (open && sid) {
      loadKeepAlive(true)
    } else {
      ka.value = null
    }
  },
  { immediate: true },
)
onBeforeUnmount(() => {
  kaReqGen++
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
</script>

<template>
  <UiDrawer :open="open" :width="460" @close="emit('close')">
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
                <span class="faint" v-if="!acc.password_configured">未填密码</span>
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
.title { display: flex; align-items: center; gap: 12px; min-width: 0; }
.title h2 { margin: 0; font-size: 16px; font-weight: 600; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.state { display: inline-flex; align-items: center; gap: 6px; font-size: 12.5px; color: var(--text-2); white-space: nowrap; }
.primary { display: flex; gap: 8px; margin-bottom: 24px; }
.primary > :first-child { flex: 1; }
.usage { display: flex; flex-direction: column; gap: 6px; padding: 16px 18px; border-radius: var(--radius); background: var(--surface-2); border: 1px solid var(--border); margin-bottom: 14px; }
.big { font-size: 28px; font-weight: 700; letter-spacing: -0.03em; line-height: 1.15; }
.usage .faint { font-size: 12.5px; margin-bottom: 4px; }
.props { margin: 0; padding: 6px 0 12px; border-bottom: 1px solid var(--border); }
.props div { display: flex; gap: 16px; padding: 9px 0; font-size: 13.5px; }
.props dt { flex: 0 0 84px; color: var(--text-3); font-size: 12.5px; }
.props dd { flex: 1; margin: 0; min-width: 0; overflow-wrap: anywhere; display: flex; align-items: center; gap: 6px; flex-wrap: wrap; }
.bad-text { color: var(--bad); }
.block { padding-top: 20px; }
h3 { margin: 0 0 10px; font-size: 12.5px; font-weight: 600; color: var(--text-2); display: inline-flex; align-items: center; gap: 6px; }
h3 svg { width: 14px; height: 14px; color: var(--accent); }
.ka-head { display: flex; align-items: center; justify-content: space-between; margin-bottom: 10px; }
.ka-head h3 { margin: 0; }
.ka-card { display: flex; flex-direction: column; gap: 12px; padding: 14px; border-radius: var(--radius); background: var(--surface-2); border: 1px solid var(--border); }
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
.menu button { display: flex; align-items: center; justify-content: space-between; height: 40px; padding: 0 12px; border: 0; border-radius: var(--radius-sm); background: var(--surface-2); font-size: 13.5px; font-weight: 500; text-align: left; cursor: pointer; transition: background var(--dur) var(--ease); }
.menu button:hover:not(:disabled) { background: var(--surface-hover); }
.menu button:disabled { opacity: 0.4; cursor: default; }
.menu svg { width: 15px; height: 15px; color: var(--text-3); }
.menu .danger { color: var(--bad); }
.menu .danger:hover:not(:disabled) { background: var(--bad-soft); }
</style>
