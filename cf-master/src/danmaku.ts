import { sealEdgeEgressTicket } from './crypto.ts'
import { edgeNodeOnlineWindowSec, getEdgeNodeWithToken } from './edges.ts'
import { isIsoOnline, joinOriginPath, jsonErr, jsonOK, normalizeTargetUrl, readJsonBody } from './http.ts'
import { shareUserDanmakuSlug, shareUserStatus } from './shares.ts'
import type { Env, ShareUserRow } from './types.ts'
import { EDGE_EGRESS_MARKER_HEADER, EDGE_EGRESS_PATH, EDGE_EGRESS_TICKET_HEADER } from './types.ts'

const DANMAKU_VID_OFFSET = 100_000_000
const DANMAKU_SLUG_RE = /^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$/
const DANMAKU_DIGITS_RE = /^[0-9]+$/
const DANMAKU_MAX_REQ_BODY = 2 * 1024 * 1024
const DANMAKU_SANDBOX_CSP = "sandbox; default-src 'none'; base-uri 'none'; form-action 'none'"

type DanmakuRouteKind =
  | 'search_anime'
  | 'search_episodes'
  | 'bangumi'
  | 'comment_id'
  | 'comment_url'
  | 'match'
  | 'segmentcomment'
  | 'fongmi'

interface DanmakuSourceRow {
  id: number
  name: string
  upstream_url: string
  egress_node_id: number
  enabled: number
  sort_order: number
  note: string
}

function classifyDanmakuRequest(method: string, restPath: string): { kind: DanmakuRouteKind; arg: string } | null {
  if (!restPath || !restPath.startsWith('/')) return null
  if (restPath.includes('\\') || restPath.includes('..') || restPath.includes('//')) return null
  for (let i = 0; i < restPath.length; i++) {
    const code = restPath.charCodeAt(i)
    if (code < 0x20 || code === 0x7f) return null
  }
  const lower = restPath.toLowerCase()
  if (lower.includes('%2e') || lower.includes('%2f') || lower.includes('%5c') || lower.includes('%00')) {
    return null
  }
  const exact = lower.length > 1 && lower.endsWith('/') ? lower.slice(0, -1) : lower
  if (method === 'GET' || method === 'HEAD') {
    if (exact === '/api/v2/search/anime') return { kind: 'search_anime', arg: '' }
    if (exact === '/api/v2/search/episodes') return { kind: 'search_episodes', arg: '' }
    if (exact === '/api/v2/comment') return { kind: 'comment_url', arg: '' }
    if (
      exact === '/api/v2/fongmi/danmaku' ||
      exact === '/danmaku' ||
      exact === '/danmaku/api/v2/fongmi/danmaku'
    ) {
      return { kind: 'fongmi', arg: '' }
    }
    if (lower.startsWith('/api/v2/bangumi/')) {
      const id = restPath.slice('/api/v2/bangumi/'.length)
      if (id && !id.includes('/')) return { kind: 'bangumi', arg: id }
      return null
    }
    if (lower.startsWith('/api/v2/comment/')) {
      const id = restPath.slice('/api/v2/comment/'.length)
      if (id && !id.includes('/')) return { kind: 'comment_id', arg: id }
      return null
    }
  } else if (method === 'POST') {
    if (exact === '/api/v2/match') return { kind: 'match', arg: '' }
    if (exact === '/api/v2/segmentcomment') return { kind: 'segmentcomment', arg: '' }
    if (
      exact === '/api/v2/fongmi/danmaku' ||
      exact === '/danmaku' ||
      exact === '/danmaku/api/v2/fongmi/danmaku'
    ) {
      return { kind: 'fongmi', arg: '' }
    }
  }
  return null
}

function isAllowedDanmakuMediaType(rawCt: string): boolean {
  const ct = String(rawCt || '').split(';', 1)[0].trim().toLowerCase()
  if (!ct) return true
  if (ct === 'application/json' || ct === 'application/xml' || ct === 'text/xml' || ct === 'text/plain') {
    return true
  }
  return ct.startsWith('application/') && (ct.endsWith('+json') || ct.endsWith('+xml'))
}

