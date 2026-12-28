<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { useRouter } from 'vue-router'
import { Activity, ChevronDown, ExternalLink, RefreshCw } from '@lucide/vue'
import UiButton from '@/components/ui/UiButton.vue'
import PageHeader from '@/components/ui/PageHeader.vue'
import { sitesApi, type Site } from '@/api'
import { errorMessage, toast } from '@/stores/toast'

type Severity = 'error' | 'warn' | 'ok'

interface DiagUpstreamEntry {
  label: string
  data: any
}

interface SiteDiagState {
  site: Site
  busy: boolean
  error: string
  result: any
  checkedAt: number
}

const router = useRouter()
const sites = ref<Site[]>([])
const loadingSites = ref(true)
const scanningAll = ref(false)
const scanDone = ref(0)
const diagMap = ref<Record<number, SiteDiagState>>({})
const expanded = ref<Record<number, boolean>>({})

let sitesLoadGen = 0
const diagRunGen: Record<number, number> = {}

async function loadSites() {
  const gen = ++sitesLoadGen
  loadingSites.value = true
  try {
    const res = await sitesApi.list()
    if (gen !== sitesLoadGen) return
    sites.value = res
  } catch (error) {
    if (gen === sitesLoadGen) toast.error(errorMessage(error, '读取站点列表失败'))
  } finally {
    if (gen === sitesLoadGen) loadingSites.value = false
  }
}
onMounted(loadSites)

function extractUpstreams(result: any): DiagUpstreamEntry[] {
  const u = result?.upstreams || {}
  const list: DiagUpstreamEntry[] = []
  if (u.primary) list.push({ label: '主回源', data: u.primary })
  else if (result?.health) list.push({ label: '主回源', data: { health: result.health, effective_url: '' } })
  if (u.playback && u.playback.show_health !== false && u.playback.health) list.push({ label: '播放回源', data: u.playback })
  ;(Array.isArray(u.failovers) ? u.failovers : []).forEach((f: any, i: number) => list.push({ label: `备用线路 ${i + 1}`, data: f }))
  return list
}

function classifyDiag(entry: SiteDiagState): { severity: Severity; summary: string; tip: string } {
  if (entry.error) {
    return { severity: 'error', summary: `诊断请求失败：${entry.error}`, tip: '请检查主控与该站点的网络连通性，或进入站点工作台查看配置。' }
  }
  const r = entry.result
  if (!r) return { severity: 'ok', summary: '尚未检测', tip: '' }
  const ups = extractUpstreams(r)
  const primary = ups[0]
  const primaryOnline = primary?.data?.health?.status === 'online'
  const proxyRunning = r.proxy ? !!r.proxy.running : true
  const failedFailovers = ups.slice(1).filter(u => u.data?.health?.status !== 'online')
  const tlsIssues = ups.filter(u => u.data?.tls?.enabled && (!u.data.tls.valid || (u.data.tls.days_left !== undefined && u.data.tls.days_left < 20)))
  const warnings = ups.filter(u => !!u.data?.health?.warning)

  if (!primaryOnline || !proxyRunning) {
    const reason = !primaryOnline
      ? primary?.data?.health?.error || '主回源无法连接'
      : '本地代理未运行'
    const failoverOk = ups.slice(1).some(u => u.data?.health?.status === 'online')
    return {
      severity: 'error',
      summary: `主回源异常：${reason}`,
      tip: failoverOk
        ? '检测到存在可用备用线路，建议前往站点工作台将可用备线一键设为主线路。'
        : '请检查源站地址是否有效、端口是否放行，或在站点工作台更换回源线路。',
    }
  }
  if (failedFailovers.length || tlsIssues.length || warnings.length) {
    const parts: string[] = []
    if (failedFailovers.length) parts.push(`${failedFailovers.length} 条备用线路不可达`)
    if (tlsIssues.length) {
      const minDays = tlsIssues.map(t => t.data?.tls?.days_left).find(d => d !== undefined)
      parts.push(minDays !== undefined ? `TLS 证书剩余 ${minDays} 天` : 'TLS 证书存在异常')
    }
    if (warnings.length) parts.push(warnings[0].data.health.warning)
    return {
      severity: 'warn',
      summary: `主回源正常（${primary?.data?.health?.latency_ms ?? '—'} ms）· ${parts.join(' · ')}`,
      tip: '主线路可正常访问，建议前往站点工作台清理失效备线或核查证书状态。',
    }
  }
  const ms = primary?.data?.health?.latency_ms
  const tlsDays = primary?.data?.tls?.enabled && primary?.data?.tls?.days_left !== undefined ? ` · 证书剩 ${primary.data.tls.days_left} 天` : ''
  return {
    severity: 'ok',
    summary: `全部正常 · 主回源 ${ms !== undefined ? `${ms} ms` : '可连'}${tlsDays}`,
    tip: '',
  }
}

