<script setup lang="ts">
import { computed, onMounted, reactive, ref } from 'vue'
import { useRouter } from 'vue-router'
import { Copy, Eye, EyeOff, KeyRound, RefreshCw, ShieldCheck, ShieldOff } from '@lucide/vue'
import UiBadge from '@/components/ui/UiBadge.vue'
import UiButton from '@/components/ui/UiButton.vue'
import UiDialog from '@/components/ui/UiDialog.vue'
import UiField from '@/components/ui/UiField.vue'
import UiSwitch from '@/components/ui/UiSwitch.vue'
import PageHeader from '@/components/ui/PageHeader.vue'
import {
  api,
  securityApi,
  shareApi,
  type AdminAuditLog,
  type AdminSecuritySettings,
  type AdminTOTPSetupResponse,
  type AdminTOTPStatus,
  type ShareUser,
} from '@/api'
import { logout, session } from '@/stores/session'
import { errorMessage, toast } from '@/stores/toast'
import { copyText } from '@/utils/format'

const router = useRouter()
const created = ref('')
const form = reactive({ username: '', current: '', next: '', confirm: '' })
const saving = ref(false)
const error = ref('')

const adminWatch = ref<ShareUser | null>(null)
const loadingWatch = ref(true)
const creatingWatch = ref(false)
const revealWatchPass = ref(false)

async function loadAdminWatch() {
  loadingWatch.value = true
  try {
    const res = await shareApi.adminOwner()
    adminWatch.value = res.configured ? res.user : null
  } catch {
    adminWatch.value = null
  } finally {
    loadingWatch.value = false
  }
}

onMounted(async () => {
  try {
    const account = await api.get<{ username: string; created_at?: string }>('/api/account')
    form.username = account.username
    created.value = account.created_at || ''
  } catch {
    form.username = session.username
  }
  loadAdminWatch()
  loadTOTPStatus()
  loadSecuritySettings()
  loadAuditLogs()
})

// ---------------------------------------------------------------------------
// Two-Factor Authentication (TOTP)
const totpStatus = ref<AdminTOTPStatus>({ enabled: false, enabled_at: '', recovery_codes_remaining: 0 })
const loadingTOTP = ref(true)
const securityUnsupported = computed(() => session.mode === 'cf-master' || totpUnsupported.value)
const totpUnsupported = ref(false)
const secSettingsLoaded = ref(false)

const setupDialogOpen = ref(false)
const setupStep = ref<'password' | 'verify' | 'codes'>('password')
const setupPassword = ref('')
const setupData = ref<AdminTOTPSetupResponse | null>(null)
const setupCode = ref('')
const setupBusy = ref(false)
const setupError = ref('')
const freshRecoveryCodes = ref<string[]>([])

const regenDialogOpen = ref(false)
const regenPassword = ref('')
const regenCode = ref('')
const regenBusy = ref(false)
const regenError = ref('')

const disableDialogOpen = ref(false)
const disablePassword = ref('')
const disableCode = ref('')
const disableUseRecovery = ref(false)
const disableBusy = ref(false)
const disableError = ref('')

async function loadTOTPStatus() {
  if (session.mode === 'cf-master') {
    totpUnsupported.value = true
    loadingTOTP.value = false
    return
  }
  loadingTOTP.value = true
  try {
    totpStatus.value = await securityApi.totpStatus()
    totpUnsupported.value = false
  } catch (err: any) {
    if (err?.status === 404) totpUnsupported.value = true
  } finally {
    loadingTOTP.value = false
  }
}

function openSetupDialog() {
  setupStep.value = 'password'
  setupPassword.value = ''
  setupData.value = null
  setupCode.value = ''
  setupError.value = ''
  freshRecoveryCodes.value = []
  setupDialogOpen.value = true
}

function closeSetupDialog() {
  setupDialogOpen.value = false
  setupPassword.value = ''
  setupCode.value = ''
  setupData.value = null
  setupError.value = ''
  freshRecoveryCodes.value = []
}

function closeRegenDialog() {
  regenDialogOpen.value = false
  regenPassword.value = ''
  regenCode.value = ''
  regenError.value = ''
}

function closeDisableDialog() {
  disableDialogOpen.value = false
  disablePassword.value = ''
  disableCode.value = ''
  disableUseRecovery.value = false
  disableError.value = ''
}

async function submitSetupPassword() {
  setupError.value = ''
  if (!setupPassword.value) return (setupError.value = '请输入当前管理员密码')
  setupBusy.value = true
  try {
    setupData.value = await securityApi.totpSetup(setupPassword.value)
    setupPassword.value = ''
    setupCode.value = ''
    setupStep.value = 'verify'
  } catch (err) {
    setupError.value = errorMessage(err, '生成绑定二维码失败')
  } finally {
    setupBusy.value = false
  }
}

