import { checkAuthRateLimit, getShareClaims, recordAuthFailure, requireJwtSecret, resetAuthRateLimit, SHARE_COOKIE_NAME } from './auth.ts'
import { decryptSecret, encryptSecret, hashPassword, passwordHashFingerprint, randomHex, signJwt, verifyPassword } from './crypto.ts'
import { pushEdgeCtrl } from './edges.ts'
import { buildCookie, clientIPFromRequest, formatBytes, jsonErr, jsonOK, normalizePathPrefix, readJsonBody, requestOrigin } from './http.ts'
import type { Env, ShareUserRow, SiteRow, WorkerRequest } from './types.ts'

const REDEEM_ALPHABET = 'ABCDEFGHJKLMNPQRSTUVWXYZ23456789'
const SHARE_PW_ALPHABET = 'ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz23456789'

function generateRedeemCode(): string {
  const bytes = new Uint8Array(12)
  crypto.getRandomValues(bytes)
  let raw = ''
  for (let i = 0; i < 12; i++) raw += REDEEM_ALPHABET[bytes[i] % REDEEM_ALPHABET.length]
  return `YD-${raw.slice(0, 4)}-${raw.slice(4, 8)}-${raw.slice(8, 12)}`
}

function generateSharePassword(len = 10): string {
  const bytes = new Uint8Array(len)
  crypto.getRandomValues(bytes)
  let out = ''
  for (let i = 0; i < len; i++) out += SHARE_PW_ALPHABET[bytes[i] % SHARE_PW_ALPHABET.length]
  return out
}

function isValidDateString(raw: string): boolean {
  if (!raw) return true
  if (!/^\d{4}-\d{2}-\d{2}$/.test(raw)) return false
  return !Number.isNaN(Date.parse(`${raw}T00:00:00Z`))
}

function isDateExpired(expiresAt: string): boolean {
  const trimmed = (expiresAt || '').trim()
  if (!trimmed) return false
  const exp = Date.parse(trimmed.length === 10 ? `${trimmed}T23:59:59Z` : trimmed)
  return !Number.isNaN(exp) && Date.now() > exp
}

export function shareUserDanmakuSlug(username: string, routePrefix: string): string {
  const prefix = (routePrefix || '').trim().replace(/^\/+|\/+$/g, '')
  if (prefix && /^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$/.test(prefix)) return prefix
  const name = (username || '').trim()
  if (name && /^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$/.test(name)) return name
  return 'u'
}

