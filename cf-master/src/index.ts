import { getAdminClaims, handleAccount, handleAuthCheck, handleLogin, handleLogout, handleSetup } from './auth.ts'
import { handleClientBranding } from './branding.ts'
import {
  handleAdaptiveRouteScores,
  handleDashboard,
  handleDashboardAnalytics,
  handleIngressCapabilities,
  handleISPRoutes,
  handleMasterNodeStub,
  handleSystemSettings,
} from './compat.ts'
import { handleDanmakuProxy, handleDanmakuSourceByID, handleDanmakuSources, handleDanmakuSourcesReorder, handleDanmakuTest } from './danmaku.ts'
import { ensureSchema, getKvConfig, setKvConfig } from './db.ts'
import { handleAgentHeartbeat, handleEdgeNodeByID, handleEdgeNodes } from './edges.ts'
import { appVersion, isSameOriginRequest, isStateChangingMethod, jsonErr, jsonOK, readJsonBody, withSecurityHeaders } from './http.ts'
import { handleAgentKeepAliveReport, handleKeepAliveList, handleKeepAliveRunAll, runScheduledKeepAlive } from './keepalive.ts'
import { tryHandleEmbyProxy } from './proxy.ts'
import {
  handleLiveSessions,
  handleRedeemCodeByID,
  handleRedeemCodes,
  handleRedeemRegister,
  handleShareAdminOwner,
  handleShareSelf,
  handleShareUserByID,
  handleShareUsers,
  handleShareUsersReorder,
} from './shares.ts'
import { handleSiteByID, handleSites } from './sites.ts'
import { handleTelegramSettings, handleTelegramWebhook } from './telegram.ts'
import type { Env, ExecutionContextLike, WorkerRequest } from './types.ts'

export async function handleRequest(req: WorkerRequest, env: Env, ctx?: ExecutionContextLike): Promise<Response> {
  const resp = await routeRequest(req, env, ctx)
  return withSecurityHeaders(resp, req)
}

