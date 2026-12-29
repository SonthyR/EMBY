import { loadClientBranding, rewriteBrandingJsonText, shouldRewriteBrandingMetadata, tryServeBrandingIcon } from './branding.ts'
import { decryptSecret, encryptSecret, randomHex, sealEdgeEgressTicket, sealEdgePlaybackTicket, sha256Hex } from './crypto.ts'
import { getKvConfig } from './db.ts'
import { classifyRequestISP, getEdgeNodeWithToken, resolveForcedEdgeNode } from './edges.ts'
import { clientIPFromRequest, clientRegionFromRequest, joinOriginPath, jsonErr } from './http.ts'
import { shareUserStatus } from './shares.ts'
import type { Env, ExecutionContextLike, ShareUserRow, SiteRow, WorkerRequest } from './types.ts'
import { EDGE_EGRESS_MARKER_HEADER, EDGE_EGRESS_PATH, EDGE_EGRESS_TICKET_HEADER, EDGE_TICKET_PATH_PREFIX } from './types.ts'

const HOP_BY_HOP = new Set([
  'connection',
  'keep-alive',
  'proxy-authenticate',
  'proxy-authorization',
  'te',
  'trailer',
  'transfer-encoding',
  'upgrade',
  'host',
  'cf-connecting-ip',
  'cf-ipcountry',
  'cf-ray',
  'cf-visitor',
])

function isVideoPlaybackPath(path: string): boolean {
  const p = path.toLowerCase()
  if (p.includes('/images/') || p.includes('/subtitles/') || p.includes('/playbackinfo')) return false
  return (
    p.includes('/videos/') ||
    p.includes('/audio/') ||
    p.endsWith('/stream') ||
    /\/videos\/[^/]+\/stream(\.[a-z0-9]+)?$/i.test(p) ||
    p.includes('/original') ||
    p.includes('/download')
  )
}

function buildImageCacheKey(siteId: number, strippedPath: string, url: URL): Request {
  const keys = ['tag', 'maxwidth', 'maxheight', 'width', 'height', 'quality', 'fillwidth', 'fillheight', 'format', 'blur', 'percentplayed', 'unplayedcount']
  const out = new URLSearchParams()
  for (const key of keys) {
    for (const [k, v] of url.searchParams.entries()) {
      if (k.toLowerCase() === key && v !== '') {
        out.set(key, v)
        break
      }
    }
  }
  return new Request(`https://yundu-cache.internal/site-${siteId}${strippedPath}?${out.toString()}`)
}

function isTaggedImagePath(url: URL): boolean {
  return url.pathname.toLowerCase().includes('/items/') && url.pathname.toLowerCase().includes('/images/') && url.searchParams.has('tag')
}

function extractEmbyToken(req: Request, url: URL): string {
  const h = req.headers.get('X-Emby-Token') || req.headers.get('X-MediaBrowser-Token')
  if (h) return h.trim()
  const auth = req.headers.get('X-Emby-Authorization') || req.headers.get('Authorization') || ''
  const m = auth.match(/Token="?([^",\s]+)"?/i)
  if (m) return m[1]
  for (const [k, v] of url.searchParams.entries()) {
    const kl = k.toLowerCase()
    if ((kl === 'api_key' || kl === 'apikey' || kl === 'x-emby-token' || kl === 'x-mediabrowser-token') && v.trim()) {
      return v.trim()
    }
  }
  return ''
}

function rewriteTokenHeaders(headers: Headers, targetUrl: URL, oldToken: string, newToken: string): void {
  if (!oldToken || !newToken || oldToken === newToken) return
  for (const name of ['X-Emby-Token', 'X-MediaBrowser-Token']) {
    if (headers.get(name)?.trim() === oldToken) headers.set(name, newToken)
  }
  for (const name of ['X-Emby-Authorization', 'Authorization']) {
    const val = headers.get(name)
    if (val && val.includes(oldToken)) {
      headers.set(name, val.replaceAll(oldToken, newToken))
    }
  }
  const updates: Array<[string, string]> = []
  for (const [k, v] of targetUrl.searchParams.entries()) {
    const kl = k.toLowerCase()
    if ((kl === 'api_key' || kl === 'apikey' || kl === 'x-emby-token' || kl === 'x-mediabrowser-token') && v === oldToken) {
      updates.push([k, newToken])
    }
  }
  for (const [k, v] of updates) {
    targetUrl.searchParams.set(k, v)
  }
}