function buildTextDanmakuHeaders(srcHeaders: Headers, fallbackCt = ''): Headers {
  const headers = setDanmakuHeaders(new Headers(srcHeaders))
  headers.delete('Content-Encoding')
  headers.delete('Content-Length')
  if (fallbackCt && !headers.get('Content-Type')) {
    headers.set('Content-Type', fallbackCt)
  }
  return headers
}

function setDanmakuHeaders(headers: Headers): Headers {
  headers.delete(EDGE_EGRESS_MARKER_HEADER)
  headers.delete('Set-Cookie')
  headers.delete('Set-Cookie2')
  headers.set('Content-Security-Policy', DANMAKU_SANDBOX_CSP)
  headers.set('X-Content-Type-Options', 'nosniff')
  headers.set('X-Frame-Options', 'DENY')
  headers.set('Referrer-Policy', 'no-referrer')
  headers.set('Cross-Origin-Resource-Policy', 'cross-origin')
  headers.set('Access-Control-Allow-Origin', '*')
  headers.set('Access-Control-Allow-Methods', 'GET, POST, HEAD, OPTIONS')
  headers.set('Access-Control-Allow-Headers', 'Content-Type, Authorization, Accept, X-Requested-With')
  return headers
}

async function mapVirtualID(env: Env, kind: 'anime' | 'episode', sourceId: number, rawId: string): Promise<number> {
  const clean = String(rawId || '').trim()
  if (!clean || sourceId <= 0) return 0
  await env.DB.prepare('INSERT OR IGNORE INTO danmaku_id_map(kind, source_id, raw_id) VALUES(?, ?, ?)')
    .bind(kind, sourceId, clean)
    .run()
  const row = await env.DB.prepare('SELECT vid FROM danmaku_id_map WHERE kind=? AND source_id=? AND raw_id=?')
    .bind(kind, sourceId, clean)
    .first<{ vid: number }>()
  return row ? Number(row.vid) + DANMAKU_VID_OFFSET : 0
}

async function lookupVirtualID(
  env: Env,
  kind: 'anime' | 'episode',
  virtualId: number,
): Promise<{ source_id: number; raw_id: string } | null> {
  const dbVid = virtualId - DANMAKU_VID_OFFSET
  if (!Number.isInteger(dbVid) || dbVid <= 0) return null
  const row = await env.DB.prepare('SELECT source_id, raw_id FROM danmaku_id_map WHERE vid=? AND kind=?')
    .bind(dbVid, kind)
    .first<{ source_id: number; raw_id: string }>()
  return row ? { source_id: Number(row.source_id), raw_id: String(row.raw_id) } : null
}

function isDanmakuJsonEmpty(kind: DanmakuRouteKind, obj: Record<string, unknown>): boolean {
  if (kind === 'match') {
    if (obj.isMatched === false) return true
    return !Array.isArray(obj.matches) || obj.matches.length === 0
  }
  if (kind === 'search_anime' || kind === 'search_episodes') {
    return !Array.isArray(obj.animes) || obj.animes.length === 0
  }
  if (Array.isArray(obj.comments)) return obj.comments.length === 0
  if (Array.isArray(obj.danmuku)) return obj.danmuku.length === 0
  if (obj.count === 0 || obj.count === '0') return true
  return false
}

async function fetchViaSourceEdge(
  env: Env,
  src: DanmakuSourceRow,
  method: string,
  restPath: string,
  search: string,
  body: ArrayBuffer | null,
  req: Request,
  timeoutMs = 0,
): Promise<Response | null> {
  const edge = await getEdgeNodeWithToken(env, src.egress_node_id)
  if (!edge || !edge.online || !edge.token || !edge.publicURL) return null
  let target: URL
  try {
    target = joinOriginPath(src.upstream_url, restPath, search)
  } catch {
    return null
  }
  const sealed = await sealEdgeEgressTicket(edge.token, {
    n: edge.node.id,
    t: target.toString(),
    h: new URL(src.upstream_url).host,
    exp: Math.floor(Date.now() / 1000) + 120,
  })
  const headers = new Headers({
    [EDGE_EGRESS_TICKET_HEADER]: sealed,
    Accept: req.headers.get('Accept') || '*/*',
  })
  if (method === 'POST') {
    headers.set('Content-Type', req.headers.get('Content-Type') || 'application/json')
  }
  try {
    const init: RequestInit = {
      method,
      headers,
      body: method === 'POST' && body ? body : undefined,
      redirect: 'manual',
    }
    if (timeoutMs > 0 && typeof AbortSignal !== 'undefined' && typeof AbortSignal.timeout === 'function') {
      init.signal = AbortSignal.timeout(timeoutMs)
    }
    return await fetch(`${edge.publicURL.replace(/\/+$/, '')}${EDGE_EGRESS_PATH}`, init)
  } catch {
    return null
  }
}

