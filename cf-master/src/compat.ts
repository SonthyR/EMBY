import { getKvConfig, setKvConfig } from './db.ts'
import { edgeNodeOnlineWindowSec, edgeNodePublicURL, normalizeIspGroup, type IspGroup } from './edges.ts'
import { appVersion, isIsoOnline, jsonErr, jsonOK, readJsonBody } from './http.ts'
import type { EdgeNodeRow, Env, SiteRow } from './types.ts'

const ISP_GROUP_META: Array<{ group: IspGroup; label: string }> = [
  { group: 'ct', label: '电信' },
  { group: 'cu', label: '联通' },
  { group: 'cm', label: '移动' },
  { group: 'other', label: '其他 / 海外' },
]

export async function handleDashboard(env: Env): Promise<Response> {
  const sites = await env.DB.prepare('SELECT * FROM sites ORDER BY sort_order ASC, id ASC').all<SiteRow>()
  let totalTraffic = 0
  let running = 0
  for (const s of sites.results) {
    totalTraffic += s.traffic_used
    if (s.enabled === 1) running++
  }
  return jsonOK({
    total_sites: sites.results.length,
    running_sites: running,
    total_traffic: totalTraffic,
    monthly_traffic: totalTraffic,
    billing_mode: 'bidirectional',
    traffic_reset_day: 1,
    total_requests: 0,
    uptime_seconds: 0,
    live_sites: sites.results.map(s => ({
      id: s.id,
      name: s.name,
      running: s.enabled === 1,
      traffic_quota: s.traffic_quota,
      traffic_used: s.traffic_used,
      monthly_traffic: s.traffic_used,
      requests: 0,
    })),
  })
}

export async function handleDashboardAnalytics(env: Env): Promise<Response> {
  const sites = await env.DB.prepare('SELECT * FROM sites ORDER BY traffic_used DESC').all<SiteRow>()
  const edges = await env.DB.prepare('SELECT * FROM edge_nodes ORDER BY sort_order ASC, id ASC').all<EdgeNodeRow>()
  const shareCountRow = await env.DB.prepare('SELECT COUNT(*) AS cnt FROM share_users').first<{ cnt: number }>()
  const daily = await env.DB.prepare('SELECT day, SUM(bytes_in) AS bi, SUM(bytes_out) AS bo, SUM(requests) AS reqs FROM traffic_daily GROUP BY day ORDER BY day DESC LIMIT 14').all<{
    day: string
    bi: number
    bo: number
    reqs: number
  }>()
  const maxAge = edgeNodeOnlineWindowSec(env)
  let totalBps = 0
  let activeStreams = 0
  let onlineEdges = 0
  let edgeTraffic = 0
  for (const e of edges.results) {
    edgeTraffic += Number(e.traffic_used || 0)
    if (isIsoOnline(e.last_seen_at, maxAge)) {
      onlineEdges++
      activeStreams += e.active_streams
      totalBps += e.current_bps
    }
  }
  const totalTraffic = sites.results.reduce((acc, s) => acc + s.traffic_used, 0)
  const effectiveEdgeTraffic = edgeTraffic > 0 ? edgeTraffic : totalTraffic
  const offloadPercent = effectiveEdgeTraffic > 0 ? 100 : 0
  return jsonOK({
    generated_at: new Date().toISOString(),
    billing_mode: 'bidirectional',
    summary: {
      total_traffic: totalTraffic,
      monthly_traffic: totalTraffic,
      master_traffic: 0,
      edge_traffic: effectiveEdgeTraffic,
      offload_percent: offloadPercent,
      total_requests: daily.results.reduce((a, d) => a + Number(d.reqs || 0), 0),
      active_streams: activeStreams,
      online_sessions: activeStreams,
      share_user_count: Number(shareCountRow?.cnt || 0),
      active_edge_nodes: onlineEdges,
      total_edge_nodes: edges.results.length,
      online_edges: onlineEdges,
      total_edges: edges.results.length,
      total_bps: totalBps,
      running_sites: sites.results.filter(s => s.enabled === 1).length,
      total_sites: sites.results.length,
    },
    node_breakdown: edges.results.map(e => {
      const online = isIsoOnline(e.last_seen_at, maxAge)
      return {
        node_id: e.id,
        name: e.name,
        is_master: false,
        online,
        status: e.enabled === 0 ? 'disabled' : online ? 'online' : 'offline',
        active_streams: online ? e.active_streams : 0,
        current_bps: online ? e.current_bps : 0,
        traffic_used: e.traffic_used,
        traffic_quota: e.traffic_quota,
        share_percent: effectiveEdgeTraffic > 0 ? Math.round((e.traffic_used * 100) / effectiveEdgeTraffic) : 0,
      }
    }),
    top_share_users: [],
    site_breakdown: sites.results.map(s => ({
      id: s.id,
      name: s.name,
      running: s.enabled === 1,
      traffic_used: s.traffic_used,
      monthly_traffic: s.traffic_used,
      cumulative_bytes_in: 0,
      cumulative_bytes_out: s.traffic_used,
      requests: 0,
      traffic_quota: s.traffic_quota,
      share_percent: totalTraffic > 0 ? Math.round((s.traffic_used * 100) / totalTraffic) : 0,
    })),
    daily_activity: daily.results.reverse().map(d => ({
      date: d.day,
      label: d.day.slice(5),
      traffic_bytes: Number(d.bi || 0) + Number(d.bo || 0),
      bytes_in: Number(d.bi || 0),
      bytes_out: Number(d.bo || 0),
      requests: Number(d.reqs || 0),
    })),
  })
}