function isDownloadRequest(strippedPath: string, url: URL): boolean {
  let decoded = strippedPath
  for (let i = 0; i < 3; i++) {
    try {
      const next = decodeURIComponent(decoded)
      if (next === decoded) break
      decoded = next
    } catch {
      break
    }
  }
  const lower = decoded.toLowerCase()
  if (/(^|\/)(download|file)(\/|$)/.test(lower) || lower.includes('/items/') && lower.endsWith('/file')) {
    return true
  }
  for (const [k, v] of url.searchParams.entries()) {
    if (k.toLowerCase() === 'download' && (v.toLowerCase() === 'true' || v === '1')) {
      return true
    }
  }
  return false
}

function matchesClientFilter(req: Request, cfg: { mode?: string; rules?: string[] }): boolean {
  const mode = (cfg?.mode || 'off').toLowerCase()
  const rules = Array.isArray(cfg?.rules) ? cfg.rules.map(r => String(r || '').trim().toLowerCase()).filter(Boolean) : []
  if (mode !== 'whitelist' && mode !== 'blacklist') return true
  if (rules.length === 0) return mode !== 'whitelist'
  const ua = (req.headers.get('User-Agent') || '').toLowerCase()
  const auth = (req.headers.get('X-Emby-Authorization') || req.headers.get('Authorization') || '').toLowerCase()
  const client = auth.match(/client="?([^",]+)"?/i)?.[1] || ''
  const device = auth.match(/device="?([^",]+)"?/i)?.[1] || ''
  const haystack = `${ua} ${client} ${device}`
  const matched = rules.some(rule => haystack.includes(rule))
  return mode === 'whitelist' ? matched : !matched
}

export function isShareEmbyRequestAllowed(method: string, rawPath: string, headers: Headers, searchParams: URLSearchParams): boolean {
  for (const h of ['X-HTTP-Method-Override', 'X-Method-Override', 'X-HTTP-Method']) {
    if ((headers.get(h) || '').trim() !== '') return false
  }
  for (const [k, v] of searchParams.entries()) {
    const lk = k.trim().toLowerCase()
    if ((lk === '_method' || lk === 'x-http-method-override') && v.trim() !== '') return false
  }
  const lowerRaw = rawPath.toLowerCase()
  if (lowerRaw.includes('%2f') || lowerRaw.includes('%5c') || lowerRaw.includes('%2e') || rawPath.includes('\\') || rawPath.includes('..') || rawPath.includes('\0')) {
    return false
  }
  const segs: string[] = []
  for (const part of rawPath.split('/')) {
    if (!part || part === '.') continue
    if (part === '..') return false
    segs.push(part.toLowerCase())
  }
  let prefixCount = 0
  while (segs.length > 0 && (segs[0] === 'emby' || segs[0] === 'jellyfin')) {
    prefixCount++
    if (prefixCount > 1) return false
    segs.shift()
  }
  const norm = '/' + segs.join('/')
  const upperMethod = method.toUpperCase()
  if (upperMethod === 'GET' || upperMethod === 'HEAD' || upperMethod === 'OPTIONS') {
    if (norm === '/users' || norm === '/users/query' || norm === '/sessions') return false
    const adminPrefixes = [
      '/system/configuration',
      '/system/logs',
      '/system/activitylog',
      '/system/endpoint',
      '/system/storage',
      '/library/virtualfolders',
      '/library/physicalpaths',
      '/library/mediafolders',
      '/auth/keys',
      '/auth/providers',
      '/apikeys',
      '/environment',
      '/scheduledtasks',
      '/plugins',
      '/devices',
      '/backup',
      '/packages',
      '/connect',
      '/dlna',
      '/encoding',
      '/transcoding',
    ]
    for (const prefix of adminPrefixes) {
      if (norm === prefix || norm.startsWith(prefix + '/')) return false
    }
    return true
  }
  if (upperMethod === 'POST') {
    const allowedPost = new Set([
      '/sessions/capabilities',
      '/sessions/capabilities/full',
      '/sessions/playing',
      '/sessions/playing/progress',
      '/sessions/playing/stopped',
      '/sessions/playing/ping',
      '/videos/activeencodings/ping',
      '/hls/ping',
      '/livestreams/open',
      '/livestreams/close',
    ])
    if (allowedPost.has(norm)) return true
    if (segs.length === 3 && segs[0] === 'items' && segs[2] === 'playbackinfo') return true
    if (segs.length === 5 && segs[0] === 'users' && segs[2] === 'items' && segs[4] === 'playbackinfo') return true
    return false
  }
  if (upperMethod === 'DELETE') {
    return norm === '/videos/activeencodings'
  }
  return false
}