export function shareUserStatus(u: ShareUserRow): 'active' | 'disabled' | 'expired' | 'quota' {
  if (u.enabled === 0) return 'disabled'
  if (u.expires_at && isDateExpired(u.expires_at)) return 'expired'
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

  const dmRes = await env.DB.prepare(
    `SELECT d.id, d.name, d.note, d.enabled FROM share_user_danmaku sud
     JOIN danmaku_sources d ON d.id=sud.danmaku_source_id
     WHERE sud.share_user_id=? ORDER BY d.sort_order ASC, d.id ASC`,
  )
    .bind(u.id)
    .all<{ id: number; name: string; note: string; enabled: number }>()

  let password: string | undefined
  if (includePassword && u.password_ciphertext) {
    password = await decryptSecret(u.password_ciphertext, env.JWT_SECRET).catch(() => undefined)
  }
  const activeStreams = sessRes.results.filter(s => Number(s.playing) === 1).length
  const status = shareUserStatus(u)
  const enabledDm = dmRes.results.filter(d => Number(d.enabled) === 1)
  const unifiedDmURL =
    status === 'active' && u.danmaku_token && enabledDm.length > 0
      ? `${origin}/dm/${shareUserDanmakuSlug(u.username, u.route_prefix)}/${u.danmaku_token}`
      : ''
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
    status,
    session_count: sessRes.results.length,
    active_streams: activeStreams,
    max_devices: u.max_devices,
    max_concurrent_streams: u.max_concurrent_streams,
    speed_limit: u.speed_limit,
    traffic_reset_day: u.traffic_reset_day,
    danmaku_source_ids: dmRes.results.map(d => Number(d.id)),
    danmaku_url: unifiedDmURL || undefined,
    danmaku_sources: unifiedDmURL
      ? enabledDm.map(d => ({
          id: Number(d.id),
          name: String(d.name),
          url: unifiedDmURL,
          note: String(d.note || ''),
        }))
      : [],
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

async function ensureUniqueRoutePrefix(env: Env, prefix: string, excludeUserId = 0): Promise<boolean> {
  if (!prefix) return true
  const siteDup = await env.DB.prepare('SELECT id FROM sites WHERE LOWER(path_prefix)=LOWER(?)').bind(prefix).first()
  if (siteDup) return false
  const userDup = await env.DB.prepare('SELECT id FROM share_users WHERE LOWER(route_prefix)=LOWER(?) AND id<>?')
    .bind(prefix, excludeUserId)
    .first()
  return !userDup
}

async function generateUniqueRoutePrefix(env: Env): Promise<string> {
  for (let i = 0; i < 8; i++) {
    const candidate = `/${randomHex(3)}`
    if (await ensureUniqueRoutePrefix(env, candidate)) return candidate
  }
  return `/${randomHex(5)}`
}

async function isShareUsernameTaken(env: Env, username: string, excludeUserId = 0): Promise<boolean> {
  const adminDup = await env.DB.prepare('SELECT id FROM users WHERE LOWER(username)=LOWER(?)').bind(username).first()
  if (adminDup) return true
  const shareDup = await env.DB.prepare('SELECT id FROM share_users WHERE LOWER(username)=LOWER(?) AND id<>?')
    .bind(username, excludeUserId)
    .first()
  return Boolean(shareDup)
}

async function revokeAllShareSessions(env: Env, userId: number): Promise<number> {
  const sess = await env.DB.prepare('SELECT token_hash, egress_node_id FROM share_user_sessions WHERE share_user_id=?')
    .bind(userId)
    .all<{ token_hash: string; egress_node_id: number }>()
  const nowMs = Date.now()
  await env.DB.batch([
    ...sess.results.map(s =>
      env.DB.prepare('INSERT OR REPLACE INTO edge_revoked_sessions(token_hash, revoked_at_ms) VALUES(?, ?)').bind(s.token_hash, nowMs),
    ),
    env.DB.prepare('DELETE FROM share_user_sessions WHERE share_user_id=?').bind(userId),
  ])
  for (const s of sess.results) {
    if (s.egress_node_id > 0) await pushEdgeCtrl(env, s.egress_node_id, 'revoke_session', { rv: s.token_hash })
  }
  return sess.results.length
}

export async function handleShareUsersReorder(req: Request, env: Env): Promise<Response> {
  if (req.method !== 'PUT') return jsonErr(405, 'method not allowed')
  const body = await readJsonBody<{ user_ids?: number[] }>(req)
  const ids = Array.isArray(body.user_ids) ? body.user_ids.map(Number).filter(n => n > 0) : []
  if (ids.length > 0) {
    await env.DB.batch(ids.map((uid, idx) => env.DB.prepare('UPDATE share_users SET sort_order=? WHERE id=?').bind(idx + 1, uid)))
  }
  return jsonOK({ user_ids: ids })
}

export async function handleShareAdminOwner(req: WorkerRequest, env: Env): Promise<Response> {
  const origin = requestOrigin(req, env)
  if (req.method === 'GET') {
    const owner = await env.DB.prepare('SELECT * FROM share_users WHERE is_admin=1 ORDER BY id ASC LIMIT 1').first<ShareUserRow>()
    if (!owner) return jsonOK({ configured: false, user: null })
    return jsonOK({ configured: true, user: await buildShareUserView(env, owner, origin, true) })
  }
  if (req.method === 'POST') {
    const existing = await env.DB.prepare('SELECT * FROM share_users WHERE is_admin=1 ORDER BY id ASC LIMIT 1').first<ShareUserRow>()
    if (existing) {
      return jsonOK({ configured: true, created: false, user: await buildShareUserView(env, existing, origin, true) })
    }
    const body = await readJsonBody<{ username?: string; password?: string; route_prefix?: string }>(req)
    const username = String(body.username || 'owner').trim()
    if (!username || /\s/.test(username) || username.length > 64) return jsonErr(400, '用户名无效')
    if (await isShareUsernameTaken(env, username)) return jsonErr(409, '用户名已存在或与管理员重名')
    const password = String(body.password || '') || generateSharePassword(10)
    let routePrefix = ''
    try {
      routePrefix = body.route_prefix ? normalizePathPrefix(String(body.route_prefix)) : await generateUniqueRoutePrefix(env)
    } catch (err) {
      return jsonErr(400, err instanceof Error ? err.message : '专属后缀无效')
    }
    if (body.route_prefix && !(await ensureUniqueRoutePrefix(env, routePrefix))) {
      return jsonErr(409, '专属后缀已被占用')
    }
    const pwHash = await hashPassword(password)
    const pwCipher = await encryptSecret(password, env.JWT_SECRET)
    const res = await env.DB.prepare(
      `INSERT INTO share_users(username, password_hash, password_ciphertext, route_prefix, enabled, is_admin, all_sites, portal_token, danmaku_token)
       VALUES(?, ?, ?, ?, 1, 1, 1, ?, ?)`,
    )
      .bind(username, pwHash, pwCipher, routePrefix, randomHex(16), randomHex(16))
      .run()
    const uid = Number(res.meta?.last_row_id || 0)
    const created = (await env.DB.prepare('SELECT * FROM share_users WHERE id=?').bind(uid).first<ShareUserRow>())!
    return jsonOK({ configured: true, created: true, user: await buildShareUserView(env, created, origin, true) }, 201)
  }
  return jsonErr(405, 'method not allowed')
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
    let password = String(body.password || '')
    if (!username || /\s/.test(username) || username.length > 64) return jsonErr(400, '用户名无效')
    if (password === '') {
      password = generateSharePassword(10)
    } else if (password.length < 4 || password.length > 128) {
      return jsonErr(400, '密码长度应为 4–128 位')
    }
    let routePrefix = ''
    try {
      routePrefix = body.route_prefix ? normalizePathPrefix(String(body.route_prefix)) : await generateUniqueRoutePrefix(env)
    } catch (err) {
      return jsonErr(400, err instanceof Error ? err.message : '专属后缀无效')
    }
    if (body.route_prefix && !(await ensureUniqueRoutePrefix(env, routePrefix))) {
      return jsonErr(409, '专属后缀已被占用')
    }
    const expiresAt = String(body.expires_at || '').trim()
    if (!isValidDateString(expiresAt)) return jsonErr(400, '到期日期格式应为 YYYY-MM-DD')
    if (await isShareUsernameTaken(env, username)) return jsonErr(409, '用户名已存在或与管理员重名')

    const enabled = body.enabled === undefined ? 1 : body.enabled ? 1 : 0
    const allSites = body.all_sites ? 1 : 0
    const isolateWatch = body.isolate_watch_history ? 1 : 0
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
    const dmIds = Array.isArray(body.danmaku_source_ids)
      ? Array.from(new Set(body.danmaku_source_ids.map(Number).filter(n => Number.isInteger(n) && n > 0)))
      : []
    const extraStmts = [
      ...sites.map((s, idx) =>
        env.DB.prepare('INSERT OR REPLACE INTO share_user_sites(share_user_id, site_id, site_account_id, sort_order) VALUES(?, ?, ?, ?)')
          .bind(uid, Number(s.site_id), Number(s.site_account_id || 0), idx),
      ),
      ...dmIds.map(dmId =>
        env.DB.prepare('INSERT OR IGNORE INTO share_user_danmaku(share_user_id, danmaku_source_id) VALUES(?, ?)').bind(uid, dmId),
      ),
    ]
    if (extraStmts.length > 0) await env.DB.batch(extraStmts)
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
      if (!username || /\s/.test(username) || username.length > 64) return jsonErr(400, '用户名无效')
      if (await isShareUsernameTaken(env, username, id)) return jsonErr(409, '用户名已存在或与管理员重名')
      let routePrefix = user.route_prefix
      if (body.route_prefix !== undefined) {
        try {
          routePrefix = normalizePathPrefix(String(body.route_prefix))
        } catch (err) {
          return jsonErr(400, err instanceof Error ? err.message : '专属后缀无效')
        }
        if (routePrefix && !(await ensureUniqueRoutePrefix(env, routePrefix, id))) {
          return jsonErr(409, '专属后缀已被占用')
        }
      }
      const expiresAt = String(body.expires_at ?? user.expires_at).trim()
      if (!isValidDateString(expiresAt)) return jsonErr(400, '到期日期格式应为 YYYY-MM-DD')
      const enabled = body.enabled === undefined ? user.enabled : body.enabled ? 1 : 0
      const allSites = body.all_sites === undefined ? user.all_sites : body.all_sites ? 1 : 0
      const isolateWatch =
        body.isolate_watch_history === undefined ? Number(user.isolate_watch_history || 0) : body.isolate_watch_history ? 1 : 0
      const quota = Math.max(0, Number(body.traffic_quota ?? user.traffic_quota) || 0)
      const maxDev = Math.max(0, Number(body.max_devices ?? user.max_devices) || 0)
      const maxStr = Math.max(0, Number(body.max_concurrent_streams ?? user.max_concurrent_streams) || 0)
      const speed = Math.max(0, Number(body.speed_limit ?? user.speed_limit) || 0)
      const resetDay = Math.min(28, Math.max(0, Number(body.traffic_reset_day ?? user.traffic_reset_day) || 0))
      const note = String(body.note ?? user.note).trim()
      let pwHash = user.password_hash
      let pwCipher = user.password_ciphertext
      if (body.password !== undefined && String(body.password) !== '') {
        if (String(body.password).length < 4 || String(body.password).length > 128) {
          return jsonErr(400, '密码长度应为 4–128 位')
        }
        pwHash = await hashPassword(String(body.password))
        pwCipher = await encryptSecret(String(body.password), env.JWT_SECRET)
      }
      await env.DB.prepare(
        `UPDATE share_users SET username=?, password_hash=?, password_ciphertext=?, route_prefix=?, note=?, enabled=?, all_sites=?, isolate_watch_history=?, expires_at=?, traffic_quota=?, max_devices=?, max_concurrent_streams=?, speed_limit=?, traffic_reset_day=?, updated_at=CURRENT_TIMESTAMP WHERE id=?`,
      )
        .bind(username, pwHash, pwCipher, routePrefix, note, enabled, allSites, isolateWatch, expiresAt, quota, maxDev, maxStr, speed, resetDay, id)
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
      if (Array.isArray(body.danmaku_source_ids)) {
        const dmIds = Array.from(new Set(body.danmaku_source_ids.map(Number).filter(n => Number.isInteger(n) && n > 0)))
        await env.DB.batch([
          env.DB.prepare('DELETE FROM share_user_danmaku WHERE share_user_id=?').bind(id),
          ...dmIds.map(dmId =>
            env.DB.prepare('INSERT OR IGNORE INTO share_user_danmaku(share_user_id, danmaku_source_id) VALUES(?, ?)').bind(id, dmId),
          ),
        ])
      }
      if ((enabled === 0 && user.enabled === 1) || (body.password !== undefined && String(body.password) !== '')) {
        await revokeAllShareSessions(env, id)
      }
      const updated = (await env.DB.prepare('SELECT * FROM share_users WHERE id=?').bind(id).first<ShareUserRow>())!
      return jsonOK(await buildShareUserView(env, updated, origin, true))
    }
    if (req.method === 'DELETE') {
      if (user.is_admin === 1) {
        return jsonErr(400, '管理员自用账号受保护，不能直接删除；如需删除请先取消管理员自用标记')
      }
      await revokeAllShareSessions(env, id)
      await env.DB.batch([
        env.DB.prepare('DELETE FROM share_favorites WHERE share_user_id=?').bind(id),
        env.DB.prepare('DELETE FROM user_node_quality WHERE share_user_id=?').bind(id),
        env.DB.prepare('DELETE FROM share_user_danmaku WHERE share_user_id=?').bind(id),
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
  if ((tail === 'history' || tail.startsWith('history/')) && (req.method === 'DELETE' || req.method === 'POST')) {
    return jsonOK({ deleted: 0, updated: true, played: false })
  }
  if (tail === 'favorites' || tail.startsWith('favorites/')) {
    return handleShareFavoritesAction(req, env, user, tail.slice('favorites'.length).replace(/^\/+/, ''))
  }
  if (tail === 'kick' && req.method === 'POST') {
    const revoked = await revokeAllShareSessions(env, id)
    return jsonOK({ revoked })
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
  if (tail === 'reset-danmaku-token' && req.method === 'POST') {
    await env.DB.prepare('UPDATE share_users SET danmaku_token=?, updated_at=CURRENT_TIMESTAMP WHERE id=?').bind(randomHex(16), id).run()
    const updated = (await env.DB.prepare('SELECT * FROM share_users WHERE id=?').bind(id).first<ShareUserRow>())!
    return jsonOK(await buildShareUserView(env, updated, origin, true))
  }
  if (tail === 'admin-owner' && req.method === 'POST') {
    const body = await readJsonBody<{ is_admin?: boolean; all_sites?: boolean }>(req)
    const isAdmin = body.is_admin === undefined ? 1 : body.is_admin ? 1 : 0
    const allSites = body.all_sites === undefined ? user.all_sites : body.all_sites ? 1 : 0
    if (isAdmin === 1) {
      await env.DB.prepare('UPDATE share_users SET is_admin=0 WHERE id<>?').bind(id).run()
    }
    await env.DB.prepare('UPDATE share_users SET is_admin=?, all_sites=?, updated_at=CURRENT_TIMESTAMP WHERE id=?').bind(isAdmin, allSites, id).run()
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
    const resetDay = Math.min(28, Math.max(0, Number(body.traffic_reset_day) || 0))
    const maxDevices = Math.min(100, Math.max(0, Number(body.max_devices) || 0))
    const speedLimit = Math.min(100000, Math.max(0, Number(body.speed_limit) || 0))
    const expiresAt = String(body.expires_at || '').trim()
    if (!isValidDateString(expiresAt)) return jsonErr(400, '兑换码有效期格式应为 YYYY-MM-DD')
    const siteIds = Array.isArray(body.site_ids) ? body.site_ids.map(Number).filter(n => n > 0) : []
    const note = String(body.note || '').trim().slice(0, 120)
    const created = []
    for (let i = 0; i < count; i++) {
      const code = generateRedeemCode()
      const res = await env.DB.prepare(
        `INSERT INTO share_redeem_codes(code, kind, days, traffic_quota, traffic_reset_day, max_devices, speed_limit, sites_json, expires_at, note, status)
         VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'unused')`,
      )
        .bind(code, kind, days, quota, resetDay, maxDevices, speedLimit, JSON.stringify(siteIds), expiresAt, note)
        .run()
      created.push({
        id: Number(res.meta?.last_row_id || 0),
        code,
        kind,
        days,
        traffic_quota: quota,
        traffic_reset_day: resetDay,
        max_devices: maxDevices,
        speed_limit: speedLimit,
        site_ids: siteIds,
        expires_at: expiresAt,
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
  const rlKey = `redeem|${clientIPFromRequest(req)}`
  const rl = await checkAuthRateLimit(env, rlKey)
  if (!rl.allowed) return jsonOK({ error: '尝试次数过多，请稍后再试', retry_after_seconds: rl.retryAfterSec }, 429)

  const body = await readJsonBody<{ code?: string; username?: string; password?: string }>(req)
  const code = String(body.code || '').trim().toUpperCase()
  const username = String(body.username || '').trim()
  const password = String(body.password || '')
  if (!code || !username || /\s/.test(username) || username.length > 64 || password.length < 4 || password.length > 128) {
    await recordAuthFailure(env, rlKey)
    return jsonErr(400, '请完整填写卡密、有效用户名和密码（4–128 位）')
  }

  // Validate redeem code BEFORE checking username collisions so attackers cannot enumerate admin/share usernames.
  const item = await env.DB.prepare(`SELECT * FROM share_redeem_codes WHERE code=? AND status='unused' AND kind='register'`)
    .bind(code)
    .first<Record<string, unknown>>()
  if (!item) {
    const fail = await recordAuthFailure(env, rlKey)
    if (fail.blocked) return jsonOK({ error: '尝试次数过多，请稍后再试', retry_after_seconds: fail.retryAfterSec }, 429)
    return jsonErr(400, '开号兑换码无效或已使用')
  }
  if (isDateExpired(String(item.expires_at || ''))) {
    await recordAuthFailure(env, rlKey)
    return jsonErr(400, '该兑换码已过使用期限')
  }

  const dupAdmin = await env.DB.prepare('SELECT id FROM users WHERE LOWER(username)=LOWER(?)').bind(username).first()
  const dupShare = await env.DB.prepare('SELECT id FROM share_users WHERE LOWER(username)=LOWER(?)').bind(username).first()
  if (dupAdmin || dupShare) return jsonErr(409, '该用户名已被占用，请更换')

  // Atomically claim the redeem code before creating the account to eliminate TOCTOU races.
  const nowIso = new Date().toISOString()
  const claim = await env.DB.prepare(
    `UPDATE share_redeem_codes SET status='used', used_by_username=?, used_at=? WHERE id=? AND status='unused'`,
  )
    .bind(username, nowIso, Number(item.id))
    .run()
  if (Number(claim.meta?.changes ?? 0) !== 1) {
    return jsonErr(400, '开号兑换码已被使用')
  }

  const days = Number(item.days || 0)
  const quota = Number(item.traffic_quota || 0)
  const resetDay = Math.min(28, Math.max(0, Number(item.traffic_reset_day) || 0))
  const maxDevices = Math.max(0, Number(item.max_devices) || 0)
  const speedLimit = Math.max(0, Number(item.speed_limit) || 0)
  const siteIds = JSON.parse(String(item.sites_json || '[]')) as number[]
  const expiresAt = days > 0 ? new Date(Date.now() + days * 86400_000).toISOString().slice(0, 10) : ''
  const routePrefix = `/${randomHex(3)}`
  const pwHash = await hashPassword(password)
  const pwCipher = await encryptSecret(password, env.JWT_SECRET)

  let uid = 0
  try {
    const res = await env.DB.prepare(
      `INSERT INTO share_users(username, password_hash, password_ciphertext, route_prefix, enabled, all_sites, expires_at, traffic_quota, traffic_reset_day, max_devices, speed_limit, portal_token, danmaku_token)
       VALUES(?, ?, ?, ?, 1, ?, ?, ?, ?, ?, ?, ?, ?)`,
    )
      .bind(
        username,
        pwHash,
        pwCipher,
        routePrefix,
        siteIds.length === 0 ? 1 : 0,
        expiresAt,
        quota,
        resetDay,
        maxDevices,
        speedLimit,
        randomHex(16),
        randomHex(16),
      )
      .run()
    uid = Number(res.meta?.last_row_id || 0)
  } catch {
    await env.DB.prepare(`UPDATE share_redeem_codes SET status='unused', used_by_username='', used_at='' WHERE id=?`)
      .bind(Number(item.id))
      .run()
    return jsonErr(409, '该用户名已被占用，请更换')
  }

  const stmts = [
    env.DB.prepare(`UPDATE share_redeem_codes SET used_by_user_id=? WHERE id=?`).bind(uid, Number(item.id)),
    ...siteIds.map((sid, idx) =>
      env.DB.prepare('INSERT OR IGNORE INTO share_user_sites(share_user_id, site_id, sort_order) VALUES(?, ?, ?)').bind(uid, sid, idx),
    ),
  ]
  await env.DB.batch(stmts)
  await resetAuthRateLimit(env, rlKey)
  const secret = requireJwtSecret(env)
  const fp = await passwordHashFingerprint(pwHash)
  const jwt = await signJwt({ sub: username, role: 'share', uid, fp, exp: Math.floor(Date.now() / 1000) + 7 * 86400 }, secret)
  const origin = requestOrigin(req, env)
  return jsonOK(
    { username, route_prefix: routePrefix, route_url: `${origin}${routePrefix}/`, share_account: true },
    200,
    { 'Set-Cookie': buildCookie(SHARE_COOKIE_NAME, jwt, 7 * 86400, req) },
  )
}

async function listOrderedUserSites(env: Env, user: ShareUserRow): Promise<SiteRow[]> {
  if (user.all_sites === 1) {
    return (
      await env.DB.prepare(
        `SELECT s.* FROM sites s
         LEFT JOIN share_user_sites sus ON sus.site_id=s.id AND sus.share_user_id=?
         WHERE s.enabled=1
         ORDER BY COALESCE(sus.sort_order, 1000000 + s.sort_order) ASC, s.sort_order ASC, s.id ASC`,
      )
        .bind(user.id)
        .all<SiteRow>()
    ).results
  }
  return (
    await env.DB.prepare(
      `SELECT s.* FROM share_user_sites sus JOIN sites s ON s.id=sus.site_id
       WHERE sus.share_user_id=? ORDER BY sus.sort_order ASC, s.sort_order ASC, s.id ASC`,
    )
      .bind(user.id)
      .all<SiteRow>()
  ).results
}

async function buildShareSelfPayload(env: Env, user: ShareUserRow, origin: string) {
  const view = await buildShareUserView(env, user, origin, false)
  const orderedSites = await listOrderedUserSites(env, user)
  return {
    ...view,
    note: '',
    servers: orderedSites.map((s, idx) => ({
      site_id: s.id,
      name: s.name,
      enabled: s.enabled === 1,
      active: idx === 0,
      direct_stream: s.main_video_stream_mode === 'direct',
      addresses: [user.route_prefix ? `${origin}${user.route_prefix}/` : `${origin}${s.path_prefix}/`],
    })),
  }
}

async function handleShareFavoritesAction(req: Request, env: Env, user: ShareUserRow, subPath: string): Promise<Response> {
  if (!subPath) {
    if (req.method === 'GET') {
      const url = new URL(req.url)
      const siteId = Math.max(0, Number(url.searchParams.get('site_id') || 0) || 0)
      const typeFilter = (url.searchParams.get('type') || '').trim().toLowerCase()
      const q = (url.searchParams.get('q') || '').trim().toLowerCase()
      const limit = Math.min(200, Math.max(1, Number(url.searchParams.get('limit') || 50) || 50))
      const offset = Math.max(0, Number(url.searchParams.get('offset') || 0) || 0)
      const allRows = (
        await env.DB.prepare('SELECT * FROM share_favorites WHERE share_user_id=? ORDER BY favorited_at_ms DESC, id DESC')
          .bind(user.id)
          .all<Record<string, unknown>>()
      ).results
      let movieCount = 0
      let seriesCount = 0
      let episodeCount = 0
      let otherCount = 0
      const siteCounts = new Map<number, { site_id: number; site_name: string; count: number }>()
      for (const r of allRows) {
        const t = String(r.item_type || '').toLowerCase()
        if (t === 'movie') movieCount++
        else if (t === 'series') seriesCount++
        else if (t === 'episode') episodeCount++
        else otherCount++
        const sid = Number(r.site_id || 0)
        if (sid > 0) {
          const prev = siteCounts.get(sid)
          if (prev) prev.count++
          else siteCounts.set(sid, { site_id: sid, site_name: String(r.site_name || `站点 #${sid}`), count: 1 })
        }
      }
      const filtered = allRows.filter(r => {
        if (siteId > 0 && Number(r.site_id || 0) !== siteId) return false
        const t = String(r.item_type || '').toLowerCase()
        if (typeFilter === 'movie' || typeFilter === 'series' || typeFilter === 'episode') {
          if (t !== typeFilter) return false
        } else if (typeFilter === 'other') {
          if (t === 'movie' || t === 'series' || t === 'episode') return false
        }
        if (q) {
          const title = String(r.title || '').toLowerCase()
          const series = String(r.series_name || '').toLowerCase()
          if (!title.includes(q) && !series.includes(q)) return false
        }
        return true
      })
      const items = filtered.slice(offset, offset + limit).map(r => ({
        id: Number(r.id),
        media_key: String(r.media_key || ''),
        site_id: Number(r.site_id || 0),
        site_name: String(r.site_name || ''),
        item_id: String(r.item_id || ''),
        item_type: String(r.item_type || ''),
        title: String(r.title || ''),
        series_name: String(r.series_name || ''),
        season_number: Number(r.season_number || 0),
        episode_number: Number(r.episode_number || 0),
        production_year: Number(r.production_year || 0),
        favorited_at_ms: Number(r.favorited_at_ms || 0),
        favorited_at: Number(r.favorited_at_ms || 0) > 0 ? new Date(Number(r.favorited_at_ms)).toISOString() : '',
      }))
      return jsonOK({
        items,
        total: filtered.length,
        summary: {
          total_items: allRows.length,
          movie_count: movieCount,
          series_count: seriesCount,
          episode_count: episodeCount,
          other_count: otherCount,
        },
        sites: Array.from(siteCounts.values()).sort((a, b) => b.count - a.count || a.site_id - b.site_id),
        isolate_watch_history: Number(user.isolate_watch_history || 0) === 1,
      })
    }
    if (req.method === 'DELETE') {
      const url = new URL(req.url)
      const rawSite = (url.searchParams.get('site_id') || '').trim()
      let siteId = 0
      if (rawSite !== '') {
        siteId = Number(rawSite)
        if (!Number.isInteger(siteId) || siteId <= 0) return jsonErr(400, '无效的 site_id 参数')
      }
      const res =
        siteId > 0
          ? await env.DB.prepare('DELETE FROM share_favorites WHERE share_user_id=? AND site_id=?').bind(user.id, siteId).run()
          : await env.DB.prepare('DELETE FROM share_favorites WHERE share_user_id=?').bind(user.id).run()
      return jsonOK({ deleted: Number(res.meta?.changes ?? 0) })
    }
    return jsonErr(405, 'method not allowed')
  }
  const recordId = Number(subPath)
  if (!Number.isInteger(recordId) || recordId <= 0) return jsonErr(404, 'not found')
  if (req.method !== 'DELETE') return jsonErr(405, 'method not allowed')
  const res = await env.DB.prepare('DELETE FROM share_favorites WHERE id=? AND share_user_id=?').bind(recordId, user.id).run()
  if (Number(res.meta?.changes ?? 0) === 0) return jsonErr(404, '收藏记录不存在')
  return jsonOK({ deleted: true })
}

export async function handleShareSelf(req: WorkerRequest, env: Env, sub: string): Promise<Response> {
  const origin = requestOrigin(req, env)
  if (sub === 'login' && req.method === 'POST') {
    const rlKey = `share|${clientIPFromRequest(req)}`
    const rl = await checkAuthRateLimit(env, rlKey)
    if (!rl.allowed) return jsonOK({ error: '登录失败次数过多，请稍后再试', retry_after_seconds: rl.retryAfterSec }, 429)

    const body = await readJsonBody<{ username?: string; password?: string }>(req)
    const rawName = String(body.username || '').trim()
    const u = await env.DB.prepare('SELECT * FROM share_users WHERE LOWER(username)=LOWER(?)')
      .bind(rawName)
      .first<ShareUserRow>()
    if (!u) {
      // Do not increment share login lockout when the username matches an admin
      // account so unified login fallback cannot lock out the administrator.
      const isAdminName = await env.DB.prepare('SELECT id FROM users WHERE LOWER(username)=LOWER(?)').bind(rawName).first()
      if (!isAdminName) {
        const fail = await recordAuthFailure(env, rlKey)
        if (fail.blocked) return jsonOK({ error: '登录失败次数过多，请稍后再试', retry_after_seconds: fail.retryAfterSec }, 429)
      }
      return jsonOK({ error: 'not a share account', share_account: false }, 404)
    }
    if (!(await verifyPassword(String(body.password || ''), u.password_hash))) {
      const fail = await recordAuthFailure(env, rlKey)
      if (fail.blocked) return jsonOK({ error: '登录失败次数过多，请稍后再试', retry_after_seconds: fail.retryAfterSec }, 429)
      return jsonErr(401, '用户名或密码错误')
    }
    if (u.enabled === 0) {
      return jsonErr(403, '该分享账号已被停用，请联系管理员')
    }
    await resetAuthRateLimit(env, rlKey)
    const secret = requireJwtSecret(env)
    const fp = await passwordHashFingerprint(u.password_hash)
    const jwt = await signJwt({ sub: u.username, role: 'share', uid: u.id, fp, exp: Math.floor(Date.now() / 1000) + 7 * 86400 }, secret)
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
  if (user.enabled === 0 && (req.method === 'POST' || req.method === 'PUT' || req.method === 'DELETE' || req.method === 'PATCH')) {
    return jsonErr(403, '该分享账号已被停用，无法修改设置')
  }

  if (!sub && req.method === 'GET') {
    return jsonOK(await buildShareSelfPayload(env, user, origin))
  }
  if (sub === 'sites/order' && req.method === 'PUT') {
    const body = await readJsonBody<{ site_ids?: number[] }>(req)
    const allowedSites = await listOrderedUserSites(env, user)
    const allowedSet = new Set(allowedSites.map(s => s.id))
    const ids = Array.isArray(body.site_ids) ? Array.from(new Set(body.site_ids.map(Number).filter(n => allowedSet.has(n)))) : []
    let revokedCount = 0
    if (ids.length > 0) {
      await env.DB.batch(
        ids.map((sid, idx) =>
          env.DB.prepare(
            `INSERT INTO share_user_sites(share_user_id, site_id, sort_order) VALUES(?, ?, ?)
             ON CONFLICT(share_user_id, site_id) DO UPDATE SET sort_order=excluded.sort_order`,
          ).bind(user.id, sid, idx),
        ),
      )
      // Revoke stale Emby sessions pinned to other sites when switching primary site.
      const primarySiteId = ids[0]
      const stale = await env.DB.prepare('SELECT token_hash, egress_node_id FROM share_user_sessions WHERE share_user_id=? AND site_id<>?')
        .bind(user.id, primarySiteId)
        .all<{ token_hash: string; egress_node_id: number }>()
      if (stale.results.length > 0) {
        revokedCount = stale.results.length
        const nowMs = Date.now()
        await env.DB.batch([
          ...stale.results.map(s =>
            env.DB.prepare('INSERT OR REPLACE INTO edge_revoked_sessions(token_hash, revoked_at_ms) VALUES(?, ?)').bind(s.token_hash, nowMs),
          ),
          env.DB.prepare('DELETE FROM share_user_sessions WHERE share_user_id=? AND site_id<>?').bind(user.id, primarySiteId),
        ])
        for (const s of stale.results) {
          if (s.egress_node_id > 0) await pushEdgeCtrl(env, s.egress_node_id, 'revoke_session', { rv: s.token_hash })
        }
      }
    }
    const payload = await buildShareSelfPayload(env, user, origin)
    return jsonOK({ ...payload, revoked: revokedCount, draining: 0, seamless: revokedCount === 0 ? 1 : 0 })
  }
  if (sub === 'kick' && req.method === 'POST') {
    const revoked = await revokeAllShareSessions(env, user.id)
    return jsonOK({ revoked })
  }
  if (sub.startsWith('sessions/') && sub.endsWith('/kick') && req.method === 'POST') {
    const sid = sub.slice('sessions/'.length, -'/kick'.length)
    const row = await env.DB.prepare('SELECT token_hash, egress_node_id FROM share_user_sessions WHERE share_user_id=? AND token_hash=?')
      .bind(user.id, sid)
      .first<{ token_hash: string; egress_node_id: number }>()
    if (!row) return jsonErr(404, '会话不存在')
    await env.DB.batch([
      env.DB.prepare('INSERT OR REPLACE INTO edge_revoked_sessions(token_hash, revoked_at_ms) VALUES(?, ?)').bind(sid, Date.now()),
      env.DB.prepare('DELETE FROM share_user_sessions WHERE token_hash=?').bind(sid),
    ])
    if (row.egress_node_id > 0) await pushEdgeCtrl(env, row.egress_node_id, 'revoke_session', { rv: sid })
    return jsonOK({ revoked: true })
  }
  if (sub === 'password' && req.method === 'POST') {
    const rlKey = `share_pw|${clientIPFromRequest(req)}`
    const rl = await checkAuthRateLimit(env, rlKey)
    if (!rl.allowed) return jsonOK({ error: '尝试次数过多，请稍后再试', retry_after_seconds: rl.retryAfterSec }, 429)
    const body = await readJsonBody<{ current_password?: string; new_password?: string }>(req)
    if (!(await verifyPassword(String(body.current_password || ''), user.password_hash))) {
      const fail = await recordAuthFailure(env, rlKey)
      if (fail.blocked) return jsonOK({ error: '尝试次数过多，请稍后再试', retry_after_seconds: fail.retryAfterSec }, 429)
      return jsonErr(403, '当前密码不正确')
    }
    await resetAuthRateLimit(env, rlKey)
    const nextPw = String(body.new_password || '')
    if (nextPw.length < 4 || nextPw.length > 128) return jsonErr(400, '新密码长度应为 4–128 位')
    const pwHash = await hashPassword(nextPw)
    const pwCipher = await encryptSecret(nextPw, env.JWT_SECRET)
    await env.DB.prepare('UPDATE share_users SET password_hash=?, password_ciphertext=?, updated_at=CURRENT_TIMESTAMP WHERE id=?')
      .bind(pwHash, pwCipher, user.id)
      .run()
    await revokeAllShareSessions(env, user.id)
    const secret = requireJwtSecret(env)
    const fp = await passwordHashFingerprint(pwHash)
    const jwt = await signJwt({ sub: user.username, role: 'share', uid: user.id, fp, exp: Math.floor(Date.now() / 1000) + 7 * 86400 }, secret)
    return jsonOK({ changed: true }, 200, {
      'Set-Cookie': buildCookie(SHARE_COOKIE_NAME, jwt, 7 * 86400, req),
    })
  }
  if (sub === 'redeem' && req.method === 'POST') {
    if (user.enabled === 0) return jsonErr(403, '账号已停用，无法兑换续期码')
    const rlKey = `share_redeem|${clientIPFromRequest(req)}`
    const rl = await checkAuthRateLimit(env, rlKey)
    if (!rl.allowed) return jsonOK({ error: '尝试次数过多，请稍后再试', retry_after_seconds: rl.retryAfterSec }, 429)
    const body = await readJsonBody<{ code?: string }>(req)
    const code = String(body.code || '').trim().toUpperCase()
    const item = await env.DB.prepare(`SELECT * FROM share_redeem_codes WHERE code=? AND status='unused' AND kind='renew'`)
      .bind(code)
      .first<Record<string, unknown>>()
    if (!item) {
      const fail = await recordAuthFailure(env, rlKey)
      if (fail.blocked) return jsonOK({ error: '尝试次数过多，请稍后再试', retry_after_seconds: fail.retryAfterSec }, 429)
      return jsonErr(400, '续期兑换码无效或已使用')
    }
    await resetAuthRateLimit(env, rlKey)
    if (isDateExpired(String(item.expires_at || ''))) return jsonErr(400, '该兑换码已过使用期限')

    // Atomically claim the code before applying benefits.
    const claim = await env.DB.prepare(
      `UPDATE share_redeem_codes SET status='used', used_by_user_id=?, used_by_username=?, used_at=? WHERE id=? AND status='unused'`,
    )
      .bind(user.id, user.username, new Date().toISOString(), Number(item.id))
      .run()
    if (Number(claim.meta?.changes ?? 0) !== 1) {
      return jsonErr(400, '该兑换码已被使用')
    }

    const days = Number(item.days || 0)
    const nextQuota = Number(item.traffic_quota || 0) > 0 ? Number(item.traffic_quota) : user.traffic_quota
    const nextResetDay = Number(item.traffic_reset_day || 0) > 0 ? Number(item.traffic_reset_day) : user.traffic_reset_day
    const nextMaxDev = Number(item.max_devices || 0) > 0 ? Number(item.max_devices) : user.max_devices
    const nextSpeed = Number(item.speed_limit || 0) > 0 ? Number(item.speed_limit) : user.speed_limit
    const nextUsed = Number(item.traffic_quota || 0) > 0 && user.traffic_quota > 0 && user.traffic_used >= user.traffic_quota ? 0 : user.traffic_used
    let nextExp = user.expires_at
    if (days > 0 && user.expires_at !== '') {
      let base = Date.now()
      const cur = Date.parse(user.expires_at)
      if (!Number.isNaN(cur) && cur > base) base = cur
      nextExp = new Date(base + days * 86400_000).toISOString().slice(0, 10)
    }
    const siteIds = JSON.parse(String(item.sites_json || '[]')) as number[]
    await env.DB.batch([
      env.DB.prepare(
        'UPDATE share_users SET expires_at=?, traffic_quota=?, traffic_used=?, traffic_reset_day=?, max_devices=?, speed_limit=?, updated_at=CURRENT_TIMESTAMP WHERE id=?',
      ).bind(nextExp, nextQuota, nextUsed, nextResetDay, nextMaxDev, nextSpeed, user.id),
      ...siteIds.map((sid, idx) =>
        env.DB.prepare('INSERT OR IGNORE INTO share_user_sites(share_user_id, site_id, sort_order) VALUES(?, ?, ?)').bind(user.id, sid, 100 + idx),
      ),
    ])
    const updated = (await env.DB.prepare('SELECT * FROM share_users WHERE id=?').bind(user.id).first<ShareUserRow>())!
    return jsonOK({
      ...(await buildShareSelfPayload(env, updated, origin)),
      redeem_summary: `已兑换：${days > 0 ? `+${days}天` : ''}${Number(item.traffic_quota || 0) > 0 ? ` / 额度 ${formatBytes(nextQuota)}` : ''}`.replace(/^已兑换：\s*\/\s*/, '已兑换：'),
    })
  }
  if (sub === 'history' && req.method === 'GET') {
    return jsonOK({
      items: [],
      total: 0,
      summary: { total_items: 0, watching_count: 0, played_count: 0, total_watched_seconds: 0 },
      sites: [],
      isolate_watch_history: Number(user.isolate_watch_history || 0) === 1,
    })
  }
  if ((sub === 'history' || sub.startsWith('history/')) && (req.method === 'DELETE' || req.method === 'POST')) {
    return jsonOK({ deleted: 0, updated: true, played: false })
  }
  if (sub === 'favorites' || sub.startsWith('favorites/')) {
    return handleShareFavoritesAction(req, env, user, sub.slice('favorites'.length).replace(/^\/+/, ''))
  }
  return jsonErr(404, 'not found')
}
