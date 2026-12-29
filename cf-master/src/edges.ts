import { decryptSecret, encryptSecret, randomHex, sealEdgeCtrlEnvelope, sha256Hex, timingSafeEqualString, type EdgeCtrlEnvelope } from './crypto.ts'
import { appVersion, clientIPFromRequest, heartbeatIntervals, isIsoOnline, jsonErr, jsonOK, normalizeEdgeHost, readJsonBody, requestOrigin } from './http.ts'
import type { EdgeNodeRow, Env, WorkerRequest } from './types.ts'
import { EDGE_CTRL_PATH, EDGE_CTRL_TICKET_HEADER } from './types.ts'

// Cloudflare native ASN -> Chinese ISP mapping (zero IP2Region DB needed!)
const TELECOM_ASNS = new Set([4134, 4809, 4811, 4812, 4813, 4816, 4847, 17638, 23724, 134774, 140061, 141998])
const UNICOM_ASNS = new Set([4837, 9929, 4808, 17621, 17622, 17623, 17816, 134542, 134543])
const MOBILE_ASNS = new Set([9808, 56040, 56041, 56042, 56044, 56046, 56047, 56048, 24400, 24444, 24445, 24547, 58453])

export type IspGroup = 'ct' | 'cu' | 'cm' | 'other'

export function normalizeIspGroup(raw: string): IspGroup {
  switch ((raw || '').trim().toLowerCase()) {
    case 'ct':
    case 'telecom':
      return 'ct'
    case 'cu':
    case 'unicom':
      return 'cu'
    case 'cm':
    case 'mobile':
      return 'cm'
    default:
      return 'other'
  }
}

export function classifyRequestISP(req: WorkerRequest): { group: IspGroup; label: string; nonMainland: boolean } {
  const cf = req.cf
  const country = (cf?.country || '').toUpperCase()
  const nonMainland = country !== '' && country !== 'CN'
  const asn = Number(cf?.asn || 0)
  if (TELECOM_ASNS.has(asn)) return { group: 'ct', label: '中国电信', nonMainland }
  if (UNICOM_ASNS.has(asn)) return { group: 'cu', label: '中国联通', nonMainland }
  if (MOBILE_ASNS.has(asn)) return { group: 'cm', label: '中国移动', nonMainland }
  const org = (cf?.asOrganization || '').toLowerCase()
  if (org.includes('chinanet') || org.includes('telecom')) return { group: 'ct', label: '中国电信', nonMainland }
  if (org.includes('unicom') || org.includes('cncgroup')) return { group: 'cu', label: '中国联通', nonMainland }
  if (org.includes('mobile') || org.includes('cmnet')) return { group: 'cm', label: '中国移动', nonMainland }
  return { group: 'other', label: nonMainland ? country || '海外' : '其他线路', nonMainland }
}

export function edgeNodePublicURL(node: EdgeNodeRow): string {
  const host = (node.public_host || node.public_ip || node.detected_ip || '').trim()
  if (!host) return ''
  const useHTTPS = node.tls_mode === 'external' || (node.tls_mode !== 'http' && node.tls_active === 1)
  const scheme = useHTTPS ? 'https' : 'http'
  const port = Number(node.public_port) || 19090
  const isDefault = (scheme === 'https' && port === 443) || (scheme === 'http' && port === 80)
  const formattedHost = host.includes(':') && !host.startsWith('[') ? `[${host}]` : host
  return isDefault ? `${scheme}://${formattedHost}` : `${scheme}://${formattedHost}:${port}`
}

export function edgeNodeOnlineWindowSec(env: Env): number {
  const { idleSec } = heartbeatIntervals(env)
  // Allow 2.5x idle heartbeat interval before marking offline (e.g. 5m idle -> 12.5m window).
  return Math.max(90, Math.round(idleSec * 2.5))
}

export async function getEdgeNodeWithToken(
  env: Env,
  nodeId: number,
): Promise<{ node: EdgeNodeRow; token: string; publicURL: string; online: boolean } | null> {
  const node = await env.DB.prepare('SELECT * FROM edge_nodes WHERE id=?').bind(nodeId).first<EdgeNodeRow>()
  if (!node) return null
  const token = node.token_ciphertext ? await decryptSecret(node.token_ciphertext, env.JWT_SECRET) : ''
  const publicURL = edgeNodePublicURL(node)
  const online = node.enabled === 1 && isIsoOnline(node.last_seen_at, edgeNodeOnlineWindowSec(env))
  return { node, token, publicURL, online }
}