async function rewriteAnimeObj(
  env: Env,
  item: Record<string, unknown>,
  src: DanmakuSourceRow,
  annotate: boolean,
  rewriteEpisodes: boolean,
): Promise<void> {
  if (item.animeId !== undefined && item.animeId !== null && String(item.animeId).trim() !== '') {
    const vid = await mapVirtualID(env, 'anime', src.id, String(item.animeId))
    if (vid > 0) item.animeId = vid
  }
  if (annotate && src.name.trim()) {
    const suffix = ` [${src.name.trim()}]`
    if (typeof item.animeTitle === 'string' && item.animeTitle && !item.animeTitle.endsWith(suffix)) {
      item.animeTitle = item.animeTitle + suffix
    }
  }
  if (rewriteEpisodes && Array.isArray(item.episodes)) {
    for (const ep of item.episodes) {
      if (ep && typeof ep === 'object') {
        const epObj = ep as Record<string, unknown>
        if (epObj.episodeId !== undefined && epObj.episodeId !== null && String(epObj.episodeId).trim() !== '') {
          const vid = await mapVirtualID(env, 'episode', src.id, String(epObj.episodeId))
          if (vid > 0) epObj.episodeId = vid
        }
      }
    }
  }
}

function buildDanmakuJsonResponse(data: unknown, status = 200): Response {
  const headers = setDanmakuHeaders(new Headers({ 'Content-Type': 'application/json; charset=utf-8' }))
  return new Response(JSON.stringify(data), { status, headers })
}

export async function handleDanmakuSources(req: Request, env: Env): Promise<Response> {
  if (req.method === 'GET') {
    const onlineWindow = edgeNodeOnlineWindowSec(env)
    const rows = await env.DB.prepare(
      `SELECT d.*, COALESCE(e.name,'') AS egress_name, COALESCE(e.enabled,0) AS egress_enabled, COALESCE(e.last_seen_at,'') AS egress_last_seen,
              (SELECT COUNT(*) FROM share_user_danmaku sud WHERE sud.danmaku_source_id=d.id) AS assigned_user_count
       FROM danmaku_sources d LEFT JOIN edge_nodes e ON e.id=d.egress_node_id ORDER BY d.sort_order ASC, d.id ASC`,
    ).all<Record<string, unknown>>()
    return jsonOK(
      rows.results.map(r => ({
        id: Number(r.id),
        name: String(r.name),
        upstream_url: String(r.upstream_url),
        egress_node_id: Number(r.egress_node_id),
        egress_name: String(r.egress_name || ''),
        egress_online: Number(r.egress_enabled) === 1 && isIsoOnline(String(r.egress_last_seen || ''), onlineWindow),
        enabled: Number(r.enabled) === 1,
        sort_order: Number(r.sort_order || 0),
        note: String(r.note || ''),
        assigned_user_count: Number(r.assigned_user_count || 0),
      })),
    )
  }
  if (req.method === 'POST') {
    const body = await readJsonBody<Record<string, unknown>>(req)
    const name = String(body.name || '').trim()
    if (!name) return jsonErr(400, '请填写弹幕源名称')
    let upstreamUrl: string
    try {
      upstreamUrl = normalizeTargetUrl(String(body.upstream_url || ''))
    } catch (err) {
      return jsonErr(400, err instanceof Error ? err.message : '弹幕源地址无效')
    }
    const egressNodeId = Number(body.egress_node_id || 0)
    if (egressNodeId <= 0) return jsonErr(400, 'CF 主控模式下弹幕源必须绑定指定从机出口（禁止直连 CF IP）')
    const maxRow = await env.DB.prepare('SELECT COALESCE(MAX(sort_order), 0) AS m FROM danmaku_sources').first<{ m: number }>()
    const sortOrder = Number(maxRow?.m || 0) + 1
    const res = await env.DB.prepare(
      'INSERT INTO danmaku_sources(name, upstream_url, egress_node_id, enabled, sort_order, note) VALUES(?, ?, ?, ?, ?, ?)',
    )
      .bind(name, upstreamUrl, egressNodeId, body.enabled === false ? 0 : 1, sortOrder, String(body.note || '').trim())
      .run()
    return jsonOK(
      { id: Number(res.meta?.last_row_id || 0), name, upstream_url: upstreamUrl, egress_node_id: egressNodeId, sort_order: sortOrder, enabled: body.enabled !== false },
      201,
    )
  }
  return jsonErr(405, 'method not allowed')
}

