import { getShareClaims, requireJwtSecret, SHARE_COOKIE_NAME } from './auth.ts'
import { decryptSecret, encryptSecret, hashPassword, randomHex, signJwt, verifyPassword } from './crypto.ts'
import { pushEdgeCtrl } from './edges.ts'
import { buildCookie, formatBytes, jsonErr, jsonOK, normalizePathPrefix, readJsonBody, requestOrigin } from './http.ts'
import type { Env, ShareUserRow, SiteRow, WorkerRequest } from './types.ts'

const REDEEM_ALPHABET = 'ABCDEFGHJKLMNPQRSTUVWXYZ23456789'

function generateRedeemCode(): string {
  const bytes = new Uint8Array(12)
  crypto.getRandomValues(bytes)
  let raw = ''
  for (let i = 0; i < 12; i++) raw += REDEEM_ALPHABET[bytes[i] % REDEEM_ALPHABET.length]
  return `YD-${raw.slice(0, 4)}-${raw.slice(4, 8)}-${raw.slice(8, 12)}`
}

export function shareUserStatus(u: ShareUserRow): 'active' | 'disabled' | 'expired' | 'quota' {
  if (u.enabled === 0) return 'disabled'
  if (u.expires_at) {
    const exp = Date.parse(u.expires_at.length === 10 ? `${u.expires_at}T23:59:59Z` : u.expires_at)
    if (!Number.isNaN(exp) && Date.now() > exp) return 'expired'
  }
  if (u.traffic_quota > 0 && u.traffic_used >= u.traffic_quota) return 'quota'
  return 'active'
}

export async function buildShareUserView(env: Env, u: ShareUserRow, origin: string, includePassword = false) {
  const sitesRes = await env.DB.prepare(
    `SELECT sus.site_id, sus.site_account_id, sus.sort_order, s.name AS site_name, s.enabled AS site_enabled
     FROM share_user_sites sus JOIN sites s ON s.id=sus.site_id
     WHERE sus.share_user_id=? ORDER BY sus.sort_order ASC, s.sort_order ASC, s.id ASC`,
  )
    .bind(u.id)
    .all<{ site_id: number; site_account_id: number; sort_order: number; site_name: string; site_enabled: number }>()

  const sessRes = await env.DB.prepare(
    `SELECT s.token_hash, s.site_id, COALESCE(t.name,'') AS site_name, s.device_name, s.client, s.client_ip, s.client_region, s.playing, s.created_at, s.last_seen_at
     FROM share_user_sessions s LEFT JOIN sites t ON t.id=s.site_id WHERE s.share_user_id=? ORDER BY s.last_seen_at DESC`,
  )
    .bind(u.id)
    .all<Record<string, unknown>>()

  let password: string | undefined
  if (includePassword && u.password_ciphertext) {
    password = await decryptSecret(u.password_ciphertext, env.JWT_SECRET).catch(() => undefined)
  }
  const activeStreams = sessRes.results.filter(s => Number(s.playing) === 1).length
  return {
    id: u.id,
    username: u.username,
    password,
    route_prefix: u.route_prefix,
    route_url: u.route_prefix ? `${origin}${u.route_prefix}/` : '',
    note: u.note,
    enabled: u.enabled === 1,
    is_admin: u.is_admin === 1,
    all_sites: u.all_sites === 1,
    isolate_watch_history: Number(u.isolate_watch_history || 0) === 1,
    expires_at: u.expires_at,
    traffic_quota: u.traffic_quota,
    traffic_used: u.traffic_used,
    status: shareUserStatus(u),
    session_count: sessRes.results.length,
    active_streams: activeStreams,
    max_devices: u.max_devices,
    max_concurrent_streams: u.max_concurrent_streams,
    speed_limit: u.speed_limit,
    traffic_reset_day: u.traffic_reset_day,
    sites: sitesRes.results.map((s, idx) => ({
      site_id: s.site_id,
      site_account_id: s.site_account_id,
      site_name: s.site_name,
      site_enabled: s.site_enabled === 1,
      sort_order: s.sort_order,
      active: idx === 0,
    })),
    sessions: sessRes.results.map(s => ({
      session_id: String(s.token_hash),
      site_id: Number(s.site_id),
      site_name: String(s.site_name),
      device_name: String(s.device_name),
      client: String(s.client),
      client_ip: String(s.client_ip),
      client_region: String(s.client_region),
      playing: Number(s.playing) === 1,
      created_at: String(s.created_at),
      last_seen_at: String(s.last_seen_at),
    })),
    created_at: u.created_at,
    updated_at: u.updated_at,
  }
}