// Fail-Closed single-origin-IP edge resolver: NEVER falls back to CF master IP!
export async function resolveForcedEdgeNode(
  env: Env,
  pinnedNodeId: number,
  req?: WorkerRequest,
): Promise<{ node: EdgeNodeRow; token: string; publicURL: string } | null> {
  const maxAge = edgeNodeOnlineWindowSec(env)
  if (pinnedNodeId > 0) {
    const resolved = await getEdgeNodeWithToken(env, pinnedNodeId)
    if (!resolved || !resolved.online || !resolved.token || !resolved.publicURL) return null
    if (resolved.node.traffic_quota > 0 && resolved.node.traffic_used >= resolved.node.traffic_quota) return null
    return resolved
  }

  // Dynamic ISP routing across enabled online edge nodes
  const isp = req ? classifyRequestISP(req) : { group: 'other' as IspGroup, label: '', nonMainland: false }
  const rulesRes = await env.DB.prepare(
    'SELECT node_id FROM isp_route_rules WHERE isp_group=? AND enabled=1 AND node_id>0 ORDER BY sort_order ASC',
  )
    .bind(isp.group)
    .all<{ node_id: number }>()

  const candidateIds = rulesRes.results.map(r => r.node_id)
  if (candidateIds.length === 0) {
    const allRes = await env.DB.prepare('SELECT id FROM edge_nodes WHERE enabled=1 ORDER BY sort_order ASC, id ASC').all<{
      id: number
    }>()
    candidateIds.push(...allRes.results.map(r => r.id))
  }

  for (const id of candidateIds) {
    const resolved = await getEdgeNodeWithToken(env, id)
    if (!resolved || !resolved.token || !resolved.publicURL) continue
    if (resolved.node.enabled !== 1 || !isIsoOnline(resolved.node.last_seen_at, maxAge)) continue
    if (resolved.node.traffic_quota > 0 && resolved.node.traffic_used >= resolved.node.traffic_quota) continue
    return resolved
  }
  return null
}

// Push signed control command directly to Edge Agent's POST /_yundu/ctrl (zero polling latency!)
export async function pushEdgeCtrl(
  env: Env,
  nodeId: number,
  action: EdgeCtrlEnvelope['a'],
  extra: Partial<Omit<EdgeCtrlEnvelope, 'v' | 'n' | 'a' | 'exp'>> = {},
): Promise<{ ok: boolean; status: number; data?: Record<string, unknown>; error?: string }> {
  const resolved = await getEdgeNodeWithToken(env, nodeId)
  if (!resolved || !resolved.token || !resolved.publicURL) {
    return { ok: false, status: 404, error: '从机不存在或缺少公网地址' }
  }
  const sealed = await sealEdgeCtrlEnvelope(resolved.token, {
    n: nodeId,
    a: action,
    exp: Math.floor(Date.now() / 1000) + 120,
    ...extra,
  })
  try {
    const resp = await fetch(`${resolved.publicURL.replace(/\/+$/, '')}${EDGE_CTRL_PATH}`, {
      method: 'POST',
      headers: {
        [EDGE_CTRL_TICKET_HEADER]: sealed,
        'Content-Type': 'text/plain',
      },
      body: sealed,
    })
    const data = (await resp.json().catch(() => ({}))) as Record<string, unknown>
    if (!resp.ok) {
      return { ok: false, status: resp.status, error: String(data.error || `HTTP ${resp.status}`) }
    }
    return { ok: true, status: resp.status, data }
  } catch (err) {
    return { ok: false, status: 502, error: err instanceof Error ? err.message : '无法连接从机控制接口' }
  }
}

export function buildEdgeInstallCommand(node: EdgeNodeRow, token: string, origin: string, env: Env): string {
  const { idleSec, activeSec } = heartbeatIntervals(env)
  const port = Number(node.public_port) || 19090
  return `curl -fsSL https://raw.githubusercontent.com/SonthyR/EMBY/master/install.sh | bash -s -- agent --master ${origin} --id ${node.id} --token ${token} --port ${port} --heartbeat-idle ${idleSec}s --heartbeat-active ${activeSec}s`
}