export async function handleDanmakuSourcesReorder(req: Request, env: Env): Promise<Response> {
  if (req.method !== 'PUT') return jsonErr(405, 'method not allowed')
  const body = await readJsonBody<{ source_ids?: number[] }>(req)
  const supplied = Array.isArray(body.source_ids) ? body.source_ids.map(Number) : []
  const existingRows = await env.DB.prepare('SELECT id FROM danmaku_sources ORDER BY sort_order ASC, id ASC').all<{ id: number }>()
  const existing = existingRows.results.map(r => Number(r.id))
  const existingSet = new Set(existing)
  const seen = new Set<number>()
  const ordered: number[] = []
  for (const id of supplied) {
    if (Number.isInteger(id) && id > 0 && existingSet.has(id) && !seen.has(id)) {
      seen.add(id)
      ordered.push(id)
    }
  }
  for (const id of existing) {
    if (!seen.has(id)) {
      seen.add(id)
      ordered.push(id)
    }
  }
  if (ordered.length > 0) {
    await env.DB.batch(
      ordered.map((id, idx) =>
        env.DB.prepare('UPDATE danmaku_sources SET sort_order=?, updated_at=CURRENT_TIMESTAMP WHERE id=?').bind(idx + 1, id),
      ),
    )
  }
  return jsonOK({ source_ids: ordered })
}

export async function handleDanmakuSourceByID(req: Request, env: Env, id: number, action: string): Promise<Response> {
  if (!action && req.method === 'DELETE') {
    await env.DB.batch([
      env.DB.prepare('DELETE FROM share_user_danmaku WHERE danmaku_source_id=?').bind(id),
      env.DB.prepare('DELETE FROM danmaku_id_map WHERE source_id=?').bind(id),
      env.DB.prepare('DELETE FROM danmaku_sources WHERE id=?').bind(id),
    ])
    return jsonOK({ deleted: true })
  }
  if (!action && req.method === 'PUT') {
    const body = await readJsonBody<Record<string, unknown>>(req)
    const egressNodeId = Number(body.egress_node_id || 0)
    if (egressNodeId <= 0) return jsonErr(400, '弹幕源必须绑定从机出口')
    let upstreamUrl: string
    try {
      upstreamUrl = normalizeTargetUrl(String(body.upstream_url || ''))
    } catch (err) {
      return jsonErr(400, err instanceof Error ? err.message : '弹幕源地址无效')
    }
    await env.DB.prepare('UPDATE danmaku_sources SET name=?, upstream_url=?, egress_node_id=?, enabled=?, note=?, updated_at=CURRENT_TIMESTAMP WHERE id=?')
      .bind(String(body.name || '').trim(), upstreamUrl, egressNodeId, body.enabled === false ? 0 : 1, String(body.note || '').trim(), id)
      .run()
    return jsonOK({ id, updated: true })
  }
  if (action === 'test' && req.method === 'POST') {
    const src = await env.DB.prepare('SELECT upstream_url, egress_node_id FROM danmaku_sources WHERE id=?')
      .bind(id)
      .first<{ upstream_url: string; egress_node_id: number }>()
    if (!src) return jsonErr(404, '弹幕源不存在')
    return runDanmakuConnectivityTest(env, src.upstream_url, src.egress_node_id)
  }
  return jsonErr(404, 'not found')
}