async function runSingle(site: Site) {
  const gen = (diagRunGen[site.id] = (diagRunGen[site.id] || 0) + 1)
  diagMap.value[site.id] = {
    site,
    busy: true,
    error: '',
    result: diagMap.value[site.id]?.result || null,
    checkedAt: Date.now(),
  }
  try {
    const res = await sitesApi.diag(site.id)
    if (diagRunGen[site.id] !== gen) return
    const entry: SiteDiagState = { site, busy: false, error: '', result: res, checkedAt: Date.now() }
    diagMap.value[site.id] = entry
    const sev = classifyDiag(entry).severity
    if (sev === 'error' || sev === 'warn') expanded.value[site.id] = true
  } catch (error) {
    if (diagRunGen[site.id] !== gen) return
    diagMap.value[site.id] = { site, busy: false, error: errorMessage(error, '诊断失败'), result: null, checkedAt: Date.now() }
    expanded.value[site.id] = true
  }
}

async function runAll() {
  if (!sites.value.length || scanningAll.value) return
  scanningAll.value = true
  scanDone.value = 0
  try {
    await Promise.allSettled(
      sites.value.map(async site => {
        await runSingle(site)
        scanDone.value++
      }),
    )
    toast.success(`已完成全部 ${sites.value.length} 个站点巡检`)
  } finally {
    scanningAll.value = false
  }
}

const checkedEntries = computed(() => {
  const rank: Record<Severity, number> = { error: 0, warn: 1, ok: 2 }
  return sites.value
    .map(site => {
      const st = diagMap.value[site.id]
      const info = st && !st.busy ? classifyDiag(st) : null
      return { site, st, info }
    })
    .sort((a, b) => {
      const ra = a.info ? rank[a.info.severity] : 3
      const rb = b.info ? rank[b.info.severity] : 3
      return ra - rb
    })
})

const stats = computed(() => {
  let checked = 0
  let ok = 0
  let warn = 0
  let error = 0
  for (const row of checkedEntries.value) {
    if (!row.info) continue
    checked++
    if (row.info.severity === 'ok') ok++
    else if (row.info.severity === 'warn') warn++
    else error++
  }
  return { total: sites.value.length, checked, ok, warn, error }
})

const healthTone = (h: any) => (h?.status === 'online' ? (h.warning ? 'warn' : 'good') : 'bad')
const healthText = (h: any) => (h?.status === 'online' ? '可连接' : h?.status === 'offline' ? '无法连接' : h?.status || '未知')

function openSiteWorkspace(siteId: number) {
  router.push({ path: '/sites', query: { site: String(siteId) } })
}
</script>

