import { requireJwtSecret } from './auth.ts'
import { decryptSecret, encryptSecret, randomHex, sha256Hex, timingSafeEqualString } from './crypto.ts'
import { edgeNodeOnlineWindowSec, pushEdgeCtrl } from './edges.ts'
import { appVersion, formatBytes, formatRate, isIsoOnline, jsonErr, jsonOK, normalizeTargetUrl, readJsonBody, requestOrigin } from './http.ts'
import { buildSiteKeepAliveStatus, dispatchKeepAliveToEdge } from './keepalive.ts'
import { buildShareLoginCard } from './shares.ts'
import type { EdgeNodeRow, Env, ShareUserRow, SiteRow, WorkerRequest } from './types.ts'

interface TgButton {
  text: string
  callback_data?: string
  url?: string
}

interface TgSettingsRow {
  report_enabled: number
  bot_enabled: number
  bot_token_ciphertext: string
  chat_id: string
  admin_ids_json: string
  public_url: string
  schedule_time: string
  frequency: string
  weekday: number
}

const TG_COMMANDS = [
  { command: 'start', description: '打开云渡 CF 主控面板' },
  { command: 'menu', description: '返回主菜单' },
  { command: 'live', description: '实时观影与踢人' },
  { command: 'nodes', description: '从机节点中心与升级' },
  { command: 'share', description: '分享账号管理' },
  { command: 'redeem', description: '兑换码快捷生成' },
  { command: 'keepalive', description: '从机源站保活' },
  { command: 'sites', description: '站点列表' },
  { command: 'report', description: '立即查看日报' },
  { command: 'help', description: '命令帮助' },
  { command: 'id', description: '查看我的 Telegram ID' },
]

export async function effectiveTelegramWebhookSecret(env: Env): Promise<string> {
  const explicit = (env.TG_WEBHOOK_SECRET || '').trim()
  if (explicit) return explicit
  const derived = await sha256Hex(`yundu-tg-webhook:${requireJwtSecret(env)}`)
  return derived.slice(0, 48)
}

async function tgApi(token: string, method: string, payload: Record<string, unknown>): Promise<boolean> {
  if (!token) return false
  const resp = await fetch(`https://api.telegram.org/bot${encodeURIComponent(token)}/${method}`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(payload),
  })
  return resp.ok
}

async function sendOrEdit(
  token: string,
  chatId: number,
  messageId: number | undefined,
  text: string,
  keyboard: TgButton[][],
): Promise<void> {
  const payload: Record<string, unknown> = {
    chat_id: chatId,
    text: text.slice(0, 4000),
    disable_web_page_preview: true,
    reply_markup: { inline_keyboard: keyboard },
  }
  if (messageId && messageId > 0) {
    const ok = await tgApi(token, 'editMessageText', { ...payload, message_id: messageId })
    if (ok) return
  }
  await tgApi(token, 'sendMessage', payload)
}

async function loadTgSettings(env: Env): Promise<TgSettingsRow> {
  const row = await env.DB.prepare('SELECT * FROM telegram_settings WHERE id=1').first<TgSettingsRow>()
  return (
    row || {
      report_enabled: 0,
      bot_enabled: 0,
      bot_token_ciphertext: '',
      chat_id: '',
      admin_ids_json: '[]',
      public_url: '',
      schedule_time: '20:00',
      frequency: 'daily',
      weekday: 1,
    }
  )
}

export async function notifyTelegramFailure(env: Env, siteId: number, siteName: string, message: string): Promise<void> {
  const cfg = await loadTgSettings(env)
  if (!cfg.bot_token_ciphertext || (cfg.bot_enabled === 0 && cfg.report_enabled === 0)) return
  const token = await decryptSecret(cfg.bot_token_ciphertext, env.JWT_SECRET).catch(() => '')
  if (!token) return

  const text = `⚠️ 云渡 CF 主控保活失败\n\n站点：${siteName}\n详情：${message}`
  const keyboard: TgButton[][] = [
    [
      { text: '🔄 立即重试', callback_data: `ka:run:${siteId}` },
      { text: '💓 查看保活', callback_data: `ka:site:${siteId}` },
    ],
  ]
  const admins = (JSON.parse(cfg.admin_ids_json || '[]') as number[]).filter(n => n > 0)
  const sent = new Set<string>()
  if (cfg.bot_enabled === 1) {
    for (const adminId of admins) {
      sent.add(String(adminId))
      await tgApi(token, 'sendMessage', {
        chat_id: adminId,
        text,
        disable_web_page_preview: true,
        reply_markup: { inline_keyboard: keyboard },
      }).catch(() => {})
    }
  }
  if (cfg.chat_id && !sent.has(cfg.chat_id)) {
    await tgApi(token, 'sendMessage', { chat_id: cfg.chat_id, text, disable_web_page_preview: true }).catch(() => {})
  }
}