export async function handleDanmakuTest(req: Request, env: Env): Promise<Response> {
  if (req.method !== 'POST') return jsonErr(405, 'method not allowed')
  const body = await readJsonBody<{ upstream_url?: string; egress_node_id?: number }>(req)
  let upstreamUrl: string
  try {
    upstreamUrl = normalizeTargetUrl(String(body.upstream_url || ''))
  } catch (err) {
    return jsonErr(400, err instanceof Error ? err.message : '弹幕源地址无效')
  }
  const egressNodeId = Number(body.egress_node_id || 0)
  if (egressNodeId <= 0) return jsonErr(400, 'CF 主控模式下测试弹幕源必须选择从机出口')
  return runDanmakuConnectivityTest(env, upstreamUrl, egressNodeId)
}

async function probeTargetOnce(
  edgePublicURL: string,
  edgeToken: string,
  edgeNodeId: number,
  edgeName: string,
  target: URL,
): Promise<{ ok: boolean; status_code: number; latency_ms: number; egress_name: string; error?: string }> {
  const started = Date.now()
  try {
    const sealed = await sealEdgeEgressTicket(edgeToken, {
      n: edgeNodeId,
      t: target.toString(),
      h: target.host,
      exp: Math.floor(Date.now() / 1000) + 60,
    })
    const resp = await fetch(`${edgePublicURL.replace(/\/+$/, '')}${EDGE_EGRESS_PATH}`, {
      method: 'GET',
      headers: { [EDGE_EGRESS_TICKET_HEADER]: sealed, Accept: 'application/json, text/plain, */*' },
      redirect: 'manual',
    })
    const latencyMs = Math.max(1, Date.now() - started)
    return {
      ok: resp.status > 0 && resp.status < 500,
      status_code: resp.status,
      latency_ms: latencyMs,
      egress_name: edgeName,
      error: resp.status >= 500 ? `上游返回服务端错误 HTTP ${resp.status}` : undefined,
    }
  } catch (err) {
    return {
      ok: false,
      status_code: 0,
      latency_ms: Math.max(1, Date.now() - started),
      egress_name: edgeName,
      error: err instanceof Error ? err.message : '连接失败',
    }
  }
}

async function runDanmakuConnectivityTest(env: Env, upstreamUrl: string, egressNodeId: number): Promise<Response> {
  const edge = await getEdgeNodeWithToken(env, egressNodeId)
  if (!edge || !edge.online || !edge.token || !edge.publicURL) {
    return jsonOK({ ok: false, status_code: 0, latency_ms: 0, error: '绑定的从机离线或不可用（绝不回落 CF IP）', egress_name: edge?.node.name || '' })
  }
  try {
    const searchTarget = joinOriginPath(upstreamUrl, '/api/v2/search/anime', '?keyword=test')
    const searchRes = await probeTargetOnce(edge.publicURL, edge.token, edge.node.id, edge.node.name, searchTarget)
    if (searchRes.ok && searchRes.status_code === 200) return jsonOK(searchRes)
    if (searchRes.status_code !== 404 && searchRes.status_code !== 405) return jsonOK(searchRes)
  } catch {
    // Fall through to root probe.
  }
  const rootRes = await probeTargetOnce(edge.publicURL, edge.token, edge.node.id, edge.node.name, new URL(upstreamUrl))
  return jsonOK(rootRes)
}

