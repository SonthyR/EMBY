import { encryptSecret } from './crypto.ts'
import { jsonErr, jsonOK, normalizeEdgeHost, normalizePathPrefix, normalizeTargetUrl, readJsonBody } from './http.ts'
import type { Env, SiteRow, WorkerRequest } from './types.ts'
import { handleSiteKeepAlive } from './keepalive.ts'

export function formatSiteView(row: SiteRow, accountCount = 0) {
  return {
    id: row.id,
    sort_order: row.sort_order,
    name: row.name,
    enabled: row.enabled === 1,
    running: row.enabled === 1,
    target_url: row.target_url,
    ingress_mode: row.ingress_mode || 'path',
    listen_port: 443,
    public_host: row.public_host,
    path_prefix: row.path_prefix,
    main_video_stream_mode: row.main_video_stream_mode || 'proxy',
    // CF Master strictly forces single-origin-IP edge_full for every site!
    edge_routing_mode: 'edge_full',
    edge_pinned_node_id: row.edge_pinned_node_id,
    ua_mode: row.ua_mode || 'passthrough',
    custom_user_agent: row.custom_user_agent,
    traffic_quota: row.traffic_quota,
    traffic_used: row.traffic_used,
    monthly_traffic: row.traffic_used,
    speed_limit: row.speed_limit,
    max_concurrent_streams: row.max_concurrent_streams,
    block_download: row.block_download === 1,
    direct_redirect_cache_sec: row.direct_redirect_cache_sec,
    account_count: accountCount,
    created_at: row.created_at,
    updated_at: row.updated_at,
  }
}

export async function handleSites(req: WorkerRequest, env: Env): Promise<Response> {
  if (req.method === 'GET') {
    const sites = await env.DB.prepare('SELECT * FROM sites ORDER BY sort_order ASC, id ASC').all<SiteRow>()
    const counts = await env.DB.prepare('SELECT site_id, COUNT(*) AS cnt FROM site_accounts GROUP BY site_id').all<{
      site_id: number
      cnt: number
    }>()
    const countMap = new Map(counts.results.map(c => [c.site_id, Number(c.cnt)]))
    return jsonOK(sites.results.map(s => formatSiteView(s, countMap.get(s.id) || 0)))
  }

  if (req.method === 'POST') {
    const body = await readJsonBody<Record<string, unknown>>(req)
    const name = String(body.name || '').trim()
    if (!name) return jsonErr(400, '请填写站点名称')

    let targetUrl: string
    let pathPrefix: string
    try {
      targetUrl = normalizeTargetUrl(String(body.target_url || ''))
      pathPrefix = normalizePathPrefix(String(body.path_prefix || ''))
    } catch (err) {
      return jsonErr(400, err instanceof Error ? err.message : '站点配置无效')
    }
    let publicHost = ''
    try {
      publicHost = normalizeEdgeHost(String(body.public_host || ''))
    } catch (err) {
      return jsonErr(400, err instanceof Error ? err.message : '访问域名无效')
    }
    if (!pathPrefix && !publicHost) {
      return jsonErr(400, 'CF 主控模式下站点必须配置路径前缀（如 /emby）或访问域名')
    }

    // Strict architectural rule: CF Master NEVER hits origin directly — reject `master` mode!
    const requestedEdgeMode = String(body.edge_routing_mode || 'edge_full').trim()
    if (requestedEdgeMode === 'master') {
      return jsonErr(400, 'CF 主控禁止站点直连主控回源，必须使用同源单 IP 从机出口（edge_full）')
    }
    const pinnedNodeId = Math.max(0, Number(body.edge_pinned_node_id) || 0)
    if (pinnedNodeId > 0) {
      const nodeExists = await env.DB.prepare('SELECT id FROM edge_nodes WHERE id=?').bind(pinnedNodeId).first()
      if (!nodeExists) return jsonErr(400, `绑定的从机 #${pinnedNodeId} 不存在`)
    } else {
      const anyEdge = await env.DB.prepare('SELECT COUNT(*) AS cnt FROM edge_nodes').first<{ cnt: number }>()
      if (!anyEdge || Number(anyEdge.cnt) === 0) {
        return jsonErr(400, '请先添加至少一台从机节点：CF 主控强制所有站点走从机出口')
      }
    }

    const ingressMode = publicHost && !pathPrefix ? 'host' : 'path'
    const streamMode = String(body.main_video_stream_mode || 'proxy') === 'direct' ? 'direct' : 'proxy'
    const uaMode = String(body.ua_mode || 'passthrough')
    const customUA = String(body.custom_user_agent || '').trim()
    const quota = Math.max(0, Number(body.traffic_quota) || 0)
    const speedLimit = Math.max(0, Number(body.speed_limit) || 0)
    const maxStreams = Math.max(0, Number(body.max_concurrent_streams) || 0)
    const blockDownload = body.block_download ? 1 : 0
    const directCache = Math.max(0, Number(body.direct_redirect_cache_sec) || 0)

    const res = await env.DB.prepare(
      `INSERT INTO sites(name, path_prefix, public_host, ingress_mode, target_url, main_video_stream_mode, edge_routing_mode, edge_pinned_node_id, ua_mode, custom_user_agent, enabled, traffic_quota, speed_limit, max_concurrent_streams, block_download, direct_redirect_cache_sec)
       VALUES(?, ?, ?, ?, ?, ?, 'edge_full', ?, ?, ?, 1, ?, ?, ?, ?, ?)`,
    )
      .bind(
        name,
        pathPrefix,
        publicHost,
        ingressMode,
        targetUrl,
        streamMode,
        pinnedNodeId,
        uaMode,
        customUA,
        quota,
        speedLimit,
        maxStreams,
        blockDownload,
        directCache,
      )
      .run()
    const id = Number(res.meta?.last_row_id || 0)
    let accountCount = 0
    if (Array.isArray(body.accounts) && body.accounts.length > 0) {
      const accStmts = []
      for (const rawAcc of body.accounts as Array<Record<string, unknown>>) {
        const username = String(rawAcc.username || rawAcc.account_name || '').trim()
        const accountName = String(rawAcc.account_name || username).trim()
        if (!username) continue
        const pwCipher = rawAcc.password ? await encryptSecret(String(rawAcc.password), env.JWT_SECRET) : ''
        const secCipher = rawAcc.security_password ? await encryptSecret(String(rawAcc.security_password), env.JWT_SECRET) : ''
        const expiresAt = String(rawAcc.expires_at || '').trim()
        const note = String(rawAcc.note || '').trim()
        accStmts.push(
          env.DB.prepare(
            'INSERT INTO site_accounts(site_id, account_name, username, password_ciphertext, security_password_ciphertext, expires_at, note) VALUES(?, ?, ?, ?, ?, ?, ?)',
          ).bind(id, accountName, username, pwCipher, secCipher, expiresAt, note),
        )
        accountCount++
      }
      if (accStmts.length > 0) await env.DB.batch(accStmts)
    }
    const created = (await env.DB.prepare('SELECT * FROM sites WHERE id=?').bind(id).first<SiteRow>())!
    return jsonOK(formatSiteView(created, accountCount), 201)
  }
  return jsonErr(405, 'method not allowed')
}