<template>
  <div class="diag-page">
    <PageHeader title="诊断" description="一键并发巡检全部站点的回源线路、备用线、TLS 证书与代理状态，故障与告警自动置顶。">
      <UiButton variant="primary" :loading="scanningAll" :disabled="!sites.length" @click="runAll">
        <Activity />{{ scanningAll ? `正在巡检 (${scanDone}/${sites.length})…` : '一键全站巡检' }}
      </UiButton>
    </PageHeader>

    <dl class="kpi-grid">
      <div class="kpi-card">
        <dt>站点总数</dt>
        <dd class="num">{{ stats.total }}<small v-if="stats.checked">已检 {{ stats.checked }}</small></dd>
      </div>
      <div class="kpi-card">
        <dt><span class="dot good" />全部正常</dt>
        <dd class="num good">{{ stats.ok }}</dd>
      </div>
      <div class="kpi-card">
        <dt><span class="dot warn" />存在告警</dt>
        <dd class="num warn">{{ stats.warn }}</dd>
      </div>
      <div class="kpi-card">
        <dt><span class="dot bad" />回源故障</dt>
        <dd class="num bad">{{ stats.error }}</dd>
      </div>
    </dl>

    <div v-if="loadingSites" class="empty-card"><p class="faint">正在读取站点列表…</p></div>
    <div v-else-if="!sites.length" class="empty-card">
      <h2>还没有站点可诊断</h2>
      <p class="faint">请先在「站点」页面添加至少一个 Emby 源站。</p>
    </div>

    <div v-else class="diag-list">
      <article v-for="{ site, st, info } in checkedEntries" :key="site.id" class="diag-item" :class="info?.severity || 'idle'">
        <div class="diag-head" role="button" tabindex="0" @click="expanded[site.id] = !expanded[site.id]" @keydown.enter="expanded[site.id] = !expanded[site.id]">
          <div class="diag-head-left">
            <span v-if="st?.busy" class="sev-pill muted">检测中…</span>
            <span v-else-if="info?.severity === 'error'" class="sev-pill bad">回源故障</span>
            <span v-else-if="info?.severity === 'warn'" class="sev-pill warn">告警</span>
            <span v-else-if="info?.severity === 'ok'" class="sev-pill good">正常</span>
            <span v-else class="sev-pill muted">未检测</span>

            <div class="diag-title-col">
              <div class="diag-name-row">
                <h3>{{ site.name }}</h3>
                <span v-if="site.main_video_stream_mode === 'direct'" class="mini-tag">302 直连</span>
                <span v-if="!site.enabled" class="mini-tag off">已停用</span>
              </div>
              <p class="faint diag-summary">
                {{ st?.busy ? '正在并发探测主回源、备用线与 TLS 证书…' : info ? info.summary : '点击右侧「单站检测」或顶部「一键全站巡检」开始体检' }}
              </p>
            </div>
          </div>

          <div class="diag-head-acts" @click.stop>
            <UiButton size="sm" variant="secondary" :loading="st?.busy" @click="runSingle(site)">
              <RefreshCw />{{ st ? '重测' : '检测' }}
            </UiButton>
            <button
              v-if="st && !st.busy"
              type="button"
              class="expand-btn"
              :aria-expanded="!!expanded[site.id]"
              @click="expanded[site.id] = !expanded[site.id]"
            >
              <span>{{ expanded[site.id] ? '收起' : '明细' }}</span>
              <ChevronDown :class="{ open: !!expanded[site.id] }" />
            </button>
          </div>
        </div>

        <div v-if="expanded[site.id] && st && !st.busy" class="diag-detail">
          <div v-if="info?.tip" class="tip-bar" :class="info.severity">
            <span><strong>排查建议：</strong>{{ info.tip }}</span>
            <UiButton size="sm" variant="secondary" @click="openSiteWorkspace(site.id)"><ExternalLink />前往站点工作台</UiButton>
          </div>

          <div v-if="st.result" class="detail-grid">
            <section class="detail-box">
              <h4>回源线路</h4>
              <div v-for="u in extractUpstreams(st.result)" :key="u.label" class="up-row">
                <div class="up-top">
                  <span class="dot" :class="healthTone(u.data.health)" />
                  <strong>{{ u.label }}</strong>
                  <span class="faint">{{ healthText(u.data.health) }}</span>
                  <span v-if="u.data.health?.latency_ms !== undefined" class="num up-ms">{{ u.data.health.latency_ms }} ms</span>
                </div>
                <div v-if="u.data.effective_url" class="mono faint up-url">{{ u.data.effective_url }}</div>
                <div v-if="u.data.health?.probe?.http_status" class="faint up-sub num">HTTP {{ u.data.health.probe.http_status }}</div>
                <div v-if="u.data.health?.error" class="bad up-sub">{{ u.data.health.error }}</div>
                <div v-if="u.data.health?.warning" class="warn up-sub">{{ u.data.health.warning }}</div>
                <div v-if="u.data.tls?.enabled" class="up-sub">
                  TLS：
                  <span :class="u.data.tls.valid ? 'good' : 'bad'">{{ u.data.tls.valid ? '有效' : '无效' }}</span>
                  <span v-if="u.data.tls.days_left !== undefined" class="faint"> · 剩 {{ u.data.tls.days_left }} 天</span>
                  <span v-if="u.data.tls.issuer" class="faint"> · {{ u.data.tls.issuer }}</span>
                </div>
              </div>
            </section>

            <section v-if="st.result.proxy" class="detail-box">
              <h4>代理与入口</h4>
              <dl class="kv">
                <div><dt>状态</dt><dd><span class="dot" :class="st.result.proxy.running ? 'good' : 'bad'" />{{ st.result.proxy.running ? '运行中' : '未运行' }}</dd></div>
                <div><dt>入口模式</dt><dd>{{ { port: '独立端口', path: '路径', host: '域名前缀', both: '域名前缀（兼容）', unset: '未配置' }[String(st.result.proxy.ingress_mode)] || st.result.proxy.ingress_mode }}</dd></div>
                <div v-if="st.result.proxy.path_prefix"><dt>路径</dt><dd class="mono">{{ st.result.proxy.path_prefix }}</dd></div>
                <div v-if="st.result.proxy.public_host"><dt>域名</dt><dd class="mono">{{ st.result.proxy.public_host }}</dd></div>
                <div v-if="st.result.proxy.listen_port"><dt>端口</dt><dd class="num">{{ st.result.proxy.listen_port }}</dd></div>
                <div><dt>累计请求</dt><dd class="num">{{ st.result.proxy.total_requests ?? 0 }}</dd></div>
              </dl>
            </section>

            <section v-if="st.result.headers" class="detail-box">
              <h4>客户端身份</h4>
              <dl class="kv">
                <div><dt>模式</dt><dd>{{ st.result.headers.passthrough ? '透传真实客户端身份' : '改写为固定身份' }}</dd></div>
                <div v-if="st.result.headers.current_ua"><dt>UA</dt><dd class="mono small">{{ st.result.headers.current_ua }}</dd></div>
                <div v-if="st.result.headers.client_field"><dt>Client</dt><dd>{{ st.result.headers.client_field }}</dd></div>
                <div v-if="st.result.headers.version_field"><dt>Version</dt><dd>{{ st.result.headers.version_field }}</dd></div>
                <div v-if="st.result.headers.profile_error"><dt>错误</dt><dd class="bad">{{ st.result.headers.profile_error }}</dd></div>
              </dl>
            </section>
          </div>
          <p v-else-if="st.error" class="bad diag-err">{{ st.error }}</p>
        </div>
      </article>
    </div>

    <p class="faint foot-note">说明：诊断仅检测回源连通性、TLS 证书与本地代理状态，不模拟用户账号登录和客户端网络，最终以实际播放为准。</p>
  </div>