export async function handleSystemSettings(req: Request, env: Env): Promise<Response> {
  const defaults = {
    ui_mode: 'novice',
    ui_radius: 10,
    traffic_billing_mode: 'bidirectional',
    traffic_reset_day: 1,
    schedule_timezone: 'Asia/Shanghai',
    in_player_site_switch_enabled: true,
    in_player_profile_enabled: true,
    in_player_profile_notice: '',
  }
  if (req.method === 'GET') {
    return jsonOK(await getKvConfig(env.DB, 'system_settings', defaults))
  }
  if (req.method === 'PUT' || req.method === 'POST') {
    const body = await readJsonBody<Record<string, unknown>>(req)
    const merged = { ...(await getKvConfig(env.DB, 'system_settings', defaults)), ...body }
    await setKvConfig(env.DB, 'system_settings', merged)
    return jsonOK(merged)
  }
  return jsonErr(405, 'method not allowed')
}

async function buildISPRoutesResponse(env: Env) {
  const [rulesRes, settingsRes, edgesRes] = await Promise.all([
    env.DB.prepare('SELECT isp_group, node_id, sort_order, enabled FROM isp_route_rules WHERE node_id>0 ORDER BY sort_order ASC, node_id ASC').all<{
      isp_group: string
      node_id: number
      sort_order: number
      enabled: number
    }>(),
    env.DB.prepare('SELECT isp_group, block_connect, strategy FROM isp_group_settings').all<{
      isp_group: string
      block_connect: number
      strategy: string
    }>(),
    env.DB.prepare('SELECT * FROM edge_nodes ORDER BY sort_order ASC, id ASC').all<EdgeNodeRow>(),
  ])

  const settingsMap = new Map<string, { block_connect: boolean; strategy: string }>()
  for (const s of settingsRes.results) {
    settingsMap.set(s.isp_group, {
      block_connect: Number(s.block_connect) === 1,
      strategy: s.strategy === 'balance' ? 'balance' : 'priority',
    })
  }
  const blockNonMainland = settingsMap.get('non_mainland')?.block_connect ?? false

  const maxAge = edgeNodeOnlineWindowSec(env)
  const edgeMap = new Map(edgesRes.results.map(e => [e.id, e]))

  const groups = ISP_GROUP_META.map(({ group, label }) => {
    const grpSetting = settingsMap.get(group) || { block_connect: false, strategy: 'priority' }
    const grpRules = rulesRes.results.filter(r => normalizeIspGroup(r.isp_group) === group)
    const ruleByNode = new Map(grpRules.map(r => [r.node_id, r]))
    const orderedIds: number[] = []
    for (const r of grpRules) {
      if (edgeMap.has(r.node_id) && !orderedIds.includes(r.node_id)) orderedIds.push(r.node_id)
    }
    for (const e of edgesRes.results) {
      if (!orderedIds.includes(e.id)) orderedIds.push(e.id)
    }

    let firstActiveAssigned = false
    const nodes = orderedIds.map(nid => {
      const e = edgeMap.get(nid)!
      const rule = ruleByNode.get(nid)
      const enabled = rule ? Number(rule.enabled) === 1 : true
      const online = e.enabled === 1 && isIsoOnline(e.last_seen_at, maxAge)
      const quotaExceeded = e.traffic_quota > 0 && e.traffic_used >= e.traffic_quota
      const status = e.enabled === 0 ? 'disabled' : quotaExceeded ? 'quota' : online ? 'online' : 'offline'
      const usable = enabled && online && !quotaExceeded
      let active = false
      if (usable) {
        if (grpSetting.strategy === 'balance') {
          active = true
        } else if (!firstActiveAssigned) {
          active = true
          firstActiveAssigned = true
        }
      }
      return {
        node_id: e.id,
        name: e.name,
        is_master: false,
        enabled,
        online,
        status,
        active,
        max_balance_streams: Math.max(1, Number(e.max_balance_streams) || 2),
        active_sessions: online ? e.active_streams : 0,
        public_url: edgeNodePublicURL(e),
      }
    })

    return {
      group,
      label,
      strategy: grpSetting.strategy,
      block_connect: grpSetting.block_connect,
      nodes,
    }
  })

  return {
    block_non_mainland: blockNonMainland,
    edge_bind_client_ip: true,
    edge_bind_client_ip_mode: 'compatible',
    legacy_ip_check_nodes: 0,
    groups,
    asn_source: 'cloudflare_native',
  }
}