// GET/POST /api/telegram-report — saves config & auto-registers Telegram Webhook (0 polling!)
export async function handleTelegramSettings(req: WorkerRequest, env: Env): Promise<Response> {
  const cur = await loadTgSettings(env)
  const origin = requestOrigin(req, env)
  if (req.method === 'GET') {
    const adminIds = JSON.parse(cur.admin_ids_json || '[]') as number[]
    return jsonOK({
      enabled: cur.report_enabled === 1,
      bot_token_configured: Boolean(cur.bot_token_ciphertext),
      secret_stable: Boolean(env.JWT_SECRET && env.JWT_SECRET.length >= 16),
      chat_id: cur.chat_id,
      schedule_time: cur.schedule_time,
      frequency: cur.frequency,
      weekday: cur.weekday,
      bot: {
        enabled: cur.bot_enabled === 1,
        admin_ids: adminIds,
        public_url: cur.public_url || origin,
        status: cur.bot_enabled === 1 && cur.bot_token_ciphertext ? 'online' : 'disabled',
        status_message: cur.bot_enabled === 1 ? 'Webhook 模式已就绪（零轮询消耗）' : '未启用',
      },
    })
  }
  if (req.method !== 'POST') return jsonErr(405, 'method not allowed')

  const body = await readJsonBody<{
    action?: string
    bot_token?: string
    chat_id?: string
    enabled?: boolean
    frequency?: string
    weekday?: number
    schedule_time?: string
    bot?: { enabled?: boolean; admin_ids?: number[]; public_url?: string }
  }>(req)

  let token = (body.bot_token || '').trim()
  let tokenCipher = cur.bot_token_ciphertext
  if (token) {
    tokenCipher = await encryptSecret(token, env.JWT_SECRET)
  } else if (cur.bot_token_ciphertext) {
    token = await decryptSecret(cur.bot_token_ciphertext, env.JWT_SECRET).catch(() => '')
  }

  if (body.action === 'test') {
    const targetChat = (body.chat_id || cur.chat_id || '').trim()
    if (!token || !targetChat) return jsonErr(400, '请先填写 Bot Token 和 Chat ID')
    const ok = await tgApi(token, 'sendMessage', { chat_id: targetChat, text: await buildDailyReportText(env) })
    if (!ok) return jsonErr(502, '发送测试日报失败，请检查 Token 与 Chat ID')
    return jsonOK({ sent: true })
  }

  const reportEnabled = body.enabled ? 1 : 0
  const botEnabled = body.bot?.enabled ? 1 : 0
  const adminIds = Array.isArray(body.bot?.admin_ids) ? body.bot!.admin_ids.map(Number).filter(n => n > 0) : JSON.parse(cur.admin_ids_json || '[]')
  let publicUrl = (body.bot?.public_url || cur.public_url || origin).replace(/\/+$/, '')
  if (publicUrl) {
    try {
      publicUrl = normalizeTargetUrl(publicUrl)
    } catch (err) {
      return jsonErr(400, err instanceof Error ? err.message : 'Telegram 回调公网地址无效')
    }
  }

  await env.DB.prepare(
    `UPDATE telegram_settings SET report_enabled=?, bot_enabled=?, bot_token_ciphertext=?, chat_id=?, admin_ids_json=?, public_url=?, schedule_time=?, frequency=?, weekday=?, updated_at=CURRENT_TIMESTAMP WHERE id=1`,
  )
    .bind(
      reportEnabled,
      botEnabled,
      tokenCipher,
      (body.chat_id ?? cur.chat_id).trim(),
      JSON.stringify(adminIds),
      publicUrl,
      body.schedule_time || cur.schedule_time || '20:00',
      body.frequency || cur.frequency || 'daily',
      Number.isInteger(body.weekday) ? body.weekday : cur.weekday,
    )
    .run()

  // Auto-sync Webhook & command menu when bot is enabled!
  if (botEnabled === 1 && token && publicUrl) {
    const webhookSecret = await effectiveTelegramWebhookSecret(env)
    const webhookPayload: Record<string, unknown> = {
      url: `${publicUrl}/api/telegram/webhook`,
      allowed_updates: ['message', 'callback_query'],
      secret_token: webhookSecret,
    }
    await tgApi(token, 'setWebhook', webhookPayload).catch(() => {})
    await tgApi(token, 'setMyCommands', { commands: TG_COMMANDS }).catch(() => {})
  }
  return jsonOK({ saved: true })
}