export async function handleSiteByID(req: WorkerRequest, env: Env, id: number, tail: string): Promise<Response> {
  const site = await env.DB.prepare('SELECT * FROM sites WHERE id=?').bind(id).first<SiteRow>()
  if (!site) return jsonErr(404, 'site not found')

  if (tail === 'keepalive' || tail.startsWith('keepalive/')) {
    return handleSiteKeepAlive(req, env, site, tail.replace(/^keepalive\/?/, ''))
  }
  if (tail === 'accounts' || tail.startsWith('accounts/')) {
    return handleSiteAccounts(req, env, site, tail.replace(/^accounts\/?/, ''))
  }
  if (tail === 'icon') {
    return new Response(null, { status: 404, headers: { 'X-Site-Icon-Source': 'default' } })
  }
  if (tail === 'toggle' && req.method === 'POST') {
    const next = site.enabled === 1 ? 0 : 1
    await env.DB.prepare('UPDATE sites SET enabled=?, updated_at=CURRENT_TIMESTAMP WHERE id=?').bind(next, id).run()
    return jsonOK({ enabled: next === 1 })
  }
  if (tail === 'diag' && req.method === 'GET') {
    return jsonOK({
      health: { status: site.enabled === 1 ? 'online' : 'offline', probe: { http_status: 200, latency_ms: 0 } },
      mode: 'cf-master-edge-full',
    })
  }
  if (tail !== '') return jsonErr(404, 'not found')

  if (req.method === 'GET') {
    const cnt = await env.DB.prepare('SELECT COUNT(*) AS cnt FROM site_accounts WHERE site_id=?').bind(id).first<{ cnt: number }>()
    return jsonOK(formatSiteView(site, Number(cnt?.cnt || 0)))
  }
  if (req.method === 'PUT') {
    const body = await readJsonBody<Record<string, unknown>>(req)
    const requestedEdgeMode = String(body.edge_routing_mode ?? 'edge_full').trim()
    if (requestedEdgeMode === 'master') {
      return jsonErr(400, 'CF 主控禁止站点直连主控回源，必须使用同源单 IP 从机出口（edge_full）')
    }
    const name = String(body.name ?? site.name).trim() || site.name
    let targetUrl: string
    let pathPrefix: string
    try {
      targetUrl = body.target_url ? normalizeTargetUrl(String(body.target_url)) : site.target_url
      pathPrefix = body.path_prefix !== undefined ? normalizePathPrefix(String(body.path_prefix)) : site.path_prefix
    } catch (err) {
      return jsonErr(400, err instanceof Error ? err.message : '站点配置无效')
    }
    let publicHost = site.public_host
    if (body.public_host !== undefined) {
      try {
        publicHost = normalizeEdgeHost(String(body.public_host || ''))
      } catch (err) {
        return jsonErr(400, err instanceof Error ? err.message : '访问域名无效')
      }
    }
    if (!pathPrefix && !publicHost) {
      return jsonErr(400, 'CF 主控模式下站点必须配置路径前缀（如 /emby）或访问域名')
    }
    const ingressMode = publicHost && !pathPrefix ? 'host' : 'path'
    const pinnedNodeId = Math.max(0, Number(body.edge_pinned_node_id ?? site.edge_pinned_node_id) || 0)
    const streamMode = String(body.main_video_stream_mode ?? site.main_video_stream_mode) === 'direct' ? 'direct' : 'proxy'
    const uaMode = String(body.ua_mode ?? site.ua_mode) || 'passthrough'
    const customUA = String(body.custom_user_agent ?? site.custom_user_agent).trim()
    const quota = Math.max(0, Number(body.traffic_quota ?? site.traffic_quota) || 0)
    const speedLimit = Math.max(0, Number(body.speed_limit ?? site.speed_limit) || 0)
    const maxStreams = Math.max(0, Number(body.max_concurrent_streams ?? site.max_concurrent_streams) || 0)
    const blockDownload = body.block_download === undefined ? site.block_download : body.block_download ? 1 : 0
    const directCache = Math.max(0, Number(body.direct_redirect_cache_sec ?? site.direct_redirect_cache_sec) || 0)

    await env.DB.prepare(
      `UPDATE sites SET name=?, path_prefix=?, public_host=?, ingress_mode=?, target_url=?, main_video_stream_mode=?, edge_routing_mode='edge_full',
       edge_pinned_node_id=?, ua_mode=?, custom_user_agent=?, traffic_quota=?, speed_limit=?, max_concurrent_streams=?,
       block_download=?, direct_redirect_cache_sec=?, updated_at=CURRENT_TIMESTAMP WHERE id=?`,
    )
      .bind(
        name,
        pathPrefix,
        publicHost,
        ingressMode,
        targetUrl,
        streamMode,
        pinnedNodeId,
        uaMode,
        customUA,
        quota,
        speedLimit,
        maxStreams,
        blockDownload,
        directCache,
        id,
      )
      .run()
    const updated = (await env.DB.prepare('SELECT * FROM sites WHERE id=?').bind(id).first<SiteRow>())!
    const cnt = await env.DB.prepare('SELECT COUNT(*) AS cnt FROM site_accounts WHERE site_id=?').bind(id).first<{ cnt: number }>()
    return jsonOK(formatSiteView(updated, Number(cnt?.cnt || 0)))
  }
  if (req.method === 'DELETE') {
    const stale = await env.DB.prepare('SELECT token_hash FROM share_user_sessions WHERE site_id=?')
      .bind(id)
      .all<{ token_hash: string }>()
    const nowMs = Date.now()
    const stmts = [
      ...stale.results.map(s =>
        env.DB.prepare('INSERT OR REPLACE INTO edge_revoked_sessions(token_hash, revoked_at_ms) VALUES(?, ?)').bind(s.token_hash, nowMs),
      ),
      env.DB.prepare('DELETE FROM share_user_sessions WHERE site_id=?').bind(id),
      env.DB.prepare('DELETE FROM traffic_daily WHERE site_id=?').bind(id),
      env.DB.prepare('DELETE FROM site_accounts WHERE site_id=?').bind(id),
      env.DB.prepare('DELETE FROM site_keepalive_settings WHERE site_id=?').bind(id),
      env.DB.prepare('DELETE FROM site_keepalive_accounts WHERE site_id=?').bind(id),
      env.DB.prepare('DELETE FROM share_user_sites WHERE site_id=?').bind(id),
      env.DB.prepare('DELETE FROM sites WHERE id=?').bind(id),
    ]
    await env.DB.batch(stmts)
    return jsonOK({ deleted: true })
  }
  return jsonErr(405, 'method not allowed')
}