export async function buildShareLoginCard(env: Env, u: ShareUserRow, origin: string): Promise<string> {
  const pw = u.password_ciphertext ? await decryptSecret(u.password_ciphertext, env.JWT_SECRET).catch(() => '(未保存)') : '(未保存)'
  const url = u.route_prefix ? `${origin}${u.route_prefix}/` : origin
  const exp = u.expires_at || '永久有效'
  const quota = u.traffic_quota > 0 ? formatBytes(u.traffic_quota) : '不限流量'
  return `🎬 云渡 Emby 观影账号\n\n服务器地址：${url}\n用户名：${u.username}\n密码：${pw}\n有效期：${exp}\n流量额度：${quota}\n自助切服与查询：${origin}/#/me`
}

export async function handleShareUsers(req: WorkerRequest, env: Env): Promise<Response> {
  const origin = requestOrigin(req, env)
  if (req.method === 'GET') {
    const rows = await env.DB.prepare('SELECT * FROM share_users ORDER BY is_admin DESC, sort_order ASC, id ASC').all<ShareUserRow>()
    const views = await Promise.all(rows.results.map(u => buildShareUserView(env, u, origin, false)))
    return jsonOK(views)
  }
  if (req.method === 'POST') {
    const body = await readJsonBody<Record<string, unknown>>(req)
    const username = String(body.username || '').trim()
    const password = String(body.password || '')
    if (!username || /\s/.test(username) || username.length > 64) return jsonErr(400, '用户名无效')
    if (password.length < 4 || password.length > 128) return jsonErr(400, '密码长度应为 4–128 位')
    let routePrefix = ''
    try {
      routePrefix = body.route_prefix ? normalizePathPrefix(String(body.route_prefix)) : `/${randomHex(3)}`
    } catch (err) {
      return jsonErr(400, err instanceof Error ? err.message : '专属后缀无效')
    }
    const enabled = body.enabled === undefined ? 1 : body.enabled ? 1 : 0
    const allSites = body.all_sites ? 1 : 0
    const isolateWatch = body.isolate_watch_history ? 1 : 0
    const expiresAt = String(body.expires_at || '').trim()
    const quota = Math.max(0, Number(body.traffic_quota) || 0)
    const maxDev = Math.max(0, Number(body.max_devices) || 0)
    const maxStr = Math.max(0, Number(body.max_concurrent_streams) || 0)
    const speed = Math.max(0, Number(body.speed_limit) || 0)
    const resetDay = Math.min(28, Math.max(0, Number(body.traffic_reset_day) || 0))
    const note = String(body.note || '').trim()

    const pwHash = await hashPassword(password)
    const pwCipher = await encryptSecret(password, env.JWT_SECRET)
    const portalToken = randomHex(16)
    const danmakuToken = randomHex(16)
    const res = await env.DB.prepare(
      `INSERT INTO share_users(username, password_hash, password_ciphertext, route_prefix, note, enabled, all_sites, isolate_watch_history, expires_at, traffic_quota, max_devices, max_concurrent_streams, speed_limit, traffic_reset_day, portal_token, danmaku_token)
       VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
    )
      .bind(username, pwHash, pwCipher, routePrefix, note, enabled, allSites, isolateWatch, expiresAt, quota, maxDev, maxStr, speed, resetDay, portalToken, danmakuToken)
      .run()
    const uid = Number(res.meta?.last_row_id || 0)
    const sites = Array.isArray(body.sites) ? (body.sites as Array<{ site_id: number; site_account_id?: number }>) : []
    if (sites.length > 0) {
      await env.DB.batch(
        sites.map((s, idx) =>
          env.DB.prepare('INSERT OR REPLACE INTO share_user_sites(share_user_id, site_id, site_account_id, sort_order) VALUES(?, ?, ?, ?)')
            .bind(uid, Number(s.site_id), Number(s.site_account_id || 0), idx),
        ),
      )
    }
    const created = (await env.DB.prepare('SELECT * FROM share_users WHERE id=?').bind(uid).first<ShareUserRow>())!
    return jsonOK(await buildShareUserView(env, created, origin, true), 201)
  }
  return jsonErr(405, 'method not allowed')
}

export async function handleShareUserByID(req: WorkerRequest, env: Env, id: number, tail: string): Promise<Response> {
  const origin = requestOrigin(req, env)
  const user = await env.DB.prepare('SELECT * FROM share_users WHERE id=?').bind(id).first<ShareUserRow>()
  if (!user) return jsonErr(404, '分享账号不存在')

  if (!tail) {
    if (req.method === 'GET') return jsonOK(await buildShareUserView(env, user, origin, true))
    if (req.method === 'PUT') {
      const body = await readJsonBody<Record<string, unknown>>(req)
      const username = String(body.username ?? user.username).trim() || user.username
      const routePrefix = body.route_prefix !== undefined ? normalizePathPrefix(String(body.route_prefix)) : user.route_prefix
      const enabled = body.enabled === undefined ? user.enabled : body.enabled ? 1 : 0
      const allSites = body.all_sites === undefined ? user.all_sites : body.all_sites ? 1 : 0
      const isolateWatch =
        body.isolate_watch_history === undefined ? Number(user.isolate_watch_history || 0) : body.isolate_watch_history ? 1 : 0
      const expiresAt = String(body.expires_at ?? user.expires_at).trim()
      const quota = Math.max(0, Number(body.traffic_quota ?? user.traffic_quota) || 0)
      const maxDev = Math.max(0, Number(body.max_devices ?? user.max_devices) || 0)
      const maxStr = Math.max(0, Number(body.max_concurrent_streams ?? user.max_concurrent_streams) || 0)
      const speed = Math.max(0, Number(body.speed_limit ?? user.speed_limit) || 0)
      const note = String(body.note ?? user.note).trim()
      let pwHash = user.password_hash
      let pwCipher = user.password_ciphertext
      if (body.password && String(body.password).length >= 4) {
        pwHash = await hashPassword(String(body.password))
        pwCipher = await encryptSecret(String(body.password), env.JWT_SECRET)
      }
      await env.DB.prepare(
        `UPDATE share_users SET username=?, password_hash=?, password_ciphertext=?, route_prefix=?, note=?, enabled=?, all_sites=?, isolate_watch_history=?, expires_at=?, traffic_quota=?, max_devices=?, max_concurrent_streams=?, speed_limit=?, updated_at=CURRENT_TIMESTAMP WHERE id=?`,
      )
        .bind(username, pwHash, pwCipher, routePrefix, note, enabled, allSites, isolateWatch, expiresAt, quota, maxDev, maxStr, speed, id)
        .run()
      if (Array.isArray(body.sites)) {
        const sites = body.sites as Array<{ site_id: number; site_account_id?: number }>
        await env.DB.batch([
          env.DB.prepare('DELETE FROM share_user_sites WHERE share_user_id=?').bind(id),
          ...sites.map((s, idx) =>
            env.DB.prepare('INSERT INTO share_user_sites(share_user_id, site_id, site_account_id, sort_order) VALUES(?, ?, ?, ?)')
              .bind(id, Number(s.site_id), Number(s.site_account_id || 0), idx),
          ),
        ])
      }
      const updated = (await env.DB.prepare('SELECT * FROM share_users WHERE id=?').bind(id).first<ShareUserRow>())!
      return jsonOK(await buildShareUserView(env, updated, origin, true))
    }
    if (req.method === 'DELETE') {
      await env.DB.batch([
        env.DB.prepare('DELETE FROM share_user_sessions WHERE share_user_id=?').bind(id),
        env.DB.prepare('DELETE FROM share_user_sites WHERE share_user_id=?').bind(id),
        env.DB.prepare('DELETE FROM share_users WHERE id=?').bind(id),
      ])
      return jsonOK({ deleted: true })
    }
    return jsonErr(405, 'method not allowed')
  }

  if (tail === 'text' && req.method === 'GET') {
    return jsonOK({ text: await buildShareLoginCard(env, user, origin) })
  }
  if (tail === 'history' && req.method === 'GET') {
    return jsonOK({
      items: [],
      total: 0,
      summary: { total_items: 0, watching_count: 0, played_count: 0, total_watched_seconds: 0 },
      sites: [],
      isolate_watch_history: Number(user.isolate_watch_history || 0) === 1,
    })
  }
  if (tail === 'kick' && req.method === 'POST') {
    const sess = await env.DB.prepare('SELECT token_hash, egress_node_id FROM share_user_sessions WHERE share_user_id=?')
      .bind(id)
      .all<{ token_hash: string; egress_node_id: number }>()
    await env.DB.prepare('DELETE FROM share_user_sessions WHERE share_user_id=?').bind(id).run()
    for (const s of sess.results) {
      if (s.egress_node_id > 0) await pushEdgeCtrl(env, s.egress_node_id, 'revoke_session', { rv: s.token_hash })
    }
    return jsonOK({ revoked: sess.results.length })
  }
  if (tail.startsWith('sessions/') && tail.endsWith('/kick') && req.method === 'POST') {
    const sid = tail.slice('sessions/'.length, -'/kick'.length)
    const row = await env.DB.prepare('SELECT token_hash, egress_node_id FROM share_user_sessions WHERE share_user_id=? AND token_hash=?')
      .bind(id, sid)
      .first<{ token_hash: string; egress_node_id: number }>()
    if (!row) return jsonErr(404, '会话不存在')
    await env.DB.prepare('DELETE FROM share_user_sessions WHERE token_hash=?').bind(sid).run()
    if (row.egress_node_id > 0) await pushEdgeCtrl(env, row.egress_node_id, 'revoke_session', { rv: sid })
    return jsonOK({ revoked: true })
  }
  if (tail === 'reset-traffic' && req.method === 'POST') {
    await env.DB.prepare('UPDATE share_users SET traffic_used=0, updated_at=CURRENT_TIMESTAMP WHERE id=?').bind(id).run()
    const updated = (await env.DB.prepare('SELECT * FROM share_users WHERE id=?').bind(id).first<ShareUserRow>())!
    return jsonOK(await buildShareUserView(env, updated, origin, true))
  }
  if (tail === 'renew' && req.method === 'POST') {
    const body = await readJsonBody<{ days?: number }>(req)
    const days = Number(body.days)
    if (!Number.isInteger(days) || days < 1 || days > 3650) return jsonErr(400, '续期天数应为 1–3650')
    let base = Date.now()
    if (user.expires_at) {
      const cur = Date.parse(user.expires_at)
      if (!Number.isNaN(cur) && cur > base) base = cur
    }
    const next = new Date(base + days * 86400_000).toISOString().slice(0, 10)
    await env.DB.prepare('UPDATE share_users SET expires_at=?, updated_at=CURRENT_TIMESTAMP WHERE id=?').bind(next, id).run()
    const updated = (await env.DB.prepare('SELECT * FROM share_users WHERE id=?').bind(id).first<ShareUserRow>())!
    return jsonOK(await buildShareUserView(env, updated, origin, true))
  }
  return jsonErr(404, 'not found')
}

export async function handleLiveSessions(req: Request, env: Env): Promise<Response> {
  if (req.method !== 'GET') return jsonErr(405, 'method not allowed')
  const rows = await env.DB.prepare(
    `SELECT s.token_hash, s.share_user_id, COALESCE(u.username,'') AS username, s.site_id, COALESCE(t.name,'') AS site_name,
            COALESCE(e.name,'') AS node_name, s.device_name, s.client, s.client_ip, s.client_region,
            s.playing, s.now_playing_title, s.current_bps, s.last_seen_at
     FROM share_user_sessions s
     JOIN share_users u ON u.id=s.share_user_id
     LEFT JOIN sites t ON t.id=s.site_id
     LEFT JOIN edge_nodes e ON e.id=s.egress_node_id
     ORDER BY s.playing DESC, s.last_seen_at DESC LIMIT 200`,
  ).all<Record<string, unknown>>()
  return jsonOK(
    rows.results.map(r => ({
      session_id: String(r.token_hash),
      share_user_id: Number(r.share_user_id),
      username: String(r.username),
      site_id: Number(r.site_id),
      site_name: String(r.site_name),
      node_name: String(r.node_name),
      device_name: String(r.device_name),
      client: String(r.client),
      client_ip: String(r.client_ip),
      client_region: String(r.client_region),
      playing: Number(r.playing) === 1,
      now_playing_title: String(r.now_playing_title || ''),
      current_bytes_per_sec: Number(r.current_bps || 0),
      last_seen_at: String(r.last_seen_at || ''),
    })),
  )
}

export async function handleRedeemCodes(req: Request, env: Env): Promise<Response> {
  if (req.method === 'GET') {
    const rows = await env.DB.prepare('SELECT * FROM share_redeem_codes ORDER BY id DESC LIMIT 200').all<Record<string, unknown>>()
    return jsonOK(
      rows.results.map(r => ({
        ...r,
        site_ids: JSON.parse(String(r.sites_json || '[]')),
      })),
    )
  }
  if (req.method === 'POST') {
    const body = await readJsonBody<Record<string, unknown>>(req)
    const kind = body.kind === 'register' ? 'register' : 'renew'
    const count = Math.min(50, Math.max(1, Number(body.count) || 1))
    const days = Math.min(3650, Math.max(0, Number(body.days) || 0))
    const quota = Math.max(0, Number(body.traffic_quota) || 0)
    const siteIds = Array.isArray(body.site_ids) ? body.site_ids.map(Number).filter(n => n > 0) : []
    const note = String(body.note || '').trim().slice(0, 120)
    const created = []
    for (let i = 0; i < count; i++) {
      const code = generateRedeemCode()
      const res = await env.DB.prepare(
        `INSERT INTO share_redeem_codes(code, kind, days, traffic_quota, sites_json, note, status) VALUES(?, ?, ?, ?, ?, ?, 'unused')`,
      )
        .bind(code, kind, days, quota, JSON.stringify(siteIds), note)
        .run()
      created.push({
        id: Number(res.meta?.last_row_id || 0),
        code,
        kind,
        days,
        traffic_quota: quota,
        site_ids: siteIds,
        note,
        status: 'unused',
      })
    }
    return jsonOK(created, 201)
  }
  return jsonErr(405, 'method not allowed')
}

export async function handleRedeemCodeByID(req: Request, env: Env, id: number, action: string): Promise<Response> {
  if (!action && req.method === 'DELETE') {
    await env.DB.prepare('DELETE FROM share_redeem_codes WHERE id=?').bind(id).run()
    return jsonOK({ deleted: true })
  }
  if (action === 'revoke' && req.method === 'POST') {
    await env.DB.prepare(`UPDATE share_redeem_codes SET status='revoked' WHERE id=? AND status='unused'`).bind(id).run()
    return jsonOK({ revoked: true })
  }
  return jsonErr(404, 'not found')
}

export async function handleRedeemRegister(req: WorkerRequest, env: Env): Promise<Response> {
  if (req.method !== 'POST') return jsonErr(405, 'method not allowed')
  const body = await readJsonBody<{ code?: string; username?: string; password?: string }>(req)
  const code = String(body.code || '').trim().toUpperCase()
  const username = String(body.username || '').trim()
  const password = String(body.password || '')
  if (!code || !username || password.length < 4) return jsonErr(400, '请完整填写卡密、用户名和密码（至少 4 位）')

  const item = await env.DB.prepare(`SELECT * FROM share_redeem_codes WHERE code=? AND status='unused' AND kind='register'`)
    .bind(code)
    .first<Record<string, unknown>>()
  if (!item) return jsonErr(400, '开号兑换码无效或已使用')

  const days = Number(item.days || 0)
  const quota = Number(item.traffic_quota || 0)
  const siteIds = JSON.parse(String(item.sites_json || '[]')) as number[]
  const expiresAt = days > 0 ? new Date(Date.now() + days * 86400_000).toISOString().slice(0, 10) : ''
  const routePrefix = `/${randomHex(3)}`
  const pwHash = await hashPassword(password)
  const pwCipher = await encryptSecret(password, env.JWT_SECRET)

  const res = await env.DB.prepare(
    `INSERT INTO share_users(username, password_hash, password_ciphertext, route_prefix, enabled, all_sites, expires_at, traffic_quota, portal_token, danmaku_token)
     VALUES(?, ?, ?, ?, 1, ?, ?, ?, ?, ?)`,
  )
    .bind(username, pwHash, pwCipher, routePrefix, siteIds.length === 0 ? 1 : 0, expiresAt, quota, randomHex(16), randomHex(16))
    .run()
  const uid = Number(res.meta?.last_row_id || 0)
  const stmts = [
    env.DB.prepare(`UPDATE share_redeem_codes SET status='used', used_by_user_id=?, used_by_username=?, used_at=? WHERE id=?`)
      .bind(uid, username, new Date().toISOString(), Number(item.id)),
    ...siteIds.map((sid, idx) =>
      env.DB.prepare('INSERT OR IGNORE INTO share_user_sites(share_user_id, site_id, sort_order) VALUES(?, ?, ?)').bind(uid, sid, idx),
    ),
  ]
  await env.DB.batch(stmts)
  const secret = requireJwtSecret(env)
  const jwt = await signJwt({ sub: username, role: 'share', uid, exp: Math.floor(Date.now() / 1000) + 7 * 86400 }, secret)
  const origin = requestOrigin(req, env)
  return jsonOK(
    { username, route_prefix: routePrefix, route_url: `${origin}${routePrefix}/`, share_account: true },
    200,
    { 'Set-Cookie': buildCookie(SHARE_COOKIE_NAME, jwt, 7 * 86400, req) },
  )
}

export async function handleShareSelf(req: WorkerRequest, env: Env, sub: string): Promise<Response> {
  const origin = requestOrigin(req, env)
  if (sub === 'login' && req.method === 'POST') {
    const body = await readJsonBody<{ username?: string; password?: string }>(req)
    const u = await env.DB.prepare('SELECT * FROM share_users WHERE username=?').bind(String(body.username || '').trim()).first<ShareUserRow>()
    if (!u || !(await verifyPassword(String(body.password || ''), u.password_hash))) {
      return jsonErr(404, 'invalid credentials')
    }
    const secret = requireJwtSecret(env)
    const jwt = await signJwt({ sub: u.username, role: 'share', uid: u.id, exp: Math.floor(Date.now() / 1000) + 7 * 86400 }, secret)
    return jsonOK({ username: u.username, share_account: true }, 200, {
      'Set-Cookie': buildCookie(SHARE_COOKIE_NAME, jwt, 7 * 86400, req),
    })
  }
  if (sub === 'logout' && req.method === 'POST') {
    return jsonOK({ logged_out: true }, 200, { 'Set-Cookie': buildCookie(SHARE_COOKIE_NAME, '', 0, req) })
  }

  const claims = await getShareClaims(req, env)
  if (!claims || !claims.uid) return jsonErr(401, 'unauthorized')
  const user = await env.DB.prepare('SELECT * FROM share_users WHERE id=?').bind(claims.uid).first<ShareUserRow>()
  if (!user) return jsonErr(401, 'unauthorized')

  if (!sub && req.method === 'GET') {
    const view = await buildShareUserView(env, user, origin, false)
    const allSites = user.all_sites === 1
      ? (await env.DB.prepare('SELECT * FROM sites WHERE enabled=1 ORDER BY sort_order ASC, id ASC').all<SiteRow>()).results
      : (await env.DB.prepare('SELECT s.* FROM share_user_sites sus JOIN sites s ON s.id=sus.site_id WHERE sus.share_user_id=? ORDER BY sus.sort_order ASC').bind(user.id).all<SiteRow>()).results
    return jsonOK({
      ...view,
      servers: allSites.map((s, idx) => ({
        site_id: s.id,
        name: s.name,
        enabled: s.enabled === 1,
        active: idx === 0,
        direct_stream: s.main_video_stream_mode === 'direct',
        addresses: [user.route_prefix ? `${origin}${user.route_prefix}/` : `${origin}${s.path_prefix}/`],
      })),
    })
  }
  if (sub === 'sites/order' && req.method === 'PUT') {
    const body = await readJsonBody<{ site_ids?: number[] }>(req)
    const ids = Array.isArray(body.site_ids) ? body.site_ids.map(Number).filter(n => n > 0) : []
    await env.DB.batch(
      ids.map((sid, idx) =>
        env.DB.prepare('UPDATE share_user_sites SET sort_order=? WHERE share_user_id=? AND site_id=?').bind(idx, user.id, sid),
      ),
    )
    const view = await buildShareUserView(env, user, origin, false)
    return jsonOK({ ...view, revoked: 0, draining: 0, seamless: 1 })
  }
  if (sub === 'redeem' && req.method === 'POST') {
    const body = await readJsonBody<{ code?: string }>(req)
    const code = String(body.code || '').trim().toUpperCase()
    const item = await env.DB.prepare(`SELECT * FROM share_redeem_codes WHERE code=? AND status='unused' AND kind='renew'`)
      .bind(code)
      .first<Record<string, unknown>>()
    if (!item) return jsonErr(400, '续期兑换码无效或已使用')
    const days = Number(item.days || 0)
    const addQuota = Number(item.traffic_quota || 0)
    let nextExp = user.expires_at
    if (days > 0) {
      let base = Date.now()
      if (user.expires_at) {
        const cur = Date.parse(user.expires_at)
        if (!Number.isNaN(cur) && cur > base) base = cur
      }
      nextExp = new Date(base + days * 86400_000).toISOString().slice(0, 10)
    }
    await env.DB.batch([
      env.DB.prepare('UPDATE share_users SET expires_at=?, traffic_quota=traffic_quota+?, updated_at=CURRENT_TIMESTAMP WHERE id=?')
        .bind(nextExp, addQuota, user.id),
      env.DB.prepare(`UPDATE share_redeem_codes SET status='used', used_by_user_id=?, used_by_username=?, used_at=? WHERE id=?`)
        .bind(user.id, user.username, new Date().toISOString(), Number(item.id)),
    ])
    const updated = (await env.DB.prepare('SELECT * FROM share_users WHERE id=?').bind(user.id).first<ShareUserRow>())!
    return jsonOK({ ...(await buildShareUserView(env, updated, origin, false)), redeem_summary: `已兑换：+${days}天 / +${formatBytes(addQuota)}` })
  }
  if (action === 'history' && req.method === 'GET') {
    return jsonOK({
      items: [],
      total: 0,
      summary: { total_items: 0, watching_count: 0, played_count: 0, total_watched_seconds: 0 },
      sites: [],
      isolate_watch_history: Number(user.isolate_watch_history || 0) === 1,
    })
  }
  return jsonErr(404, 'not found')
}