export async function formatEdgeNodeView(env: Env, node: EdgeNodeRow, origin: string, includeCmd: boolean) {
  const maxAge = edgeNodeOnlineWindowSec(env)
  const online = isIsoOnline(node.last_seen_at, maxAge)
  const masterVer = appVersion(env)
  let token = ''
  if (includeCmd && node.token_ciphertext) {
    token = await decryptSecret(node.token_ciphertext, env.JWT_SECRET).catch(() => '')
  }
  return {
    id: node.id,
    name: node.name,
    public_port: node.public_port,
    public_host: node.public_host,
    public_ip: node.public_ip,
    detected_ip: node.detected_ip,
    tls_mode: node.tls_mode,
    enabled: node.enabled === 1,
    traffic_quota: node.traffic_quota,
    traffic_used: node.traffic_used,
    traffic_reset_day: node.traffic_reset_day,
    max_balance_streams: node.max_balance_streams,
    note: node.note,
    agent_version: node.agent_version,
    master_version: masterVer,
    upgrade_available: online && Boolean(node.agent_version) && node.agent_version !== masterVer,
    online,
    tls_active: node.tls_active === 1,
    active_streams: online ? node.active_streams : 0,
    current_bps: online ? node.current_bps : 0,
    memory_bytes: node.memory_bytes,
    uptime_sec: node.uptime_sec,
    public_url: edgeNodePublicURL(node),
    status: node.enabled === 0 ? 'disabled' : online ? 'online' : 'offline',
    last_seen_at: node.last_seen_at,
    install_command: includeCmd && token ? buildEdgeInstallCommand(node, token, origin, env) : undefined,
  }
}

export async function handleEdgeNodes(req: WorkerRequest, env: Env): Promise<Response> {
  const origin = requestOrigin(req, env)
  if (req.method === 'GET') {
    const rows = await env.DB.prepare('SELECT * FROM edge_nodes ORDER BY sort_order ASC, id ASC').all<EdgeNodeRow>()
    // Never include plaintext agent install tokens on list polling (only returned on create/detail/reset-token).
    const views = await Promise.all(rows.results.map(n => formatEdgeNodeView(env, n, origin, false)))
    return jsonOK(views)
  }
  if (req.method === 'POST') {
    const body = await readJsonBody<Record<string, unknown>>(req)
    const name = String(body.name || '').trim()
    if (!name) return jsonErr(400, '请填写从机名称')
    const publicPort = Math.min(65535, Math.max(1, Number(body.public_port) || 19090))
    let publicHost = ''
    let publicIp = ''
    try {
      publicHost = normalizeEdgeHost(String(body.public_host || ''))
      publicIp = normalizeEdgeHost(String(body.public_ip || ''))
    } catch (err) {
      return jsonErr(400, err instanceof Error ? err.message : '从机地址无效')
    }
    const tlsMode = ['auto', 'external', 'http'].includes(String(body.tls_mode || '')) ? String(body.tls_mode) : 'auto'
    const quota = Math.max(0, Number(body.traffic_quota) || 0)
    const resetDay = Math.min(28, Math.max(0, Number(body.traffic_reset_day) || 0))
    const maxBalance = Math.min(99, Math.max(1, Number(body.max_balance_streams) || 2))
    const note = String(body.note || '').trim()

    const token = randomHex(32)
    const tokenHash = await sha256Hex(token)
    const tokenCipher = await encryptSecret(token, env.JWT_SECRET)
    const res = await env.DB.prepare(
      `INSERT INTO edge_nodes(name, public_port, public_host, public_ip, tls_mode, token_hash, token_ciphertext, enabled, traffic_quota, traffic_reset_day, max_balance_streams, note)
       VALUES(?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?, ?)`,
    )
      .bind(name, publicPort, publicHost, publicIp, tlsMode, tokenHash, tokenCipher, quota, resetDay, maxBalance, note)
      .run()
    const id = Number(res.meta?.last_row_id || 0)
    const row = await env.DB.prepare('SELECT * FROM edge_nodes WHERE id=?').bind(id).first<EdgeNodeRow>()
    if (!row) return jsonErr(500, '创建从机失败')
    return jsonOK(await formatEdgeNodeView(env, row, origin, true), 201)
  }
  return jsonErr(405, 'method not allowed')
}