async function submitSetupVerify() {
  setupError.value = ''
  const code = setupCode.value.trim()
  if (!/^\d{6}$/.test(code.replace(/[\s-]/g, ''))) {
    return (setupError.value = '请输入 6 位数字动态验证码')
  }
  setupBusy.value = true
  try {
    const res = await securityApi.totpEnable(code)
    freshRecoveryCodes.value = res.recovery_codes || []
    setupStep.value = 'codes'
    toast.success('两步验证已开启')
    await Promise.all([loadTOTPStatus(), loadAuditLogs()])
  } catch (err) {
    setupError.value = errorMessage(err, '验证失败，请确认设备时间准确')
  } finally {
    setupBusy.value = false
  }
}

function openRegenDialog() {
  regenPassword.value = ''
  regenCode.value = ''
  regenError.value = ''
  regenDialogOpen.value = true
}

async function submitRegenCodes() {
  regenError.value = ''
  if (!regenPassword.value) return (regenError.value = '请输入当前管理员密码')
  if (!/^\d{6}$/.test(regenCode.value.trim().replace(/[\s-]/g, ''))) {
    return (regenError.value = '请输入 6 位数字动态验证码')
  }
  regenBusy.value = true
  try {
    const res = await securityApi.totpRegenerateRecovery(regenPassword.value, regenCode.value.trim())
    regenDialogOpen.value = false
    freshRecoveryCodes.value = res.recovery_codes || []
    setupStep.value = 'codes'
    setupDialogOpen.value = true
    toast.success('已重新生成 8 个恢复码')
    await Promise.all([loadTOTPStatus(), loadAuditLogs()])
  } catch (err) {
    regenError.value = errorMessage(err, '重新生成恢复码失败')
  } finally {
    regenBusy.value = false
  }
}

function openDisableDialog() {
  disablePassword.value = ''
  disableCode.value = ''
  disableUseRecovery.value = false
  disableError.value = ''
  disableDialogOpen.value = true
}

async function submitDisableTOTP() {
  disableError.value = ''
  if (!disablePassword.value) return (disableError.value = '请输入当前管理员密码')
  if (!disableCode.value.trim()) {
    return (disableError.value = disableUseRecovery.value ? '请输入一次性恢复码' : '请输入 6 位动态验证码')
  }
  disableBusy.value = true
  try {
    await securityApi.totpDisable(
      disablePassword.value,
      disableUseRecovery.value ? { recovery_code: disableCode.value.trim() } : { code: disableCode.value.trim() },
    )
    disableDialogOpen.value = false
    toast.success('两步验证已关闭')
    await Promise.all([loadTOTPStatus(), loadAuditLogs()])
  } catch (err) {
    disableError.value = errorMessage(err, '关闭两步验证失败')
  } finally {
    disableBusy.value = false
  }
}

async function copyAllRecoveryCodes() {
  if (!freshRecoveryCodes.value.length) return
  if (await copyText(freshRecoveryCodes.value.join('\n'))) toast.success('已复制全部恢复码，请妥善保管')
}

async function copySecret(text: string, label: string) {
  if (text && (await copyText(text))) toast.success(`已复制${label}`)
}

// ---------------------------------------------------------------------------
// Security Notification Settings (Telegram)
const secSettings = reactive<AdminSecuritySettings>({
  tg_notify_login: true,
  tg_notify_login_failed: true,
  tg_notify_sensitive: true,
  telegram_configured: false,
})
const savingSecSettings = ref(false)

async function loadSecuritySettings() {
  if (session.mode === 'cf-master') {
    secSettingsLoaded.value = false
    return
  }
  try {
    const res = await securityApi.settings()
    Object.assign(secSettings, res)
    secSettingsLoaded.value = true
  } catch (err: any) {
    if (err?.status === 404) totpUnsupported.value = true
    secSettingsLoaded.value = false
  }
}

function updateSecSetting(key: 'tg_notify_login' | 'tg_notify_login_failed' | 'tg_notify_sensitive', value: boolean) {
  secSettings[key] = value
  void saveSecuritySettings()
}

async function saveSecuritySettings() {
  savingSecSettings.value = true
  try {
    const saved = await securityApi.saveSettings({
      tg_notify_login: secSettings.tg_notify_login,
      tg_notify_login_failed: secSettings.tg_notify_login_failed,
      tg_notify_sensitive: secSettings.tg_notify_sensitive,
    })
    Object.assign(secSettings, saved)
    toast.success('安全通知设置已保存')
  } catch (err) {
    toast.error(errorMessage(err, '保存失败'))
    await loadSecuritySettings()
  } finally {
    savingSecSettings.value = false
  }
}