export async function handleISPRoutes(req: Request, env: Env): Promise<Response> {
  if (req.method === 'GET') {
    return jsonOK(await buildISPRoutesResponse(env))
  }
  if (req.method === 'PUT') {
    const body = await readJsonBody<{
      group?: string
      nodes?: Array<{ node_id: number; enabled: boolean; max_balance_streams?: number }>
      strategy?: string
      block_connect?: boolean
      block_non_mainland?: boolean
      rules?: Array<{ isp_group: string; node_id: number; sort_order: number; enabled: boolean }>
    }>(req)

    if (typeof body.block_non_mainland === 'boolean') {
      await env.DB.prepare(
        `INSERT INTO isp_group_settings(isp_group, block_connect, strategy, updated_at) VALUES('non_mainland', ?, 'priority', CURRENT_TIMESTAMP)
         ON CONFLICT(isp_group) DO UPDATE SET block_connect=excluded.block_connect, updated_at=CURRENT_TIMESTAMP`,
      )
        .bind(body.block_non_mainland ? 1 : 0)
        .run()
    }

    if (body.group) {
      const group = normalizeIspGroup(body.group)
      if (typeof body.strategy === 'string') {
        const strategy = body.strategy === 'balance' ? 'balance' : 'priority'
        await env.DB.prepare(
          `INSERT INTO isp_group_settings(isp_group, block_connect, strategy, updated_at) VALUES(?, 0, ?, CURRENT_TIMESTAMP)
           ON CONFLICT(isp_group) DO UPDATE SET strategy=excluded.strategy, updated_at=CURRENT_TIMESTAMP`,
        )
          .bind(group, strategy)
          .run()
      }
      if (typeof body.block_connect === 'boolean') {
        await env.DB.prepare(
          `INSERT INTO isp_group_settings(isp_group, block_connect, strategy, updated_at) VALUES(?, ?, 'priority', CURRENT_TIMESTAMP)
           ON CONFLICT(isp_group) DO UPDATE SET block_connect=excluded.block_connect, updated_at=CURRENT_TIMESTAMP`,
        )
          .bind(group, body.block_connect ? 1 : 0)
          .run()
      }
      if (Array.isArray(body.nodes)) {
        const stmts = [env.DB.prepare('DELETE FROM isp_route_rules WHERE isp_group=?').bind(group)]
        let order = 0
        for (const item of body.nodes) {
          const nid = Number(item.node_id)
          if (!Number.isInteger(nid) || nid <= 0) continue // CF Master forbids node_id=0
          stmts.push(
            env.DB.prepare('INSERT INTO isp_route_rules(isp_group, node_id, sort_order, enabled) VALUES(?, ?, ?, ?)')
              .bind(group, nid, order++, item.enabled ? 1 : 0),
          )
          if (item.max_balance_streams !== undefined) {
            const cap = Math.min(99, Math.max(1, Number(item.max_balance_streams) || 2))
            stmts.push(env.DB.prepare('UPDATE edge_nodes SET max_balance_streams=? WHERE id=?').bind(cap, nid))
          }
        }
        await env.DB.batch(stmts)
      }
    } else if (Array.isArray(body.rules)) {
      await env.DB.batch([
        env.DB.prepare('DELETE FROM isp_route_rules'),
        ...body.rules
          .filter(r => r.node_id > 0) // CF Master forbids node_id=0 (master direct egress)
          .map(r =>
            env.DB.prepare('INSERT INTO isp_route_rules(isp_group, node_id, sort_order, enabled) VALUES(?, ?, ?, ?)')
              .bind(normalizeIspGroup(r.isp_group), r.node_id, r.sort_order, r.enabled ? 1 : 0),
          ),
      ])
    }

    return jsonOK(await buildISPRoutesResponse(env))
  }
  return jsonErr(405, 'method not allowed')
}

export function handleIngressCapabilities(env: Env): Response {
  return jsonOK({
    panel_tls_enabled: true,
    site_listener_scheme: 'https',
    app_version: appVersion(env),
    cf_master_mode: true,
    forced_edge_full: true,
  })
}

export function handleMasterNodeStub(env: Env): Response {
  return jsonOK({
    id: 0,
    name: 'Cloudflare 主控（仅控制面，不直接回源）',
    is_master: true,
    enabled: false,
    online: true,
    public_port: 443,
    listen_port: 443,
    public_host: '',
    public_ip: '',
    detected_ip: '',
    tls_mode: 'external',
    tls_active: true,
    agent_version: appVersion(env),
    master_version: appVersion(env),
    active_streams: 0,
    current_bps: 0,
    traffic_used: 0,
    traffic_quota: 0,
    traffic_reset_day: 0,
    note: '',
    public_url: '',
    status: 'online',
    created_at: '',
    updated_at: '',
  })
}