export async function handleEdgeNodeByID(req: WorkerRequest, env: Env, id: number, action: string): Promise<Response> {
  const origin = requestOrigin(req, env)
  const existing = await env.DB.prepare('SELECT * FROM edge_nodes WHERE id=?').bind(id).first<EdgeNodeRow>()
  if (!existing) return jsonErr(404, '从机不存在')

  if (!action) {
    if (req.method === 'GET') {
      return jsonOK(await formatEdgeNodeView(env, existing, origin, true))
    }
    if (req.method === 'PUT') {
      const body = await readJsonBody<Record<string, unknown>>(req)
      const name = String(body.name ?? existing.name).trim() || existing.name
      const publicPort = Math.min(65535, Math.max(1, Number(body.public_port ?? existing.public_port) || 19090))
      let publicHost = existing.public_host
      let publicIp = existing.public_ip
      try {
        if (body.public_host !== undefined) publicHost = normalizeEdgeHost(String(body.public_host || ''))
        if (body.public_ip !== undefined) publicIp = normalizeEdgeHost(String(body.public_ip || ''))
      } catch (err) {
        return jsonErr(400, err instanceof Error ? err.message : '从机地址无效')
      }
      const tlsMode = ['auto', 'external', 'http'].includes(String(body.tls_mode ?? existing.tls_mode))
        ? String(body.tls_mode ?? existing.tls_mode)
        : existing.tls_mode
      const enabled = body.enabled === undefined ? existing.enabled : body.enabled ? 1 : 0
      const quota = Math.max(0, Number(body.traffic_quota ?? existing.traffic_quota) || 0)
      const resetDay = Math.min(28, Math.max(0, Number(body.traffic_reset_day ?? existing.traffic_reset_day) || 0))
      const maxBalance = Math.min(99, Math.max(1, Number(body.max_balance_streams ?? existing.max_balance_streams) || 2))
      const note = String(body.note ?? existing.note).trim()
      await env.DB.prepare(
        `UPDATE edge_nodes SET name=?, public_port=?, public_host=?, public_ip=?, tls_mode=?, enabled=?, traffic_quota=?, traffic_reset_day=?, max_balance_streams=?, note=?, updated_at=CURRENT_TIMESTAMP WHERE id=?`,
      )
        .bind(name, publicPort, publicHost, publicIp, tlsMode, enabled, quota, resetDay, maxBalance, note, id)
        .run()
      if (enabled !== existing.enabled) {
        await pushEdgeCtrl(env, id, 'set_enabled', { en: enabled === 1 })
      }
      const updated = (await env.DB.prepare('SELECT * FROM edge_nodes WHERE id=?').bind(id).first<EdgeNodeRow>())!
      return jsonOK(await formatEdgeNodeView(env, updated, origin, true))
    }
    if (req.method === 'DELETE') {
      await env.DB.batch([
        env.DB.prepare('DELETE FROM isp_route_rules WHERE node_id=?').bind(id),
        env.DB.prepare('UPDATE sites SET edge_pinned_node_id=0 WHERE edge_pinned_node_id=?').bind(id),
        env.DB.prepare('UPDATE danmaku_sources SET egress_node_id=0 WHERE egress_node_id=?').bind(id),
        env.DB.prepare('DELETE FROM user_node_quality WHERE node_id=?').bind(id),
        env.DB.prepare('DELETE FROM edge_traffic_batches WHERE node_id=?').bind(id),
        env.DB.prepare('DELETE FROM edge_nodes WHERE id=?').bind(id),
      ])
      return jsonOK({ deleted: true })
    }
    return jsonErr(405, 'method not allowed')
  }

  if (req.method !== 'POST') return jsonErr(405, 'method not allowed')
  switch (action) {
    case 'upgrade': {
      const body = await readJsonBody<{ version?: string }>(req).catch(() => ({} as { version?: string }))
      const version = (body.version || '').trim() || appVersion(env)
      const pushed = await pushEdgeCtrl(env, id, 'upgrade', {
        up: { version, request_id: randomHex(8) },
      })
      if (!pushed.ok) return jsonErr(502, pushed.error || '下发从机升级失败')
      return jsonOK(await formatEdgeNodeView(env, existing, origin, true))
    }
    case 'probe-isp': {
      const pushed = await pushEdgeCtrl(env, id, 'probe_isp')
      if (!pushed.ok) return jsonErr(502, pushed.error || '触发探测失败')
      return jsonOK(await formatEdgeNodeView(env, existing, origin, true))
    }
    case 'reset-circuit': {
      await env.DB.prepare(`UPDATE edge_nodes SET isp_health_json='{}', updated_at=CURRENT_TIMESTAMP WHERE id=?`).bind(id).run()
      const updated = (await env.DB.prepare('SELECT * FROM edge_nodes WHERE id=?').bind(id).first<EdgeNodeRow>())!
      return jsonOK(await formatEdgeNodeView(env, updated, origin, true))
    }
    case 'reset-traffic': {
      await env.DB.prepare('UPDATE edge_nodes SET traffic_used=0, updated_at=CURRENT_TIMESTAMP WHERE id=?').bind(id).run()
      const updated = (await env.DB.prepare('SELECT * FROM edge_nodes WHERE id=?').bind(id).first<EdgeNodeRow>())!
      return jsonOK(await formatEdgeNodeView(env, updated, origin, true))
    }
    case 'reset-token': {
      const token = randomHex(32)
      await env.DB.prepare('UPDATE edge_nodes SET token_hash=?, token_ciphertext=?, updated_at=CURRENT_TIMESTAMP WHERE id=?')
        .bind(await sha256Hex(token), await encryptSecret(token, env.JWT_SECRET), id)
        .run()
      const updated = (await env.DB.prepare('SELECT * FROM edge_nodes WHERE id=?').bind(id).first<EdgeNodeRow>())!
      return jsonOK(await formatEdgeNodeView(env, updated, origin, true))
    }
    default:
      return jsonErr(404, 'not found')
  }
}