</template>

<style scoped>
.diag-page { display: flex; flex-direction: column; gap: 18px; }
.kpi-grid { display: grid; grid-template-columns: repeat(4, minmax(0, 1fr)); gap: 14px; margin: 0; }
.kpi-card { padding: 16px 20px; border-radius: var(--radius-lg); background: var(--surface); border: 1px solid var(--border); box-shadow: var(--shadow-card); display: flex; flex-direction: column; gap: 6px; }
.kpi-card dt { display: inline-flex; align-items: center; gap: 7px; font-size: 12.5px; font-weight: 500; color: var(--text-2); }
.kpi-card dd { margin: 0; font-size: 24px; font-weight: 700; letter-spacing: -0.025em; display: flex; align-items: baseline; gap: 8px; }
.kpi-card dd small { font-size: 12px; font-weight: 500; color: var(--text-3); }
.good { color: var(--good); }
.warn { color: var(--warn); }
.bad { color: var(--bad); }

.diag-list { display: flex; flex-direction: column; gap: 12px; }
.diag-item {
  border-radius: var(--radius-lg);
  background: var(--surface);
  border: 1px solid var(--border);
  box-shadow: var(--shadow-card);
  overflow: hidden;
}
.diag-item.error { border-color: color-mix(in srgb, var(--bad) 42%, var(--border)); }
.diag-item.warn { border-color: color-mix(in srgb, var(--warn) 42%, var(--border)); }