// ---------------------------------------------------------------------------
// Admin Security Audit Logs
const AUDIT_CATEGORIES = [
  { key: 'all', label: '全部' },
  { key: 'auth', label: '登录认证' },
  { key: 'security', label: '安全设置' },
  { key: 'backup', label: '备份恢复' },
  { key: 'site', label: '站点变更' },
  { key: 'share', label: '分享账号' },
  { key: 'edge', label: '边缘节点' },
  { key: 'system', label: '系统配置' },
]

const ACTION_LABELS: Record<string, string> = {
  admin_login: '管理员登录成功',
  admin_login_failed: '管理员登录失败',
  admin_logout: '管理员退出登录',
  admin_account_updated: '修改管理员账户/密码',
  admin_totp_enabled: '开启两步验证 (2FA)',
  admin_totp_disabled: '关闭两步验证 (2FA)',
  admin_totp_recovery_regenerated: '重置 2FA 恢复码',
  security_settings_updated: '更新安全告警设置',
  backup_exported: '导出数据备份',
  backup_restored: '恢复数据备份',
  site_created: '新建站点',
  site_deleted: '删除站点',
  share_user_created: '新建分享账号',
  share_user_deleted: '删除分享账号',
  edge_node_created: '新建边缘节点',
  edge_node_deleted: '删除边缘节点',
  telegram_settings_updated: '更新 Telegram 配置',
}

const auditCategory = ref('all')
const auditItems = ref<AdminAuditLog[]>([])
const auditTotal = ref(0)
const auditOffset = ref(0)
const auditLimit = 15
const auditLoading = ref(false)
const auditHasPrev = computed(() => auditOffset.value > 0)
const auditHasNext = computed(() => auditOffset.value + auditItems.value.length < auditTotal.value)

async function loadAuditLogs(resetPage = false) {
  if (resetPage) auditOffset.value = 0
  auditLoading.value = true
  try {
    const res = await securityApi.auditLogs({
      category: auditCategory.value,
      limit: auditLimit,
      offset: auditOffset.value,
    })
    auditItems.value = res.items || []
    auditTotal.value = res.total || 0
  } catch {
    // ignore transient error
  } finally {
    auditLoading.value = false
  }
}

function selectAuditCategory(cat: string) {
  auditCategory.value = cat
  void loadAuditLogs(true)
}

function pageAudit(delta: number) {
  const next = Math.max(0, auditOffset.value + delta * auditLimit)
  if (next === auditOffset.value) return
  auditOffset.value = next
  void loadAuditLogs(false)
}