// POST /api/agent/heartbeat — Low-frequency adaptive heartbeat (300s idle / 60s active)
export async function handleAgentHeartbeat(req: WorkerRequest, env: Env): Promise<Response> {
  if (req.method !== 'POST') return jsonErr(405, 'method not allowed')
  const nodeId = Number(req.headers.get('X-Yundu-Node-ID') || '0')
  const bearer = (req.headers.get('Authorization') || '').replace(/^Bearer\s+/i, '').trim()
  if (nodeId <= 0 || !bearer) return jsonErr(401, 'unauthorized')

  const node = await env.DB.prepare('SELECT * FROM edge_nodes WHERE id=?').bind(nodeId).first<EdgeNodeRow>()
  if (!node || !timingSafeEqualString(await sha256Hex(bearer), node.token_hash)) {
    return jsonErr(401, 'invalid node credentials')
  }

  const body = await readJsonBody<{
    version?: string
    tls_active?: boolean
    active_streams?: number
    current_bps?: number
    memory_bytes?: number
    uptime_sec?: number
    upstream_latencies?: Record<string, number>
    isp_probe_results?: Record<string, unknown>
    traffic_batch_id?: string
    traffic_reports?: Array<{
      site_id: number
      share_user_id: number
      token_hash: string
      bytes_in: number
      bytes_out: number
      requests: number
      playing: boolean
    }>
  }>(req)

  const detectedIP = clientIPFromRequest(req)
  const nowIso = new Date().toISOString()
  const { idleSec, activeSec } = heartbeatIntervals(env)

  if (node.enabled !== 1) {
    // Disabled edge nodes cannot mutate traffic billing, ISP probes, or adaptive quality scores.
    await env.DB.prepare('UPDATE edge_nodes SET last_seen_at=?, updated_at=CURRENT_TIMESTAMP WHERE id=?').bind(nowIso, nodeId).run()
    return jsonOK({
      ok: true,
      node_enabled: false,
      blocked_users: [],
      revoked_hashes: [],
      user_speed_limits: {},
      traffic_batch_ack_supported: true,
      ack_traffic_batch_id: '',
      heartbeat_idle_sec: idleSec,
      heartbeat_active_sec: activeSec,
    })
  }

  let totalEdgeDelta = 0
  const batchId = (body.traffic_batch_id || '').trim()
  let ackBatchId = ''

  // Deduplicate traffic batch & aggregate writes cleanly to protect D1 free-tier quota
  const statements = []
  if (batchId && Array.isArray(body.traffic_reports) && body.traffic_reports.length > 0) {
    const dup = await env.DB.prepare('SELECT 1 FROM edge_traffic_batches WHERE node_id=? AND batch_id=?')
      .bind(nodeId, batchId)
      .first()
    ackBatchId = batchId
    if (!dup) {
      const day = nowIso.slice(0, 10)
      statements.push(
        env.DB.prepare('INSERT OR IGNORE INTO edge_traffic_batches(node_id, batch_id, created_at) VALUES(?, ?, ?)')
          .bind(nodeId, batchId, Math.floor(Date.now() / 1000)),
      )
      for (const rep of body.traffic_reports) {
        const delta = Math.max(0, Number(rep.bytes_in) || 0) + Math.max(0, Number(rep.bytes_out) || 0)
        totalEdgeDelta += delta
        if (rep.site_id > 0 && delta > 0) {
          statements.push(
            env.DB.prepare('UPDATE sites SET traffic_used=traffic_used+? WHERE id=?').bind(delta, rep.site_id),
            env.DB.prepare(
              `INSERT INTO traffic_daily(site_id, day, bytes_in, bytes_out, requests) VALUES(?, ?, ?, ?, ?)
               ON CONFLICT(site_id, day) DO UPDATE SET bytes_in=bytes_in+excluded.bytes_in, bytes_out=bytes_out+excluded.bytes_out, requests=requests+excluded.requests`,
            ).bind(rep.site_id, day, Math.max(0, rep.bytes_in || 0), Math.max(0, rep.bytes_out || 0), Math.max(0, rep.requests || 0)),
          )
        }
        if (rep.share_user_id > 0 && delta > 0) {
          statements.push(
            env.DB.prepare('UPDATE share_users SET traffic_used=traffic_used+? WHERE id=?').bind(delta, rep.share_user_id),
          )
        }
        if (rep.token_hash) {
          statements.push(
            env.DB.prepare('UPDATE share_user_sessions SET playing=?, last_seen_at=? WHERE token_hash=?')
              .bind(rep.playing ? 1 : 0, nowIso, rep.token_hash),
          )
        }
      }
    }
  }

  statements.push(
    env.DB.prepare(
      `UPDATE edge_nodes SET
        detected_ip=?, agent_version=?, tls_active=?, active_streams=?, current_bps=?,
        memory_bytes=?, uptime_sec=?, traffic_used=traffic_used+?,
        latencies_json=CASE WHEN ?<>'' THEN ? ELSE latencies_json END,
        isp_health_json=CASE WHEN ?<>'' THEN ? ELSE isp_health_json END,
        last_seen_at=?, updated_at=CURRENT_TIMESTAMP
       WHERE id=?`,
    ).bind(
      detectedIP,
      body.version || node.agent_version,
      body.tls_active ? 1 : 0,
      Math.max(0, Number(body.active_streams) || 0),
      Math.max(0, Number(body.current_bps) || 0),
      Math.max(0, Number(body.memory_bytes) || 0),
      Math.max(0, Number(body.uptime_sec) || 0),
      totalEdgeDelta,
      body.upstream_latencies ? JSON.stringify(body.upstream_latencies) : '',
      body.upstream_latencies ? JSON.stringify(body.upstream_latencies) : '',
      body.isp_probe_results ? JSON.stringify(body.isp_probe_results) : '',
      body.isp_probe_results ? JSON.stringify(body.isp_probe_results) : '',
      nowIso,
      nodeId,
    ),
  )

  await env.DB.batch(statements)

  const today = nowIso.slice(0, 10)
  const blocked = await env.DB.prepare(
    `SELECT id FROM share_users
     WHERE enabled=0
        OR (traffic_quota>0 AND traffic_used>=traffic_quota)
        OR (expires_at<>'' AND substr(expires_at, 1, 10) < ?)`,
  )
    .bind(today)
    .all<{ id: number }>()
  const limits = await env.DB.prepare('SELECT id, speed_limit FROM share_users WHERE speed_limit>0').all<{
    id: number
    speed_limit: number
  }>()
  const speedMap: Record<number, number> = {}
  for (const r of limits.results) speedMap[r.id] = r.speed_limit
  const revokeCutoffMs = Date.now() - 6 * 3600 * 1000
  const revokedRows = await env.DB.prepare('SELECT token_hash FROM edge_revoked_sessions WHERE revoked_at_ms>=?')
    .bind(revokeCutoffMs)
    .all<{ token_hash: string }>()
    .catch(() => ({ results: [] as { token_hash: string }[] }))

  return jsonOK(
    {
      ok: true,
      node_enabled: node.enabled === 1,
      blocked_users: blocked.results.map(r => r.id),
      revoked_hashes: revokedRows.results.map(r => r.token_hash),
      user_speed_limits: speedMap,
      traffic_batch_ack_supported: true,
      ack_traffic_batch_id: ackBatchId,
      heartbeat_idle_sec: idleSec,
      heartbeat_active_sec: activeSec,
    },
    200,
    ackBatchId ? { 'X-Yundu-Traffic-Batch-Ack': ackBatchId } : undefined,
  )
}