async function buildDailyReportText(env: Env): Promise<string> {
  const sites = await env.DB.prepare('SELECT COUNT(*) AS total, SUM(enabled) AS enabled, SUM(traffic_used) AS traffic FROM sites').first<{
    total: number
    enabled: number
    traffic: number
  }>()
  const edges = await env.DB.prepare('SELECT last_seen_at, active_streams, current_bps FROM edge_nodes').all<{
    last_seen_at: string
    active_streams: number
    current_bps: number
  }>()
  const maxAge = edgeNodeOnlineWindowSec(env)
  let online = 0
  let streams = 0
  let bps = 0
  for (const e of edges.results) {
    if (isIsoOnline(e.last_seen_at, maxAge)) {
      online++
      streams += e.active_streams
      bps += e.current_bps
    }
  }
  return `📊 云渡 CF 主控日报（${appVersion(env)}）\n\n🌐 站点：${Number(sites?.enabled || 0)}/${Number(sites?.total || 0)} 启用\n🛰 从机：${online}/${edges.results.length} 在线（${streams} 路播放${bps > 0 ? ` · ${formatRate(bps)}` : ''}）\n📈 累计流量：${formatBytes(Number(sites?.traffic || 0))}`
}

// POST /api/telegram/webhook — Zero-polling interactive bot control center!
export async function handleTelegramWebhook(req: WorkerRequest, env: Env): Promise<Response> {
  if (req.method !== 'POST') return jsonErr(405, 'method not allowed')
  const expectedSecret = await effectiveTelegramWebhookSecret(env)
  const provided = (req.headers.get('X-Telegram-Bot-Api-Secret-Token') || '').trim()
  if (!provided || !timingSafeEqualString(provided, expectedSecret)) {
    return jsonErr(403, 'invalid webhook secret')
  }

  const cfg = await loadTgSettings(env)
  if (cfg.bot_enabled !== 1 || !cfg.bot_token_ciphertext) return jsonOK({ ok: true })
  const token = await decryptSecret(cfg.bot_token_ciphertext, env.JWT_SECRET).catch(() => '')
  if (!token) return jsonOK({ ok: true })
  const admins = new Set((JSON.parse(cfg.admin_ids_json || '[]') as number[]).map(Number))

  const update = await readJsonBody<{
    message?: { message_id: number; from: { id: number; is_bot?: boolean }; chat: { id: number; type: string }; text?: string }
    callback_query?: { id: string; from: { id: number; is_bot?: boolean }; data?: string; message?: { message_id: number; chat: { id: number; type: string } } }
  }>(req)

  const origin = cfg.public_url || requestOrigin(req, env)

  if (update.callback_query) {
    const cb = update.callback_query
    if (cb.from.is_bot || !cb.message || cb.message.chat.type !== 'private' || !admins.has(cb.from.id)) {
      return jsonOK({ ok: true })
    }
    await tgApi(token, 'answerCallbackQuery', { callback_query_id: cb.id }).catch(() => {})
    await dispatchTelegramAction(env, token, origin, cb.from.id, cb.message.message_id, cb.data || 'home')
    return jsonOK({ ok: true })
  }

  if (update.message) {
    const msg = update.message
    if (msg.from.is_bot || msg.chat.type !== 'private' || !admins.has(msg.from.id)) {
      return jsonOK({ ok: true })
    }
    const cmd = (msg.text || '').trim().split(/\s+/)[0].split('@')[0].toLowerCase()
    const actionMap: Record<string, string> = {
      '/start': 'home',
      '/menu': 'home',
      '/live': 'live',
      '/nodes': 'nd:list',
      '/share': 'sh:list',
      '/redeem': 'rd:list',
      '/keepalive': 'ka:list',
      '/sites': 'sites',
      '/report': 'report',
      '/help': 'help',
      '/id': 'id',
    }
    await dispatchTelegramAction(env, token, origin, msg.from.id, undefined, actionMap[cmd] || 'home')
  }
  return jsonOK({ ok: true })
}