async function handleSiteAccounts(req: Request, env: Env, site: SiteRow, sub: string): Promise<Response> {
  if (!sub) {
    if (req.method === 'GET') {
      const rows = await env.DB.prepare(
        'SELECT id, site_id, account_name, username, password_ciphertext, security_password_ciphertext, expires_at, note, reminder_days, created_at, updated_at FROM site_accounts WHERE site_id=? ORDER BY id ASC',
      )
        .bind(site.id)
        .all<Record<string, unknown>>()
      return jsonOK(
        rows.results.map(r => ({
          id: r.id,
          site_id: r.site_id,
          site_name: site.name,
          account_name: r.account_name,
          username: r.username,
          password_configured: Boolean(r.password_ciphertext),
          security_password_configured: Boolean(r.security_password_ciphertext),
          expires_at: r.expires_at,
          note: r.note,
          reminder_days: r.reminder_days ?? null,
          lifecycle: 'active',
          status: 'active',
          created_at: r.created_at,
          updated_at: r.updated_at,
        })),
      )
    }
    if (req.method === 'POST') {
      const body = await readJsonBody<Record<string, unknown>>(req)
      const username = String(body.username || body.account_name || '').trim()
      const accountName = String(body.account_name || username).trim()
      if (!username) return jsonErr(400, '请填写用户名或账号名称')
      const pwCipher = body.password ? await encryptSecret(String(body.password), env.JWT_SECRET) : ''
      const secCipher = body.security_password ? await encryptSecret(String(body.security_password), env.JWT_SECRET) : ''
      const expiresAt = String(body.expires_at || '').trim()
      const note = String(body.note || '').trim()
      const res = await env.DB.prepare(
        'INSERT INTO site_accounts(site_id, account_name, username, password_ciphertext, security_password_ciphertext, expires_at, note) VALUES(?, ?, ?, ?, ?, ?, ?)',
      )
        .bind(site.id, accountName, username, pwCipher, secCipher, expiresAt, note)
        .run()
      return jsonOK(
        {
          id: Number(res.meta?.last_row_id || 0),
          site_id: site.id,
          site_name: site.name,
          account_name: accountName,
          username,
          password_configured: Boolean(pwCipher),
          security_password_configured: Boolean(secCipher),
          expires_at: expiresAt,
          note,
          lifecycle: 'active',
          status: 'active',
        },
        201,
      )
    }
    return jsonErr(405, 'method not allowed')
  }

  const accId = Number(sub.split('/')[0])
  if (!accId || accId <= 0) return jsonErr(400, 'invalid account id')
  if (req.method === 'DELETE') {
    await env.DB.batch([
      env.DB.prepare('DELETE FROM site_keepalive_accounts WHERE account_id=?').bind(accId),
      env.DB.prepare('DELETE FROM site_accounts WHERE id=? AND site_id=?').bind(accId, site.id),
    ])
    return jsonOK({ deleted: true })
  }
  if (req.method === 'PUT') {
    const existing = await env.DB.prepare('SELECT * FROM site_accounts WHERE id=? AND site_id=?')
      .bind(accId, site.id)
      .first<Record<string, unknown>>()
    if (!existing) return jsonErr(404, 'account not found')
    const body = await readJsonBody<Record<string, unknown>>(req)
    const accountName = String(body.account_name ?? existing.account_name).trim()
    const username = String(body.username ?? existing.username).trim()
    const pwCipher = body.clear_password
      ? ''
      : body.password
        ? await encryptSecret(String(body.password), env.JWT_SECRET)
        : String(existing.password_ciphertext || '')
    const secCipher = body.clear_security_password
      ? ''
      : body.security_password
        ? await encryptSecret(String(body.security_password), env.JWT_SECRET)
        : String(existing.security_password_ciphertext || '')
    const expiresAt = body.clear_expires_at ? '' : String(body.expires_at ?? existing.expires_at).trim()
    const note = body.clear_note ? '' : String(body.note ?? existing.note).trim()
    await env.DB.prepare(
      'UPDATE site_accounts SET account_name=?, username=?, password_ciphertext=?, security_password_ciphertext=?, expires_at=?, note=?, updated_at=CURRENT_TIMESTAMP WHERE id=? AND site_id=?',
    )
      .bind(accountName, username, pwCipher, secCipher, expiresAt, note, accId, site.id)
      .run()
    return jsonOK({
      id: accId,
      site_id: site.id,
      site_name: site.name,
      account_name: accountName,
      username,
      password_configured: Boolean(pwCipher),
      security_password_configured: Boolean(secCipher),
      expires_at: expiresAt,
      note,
    })
  }
  return jsonErr(405, 'method not allowed')
}