function formatAuditTime(ms: number) {
  if (!ms) return '—'
  const d = new Date(ms)
  const pad = (n: number) => String(n).padStart(2, '0')
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`
}

function statusTone(status: string): 'good' | 'bad' | 'warn' | 'neutral' {
  if (status === 'success') return 'good'
  if (status === 'failed') return 'bad'
  if (status === 'warning') return 'warn'
  return 'neutral'
}

function statusText(status: string): string {
  if (status === 'success') return '成功'
  if (status === 'failed') return '失败'
  if (status === 'warning') return '告警'
  return status || '记录'
}

const bytes = (v: string) => new TextEncoder().encode(v).length
const TRANSLATE: Record<string, string> = {
  'current password is incorrect': '当前密码不正确',
  'username must be 1-64 characters': '用户名需要 1–64 个字符',
  'password must contain at least 6 characters and at most 72 bytes': '新密码至少 6 个字符，且不超过 72 字节',
  'no account changes requested': '用户名和密码都没有修改',
}

async function save() {
  error.value = ''
  const username = form.username.trim()
  if (!username) return (error.value = '请填写用户名')
  if (!form.current) return (error.value = '请输入当前密码')
  if (form.next && ([...form.next].length < 6 || bytes(form.next) > 72)) return (error.value = '新密码至少 6 个字符，且不超过 72 字节')
  if (form.next !== form.confirm) return (error.value = '两次输入的新密码不一致')
  saving.value = true
  try {
    const result = await api.put<{ username: string }>('/api/account', { username, current_password: form.current, new_password: form.next })
    session.username = result.username || username
    Object.assign(form, { current: '', next: '', confirm: '' })
    toast.success('已保存')
  } catch (err) {
    const message = errorMessage(err, '保存失败')
    error.value = TRANSLATE[message] || message
  } finally {
    saving.value = false
  }
}

async function createAdminWatch() {
  creatingWatch.value = true
  try {
    const res = await shareApi.createAdminOwner()
    adminWatch.value = res.user
    toast.success('管理员自用观影账号已创建')
  } catch (err) {
    toast.error(errorMessage(err, '创建失败'))
  } finally {
    creatingWatch.value = false
  }
}

async function copyWatchPassword() {
  if (adminWatch.value?.password && (await copyText(adminWatch.value.password))) toast.success('独立观影密码已复制')
}

async function copyWatchInfo() {
  if (!adminWatch.value) return
  try {
    const { text } = await shareApi.text(adminWatch.value.id)
    if (await copyText(text)) toast.success('观影登录信息已复制')
  } catch (err) {
    toast.error(errorMessage(err, '复制失败'))
  }
}

function manageAdminWatch() {
  if (!adminWatch.value) return
  void router.push({ path: '/share', query: { user: String(adminWatch.value.id) } })
}
</script>

<template>
  <div class="page">
    <PageHeader title="账户" :description="created ? `管理员 · 创建于 ${created.slice(0, 10)}` : '管理员'" />
    <form class="form" @submit.prevent="save">
      <UiField label="用户名" for="ac-user"><input id="ac-user" v-model="form.username" class="input" maxlength="64" autocomplete="username" /></UiField>
      <UiField label="当前密码" for="ac-cur" help="修改任何内容都需要先验证当前密码。"><input id="ac-cur" v-model="form.current" class="input" type="password" autocomplete="current-password" /></UiField>
      <div class="grid">
        <UiField label="新密码" for="ac-new" help="不修改请留空。"><input id="ac-new" v-model="form.next" class="input" type="password" autocomplete="new-password" /></UiField>
        <UiField label="确认新密码" for="ac-confirm"><input id="ac-confirm" v-model="form.confirm" class="input" type="password" autocomplete="new-password" /></UiField>
      </div>
      <p v-if="error" class="err" role="alert">{{ error }}</p>
      <div class="actions">
        <UiButton type="submit" variant="primary" :loading="saving">保存</UiButton>
      </div>
    </form>

    <section class="watch-card">
      <div class="watch-head">
        <div>
          <strong>管理员自用观影账号</strong>
          <p class="faint">使用独立观影密码登录 Emby 播放器与 /me，与后台密码隔离；修改后台密码不会踢掉已登录播放器。</p>
        </div>
        <span v-if="adminWatch?.all_sites" class="pill">全站点自动跟随</span>
      </div>
      <template v-if="loadingWatch">
        <p class="faint">读取中…</p>
      </template>
      <template v-else-if="adminWatch">
        <dl class="watch-props">
          <div><dt>观影用户名</dt><dd class="mono">{{ adminWatch.username }}</dd></div>
          <div>
            <dt>独立观影密码</dt>
            <dd class="secret">
              <span class="mono">{{ revealWatchPass ? adminWatch.password || '无法读取' : '••••••••••••' }}</span>
              <button type="button" :aria-label="revealWatchPass ? '隐藏密码' : '显示密码'" @click="revealWatchPass = !revealWatchPass">
                <EyeOff v-if="revealWatchPass" /><Eye v-else />
              </button>
              <button v-if="adminWatch.password" type="button" aria-label="复制独立观影密码" @click="copyWatchPassword"><Copy /></button>
            </dd>
          </div>
          <div v-if="adminWatch.route_url || adminWatch.route_prefix">
            <dt>个人专属入口</dt>
            <dd class="mono">{{ adminWatch.route_url || adminWatch.route_prefix }}</dd>
          </div>
        </dl>
        <div class="watch-actions">
          <UiButton variant="secondary" size="sm" @click="copyWatchInfo"><Copy />复制观影信息</UiButton>
          <UiButton variant="ghost" size="sm" @click="manageAdminWatch">在分享账号中管理</UiButton>
        </div>
      </template>
      <template v-else>
        <div class="watch-empty">
          <p class="faint">尚未设置管理员自用账号。可一键创建，或前往「分享账号」将你已建好的自用账号设为管理员自用。</p>
          <UiButton variant="primary" size="sm" :loading="creatingWatch" @click="createAdminWatch">一键创建管理员观影账号</UiButton>
        </div>
      </template>
    </section>

    <section v-if="securityUnsupported" class="sec-card">
      <div class="sec-head">
        <div>
          <strong>安全增强（2FA 与审计日志）</strong>
          <p class="faint">当前为 Cloudflare Workers 主控模式，管理员两步验证（TOTP 2FA）、安全告警与管理审计日志仅 Go 主控支持。</p>
        </div>
        <UiBadge tone="neutral">仅 Go 主控</UiBadge>
      </div>
    </section>

    <template v-else>
    <section class="sec-card">
      <div class="sec-head">
        <div>
          <strong>两步验证（TOTP 2FA）</strong>
          <p class="faint">使用 Google Authenticator、Apple 密码、1Password 等验证器保护管理员后台登录。</p>
        </div>
        <UiBadge v-if="!loadingTOTP" :tone="totpStatus.enabled ? 'good' : 'neutral'" dot>
          {{ totpStatus.enabled ? '已开启' : '未开启' }}
        </UiBadge>
      </div>
      <template v-if="totpStatus.enabled">
        <div class="totp-meta">
          <span v-if="totpStatus.enabled_at" class="faint">开启于 {{ totpStatus.enabled_at.slice(0, 10) }}</span>
          <UiBadge :tone="totpStatus.recovery_codes_remaining <= 2 ? 'warn' : 'neutral'">
            剩余恢复码 {{ totpStatus.recovery_codes_remaining }} 个
          </UiBadge>
        </div>
        <div class="watch-actions">
          <UiButton variant="secondary" size="sm" @click="openRegenDialog"><KeyRound />重新生成恢复码</UiButton>
          <UiButton variant="danger" size="sm" @click="openDisableDialog"><ShieldOff />关闭两步验证</UiButton>
        </div>
      </template>
      <template v-else>
        <div class="watch-actions">
          <UiButton variant="primary" size="sm" @click="openSetupDialog"><ShieldCheck />开启两步验证</UiButton>
        </div>
      </template>
    </section>

    <section class="sec-card">
      <div class="sec-head">
        <div>
          <strong>安全告警通知（Telegram）</strong>
          <p class="faint">管理员登录、连续失败及敏感操作时通过已配置的 Telegram 机器人实时推送提醒。</p>
        </div>
        <UiBadge :tone="secSettings.telegram_configured ? 'good' : 'warn'" dot>
          {{ secSettings.telegram_configured ? 'TG 已连接' : '未配置 TG' }}
        </UiBadge>
      </div>
      <div class="switch-list">
        <UiSwitch
          :model-value="secSettings.tg_notify_login"
          label="管理员登录成功提醒"
          description="每次成功登录后台时发送 IP、归属地与时间。"
          :disabled="savingSecSettings || !secSettingsLoaded"
          @update:model-value="v => updateSecSetting('tg_notify_login', v)"
        />
        <UiSwitch
          :model-value="secSettings.tg_notify_login_failed"
          label="登录失败告警（同 IP 60 秒合并防刷）"
          description="密码或验证码错误时发送提醒，触发锁定时立即推送。"
          :disabled="savingSecSettings || !secSettingsLoaded"
          @update:model-value="v => updateSecSetting('tg_notify_login_failed', v)"
        />
        <UiSwitch
          :model-value="secSettings.tg_notify_sensitive"
          label="敏感操作实时通知"
          description="改密、开关 2FA、导出/恢复备份、删除站点/用户/节点及改 TG 配置时推送。"
          :disabled="savingSecSettings || !secSettingsLoaded"
          @update:model-value="v => updateSecSetting('tg_notify_sensitive', v)"
        />
      </div>
      <p v-if="!secSettings.telegram_configured" class="faint tip-line">
        请先在 <router-link to="/settings?section=telegram" class="inline-link">设置 → Telegram 机器人</router-link> 中完成配置并启用推送。
      </p>
    </section>

    <section class="sec-card">
      <div class="sec-head">
        <div>
          <strong>管理安全审计日志</strong>
          <p class="faint">保留最近 2000 条后台认证与关键变更记录（共 {{ auditTotal }} 条）。</p>
        </div>
        <UiButton variant="ghost" size="sm" :loading="auditLoading" @click="loadAuditLogs(false)"><RefreshCw />刷新</UiButton>
      </div>
      <div class="cat-pills" role="tablist" aria-label="审计日志分类">
        <button
          v-for="cat in AUDIT_CATEGORIES"
          :key="cat.key"
          type="button"
          role="tab"
          :aria-selected="auditCategory === cat.key"
          :class="{ on: auditCategory === cat.key }"
          @click="selectAuditCategory(cat.key)"
        >
          {{ cat.label }}
        </button>
      </div>
      <div v-if="auditLoading && !auditItems.length" class="faint audit-empty">读取审计日志中…</div>
      <div v-else-if="!auditItems.length" class="faint audit-empty">暂无匹配的审计记录</div>
      <div v-else class="audit-list">
        <div v-for="item in auditItems" :key="item.id" class="audit-row">
          <div class="audit-main">
            <div class="audit-title">
              <strong>{{ ACTION_LABELS[item.action] || item.action }}</strong>
              <UiBadge :tone="statusTone(item.status)">{{ statusText(item.status) }}</UiBadge>
            </div>
            <p class="audit-detail">
              <span v-if="item.actor" class="mono">{{ item.actor }}</span>
              <span v-if="item.target"> · {{ item.target }}</span>
              <span v-if="item.detail"> · {{ item.detail }}</span>
            </p>
          </div>
          <div class="audit-meta">
            <span class="mono">{{ item.client_ip || '—' }}<template v-if="item.client_region"> · {{ item.client_region }}</template></span>
            <span class="faint">{{ formatAuditTime(item.created_at_ms) }}</span>
          </div>
        </div>
      </div>
      <div v-if="auditTotal > auditLimit" class="audit-pager">
        <span class="faint">第 {{ auditOffset + 1 }}–{{ Math.min(auditOffset + auditItems.length, auditTotal) }} / {{ auditTotal }} 条</span>
        <div class="pager-btns">
          <UiButton size="sm" variant="secondary" :disabled="!auditHasPrev || auditLoading" @click="pageAudit(-1)">上一页</UiButton>
          <UiButton size="sm" variant="secondary" :disabled="!auditHasNext || auditLoading" @click="pageAudit(1)">下一页</UiButton>
        </div>
      </div>
    </section>
    </template>

    <section class="danger">
      <div><strong>退出登录</strong><p class="faint">只退出当前设备，其他设备不受影响。</p></div>
      <UiButton @click="logout">退出</UiButton>
    </section>

    <UiDialog :open="setupDialogOpen" :title="setupStep === 'codes' ? '请保存一次性恢复码' : '开启两步验证 (2FA)'" :width="460" :dismissible="setupStep !== 'codes'" @close="closeSetupDialog">
      <form v-if="setupStep === 'password'" class="dlg-form" @submit.prevent="submitSetupPassword">
        <p class="faint dlg-lead">为保护账户安全，生成绑定二维码前请先验证当前管理员密码。</p>
        <UiField label="当前管理员密码" for="totp-setup-pw">
          <input id="totp-setup-pw" v-model="setupPassword" class="input" type="password" autocomplete="current-password" autofocus />
        </UiField>
        <p v-if="setupError" class="err" role="alert">{{ setupError }}</p>
        <div class="dlg-actions">
          <UiButton type="button" variant="secondary" @click="closeSetupDialog">取消</UiButton>
          <UiButton type="submit" variant="primary" :loading="setupBusy">下一步</UiButton>
        </div>
      </form>

      <form v-else-if="setupStep === 'verify' && setupData" class="dlg-form" @submit.prevent="submitSetupVerify">
        <p class="faint dlg-lead">打开身份验证器 App 扫描下方二维码，然后输入生成的 6 位动态验证码完成绑定。</p>
        <div class="qr-wrap">
          <img :src="setupData.qr_svg_data_uri" alt="2FA 二维码" class="qr-img" />
        </div>
        <div class="secret-box">
          <span class="faint">手动密钥</span>
          <code class="mono">{{ setupData.secret }}</code>
          <button type="button" class="mini-btn" aria-label="复制密钥" @click="copySecret(setupData.secret, '绑定密钥')"><Copy /></button>
        </div>
        <UiField label="6 位动态验证码" for="totp-setup-code">
          <input
            id="totp-setup-code"
            v-model="setupCode"
            class="input mono totp-input"
            inputmode="numeric"
            autocomplete="one-time-code"
            maxlength="8"
            placeholder="000000"
            autofocus
          />
        </UiField>
        <p v-if="setupError" class="err" role="alert">{{ setupError }}</p>
        <div class="dlg-actions">
          <UiButton type="button" variant="secondary" @click="closeSetupDialog">取消</UiButton>
          <UiButton type="submit" variant="primary" :loading="setupBusy">确认开启</UiButton>
        </div>
      </form>

      <div v-else-if="setupStep === 'codes'" class="dlg-form">
        <p class="dlg-warn">恢复码仅显示这一次！请复制并妥善保存在密码管理器中，丢失手机时可用于登录或关闭两步验证。</p>
        <div class="codes-grid">
          <code v-for="code in freshRecoveryCodes" :key="code" class="mono code-pill">{{ code }}</code>
        </div>
        <div class="dlg-actions">
          <UiButton type="button" variant="secondary" @click="copyAllRecoveryCodes"><Copy />一键复制全部</UiButton>
          <UiButton type="button" variant="primary" @click="closeSetupDialog">我已保存</UiButton>
        </div>
      </div>
    </UiDialog>

    <UiDialog :open="regenDialogOpen" title="重新生成一次性恢复码" :width="420" @close="closeRegenDialog">
      <form class="dlg-form" @submit.prevent="submitRegenCodes">
        <p class="faint dlg-lead">生成新的 8 个恢复码后，旧恢复码将立即全部作废。</p>
        <UiField label="当前管理员密码" for="totp-regen-pw">
          <input id="totp-regen-pw" v-model="regenPassword" class="input" type="password" autocomplete="current-password" autofocus />
        </UiField>
        <UiField label="6 位动态验证码" for="totp-regen-code">
          <input id="totp-regen-code" v-model="regenCode" class="input mono totp-input" inputmode="numeric" maxlength="8" placeholder="000000" />
        </UiField>
        <p v-if="regenError" class="err" role="alert">{{ regenError }}</p>
        <div class="dlg-actions">
          <UiButton type="button" variant="secondary" @click="closeRegenDialog">取消</UiButton>
          <UiButton type="submit" variant="primary" :loading="regenBusy">重新生成</UiButton>
        </div>
      </form>
    </UiDialog>

    <UiDialog :open="disableDialogOpen" title="关闭两步验证" :width="420" @close="closeDisableDialog">
      <form class="dlg-form" @submit.prevent="submitDisableTOTP">
        <p class="faint dlg-lead">关闭后后台登录将只验证用户名与密码，建议仅在更换设备时临时关闭。</p>
        <UiField label="当前管理员密码" for="totp-dis-pw">
          <input id="totp-dis-pw" v-model="disablePassword" class="input" type="password" autocomplete="current-password" autofocus />
        </UiField>
        <UiField :label="disableUseRecovery ? '一次性恢复码' : '6 位动态验证码'" for="totp-dis-code">
          <input
            id="totp-dis-code"
            v-model="disableCode"
            class="input mono totp-input"
            :inputmode="disableUseRecovery ? 'text' : 'numeric'"
            :maxlength="disableUseRecovery ? 12 : 8"
            :placeholder="disableUseRecovery ? 'XXXX-XXXX' : '000000'"
          />
        </UiField>
        <button type="button" class="link-btn" @click="disableUseRecovery = !disableUseRecovery; disableCode = ''">
          {{ disableUseRecovery ? '改用动态验证码' : '改用一次性恢复码' }}
        </button>
        <p v-if="disableError" class="err" role="alert">{{ disableError }}</p>
        <div class="dlg-actions">
          <UiButton type="button" variant="secondary" @click="closeDisableDialog">取消</UiButton>
          <UiButton type="submit" variant="danger" :loading="disableBusy">确认关闭</UiButton>
        </div>
      </form>
    </UiDialog>
  </div>
</template>

<style scoped>
.page { max-width: 780px; }
.form { display: flex; flex-direction: column; gap: 18px; padding: 24px 26px; border-radius: var(--radius-lg); background: var(--surface); border: 1px solid var(--border); box-shadow: var(--shadow-card); }
.grid { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 14px; }
.actions { display: flex; justify-content: flex-end; }
.err { margin: 0; color: var(--bad); font-size: 13px; }
.watch-card { margin-top: 16px; padding: 20px 22px; border-radius: var(--radius-lg); background: var(--surface); border: 1px solid var(--border); box-shadow: var(--shadow-card); display: flex; flex-direction: column; gap: 14px; }
.watch-head { display: flex; align-items: flex-start; justify-content: space-between; gap: 12px; }
.watch-head strong { font-weight: 600; font-size: 14.5px; }
.watch-head p { margin: 4px 0 0; font-size: 12.5px; }
.pill { display: inline-flex; align-items: center; padding: 2px 9px; border-radius: 999px; background: var(--accent-soft); color: var(--accent); font-size: 11.5px; font-weight: 600; white-space: nowrap; }
.watch-props { margin: 0; display: flex; flex-direction: column; gap: 8px; padding: 10px 12px; border-radius: var(--radius); background: var(--surface-2); border: 1px solid var(--border); }
.watch-props div { display: flex; align-items: center; gap: 12px; font-size: 13px; }
.watch-props dt { flex: 0 0 88px; color: var(--text-3); font-size: 12px; }
.watch-props dd { flex: 1; margin: 0; min-width: 0; overflow-wrap: anywhere; }
.secret { display: flex; align-items: center; gap: 6px; }
.secret button { display: inline-grid; place-items: center; width: 26px; height: 26px; padding: 0; border: 0; border-radius: 6px; background: transparent; color: var(--text-2); cursor: pointer; }
.secret button:hover { background: var(--surface); color: var(--text); }
.secret button svg { width: 14px; height: 14px; }
.watch-actions { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
.watch-empty { display: flex; align-items: center; justify-content: space-between; gap: 12px; flex-wrap: wrap; }
.watch-empty p { margin: 0; font-size: 12.5px; flex: 1; min-width: 200px; }
.danger { display: flex; align-items: center; justify-content: space-between; gap: 16px; margin-top: 16px; padding: 18px 22px; border-radius: var(--radius-lg); background: var(--surface); border: 1px solid var(--border); box-shadow: var(--shadow-card); }
.danger strong { font-weight: 600; }
.danger p { margin: 3px 0 0; font-size: 13px; }
.sec-card { margin-top: 16px; padding: 20px 22px; border-radius: var(--radius-lg); background: var(--surface); border: 1px solid var(--border); box-shadow: var(--shadow-card); display: flex; flex-direction: column; gap: 14px; }
.sec-head { display: flex; align-items: flex-start; justify-content: space-between; gap: 12px; }
.sec-head strong { font-weight: 600; font-size: 14.5px; }
.sec-head p { margin: 4px 0 0; font-size: 12.5px; }
.totp-meta { display: flex; align-items: center; gap: 10px; flex-wrap: wrap; font-size: 12.5px; }
.switch-list { display: flex; flex-direction: column; gap: 14px; }
.tip-line { margin: 0; font-size: 12.5px; }
.inline-link { color: var(--accent); text-decoration: none; font-weight: 500; }
.inline-link:hover { text-decoration: underline; }
.cat-pills { display: flex; gap: 6px; flex-wrap: wrap; }
.cat-pills button { height: 28px; padding: 0 11px; border: 1px solid var(--border); border-radius: 999px; background: var(--surface-2); color: var(--text-2); font-size: 12px; cursor: pointer; transition: all var(--dur) var(--ease); }
.cat-pills button.on { background: var(--accent-soft); border-color: var(--accent-border); color: var(--accent); font-weight: 600; }
.audit-empty { padding: 18px 0; text-align: center; font-size: 13px; }
.audit-list { display: flex; flex-direction: column; border: 1px solid var(--border); border-radius: var(--radius); overflow: hidden; }
.audit-row { display: flex; align-items: flex-start; justify-content: space-between; gap: 14px; padding: 11px 14px; border-bottom: 1px solid var(--border); font-size: 13px; }
.audit-row:last-child { border-bottom: 0; }
.audit-main { min-width: 0; flex: 1; display: flex; flex-direction: column; gap: 3px; }
.audit-title { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
.audit-title strong { font-weight: 600; font-size: 13px; }
.audit-detail { margin: 0; font-size: 12px; color: var(--text-2); overflow-wrap: anywhere; }
.audit-meta { display: flex; flex-direction: column; align-items: flex-end; gap: 2px; font-size: 11.5px; white-space: nowrap; }
.audit-pager { display: flex; align-items: center; justify-content: space-between; gap: 10px; font-size: 12.5px; }
.pager-btns { display: flex; gap: 8px; }
.dlg-form { display: flex; flex-direction: column; gap: 14px; }
.dlg-lead { margin: 0; font-size: 13px; }
.dlg-warn { margin: 0; padding: 10px 12px; border-radius: var(--radius-sm); background: var(--warn-soft); color: var(--warn); font-size: 12.5px; font-weight: 500; }
.dlg-actions { display: flex; justify-content: flex-end; gap: 10px; margin-top: 4px; }
.qr-wrap { display: grid; place-items: center; padding: 14px; border-radius: var(--radius); background: #ffffff; border: 1px solid var(--border); }
.qr-img { width: 196px; height: 196px; image-rendering: pixelated; }
.secret-box { display: flex; align-items: center; gap: 10px; padding: 8px 12px; border-radius: var(--radius-sm); background: var(--surface-2); border: 1px solid var(--border); font-size: 12.5px; }
.secret-box code { flex: 1; min-width: 0; overflow-wrap: anywhere; font-weight: 600; }
.mini-btn { display: inline-grid; place-items: center; width: 28px; height: 28px; border: 0; border-radius: 6px; background: transparent; color: var(--text-2); cursor: pointer; }
.mini-btn:hover { background: var(--surface); color: var(--text); }
.mini-btn svg { width: 14px; height: 14px; }
.codes-grid { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 8px; }
.code-pill { padding: 8px 10px; border-radius: var(--radius-sm); background: var(--surface-2); border: 1px solid var(--border); text-align: center; font-size: 13.5px; font-weight: 600; letter-spacing: 0.06em; }
.totp-input { text-align: center; font-size: 17px; letter-spacing: 0.14em; }
.link-btn { align-self: flex-start; border: 0; padding: 0; background: transparent; color: var(--text-2); font-size: 12.5px; cursor: pointer; }
.link-btn:hover { color: var(--accent); }
@media (max-width: 600px) {
  .audit-row { flex-direction: column; }
  .audit-meta { align-items: flex-start; white-space: normal; }
}
@media (max-width: 520px) { .grid { grid-template-columns: minmax(0, 1fr); } .codes-grid { grid-template-columns: minmax(0, 1fr); } }
</style>