async function dispatchTelegramAction(
  env: Env,
  token: string,
  origin: string,
  chatId: number,
  msgId: number | undefined,
  data: string,
): Promise<void> {
  const parts = data.split(':')

  if (data === 'id') {
    await sendOrEdit(token, chatId, msgId, `你的 Telegram ID：${chatId}`, [[{ text: '🏠 主菜单', callback_data: 'home' }]])
    return
  }
  if (data === 'help') {
    await sendOrEdit(
      token,
      chatId,
      msgId,
      '📖 云渡 CF 主控命令手册（Webhook 零轮询模式）\n\n• /start — 实时仪表盘\n• /live — 实时观影与踢设备\n• /nodes — 从机节点状态与一键升级\n• /share — 分享账号续期/加流量/发卡片\n• /redeem — 秒生成续期/开号兑换码\n• /keepalive — 从机本地真实拉流保活\n• /sites — 站点列表\n• /report — 立即查看日报',
      [[{ text: '🏠 主菜单', callback_data: 'home' }]],
    )
    return
  }
  if (data === 'report') {
    await sendOrEdit(token, chatId, msgId, await buildDailyReportText(env), [
      [{ text: '🔄 刷新', callback_data: 'report' }, { text: '🏠 主菜单', callback_data: 'home' }],
    ])
    return
  }

  // Home live dashboard
  if (data === 'home') {
    const sites = await env.DB.prepare('SELECT COUNT(*) AS total, SUM(enabled) AS enabled, SUM(traffic_used) AS traffic FROM sites').first<{
      total: number
      enabled: number
      traffic: number
    }>()
    const edges = await env.DB.prepare('SELECT last_seen_at, active_streams, current_bps FROM edge_nodes').all<{
      last_seen_at: string
      active_streams: number
      current_bps: number
    }>()
    const ka = await env.DB.prepare('SELECT SUM(enabled) AS en, SUM(running) AS run FROM site_keepalive_settings').first<{
      en: number
      run: number
    }>()
    const maxAge = edgeNodeOnlineWindowSec(env)
    let online = 0
    let streams = 0
    let bps = 0
    for (const e of edges.results) {
      if (isIsoOnline(e.last_seen_at, maxAge)) {
        online++
        streams += e.active_streams
        bps += e.current_bps
      }
    }
    const text = `☁️ 云渡 CF 主控面板 · ${appVersion(env)}\n\n🎬 实时播放：${streams} 路${bps > 0 ? `（${formatRate(bps)}）` : ''}\n🛰 从机状态：${online}/${edges.results.length} 台在线（强制同源单 IP）\n🌐 站点：${Number(sites?.enabled || 0)}/${Number(sites?.total || 0)} 启用 · 累计 ${formatBytes(Number(sites?.traffic || 0))}\n💓 从机保活：${Number(ka?.en || 0)} 个已开启${Number(ka?.run || 0) > 0 ? ` · ${ka?.run} 运行中` : ''}`
    const keys: TgButton[][] = [
      [{ text: '🎬 实时观影', callback_data: 'live' }, { text: '🛰 节点中心', callback_data: 'nd:list' }],
      [{ text: '👥 分享账号', callback_data: 'sh:list' }, { text: '🎟 兑换码', callback_data: 'rd:list' }],
      [{ text: '💓 源站保活', callback_data: 'ka:list' }, { text: '🌐 站点列表', callback_data: 'sites' }],
      [{ text: '📊 立即日报', callback_data: 'report' }, { text: '🔄 刷新面板', callback_data: 'home' }],
    ]
    if (origin) keys.push([{ text: '🌐 打开 Web 面板', url: origin }])
    await sendOrEdit(token, chatId, msgId, text, keys)
    return
  }

  // /live
  if (data === 'live') {
    const sess = await env.DB.prepare(
      `SELECT s.token_hash, s.share_user_id, u.username, COALESCE(t.name,'') AS site_name, COALESCE(e.name,'') AS node_name, s.device_name, s.playing
       FROM share_user_sessions s JOIN share_users u ON u.id=s.share_user_id LEFT JOIN sites t ON t.id=s.site_id LEFT JOIN edge_nodes e ON e.id=s.egress_node_id
       ORDER BY s.playing DESC, s.last_seen_at DESC LIMIT 8`,
    ).all<Record<string, unknown>>()
    if (sess.results.length === 0) {
      await sendOrEdit(token, chatId, msgId, '🎬 实时观影\n\n当前暂无在线分享会话。', [
        [{ text: '🔄 刷新', callback_data: 'live' }, { text: '🏠 主菜单', callback_data: 'home' }],
      ])
      return
    }
    const lines = ['🎬 实时观影监控\n']
    const keys: TgButton[][] = []
    for (const s of sess.results) {
      lines.push(`${Number(s.playing) === 1 ? '▶️' : '💤'} ${s.username} · ${s.device_name || 'Player'}（${s.site_name} / ${s.node_name || '从机'}）`)
      keys.push([{ text: `🔌 踢出 ${s.username}`, callback_data: `lv:kick:${String(s.token_hash).slice(0, 16)}` }])
    }
    keys.push([{ text: '🔄 刷新', callback_data: 'live' }, { text: '🏠 主菜单', callback_data: 'home' }])
    await sendOrEdit(token, chatId, msgId, lines.join('\n'), keys)
    return
  }
  if (parts[0] === 'lv' && parts[1] === 'kick' && parts[2]) {
    const row = await env.DB.prepare('SELECT token_hash, egress_node_id FROM share_user_sessions WHERE token_hash LIKE ? LIMIT 1')
      .bind(`${parts[2]}%`)
      .first<{ token_hash: string; egress_node_id: number }>()
    if (row) {
      await env.DB.prepare('DELETE FROM share_user_sessions WHERE token_hash=?').bind(row.token_hash).run()
      if (row.egress_node_id > 0) await pushEdgeCtrl(env, row.egress_node_id, 'revoke_session', { rv: row.token_hash })
    }
    await dispatchTelegramAction(env, token, origin, chatId, msgId, 'live')
    return
  }

  // /nodes
  if (parts[0] === 'nd') {
    if (parts[1] === 'up' && parts[2]) {
      const id = Number(parts[2])
      const res = await pushEdgeCtrl(env, id, 'upgrade', { up: { version: appVersion(env), request_id: randomHex(8) } })
      await sendOrEdit(token, chatId, msgId, res.ok ? `🚀 已推送升级指令到从机 #${id}（目标 ${appVersion(env)}）。` : `❌ 推送升级失败：${res.error}`, [
        [{ text: '⬅️ 返回节点中心', callback_data: 'nd:list' }, { text: '🏠 主菜单', callback_data: 'home' }],
      ])
      return
    }
    const nodes = await env.DB.prepare('SELECT * FROM edge_nodes ORDER BY sort_order ASC, id ASC').all<EdgeNodeRow>()
    const maxAge = edgeNodeOnlineWindowSec(env)
    const lines = ['🛰 从机节点中心（CF 主控直推）\n']
    const keys: TgButton[][] = []
    for (const n of nodes.results) {
      const online = isIsoOnline(n.last_seen_at, maxAge)
      const icon = n.enabled === 0 ? '⏸' : online ? '🟢' : '🔴'
      lines.push(`${icon} ${n.name} · ${n.active_streams}路${n.current_bps > 0 ? ` · ${formatRate(n.current_bps)}` : ''} · ${formatBytes(n.traffic_used)} · ${n.agent_version || '未知'}`)
      if (online) {
        keys.push([{ text: `⬆️ 升级 ${n.name}`, callback_data: `nd:up:${n.id}` }])
      }
    }
    keys.push([{ text: '🔄 刷新', callback_data: 'nd:list' }, { text: '🏠 主菜单', callback_data: 'home' }])
    await sendOrEdit(token, chatId, msgId, lines.join('\n'), keys)
    return
  }

  // /share
  if (parts[0] === 'sh') {
    if (parts[1] === 'ren' && parts[2] && parts[3]) {
      const uid = Number(parts[2])
      const days = Number(parts[3])
      const u = await env.DB.prepare('SELECT * FROM share_users WHERE id=?').bind(uid).first<ShareUserRow>()
      if (u && days > 0) {
        let base = Date.now()
        if (u.expires_at) {
          const cur = Date.parse(u.expires_at)
          if (!Number.isNaN(cur) && cur > base) base = cur
        }
        const next = new Date(base + days * 86400_000).toISOString().slice(0, 10)
        await env.DB.prepare('UPDATE share_users SET expires_at=? WHERE id=?').bind(next, uid).run()
        await sendOrEdit(token, chatId, msgId, `✅ 已为 ${u.username} 续期 ${days} 天，新到期日：${next}`, [
          [{ text: '⬅️ 分享列表', callback_data: 'sh:list' }, { text: '🏠 主菜单', callback_data: 'home' }],
        ])
        return
      }
    }
    if (parts[1] === 'card' && parts[2]) {
      const u = await env.DB.prepare('SELECT * FROM share_users WHERE id=?').bind(Number(parts[2])).first<ShareUserRow>()
      if (u) {
        await sendOrEdit(token, chatId, msgId, await buildShareLoginCard(env, u, origin), [
          [{ text: '⬅️ 分享列表', callback_data: 'sh:list' }, { text: '🏠 主菜单', callback_data: 'home' }],
        ])
        return
      }
    }
    const users = await env.DB.prepare('SELECT * FROM share_users ORDER BY id ASC LIMIT 8').all<ShareUserRow>()
    const lines = ['👥 分享账号管理\n']
    const keys: TgButton[][] = []
    for (const u of users.results) {
      lines.push(`${u.enabled === 1 ? '🟢' : '⏸'} ${u.username} · ${formatBytes(u.traffic_used)} · ${u.expires_at || '永久'}`)
      keys.push([
        { text: `📋 ${u.username}卡片`, callback_data: `sh:card:${u.id}` },
        { text: '+30天', callback_data: `sh:ren:${u.id}:30` },
      ])
    }
    keys.push([{ text: '🔄 刷新', callback_data: 'sh:list' }, { text: '🏠 主菜单', callback_data: 'home' }])
    await sendOrEdit(token, chatId, msgId, lines.join('\n'), keys)
    return
  }

  // /redeem
  if (parts[0] === 'rd') {
    if (parts[1] === 'mk' && parts[2]) {
      const kind = parts[2] === 'register' ? 'register' : 'renew'
      const days = Number(parts[3] || 30)
      const gb = Number(parts[4] || 100)
      const code = `YD-${randomHex(2).toUpperCase()}-${randomHex(2).toUpperCase()}-${randomHex(2).toUpperCase()}`
      await env.DB.prepare(
        `INSERT INTO share_redeem_codes(code, kind, days, traffic_quota, sites_json, note, status) VALUES(?, ?, ?, ?, '[]', 'TG Webhook', 'unused')`,
      )
        .bind(code, kind, days, gb * 1073741824)
        .run()
      await sendOrEdit(
        token,
        chatId,
        msgId,
        `🎟 已生成${kind === 'register' ? '开号' : '续期'}兑换码：\n\n卡密：${code}\n权益：${days > 0 ? `${days} 天` : '永久'} · ${gb > 0 ? `${gb} GB` : '不限流量'}\n入口：${origin}/#/${kind === 'register' ? 'register' : 'me'}`,
        [[{ text: '🎟 返回兑换码', callback_data: 'rd:list' }, { text: '🏠 主菜单', callback_data: 'home' }]],
      )
      return
    }
    const unused = await env.DB.prepare(`SELECT code, kind, days, traffic_quota FROM share_redeem_codes WHERE status='unused' ORDER BY id DESC LIMIT 6`).all<Record<string, unknown>>()
    const lines = ['🎟 兑换码中心\n']
    for (const c of unused.results) {
      lines.push(`• ${c.code}（${c.kind === 'register' ? '开号' : '续期'} · ${c.days}天）`)
    }
    await sendOrEdit(token, chatId, msgId, lines.join('\n'), [
      [{ text: '⚡ 续期 30天/100G', callback_data: 'rd:mk:renew:30:100' }, { text: '🆕 开号 30天/100G', callback_data: 'rd:mk:register:30:100' }],
      [{ text: '🔄 刷新', callback_data: 'rd:list' }, { text: '🏠 主菜单', callback_data: 'home' }],
    ])
    return
  }

  // /keepalive
  if (parts[0] === 'ka') {
    if (parts[1] === 'run' && parts[2]) {
      const site = await env.DB.prepare('SELECT * FROM sites WHERE id=?').bind(Number(parts[2])).first<SiteRow>()
      if (!site) return
      const res = await dispatchKeepAliveToEdge(env, site, origin)
      await sendOrEdit(
        token,
        chatId,
        msgId,
        res.ok ? `▶️ 已下发 ${site.name} 的本地拉流保活任务到绑定从机。` : `❌ 下发保活失败：${res.error}`,
        [[{ text: '💓 返回保活总览', callback_data: 'ka:list' }, { text: '🏠 主菜单', callback_data: 'home' }]],
      )
      return
    }
    if (parts[1] === 'site' && parts[2]) {
      const site = await env.DB.prepare('SELECT * FROM sites WHERE id=?').bind(Number(parts[2])).first<SiteRow>()
      if (site) {
        const st = await buildSiteKeepAliveStatus(env, site)
        const text = `💓 ${st.site_name} · 从机保活\n\n状态：${st.running ? '⏳ 运行中' : st.last_status || '未执行'}\n计划：${st.enabled ? `每 ${st.interval_days} 天` : '未开启'} · ${st.mode === 'login' ? '轻量登录' : `拉流 ${st.play_minutes} 分钟`}\n可用账号：${st.eligible_accounts} 个\n详情：${st.last_message || '—'}`
        await sendOrEdit(token, chatId, msgId, text, [
          [{ text: '▶️ 立即保活', callback_data: `ka:run:${site.id}` }, { text: '⬅️ 保活总览', callback_data: 'ka:list' }],
          [{ text: '🏠 主菜单', callback_data: 'home' }],
        ])
        return
      }
    }
    const sites = await env.DB.prepare('SELECT * FROM sites ORDER BY sort_order ASC, id ASC').all<SiteRow>()
    const lines = ['💓 源站固定周期保活（从机本地拉流）\n']
    const keys: TgButton[][] = []
    for (const s of sites.results) {
      const st = await buildSiteKeepAliveStatus(env, s)
      const icon = st.running ? '⏳' : !st.enabled ? '⏸' : st.last_status === 'failed' ? '❌' : '✅'
      lines.push(`${icon} ${s.name}（每${st.interval_days}天 · ${st.mode === 'login' ? '登录' : `拉流${st.play_minutes}分`}）`)
      keys.push([{ text: `${icon} ${s.name}`, callback_data: `ka:site:${s.id}` }])
    }
    keys.push([{ text: '🔄 刷新', callback_data: 'ka:list' }, { text: '🏠 主菜单', callback_data: 'home' }])
    await sendOrEdit(token, chatId, msgId, lines.join('\n'), keys)
    return
  }

  // /sites
  const sites = await env.DB.prepare('SELECT * FROM sites ORDER BY sort_order ASC, id ASC').all<SiteRow>()
  const lines = ['🌐 站点列表（全部强制同源单 IP 从机出口）\n']
  for (const s of sites.results) {
    lines.push(`${s.enabled === 1 ? '▶' : '⏸'} ${s.name}（${s.path_prefix || s.public_host} · ${formatBytes(s.traffic_used)}）`)
  }
  await sendOrEdit(token, chatId, msgId, lines.join('\n'), [
    [{ text: '💓 源站保活', callback_data: 'ka:list' }, { text: '🏠 主菜单', callback_data: 'home' }],
  ])
}