async function routeRequest(req: WorkerRequest, env: Env, ctx?: ExecutionContextLike): Promise<Response> {
  await ensureSchema(env.DB)

  const url = new URL(req.url)
  const pathname = url.pathname

  // 1. Account-linked Danmaku proxy (forced edge egress)
  if (pathname.startsWith('/dm/')) {
    return handleDanmakuProxy(req, env)
  }

  // Enforce same-origin CSRF protection on all browser state-changing API calls
  // (excluding signed machine-to-machine agent & Telegram webhook endpoints).
  if (
    pathname.startsWith('/api/') &&
    isStateChangingMethod(req.method) &&
    !pathname.startsWith('/api/agent/') &&
    pathname !== '/api/telegram/webhook' &&
    !isSameOriginRequest(req, env)
  ) {
    return jsonErr(403, 'same-origin request required')
  }

  // 2. Public API & Agent endpoints
  if (pathname === '/api/panel-ready') return jsonOK({ ready: true, mode: 'cf-master', version: appVersion(env) })
  if (pathname === '/api/auth/check') return handleAuthCheck(req, env)
  if (pathname === '/api/auth/setup') return handleSetup(req, env)
  if (pathname === '/api/auth/login') return handleLogin(req, env)
  if (pathname === '/api/auth/logout') return handleLogout(req)
  if (pathname === '/api/agent/heartbeat') return handleAgentHeartbeat(req, env)
  if (pathname === '/api/agent/keepalive-report') return handleAgentKeepAliveReport(req, env)
  if (pathname === '/api/telegram/webhook') return handleTelegramWebhook(req, env)
  if (pathname === '/api/redeem/register') return handleRedeemRegister(req, env)

  // Share user self-service (/api/me*)
  if (pathname === '/api/me' || pathname.startsWith('/api/me/')) {
    return handleShareSelf(req, env, pathname.replace(/^\/api\/me\/?/, ''))
  }

  // 3. Protected Admin API
  if (pathname.startsWith('/api/')) {
    const claims = await getAdminClaims(req, env)
    if (!claims) return jsonErr(401, 'unauthorized')

    if (pathname === '/api/account') return handleAccount(req, env, claims)
    if (pathname === '/api/dashboard') return handleDashboard(env)
    if (pathname === '/api/dashboard-analytics') return handleDashboardAnalytics(env)
    if (pathname === '/api/dashboard-insights') return jsonOK({ log_healthy: true, latest_log_ms: 0, log_count_today: 0, dropped_logs: 0, schedule_enabled: false, schedule_label: 'CF Cron', hourly_requests: [] })
    if (pathname === '/api/dashboard-trends') return jsonOK({ range: '24h', bucket_seconds: 3600, points: [] })
    if (pathname === '/api/system-settings') return handleSystemSettings(req, env)
    if (pathname === '/api/ingress-capabilities') return handleIngressCapabilities(env)
    if (pathname === '/api/master-node') return handleMasterNodeStub(env)
    if (pathname === '/api/isp-routes') return handleISPRoutes(req, env)
    if (pathname === '/api/isp-routes/adaptive-scores') return handleAdaptiveRouteScores(req, env)
    if (pathname === '/api/ip2region') {
      return jsonOK({
        v4: { version: 'v4', downloaded: true, size_bytes: 0 },
        v6: { version: 'v6', downloaded: true, size_bytes: 0 },
        mirrors: [],
        cf_native: true,
      })
    }
    if (pathname === '/api/live-sessions') return handleLiveSessions(req, env)
    if (pathname === '/api/keepalive') return handleKeepAliveList(req, env)
    if (pathname === '/api/keepalive/run-all') return handleKeepAliveRunAll(req, env)
    if (pathname === '/api/telegram-report') return handleTelegramSettings(req, env)
    if (pathname === '/api/request-logs') return jsonOK({ logs: [], dropped_logs: 0 })
    if (pathname === '/api/system/update/check') {
      return jsonOK({
        current_version: appVersion(env),
        latest_version: appVersion(env),
        update_available: false,
        update_supported: false,
        unsupported_reason: 'CF 主控请通过 wrangler deploy 或 GitHub Actions 更新',
      })
    }
    if (pathname === '/api/client-filter') {
      if (req.method === 'GET') return jsonOK(await getKvConfig(env.DB, 'client_filter', { mode: 'off', rules: [] }))
      if (req.method === 'PUT') {
        const body = await readJsonBody(req)
        await setKvConfig(env.DB, 'client_filter', body)
        return jsonOK(body)
      }
    }
    if (pathname === '/api/client-branding' || pathname.startsWith('/api/client-branding/')) {
      return handleClientBranding(req, env, pathname.slice('/api/client-branding'.length))
    }
    if (pathname === '/api/share-alerts') {
      if (req.method === 'GET') return jsonOK(await getKvConfig(env.DB, 'share_alerts', { enabled: true, expiry_days: 3, quota_warning_pct: 80 }))
      if (req.method === 'PUT') {
        const body = await readJsonBody(req)
        await setKvConfig(env.DB, 'share_alerts', body)
        return jsonOK(body)
      }
    }

    if (pathname === '/api/sites') return handleSites(req, env)
    if (pathname === '/api/sites/reorder' && req.method === 'PUT') {
      const body = await readJsonBody<{ site_ids?: number[] }>(req)
      const ids = Array.isArray(body.site_ids) ? body.site_ids.map(Number) : []
      await env.DB.batch(ids.map((sid, idx) => env.DB.prepare('UPDATE sites SET sort_order=? WHERE id=?').bind(idx, sid)))
      return jsonOK({ site_ids: ids })
    }
    if (pathname.startsWith('/api/sites/')) {
      const rest = pathname.slice('/api/sites/'.length)
      const slash = rest.indexOf('/')
      const id = Number(slash === -1 ? rest : rest.slice(0, slash))
      const tail = slash === -1 ? '' : rest.slice(slash + 1)
      if (!id || id <= 0) return jsonErr(400, 'invalid site id')
      return handleSiteByID(req, env, id, tail)
    }

    if (pathname === '/api/edge-nodes') return handleEdgeNodes(req, env)
    if (pathname === '/api/edge-nodes/reorder' && req.method === 'PUT') {
      const body = await readJsonBody<{ node_ids?: number[] }>(req)
      const ids = Array.isArray(body.node_ids) ? body.node_ids.map(Number) : []
      await env.DB.batch(ids.map((nid, idx) => env.DB.prepare('UPDATE edge_nodes SET sort_order=? WHERE id=?').bind(idx, nid)))
      return jsonOK({ node_ids: ids })
    }
    if (pathname.startsWith('/api/edge-nodes/')) {
      const rest = pathname.slice('/api/edge-nodes/'.length)
      const slash = rest.indexOf('/')
      const id = Number(slash === -1 ? rest : rest.slice(0, slash))
      const action = slash === -1 ? '' : rest.slice(slash + 1)
      if (!id || id <= 0) return jsonErr(400, 'invalid edge node id')
      return handleEdgeNodeByID(req, env, id, action)
    }

    if (pathname === '/api/share-users') return handleShareUsers(req, env)
    if (pathname === '/api/share-users/reorder') return handleShareUsersReorder(req, env)
    if (pathname === '/api/share-users/admin-owner') return handleShareAdminOwner(req, env)
    if (pathname.startsWith('/api/share-users/')) {
      const rest = pathname.slice('/api/share-users/'.length)
      const slash = rest.indexOf('/')
      const id = Number(slash === -1 ? rest : rest.slice(0, slash))
      const tail = slash === -1 ? '' : rest.slice(slash + 1)
      if (!id || id <= 0) return jsonErr(400, 'invalid share user id')
      return handleShareUserByID(req, env, id, tail)
    }

    if (pathname === '/api/redeem-codes') return handleRedeemCodes(req, env)
    if (pathname.startsWith('/api/redeem-codes/')) {
      const rest = pathname.slice('/api/redeem-codes/'.length)
      const slash = rest.indexOf('/')
      const id = Number(slash === -1 ? rest : rest.slice(0, slash))
      const action = slash === -1 ? '' : rest.slice(slash + 1)
      if (!id || id <= 0) return jsonErr(400, 'invalid redeem code id')
      return handleRedeemCodeByID(req, env, id, action)
    }

    if (pathname === '/api/danmaku-sources') return handleDanmakuSources(req, env)
    if (pathname === '/api/danmaku-sources/reorder') return handleDanmakuSourcesReorder(req, env)
    if (pathname === '/api/danmaku-sources/test') return handleDanmakuTest(req, env)
    if (pathname.startsWith('/api/danmaku-sources/')) {
      const rest = pathname.slice('/api/danmaku-sources/'.length)
      const slash = rest.indexOf('/')
      const id = Number(slash === -1 ? rest : rest.slice(0, slash))
      const action = slash === -1 ? '' : rest.slice(slash + 1)
      if (!id || id <= 0) return jsonErr(400, 'invalid danmaku source id')
      return handleDanmakuSourceByID(req, env, id, action)
    }

    return jsonErr(404, 'API route not found')
  }

  // 4. Emby Proxy Gateway (forced edge egress + 307 video offload!)
  const proxied = await tryHandleEmbyProxy(req, env, ctx)
  if (proxied) return proxied

  // 5. Serve pre-built Vue 3 Web UI via Cloudflare Workers Static Assets
  if (env.ASSETS) {
    return env.ASSETS.fetch(req)
  }
  return new Response('Yundu CF Master is running. Build ../web/static/app or deploy with [assets] enabled.', {
    status: 200,
    headers: { 'Content-Type': 'text/plain; charset=utf-8' },
  })
}

export default {
  async fetch(req: WorkerRequest, env: Env, ctx: ExecutionContextLike): Promise<Response> {
    try {
      return await handleRequest(req, env, ctx)
    } catch (err) {
      console.error('[cf-master] unhandled error:', err)
      return withSecurityHeaders(jsonErr(500, '服务器内部错误'), req)
    }
  },
  async scheduled(_event: unknown, env: Env, ctx: ExecutionContextLike): Promise<void> {
    await ensureSchema(env.DB)
    ctx.waitUntil(runScheduledKeepAlive(env))
    ctx.waitUntil(
      env.DB.batch([
        env.DB.prepare('DELETE FROM edge_revoked_sessions WHERE revoked_at_ms<?').bind(Date.now() - 6 * 3600 * 1000),
        env.DB.prepare('DELETE FROM edge_traffic_batches WHERE created_at<?').bind(Math.floor(Date.now() / 1000) - 7 * 86400),
        env.DB.prepare("DELETE FROM danmaku_id_map WHERE created_at < datetime('now', '-14 days')"),
      ]).catch(() => {}),
    )
  },
}