function isPublicShareReadPath(method: string, rawPath: string): boolean {
  const m = method.toUpperCase()
  if (m !== 'GET' && m !== 'HEAD') return false
  const lower = rawPath.toLowerCase().replace(/^\/(?:emby|jellyfin)(?=\/|$)/, '').replace(/\/+$/, '') || '/'
  return lower === '/system/info/public' || lower === '/users/public' || lower.startsWith('/branding/') || lower === '/system/ping'
}

export async function tryHandleEmbyProxy(
  req: WorkerRequest,
  env: Env,
  ctx?: ExecutionContextLike,
): Promise<Response | null> {
  const url = new URL(req.url)
  const pathname = url.pathname

  // 1. Match personal share route (/alice/...) or direct site path (/emby/...)
  const firstSeg = pathname.split('/').filter(Boolean)[0]
  const seg = firstSeg ? '/' + firstSeg : ''
  if (!seg || seg === '/api' || seg === '/dm' || seg === '/assets' || seg === '/app') return null

  let site: SiteRow | null = null
  let shareUser: ShareUserRow | null = null
  let sharePreferredAccountId = 0
  let strippedPath = pathname

  const matchedShare = await env.DB.prepare('SELECT * FROM share_users WHERE route_prefix=?').bind(seg).first<ShareUserRow>()
  if (matchedShare) {
    shareUser = matchedShare
    if (shareUserStatus(shareUser) !== 'active') {
      return jsonErr(403, '分享账号已停用、过期或流量已耗尽')
    }
    strippedPath = pathname.slice(seg.length) || '/'
    if (shareUser.all_sites === 1) {
      const assigned = await env.DB.prepare(
        `SELECT s.*, COALESCE(sus.site_account_id, 0) AS preferred_account_id
         FROM sites s
         LEFT JOIN share_user_sites sus ON sus.site_id=s.id AND sus.share_user_id=?
         WHERE s.enabled=1
         ORDER BY COALESCE(sus.sort_order, 1000000 + s.sort_order) ASC, s.sort_order ASC, s.id ASC
         LIMIT 1`,
      )
        .bind(shareUser.id)
        .first<SiteRow & { preferred_account_id?: number }>()
      if (assigned) {
        site = assigned
        sharePreferredAccountId = Number(assigned.preferred_account_id || 0)
      }
    } else {
      const assigned = await env.DB.prepare(
        `SELECT s.*, sus.site_account_id AS preferred_account_id FROM share_user_sites sus JOIN sites s ON s.id=sus.site_id
         WHERE sus.share_user_id=? AND s.enabled=1 ORDER BY sus.sort_order ASC, s.sort_order ASC LIMIT 1`,
      )
        .bind(shareUser.id)
        .first<SiteRow & { preferred_account_id?: number }>()
      if (assigned) {
        site = assigned
        sharePreferredAccountId = Number(assigned.preferred_account_id || 0)
      }
    }
    if (!site) return jsonErr(503, '暂无可用源站服务器')
  } else {
    const matchedSite = await env.DB.prepare(`SELECT * FROM sites WHERE path_prefix=? OR (public_host<>'' AND LOWER(public_host)=LOWER(?)) LIMIT 1`)
      .bind(seg, url.hostname)
      .first<SiteRow>()
    if (!matchedSite) return null
    site = matchedSite
    if (site.path_prefix && (pathname === site.path_prefix || pathname.startsWith(site.path_prefix + '/'))) {
      strippedPath = pathname.slice(site.path_prefix.length) || '/'
    }
  }

  if (site.enabled !== 1) {
    return jsonErr(503, '站点已停用')
  }

  if (site.traffic_quota > 0 && site.traffic_used >= site.traffic_quota) {
    return jsonErr(403, '该站点本期流量额度已耗尽')
  }

  // Enforce global non-mainland & per-ISP access blocks
  const ispInfo = classifyRequestISP(req)
  const ispBlocks = await env.DB.prepare(`SELECT isp_group, block_connect FROM isp_group_settings WHERE isp_group IN ('non_mainland', ?)`)
    .bind(ispInfo.group)
    .all<{ isp_group: string; block_connect: number }>()
  for (const row of ispBlocks.results) {
    if (row.isp_group === 'non_mainland' && row.block_connect === 1 && ispInfo.nonMainland) {
      return jsonErr(403, '管理员已禁止非中国大陆线路连接')
    }
    if (row.isp_group === ispInfo.group && row.block_connect === 1) {
      return jsonErr(403, '当前运营商线路已被管理员禁止访问')
    }
  }

  // Enforce global client User-Agent / Emby client filter
  const clientFilterCfg = await getKvConfig<{ mode?: string; rules?: string[] }>(env.DB, 'client_filter', { mode: 'off', rules: [] })
  if (!matchesClientFilter(req, clientFilterCfg)) {
    return jsonErr(403, '当前客户端不在允许访问列表中')
  }

  // Block offline downloads when enabled (handles /Download, /File, ?download=true, and percent-encoding)
  if (site.block_download === 1 && isDownloadRequest(strippedPath, url)) {
    return jsonErr(403, '该站点已禁止离线下载')
  }

  // Client branding: serve unified brand icon / user avatar directly from CF Worker (0 edge hops!)
  const branding = await loadClientBranding(env.DB)
  const isShareScoped = Boolean(shareUser)
  const brandedIconResp = tryServeBrandingIcon(req, url, strippedPath, branding, isShareScoped)
  if (brandedIconResp) return brandedIconResp

  // 2. STRICT FAIL-CLOSED: Resolve bound edge node — NEVER direct-fetch origin from CF!
  const clientToken = extractEmbyToken(req, url)
  const clientTokenHash = clientToken ? await sha256Hex(clientToken) : ''
  let lockedNodeId = site.edge_pinned_node_id
  let upstreamToken = clientToken
  const isLoginRequest = req.method === 'POST' && strippedPath.toLowerCase().endsWith('/users/authenticatebyname')

  if (shareUser && !isLoginRequest) {
    if (!clientTokenHash) {
      if (!isPublicShareReadPath(req.method, strippedPath)) {
        return jsonErr(401, '请先登录分享账号')
      }
    } else if (!isShareEmbyRequestAllowed(req.method, strippedPath, req.headers, url.searchParams)) {
      return jsonErr(403, '分享账号禁止执行该修改或管理操作')
    }
  }

  if (shareUser && clientTokenHash && !isLoginRequest) {
    // Bind session strictly to the active site_id so switching sites can NEVER leak
    // Site A's upstream Emby AccessToken to Site B!
    const sess = await env.DB.prepare(
      'SELECT upstream_token_ciphertext, egress_node_id, last_seen_at FROM share_user_sessions WHERE token_hash=? AND share_user_id=? AND site_id=?',
    )
      .bind(clientTokenHash, shareUser.id, site.id)
      .first<{ upstream_token_ciphertext: string; egress_node_id: number; last_seen_at: string }>()
    if (!sess) {
      // Fail closed: revoked/kicked, cross-site, or unknown tokens must never reach the origin.
      return jsonErr(401, '会话已失效、已切服或已被下线，请重新登录')
    }
    if (sess.egress_node_id > 0 && lockedNodeId <= 0) lockedNodeId = sess.egress_node_id
    if (sess.upstream_token_ciphertext) {
      const dec = await decryptSecret(sess.upstream_token_ciphertext, env.JWT_SECRET).catch(() => '')
      if (!dec) return jsonErr(401, '会话凭据已失效，请重新登录')
      upstreamToken = dec
    }
    // Throttle last_seen_at D1 write to >= 5 min to preserve D1 free-tier quota!
    const lastTs = Date.parse(sess.last_seen_at || '')
    if (Number.isNaN(lastTs) || Date.now() - lastTs >= 5 * 60 * 1000) {
      const updatePromise = env.DB.prepare('UPDATE share_user_sessions SET last_seen_at=? WHERE token_hash=?')
        .bind(new Date().toISOString(), clientTokenHash)
        .run()
      if (ctx) ctx.waitUntil(updatePromise)
      else await updatePromise
    }
  }

  const edge =
    lockedNodeId > 0
      ? await getEdgeNodeWithToken(env, lockedNodeId).then(r => (r && r.online && r.token && r.publicURL ? r : null))
      : await resolveForcedEdgeNode(env, 0, req)

  if (!edge) {
    return jsonErr(503, '当前绑定的从机离线或不可用，CF 主控已拦截请求（绝不回落 CF IP 直连源站）')
  }

  // Build upstream target URL (strict origin confinement + base path preservation)
  const originBase = new URL(site.target_url)
  let targetUrl: URL
  try {
    targetUrl = joinOriginPath(site.target_url, strippedPath, url.search)
  } catch (err) {
    return jsonErr(400, err instanceof Error ? err.message : '请求路径不合法')
  }

  // 3. VIDEO PLAYBACK OFFLOAD: 307 Redirect with signed Go-compatible ticket directly to Edge VPS!
  // Zero video bytes ever pass through Cloudflare Workers!
  if ((req.method === 'GET' || req.method === 'HEAD') && isVideoPlaybackPath(strippedPath)) {
    // Enforce concurrent stream limits (per-site and per-share-user)
    if (req.method === 'GET' && (site.max_concurrent_streams > 0 || (shareUser && shareUser.max_concurrent_streams > 0))) {
      const cutoffIso = new Date(Date.now() - 5 * 60 * 1000).toISOString()
      if (shareUser && shareUser.max_concurrent_streams > 0) {
        const uActive = await env.DB.prepare(
          `SELECT COUNT(*) AS cnt FROM share_user_sessions WHERE share_user_id=? AND playing=1 AND token_hash<>? AND last_seen_at>=?`,
        )
          .bind(shareUser.id, clientTokenHash, cutoffIso)
          .first<{ cnt: number }>()
        if (Number(uActive?.cnt || 0) >= shareUser.max_concurrent_streams) {
          return jsonErr(429, `已达到同时播放路数上限（${shareUser.max_concurrent_streams} 路）`)
        }
      }
      if (site.max_concurrent_streams > 0) {
        const sActive = await env.DB.prepare(
          `SELECT COUNT(*) AS cnt FROM share_user_sessions WHERE site_id=? AND playing=1 AND token_hash<>? AND last_seen_at>=?`,
        )
          .bind(site.id, clientTokenHash, cutoffIso)
          .first<{ cnt: number }>()
        if (Number(sActive?.cnt || 0) >= site.max_concurrent_streams) {
          return jsonErr(429, `该站点已达到并发播放路数上限（${site.max_concurrent_streams} 路）`)
        }
      }
    }
    const outHeaders: Record<string, string> = {}
    if (req.headers.get('User-Agent')) outHeaders['User-Agent'] = req.headers.get('User-Agent')!
    if (upstreamToken) outHeaders['X-Emby-Token'] = upstreamToken
    if (req.headers.get('X-Emby-Authorization')) {
      let authHdr = req.headers.get('X-Emby-Authorization')!
      if (clientToken && upstreamToken && clientToken !== upstreamToken) {
        authHdr = authHdr.replaceAll(clientToken, upstreamToken)
      }
      outHeaders['X-Emby-Authorization'] = authHdr
    }
    if (clientToken && upstreamToken && clientToken !== upstreamToken) {
      rewriteTokenHeaders(new Headers(), targetUrl, clientToken, upstreamToken)
    }

    const sealed = await sealEdgePlaybackTicket(edge.token, {
      n: edge.node.id,
      s: site.id,
      u: shareUser?.id || 0,
      th: clientTokenHash,
      cip: clientIPFromRequest(req),
      sp: shareUser?.speed_limit || site.speed_limit || 0,
      t: targetUrl.toString(),
      h: outHeaders,
      fr: site.main_video_stream_mode !== 'direct',
      exp: Math.floor(Date.now() / 1000) + 6 * 3600,
      iat: Math.floor(Date.now() / 1000),
    })
    const redirectURL = `${edge.publicURL.replace(/\/+$/, '')}${EDGE_TICKET_PATH_PREFIX}${sealed}`
    return new Response(null, {
      status: 307,
      headers: {
        Location: redirectURL,
        'Cache-Control': 'private, no-store',
        'X-Yundu-Offload': edge.node.name,
      },
    })
  }

  // 4. Tagged public posters: check Cloudflare Edge Cache first (0 edge hops, 0 D1 reads!)
  const cacheStorage = (globalThis as unknown as { caches?: { default?: Cache } }).caches?.default
  const cacheableImage = req.method === 'GET' && isTaggedImagePath(url) && Boolean(cacheStorage)
  if (cacheableImage && cacheStorage) {
    const cacheKey = buildImageCacheKey(site.id, strippedPath, url)
    const cached = await cacheStorage.match(cacheKey)
    if (cached) return cached
  }

  // 5. Share user login interception (/Users/AuthenticateByName) — swap to source account credentials!
  let overrideBody: string | undefined
  let isShareLogin = false
  if (shareUser && isLoginRequest) {
    const loginPayload = (await req.clone().json().catch(() => ({}))) as { Username?: string; Pw?: string }
    const reqUser = String(loginPayload.Username || '').trim()
    const reqPass = String(loginPayload.Pw || '')
    if (reqUser.toLowerCase() !== shareUser.username.toLowerCase() || !(await verifySharePassword(reqPass, shareUser.password_hash))) {
      return jsonErr(401, '分享账号用户名或密码错误')
    }
    if (shareUser.max_devices > 0) {
      const authHdr = req.headers.get('X-Emby-Authorization') || ''
      const reqDeviceId = authHdr.match(/DeviceId="?([^",]+)"?/i)?.[1] || ''
      const existingSess = await env.DB.prepare('SELECT device_id FROM share_user_sessions WHERE share_user_id=?')
        .bind(shareUser.id)
        .all<{ device_id: string }>()
      const distinctDevices = new Set(existingSess.results.map(r => r.device_id || Math.random().toString()))
      if ((!reqDeviceId || !distinctDevices.has(reqDeviceId)) && existingSess.results.length >= shareUser.max_devices) {
        return jsonErr(403, `已达到最大在线设备数上限（${shareUser.max_devices} 台），请先下线旧设备`)
      }
    }
    let sourceAcc: { username: string; password_ciphertext: string } | null = null
    if (sharePreferredAccountId > 0) {
      sourceAcc = await env.DB.prepare(
        `SELECT username, password_ciphertext FROM site_accounts WHERE id=? AND site_id=? AND password_ciphertext<>'' LIMIT 1`,
      )
        .bind(sharePreferredAccountId, site.id)
        .first<{ username: string; password_ciphertext: string }>()
    }
    if (!sourceAcc) {
      sourceAcc = await env.DB.prepare(
        `SELECT username, password_ciphertext FROM site_accounts WHERE site_id=? AND password_ciphertext<>'' ORDER BY id ASC LIMIT 1`,
      )
        .bind(site.id)
        .first<{ username: string; password_ciphertext: string }>()
    }
    if (!sourceAcc) {
      return jsonErr(503, '该站点未配置可用的源站账号')
    }
    const sourcePass = await decryptSecret(sourceAcc.password_ciphertext, env.JWT_SECRET)
    overrideBody = JSON.stringify({ Username: sourceAcc.username, Pw: sourcePass })
    isShareLogin = true
  }

  // 6. Tunnel control-plane API request through bound Edge VPS (/_yundu/egress)
  const forwardHeaders = new Headers()
  req.headers.forEach((v, k) => {
    if (!HOP_BY_HOP.has(k.toLowerCase())) forwardHeaders.set(k, v)
  })
  if (site.ua_mode === 'custom' && site.custom_user_agent) {
    forwardHeaders.set('User-Agent', site.custom_user_agent)
  }
  if (clientToken && upstreamToken && clientToken !== upstreamToken) {
    rewriteTokenHeaders(forwardHeaders, targetUrl, clientToken, upstreamToken)
  }
  const wantBrandingMetadata = shouldRewriteBrandingMetadata(strippedPath, branding, isShareScoped)
  if (wantBrandingMetadata) {
    forwardHeaders.set('Accept-Encoding', 'identity')
  }

  const egressTicket = await sealEdgeEgressTicket(edge.token, {
    n: edge.node.id,
    t: targetUrl.toString(),
    h: originBase.host,
    exp: Math.floor(Date.now() / 1000) + 120,
  })
  forwardHeaders.set(EDGE_EGRESS_TICKET_HEADER, egressTicket)

  if (overrideBody !== undefined) {
    forwardHeaders.delete('content-length')
  }
  const egressResp = await fetch(`${edge.publicURL.replace(/\/+$/, '')}${EDGE_EGRESS_PATH}`, {
    method: req.method,
    headers: forwardHeaders,
    body: overrideBody !== undefined ? overrideBody : req.method === 'GET' || req.method === 'HEAD' ? undefined : req.body,
    redirect: 'manual',
  })

  if (egressResp.headers.get(EDGE_EGRESS_MARKER_HEADER) !== '1' && egressResp.status === 404) {
    return jsonErr(502, '从机版本过旧不支持全链路出口，请升级从机 Agent')
  }

  // Persist share session on successful login using an opaque proxy-only client token
  // so raw upstream Emby AccessTokens are never exposed to share users.
  if (isShareLogin && shareUser && egressResp.status === 200) {
    let rawText = await egressResp.text()
    try {
      const parsed = JSON.parse(rawText) as { AccessToken?: string; User?: { Id?: string } }
      if (parsed.AccessToken) {
        const proxyClientToken = randomHex(24)
        const hash = await sha256Hex(proxyClientToken)
        const clientCipher = await encryptSecret(proxyClientToken, env.JWT_SECRET)
        const upstreamCipher = await encryptSecret(parsed.AccessToken, env.JWT_SECRET)
        const authHdr = req.headers.get('X-Emby-Authorization') || ''
        const clientName = authHdr.match(/Client="?([^",]+)"?/i)?.[1] || 'Emby'
        const deviceName = authHdr.match(/Device="?([^",]+)"?/i)?.[1] || 'Player'
        const deviceId = authHdr.match(/DeviceId="?([^",]+)"?/i)?.[1] || ''
        await env.DB.prepare(
          `INSERT INTO share_user_sessions(token_hash, share_user_id, site_id, client_token_ciphertext, upstream_token_ciphertext, upstream_uid, egress_node_id, device_id, device_name, client, client_ip, client_region, last_seen_at)
           VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
           ON CONFLICT(token_hash) DO UPDATE SET site_id=excluded.site_id, egress_node_id=excluded.egress_node_id, last_seen_at=excluded.last_seen_at`,
        )
          .bind(
            hash,
            shareUser.id,
            site.id,
            clientCipher,
            upstreamCipher,
            parsed.User?.Id || '',
            edge.node.id,
            deviceId,
            deviceName,
            clientName,
            clientIPFromRequest(req),
            clientRegionFromRequest(req),
            new Date().toISOString(),
          )
          .run()
        parsed.AccessToken = proxyClientToken
        rawText = JSON.stringify(parsed)
      }
    } catch {
      /* pass through upstream body */
    }
    const respHeaders = new Headers(egressResp.headers)
    respHeaders.delete(EDGE_EGRESS_MARKER_HEADER)
    respHeaders.delete('Set-Cookie')
    respHeaders.delete('Set-Cookie2')
    respHeaders.delete('Content-Encoding')
    respHeaders.delete('Content-Length')
    const loginRewritten = rewriteBrandingJsonText(rawText, strippedPath, branding, true)
    return new Response(loginRewritten.text, { status: egressResp.status, headers: respHeaders })
  }

  const respHeaders = new Headers(egressResp.headers)
  respHeaders.delete(EDGE_EGRESS_MARKER_HEADER)
  respHeaders.delete('Set-Cookie')
  respHeaders.delete('Set-Cookie2')
  const respCT = (respHeaders.get('Content-Type') || '').toLowerCase()
  if (respCT.includes('text/html') || respCT.includes('svg+xml')) {
    respHeaders.set('Content-Security-Policy', "sandbox; default-src 'none'; base-uri 'none'; form-action 'none'")
  }
  if (wantBrandingMetadata && egressResp.status === 200 && respCT.includes('json')) {
    const rawText = await egressResp.text()
    const rewritten = rewriteBrandingJsonText(rawText, strippedPath, branding, isShareScoped)
    if (rewritten.changed) {
      respHeaders.delete('Content-Encoding')
      respHeaders.delete('Content-Length')
    }
    return new Response(rewritten.text, { status: egressResp.status, headers: respHeaders })
  }
  const finalResp = new Response(egressResp.body, { status: egressResp.status, headers: respHeaders })

  if (cacheableImage && cacheStorage && finalResp.status === 200) {
    const cc = (finalResp.headers.get('Cache-Control') || '').toLowerCase()
    if (cc.includes('public') || cc.includes('s-maxage') || cc.includes('max-age')) {
      const toCache = finalResp.clone()
      const cacheKey = buildImageCacheKey(site.id, strippedPath, url)
      const putPromise = cacheStorage.put(cacheKey, toCache)
      if (ctx) ctx.waitUntil(putPromise)
      else await putPromise
    }
  }
  return finalResp
}

async function verifySharePassword(plain: string, stored: string): Promise<boolean> {
  const { verifyPassword } = await import('./crypto.ts')
  return verifyPassword(plain, stored)
}
