import { sealEdgeEgressTicket } from './crypto.ts'
import { edgeNodeOnlineWindowSec, getEdgeNodeWithToken } from './edges.ts'
import { isIsoOnline, joinOriginPath, jsonErr, jsonOK, normalizeTargetUrl, readJsonBody } from './http.ts'
import { shareUserStatus } from './shares.ts'
import type { Env, ShareUserRow } from './types.ts'
import { EDGE_EGRESS_MARKER_HEADER, EDGE_EGRESS_PATH, EDGE_EGRESS_TICKET_HEADER } from './types.ts'

export async function handleDanmakuSources(req: Request, env: Env): Promise<Response> {
  if (req.method === 'GET') {
    const onlineWindow = edgeNodeOnlineWindowSec(env)
    const rows = await env.DB.prepare(
      `SELECT d.*, COALESCE(e.name,'') AS egress_name, COALESCE(e.enabled,0) AS egress_enabled, COALESCE(e.last_seen_at,'') AS egress_last_seen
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
    const res = await env.DB.prepare(
      'INSERT INTO danmaku_sources(name, upstream_url, egress_node_id, enabled, note) VALUES(?, ?, ?, ?, ?)',
    )
      .bind(name, upstreamUrl, egressNodeId, body.enabled === false ? 0 : 1, String(body.note || '').trim())
      .run()
    return jsonOK({ id: Number(res.meta?.last_row_id || 0), name, upstream_url: upstreamUrl, egress_node_id: egressNodeId, enabled: true }, 201)
  }
  return jsonErr(405, 'method not allowed')
}

export async function handleDanmakuSourceByID(req: Request, env: Env, id: number, action: string): Promise<Response> {
  if (!action && req.method === 'DELETE') {
    await env.DB.batch([
      env.DB.prepare('DELETE FROM share_user_danmaku WHERE danmaku_source_id=?').bind(id),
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

async function runDanmakuConnectivityTest(env: Env, upstreamUrl: string, egressNodeId: number): Promise<Response> {
  const edge = await getEdgeNodeWithToken(env, egressNodeId)
  if (!edge || !edge.online || !edge.token || !edge.publicURL) {
    return jsonOK({ ok: false, error: '绑定的从机离线或不可用（绝不回落 CF IP）', egress_name: edge?.node.name || '' })
  }
  const started = Date.now()
  try {
    const target = new URL(upstreamUrl)
    const sealed = await sealEdgeEgressTicket(edge.token, {
      n: edge.node.id,
      t: target.toString(),
      h: target.host,
      exp: Math.floor(Date.now() / 1000) + 60,
    })
    const resp = await fetch(`${edge.publicURL.replace(/\/+$/, '')}${EDGE_EGRESS_PATH}`, {
      method: 'GET',
      headers: { [EDGE_EGRESS_TICKET_HEADER]: sealed, Accept: '*/*' },
      redirect: 'manual',
    })
    const latencyMs = Math.max(1, Date.now() - started)
    return jsonOK({
      ok: resp.status >= 200 && resp.status < 500,
      http_status: resp.status,
      latency_ms: latencyMs,
      egress_name: edge.node.name,
    })
  } catch (err) {
    return jsonOK({
      ok: false,
      latency_ms: Math.max(1, Date.now() - started),
      egress_name: edge.node.name,
      error: err instanceof Error ? err.message : '连接失败',
    })
  }
}

// GET /dm/{sourceId}/{token}/... (Go Master format) or /dm/{token}/{sourceId}/... (legacy CF format)
export async function handleDanmakuProxy(req: Request, env: Env): Promise<Response> {
  const url = new URL(req.url)
  const parts = url.pathname.replace(/^\/dm\//, '').split('/')
  if (parts.length < 2) return jsonErr(404, 'not found')
  let token = ''
  let sourceId = 0
  if (/^\d+$/.test(parts[0]) && parts[1]) {
    sourceId = Number(parts[0])
    token = parts[1].trim()
  } else {
    token = parts[0].trim()
    sourceId = Number(parts[1])
  }
  if (!token || !Number.isInteger(sourceId) || sourceId <= 0) return jsonErr(404, 'not found')

  const user = await env.DB.prepare('SELECT * FROM share_users WHERE danmaku_token=?').bind(token).first<ShareUserRow>()
  if (!user || shareUserStatus(user) !== 'active') return jsonErr(403, '弹幕授权已失效')

  const assigned = await env.DB.prepare(
    'SELECT 1 FROM share_user_danmaku WHERE share_user_id=? AND danmaku_source_id=?',
  )
    .bind(user.id, sourceId)
    .first()
  if (!assigned) return jsonErr(403, '该账号未分配此弹幕服务')

  const src = await env.DB.prepare('SELECT * FROM danmaku_sources WHERE id=? AND enabled=1')
    .bind(sourceId)
    .first<{ upstream_url: string; egress_node_id: number }>()
  if (!src) return jsonErr(404, '弹幕源不存在')

  const edge = await getEdgeNodeWithToken(env, src.egress_node_id)
  if (!edge || !edge.online || !edge.token || !edge.publicURL) {
    return jsonErr(503, '弹幕绑定的从机离线（已拦截，绝不回落 CF IP）')
  }
  const restPath = parts.length > 2 ? '/' + parts.slice(2).join('/') : ''
  let target: URL
  try {
    if (restPath) {
      target = joinOriginPath(src.upstream_url, restPath, url.search)
    } else {
      target = new URL(src.upstream_url)
      url.searchParams.forEach((v, k) => target.searchParams.append(k, v))
    }
  } catch (err) {
    return jsonErr(400, err instanceof Error ? err.message : '弹幕请求路径无效')
  }
  const sealed = await sealEdgeEgressTicket(edge.token, {
    n: edge.node.id,
    t: target.toString(),
    h: new URL(src.upstream_url).host,
    exp: Math.floor(Date.now() / 1000) + 120,
  })
  if (req.method !== 'GET' && req.method !== 'HEAD') {
    return jsonErr(405, '弹幕代理仅支持 GET/HEAD 请求')
  }
  const upstreamResp = await fetch(`${edge.publicURL.replace(/\/+$/, '')}${EDGE_EGRESS_PATH}`, {
    method: req.method,
    headers: { [EDGE_EGRESS_TICKET_HEADER]: sealed, Accept: req.headers.get('Accept') || '*/*' },
    redirect: 'manual',
  })
  const respHeaders = new Headers(upstreamResp.headers)
  respHeaders.delete(EDGE_EGRESS_MARKER_HEADER)
  respHeaders.delete('Set-Cookie')
  respHeaders.delete('Set-Cookie2')
  respHeaders.set('Content-Security-Policy', "sandbox; default-src 'none'; base-uri 'none'; form-action 'none'")
  return new Response(upstreamResp.body, { status: upstreamResp.status, headers: respHeaders })
}