// Unified danmaku gateway: /dm/{slug}/{token}/{allowlisted_path}
export async function handleDanmakuProxy(req: Request, env: Env): Promise<Response> {
  if (req.method === 'OPTIONS') {
    return new Response(null, { status: 204, headers: setDanmakuHeaders(new Headers()) })
  }
  if (req.method !== 'GET' && req.method !== 'HEAD' && req.method !== 'POST') {
    return new Response(JSON.stringify({ error: 'method not allowed' }), {
      status: 405,
      headers: setDanmakuHeaders(new Headers({ 'Content-Type': 'application/json; charset=utf-8' })),
    })
  }
  const url = new URL(req.url)
  const trimmed = url.pathname.replace(/^\/dm\//, '')
  const slash1 = trimmed.indexOf('/')
  if (slash1 <= 0) {
    return buildDanmakuJsonResponse({ error: '弹幕凭证无效' }, 403)
  }
  const slug = trimmed.slice(0, slash1)
  if (!DANMAKU_SLUG_RE.test(slug)) {
    return buildDanmakuJsonResponse({ error: '弹幕路径无效' }, 404)
  }
  const afterSlug = trimmed.slice(slash1 + 1)
  const slash2 = afterSlug.indexOf('/')
  const token = (slash2 === -1 ? afterSlug : afterSlug.slice(0, slash2)).trim()
  const restPath = slash2 === -1 ? '' : afterSlug.slice(slash2)
  if (!token || token.length > 128) {
    return buildDanmakuJsonResponse({ error: '弹幕凭证无效' }, 403)
  }

  const user = await env.DB.prepare('SELECT * FROM share_users WHERE danmaku_token=?').bind(token).first<ShareUserRow>()
  if (!user) return buildDanmakuJsonResponse({ error: '弹幕凭证无效或已重置' }, 403)

  const expectedSlug = shareUserDanmakuSlug(user.username, user.route_prefix)
  if (DANMAKU_DIGITS_RE.test(slug) && slug !== expectedSlug) {
    return buildDanmakuJsonResponse({ error: '旧版单源弹幕地址已下线，请前往个人自助页复制新的专属聚合弹幕地址' }, 404)
  }
  if (shareUserStatus(user) !== 'active') {
    return buildDanmakuJsonResponse({ error: '弹幕授权已失效' }, 403)
  }

  const srcRes = await env.DB.prepare(
    `SELECT d.id, d.name, d.upstream_url, d.egress_node_id, d.enabled, d.sort_order, d.note
     FROM danmaku_sources d JOIN share_user_danmaku sud ON sud.danmaku_source_id=d.id
     WHERE sud.share_user_id=? AND d.enabled=1 ORDER BY d.sort_order ASC, d.id ASC`,
  )
    .bind(user.id)
    .all<DanmakuSourceRow>()
  const sources = srcRes.results
  if (!sources.length) {
    return buildDanmakuJsonResponse({ error: '该账号未分配可用弹幕服务' }, 403)
  }

  const route = classifyDanmakuRequest(req.method, restPath)
  if (!route) {
    return buildDanmakuJsonResponse({ error: '不支持或已拦截的弹幕接口路径' }, 403)
  }

  let reqBody: ArrayBuffer | null = null
  if (req.method === 'POST') {
    const rawBuf = await req.arrayBuffer()
    if (rawBuf.byteLength > DANMAKU_MAX_REQ_BODY) {
      return buildDanmakuJsonResponse({ error: '弹幕请求体超出大小限制' }, 413)
    }
    reqBody = rawBuf
  }
  const forwardPath =
    route.kind !== 'bangumi' && route.kind !== 'comment_id' && restPath.length > 1 && restPath.endsWith('/')
      ? restPath.slice(0, -1)
      : restPath

  if (route.kind === 'match') {
    let fallbackEmpty: string | null = null
    for (const src of sources) {
      const resp = await fetchViaSourceEdge(env, src, 'POST', forwardPath, url.search, reqBody, req)
      if (!resp || resp.status === 429 || resp.status >= 500 || resp.status !== 200) continue
      const obj = (await resp.json().catch(() => null)) as Record<string, unknown> | null
      if (!obj) continue
      if (isDanmakuJsonEmpty('match', obj)) {
        if (fallbackEmpty === null) fallbackEmpty = JSON.stringify(obj)
        continue
      }
      if (Array.isArray(obj.matches)) {
        for (const m of obj.matches) {
          if (m && typeof m === 'object') {
            const mObj = m as Record<string, unknown>
            if (mObj.animeId !== undefined && mObj.animeId !== null && String(mObj.animeId).trim() !== '') {
              const vid = await mapVirtualID(env, 'anime', src.id, String(mObj.animeId))
              if (vid > 0) mObj.animeId = vid
            }
            if (mObj.episodeId !== undefined && mObj.episodeId !== null && String(mObj.episodeId).trim() !== '') {
              const vid = await mapVirtualID(env, 'episode', src.id, String(mObj.episodeId))
              if (vid > 0) mObj.episodeId = vid
            }
          }
        }
      }
      return buildDanmakuJsonResponse(obj, 200)
    }
    if (fallbackEmpty !== null) {
      return new Response(fallbackEmpty, {
        status: 200,
        headers: setDanmakuHeaders(new Headers({ 'Content-Type': 'application/json; charset=utf-8' })),
      })
    }
    return buildDanmakuJsonResponse({ error: '所有弹幕源均不可用' }, 502)
  }

  if (route.kind === 'search_anime' || route.kind === 'search_episodes') {
    const annotate = sources.length > 1
    const rewriteEps = route.kind === 'search_episodes'
    const searchTimeout = sources.length > 1 ? 4000 : 0
    const outcomes = await Promise.all(
      sources.map(async src => {
        const resp = await fetchViaSourceEdge(env, src, 'GET', forwardPath, url.search, null, req, searchTimeout)
        if (!resp || resp.status !== 200 || !isAllowedDanmakuMediaType(resp.headers.get('Content-Type') || '')) {
          return { ok: false, animes: [] as Record<string, unknown>[] }
        }
        const obj = (await resp.json().catch(() => null)) as Record<string, unknown> | null
        if (!obj || !Array.isArray(obj.animes)) return { ok: false, animes: [] as Record<string, unknown>[] }
        const animes: Record<string, unknown>[] = []
        for (const a of obj.animes) {
          if (a && typeof a === 'object') {
            const item = a as Record<string, unknown>
            await rewriteAnimeObj(env, item, src, annotate, rewriteEps)
            animes.push(item)
          }
        }
        return { ok: true, animes }
      }),
    )
    const anyOk = outcomes.some(o => o.ok)
    if (!anyOk) return buildDanmakuJsonResponse({ error: '所有弹幕源均不可用' }, 502)
    return buildDanmakuJsonResponse({
      errorCode: 0,
      success: true,
      errorMessage: '',
      animes: outcomes.flatMap(o => o.animes),
    })
  }

  if (route.kind === 'bangumi') {
    let candidates = sources
    let upstreamId = route.arg
    const parsedNum = Number(route.arg)
    if (Number.isInteger(parsedNum) && parsedNum > DANMAKU_VID_OFFSET) {
      const ref = await lookupVirtualID(env, 'anime', parsedNum)
      if (!ref) return buildDanmakuJsonResponse({ error: '弹幕资源已过期，请重新搜索' }, 404)
      const matched = sources.find(s => s.id === ref.source_id)
      if (!matched) return buildDanmakuJsonResponse({ error: '弹幕资源不存在或无权访问' }, 404)
      candidates = [matched]
      upstreamId = ref.raw_id
    }
    const targetPath = `/api/v2/bangumi/${encodeURIComponent(upstreamId)}`
    for (const src of candidates) {
      const resp = await fetchViaSourceEdge(env, src, req.method, targetPath, url.search, null, req)
      if (!resp || resp.status === 429 || resp.status >= 500) continue
      const ct = resp.headers.get('Content-Type') || ''
      if (!isAllowedDanmakuMediaType(ct)) {
        return buildDanmakuJsonResponse({ error: '弹幕上游返回了不支持的内容类型' }, 502)
      }
      if (resp.status === 200 && req.method !== 'HEAD') {
        const rawText = await resp.text()
        let obj: Record<string, unknown> | null = null
        try {
          obj = JSON.parse(rawText) as Record<string, unknown>
        } catch {
          obj = null
        }
        if (obj && obj.bangumi && typeof obj.bangumi === 'object') {
          await rewriteAnimeObj(env, obj.bangumi as Record<string, unknown>, src, false, true)
          return buildDanmakuJsonResponse(obj, 200)
        }
        return new Response(rawText, {
          status: resp.status,
          headers: buildTextDanmakuHeaders(resp.headers, 'application/json; charset=utf-8'),
        })
      }
      return new Response(resp.body, { status: resp.status, headers: setDanmakuHeaders(new Headers(resp.headers)) })
    }
    return buildDanmakuJsonResponse({ error: '弹幕剧集详情获取失败' }, 502)
  }

  if (route.kind === 'comment_id') {
    let candidates = sources
    let upstreamId = route.arg
    const parsedNum = Number(route.arg)
    if (Number.isInteger(parsedNum) && parsedNum > DANMAKU_VID_OFFSET) {
      const ref = await lookupVirtualID(env, 'episode', parsedNum)
      if (!ref) return buildDanmakuJsonResponse({ error: '弹幕资源已过期，请重新搜索' }, 404)
      const matched = sources.find(s => s.id === ref.source_id)
      if (!matched) return buildDanmakuJsonResponse({ error: '弹幕资源不存在或无权访问' }, 404)
      candidates = [matched]
      upstreamId = ref.raw_id
    }
    const targetPath = `/api/v2/comment/${encodeURIComponent(upstreamId)}`
    let fallbackResp: Response | null = null
    for (const src of candidates) {
      const resp = await fetchViaSourceEdge(env, src, req.method, targetPath, url.search, null, req)
      if (!resp || resp.status === 429 || resp.status >= 500) continue
      const rawCt = resp.headers.get('Content-Type') || ''
      if (!isAllowedDanmakuMediaType(rawCt)) {
        if (candidates.length === 1) {
          return buildDanmakuJsonResponse({ error: '弹幕上游返回了不支持的内容类型' }, 502)
        }
        continue
      }
      if (resp.status === 304 || req.method === 'HEAD') {
        return new Response(resp.body, { status: resp.status, headers: setDanmakuHeaders(new Headers(resp.headers)) })
      }
      if (resp.status === 200) {
        const text = await resp.text()
        const ct = rawCt.toLowerCase()
        let empty = !text.trim()
        if (!empty && (ct.includes('xml') || text.trimStart().startsWith('<'))) {
          empty = !text.includes('<d ') && !text.includes('<d>')
        } else if (!empty) {
          try {
            empty = isDanmakuJsonEmpty('comment_id', JSON.parse(text) as Record<string, unknown>)
          } catch {
            empty = false
          }
        }
        const out = new Response(text, { status: resp.status, headers: buildTextDanmakuHeaders(resp.headers) })
        if (candidates.length === 1 || !empty) return out
        fallbackResp = out
        continue
      }
      if (!fallbackResp) {
        fallbackResp = new Response(resp.body, { status: resp.status, headers: setDanmakuHeaders(new Headers(resp.headers)) })
      }
    }
    if (fallbackResp) return fallbackResp
    return buildDanmakuJsonResponse({ error: '弹幕绑定的从机离线或上游不可用' }, 502)
  }

  // Ordered failover for comment?url=, segmentcomment, fongmi
  let fallbackResp: Response | null = null
  for (const src of sources) {
    const resp = await fetchViaSourceEdge(env, src, req.method, forwardPath, url.search, reqBody, req)
    if (!resp || resp.status === 429 || resp.status >= 500) continue
    const rawCt = resp.headers.get('Content-Type') || ''
    if (!isAllowedDanmakuMediaType(rawCt)) {
      if (sources.length === 1) {
        return buildDanmakuJsonResponse({ error: '弹幕上游返回了不支持的内容类型' }, 502)
      }
      continue
    }
    if (resp.status === 304 || req.method === 'HEAD') {
      return new Response(resp.body, { status: resp.status, headers: setDanmakuHeaders(new Headers(resp.headers)) })
    }
    if (resp.status === 200) {
      const text = await resp.text()
      const ct = rawCt.toLowerCase()
      let empty = !text.trim()
      if (!empty && (ct.includes('xml') || text.trimStart().startsWith('<'))) {
        empty = !text.includes('<d ') && !text.includes('<d>')
      } else if (!empty) {
        try {
          empty = isDanmakuJsonEmpty(route.kind, JSON.parse(text) as Record<string, unknown>)
        } catch {
          empty = false
        }
      }
      const out = new Response(text, { status: resp.status, headers: buildTextDanmakuHeaders(resp.headers) })
      if (sources.length === 1 || !empty) return out
      fallbackResp = out
      continue
    }
    if (!fallbackResp) {
      fallbackResp = new Response(resp.body, { status: resp.status, headers: setDanmakuHeaders(new Headers(resp.headers)) })
    }
  }
  if (fallbackResp) return fallbackResp
  return buildDanmakuJsonResponse({ error: '所有弹幕源均不可用' }, 502)
}
