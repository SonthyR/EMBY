import { getKvConfig, setKvConfig } from './db.ts'
import { edgeNodeOnlineWindowSec } from './edges.ts'
import { appVersion, isIsoOnline, jsonErr, jsonOK, readJsonBody } from './http.ts'
import type { EdgeNodeRow, Env, SiteRow } from './types.ts'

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
  for (const e of edges.results) {
    if (isIsoOnline(e.last_seen_at, maxAge)) {
      onlineEdges++
      activeStreams += e.active_streams
      totalBps += e.current_bps
    }
  }
  const totalTraffic = sites.results.reduce((acc, s) => acc + s.traffic_used, 0)
  return jsonOK({
    generated_at: new Date().toISOString(),
    billing_mode: 'bidirectional',
    summary: {
      total_traffic: totalTraffic,
      monthly_traffic: totalTraffic,
      total_requests: daily.results.reduce((a, d) => a + Number(d.reqs || 0), 0),
      active_streams: activeStreams,
      online_sessions: activeStreams,
      online_edges: onlineEdges,
      total_edges: edges.results.length,
      total_bps: totalBps,
      running_sites: sites.results.filter(s => s.enabled === 1).length,
      total_sites: sites.results.length,
    },
    node_breakdown: edges.results.map(e => ({
      node_id: e.id,
      name: e.name,
      is_master: false,
      online: isIsoOnline(e.last_seen_at, maxAge),
      active_streams: e.active_streams,
      current_bps: e.current_bps,
      traffic_used: e.traffic_used,
      traffic_quota: e.traffic_quota,
      share_percent: totalTraffic > 0 ? Math.round((e.traffic_used * 100) / totalTraffic) : 0,
    })),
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
  if (req.method === 'PUT') {
    const body = await readJsonBody<Record<string, unknown>>(req)
    const merged = { ...(await getKvConfig(env.DB, 'system_settings', defaults)), ...body }
    await setKvConfig(env.DB, 'system_settings', merged)
    return jsonOK(merged)
  }
  return jsonErr(405, 'method not allowed')
}

export async function handleISPRoutes(req: Request, env: Env): Promise<Response> {
  if (req.method === 'GET') {
    const rules = await env.DB.prepare('SELECT * FROM isp_route_rules ORDER BY isp_group, sort_order ASC').all()
    const settings = await env.DB.prepare('SELECT * FROM isp_group_settings').all()
    return jsonOK({ rules: rules.results, settings: settings.results, asn_source: 'cloudflare_native' })
  }
  if (req.method === 'PUT') {
    const body = await readJsonBody<{
      rules?: Array<{ isp_group: string; node_id: number; sort_order: number; enabled: boolean }>
    }>(req)
    if (Array.isArray(body.rules)) {
      await env.DB.batch([
        env.DB.prepare('DELETE FROM isp_route_rules'),
        ...body.rules
          .filter(r => r.node_id > 0) // CF Master forbids node_id=0 (master direct egress)
          .map(r =>
            env.DB.prepare('INSERT INTO isp_route_rules(isp_group, node_id, sort_order, enabled) VALUES(?, ?, ?, ?)')
              .bind(r.isp_group, r.node_id, r.sort_order, r.enabled ? 1 : 0),
          ),
      ])
    }
    return jsonOK({ saved: true })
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
    enabled: false,
    online: true,
    agent_version: appVersion(env),
    master_version: appVersion(env),
    active_streams: 0,
    current_bps: 0,
    traffic_used: 0,
    traffic_quota: 0,
    status: 'control_plane_only',
  })
}