.diag-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 14px;
  padding: 16px 20px;
  cursor: pointer;
}
.diag-head-left { display: flex; align-items: flex-start; gap: 12px; min-width: 0; flex: 1; }
.sev-pill {
  display: inline-flex;
  align-items: center;
  height: 24px;
  padding: 0 10px;
  border-radius: 999px;
  font-size: 11.5px;
  font-weight: 700;
  white-space: nowrap;
  flex: 0 0 auto;
  margin-top: 1px;
}
.sev-pill.good { background: var(--good-soft); color: var(--good); }
.sev-pill.warn { background: var(--warn-soft); color: var(--warn); }
.sev-pill.bad { background: var(--bad-soft); color: var(--bad); }
.sev-pill.muted { background: var(--surface-2); color: var(--text-3); }

.diag-title-col { min-width: 0; flex: 1; }
.diag-name-row { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
.diag-name-row h3 { margin: 0; font-size: 15.5px; font-weight: 700; }
.mini-tag { padding: 1px 7px; border-radius: 999px; background: var(--good-soft); color: var(--good); font-size: 11px; font-weight: 600; }
.mini-tag.off { background: var(--surface-2); color: var(--text-3); }
.diag-summary { margin: 4px 0 0; font-size: 12.5px; }

.diag-head-acts { display: flex; align-items: center; gap: 8px; flex: 0 0 auto; }
.expand-btn {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  height: 30px;
  padding: 0 10px;
  border: 0;
  border-radius: 8px;
  background: transparent;
  color: var(--text-2);
  font-size: 12px;
  font-weight: 600;
  cursor: pointer;
}
.expand-btn:hover { background: var(--surface-2); color: var(--text); }
.expand-btn svg { width: 14px; height: 14px; transition: transform var(--dur) var(--ease); }
.expand-btn svg.open { transform: rotate(180deg); }

.diag-detail { padding: 0 20px 18px; border-top: 1px solid var(--border); display: flex; flex-direction: column; gap: 14px; padding-top: 14px; }
.tip-bar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  flex-wrap: wrap;
  padding: 11px 14px;
  border-radius: var(--radius-sm);
  font-size: 12.5px;
}
.tip-bar.error { background: var(--bad-soft); color: var(--bad); }
.tip-bar.warn { background: var(--warn-soft); color: var(--warn); }

.detail-grid { display: grid; grid-template-columns: repeat(3, minmax(0, 1fr)); gap: 12px; }
.detail-box { padding: 14px 16px; border-radius: var(--radius-sm); background: var(--surface-2); border: 1px solid var(--border); display: flex; flex-direction: column; gap: 10px; min-width: 0; }
.detail-box h4 { margin: 0; font-size: 12.5px; font-weight: 700; color: var(--text-2); }
.up-row { display: flex; flex-direction: column; gap: 3px; padding-bottom: 8px; border-bottom: 1px solid var(--border); font-size: 12.5px; }
.up-row:last-child { padding-bottom: 0; border-bottom: 0; }
.up-top { display: flex; align-items: center; gap: 6px; flex-wrap: wrap; }
.up-ms { margin-left: auto; font-weight: 700; color: var(--good); }
.up-url { font-size: 11.5px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.up-sub { font-size: 12px; overflow-wrap: anywhere; }

.kv { margin: 0; display: flex; flex-direction: column; gap: 6px; font-size: 12.5px; }
.kv div { display: flex; gap: 10px; }
.kv dt { flex: 0 0 64px; color: var(--text-3); }
.kv dd { flex: 1; margin: 0; min-width: 0; overflow-wrap: anywhere; display: flex; align-items: center; gap: 6px; flex-wrap: wrap; }
.small { font-size: 11.5px; }
.diag-err { margin: 0; font-size: 13px; }
.empty-card { padding: 48px 20px; border-radius: var(--radius-lg); background: var(--surface); border: 1px solid var(--border); text-align: center; }
.empty-card h2 { margin: 0 0 8px; font-size: 16px; }
.foot-note { margin: 0; font-size: 12px; }

@media (max-width: 960px) {
  .kpi-grid { grid-template-columns: repeat(2, minmax(0, 1fr)); }
  .detail-grid { grid-template-columns: 1fr; }
}
@media (max-width: 600px) {
  .diag-head { flex-direction: column; align-items: stretch; }
  .diag-head-acts { justify-content: flex-end; }
}
</style>
