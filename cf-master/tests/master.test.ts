import assert from 'node:assert/strict'
import test from 'node:test'
import { openEdgeCtrlEnvelope, openEdgePlaybackTicket } from '../src/crypto.ts'
import { classifyRequestISP } from '../src/edges.ts'
import { handleRequest } from '../src/index.ts'
import { runScheduledKeepAlive } from '../src/keepalive.ts'
import type { Env, WorkerRequest } from '../src/types.ts'
import { EDGE_CTRL_TICKET_HEADER, EDGE_EGRESS_MARKER_HEADER, EDGE_EGRESS_TICKET_HEADER } from '../src/types.ts'
import { createMockD1 } from './d1-mock.ts'

function makeEnv(): Env {
  return {
    DB: createMockD1(),
    JWT_SECRET: 'test-cf-master-jwt-secret-123456',
    PUBLIC_URL: 'https://master.example.com',
    EDGE_HEARTBEAT_IDLE_SEC: '300',
    EDGE_HEARTBEAT_ACTIVE_SEC: '60',
  }
}

async function reqJson(
  env: Env,
  method: string,
  path: string,
  body?: unknown,
  headers: Record<string, string> = {},
): Promise<{ status: number; data: Record<string, unknown>; resp: Response }> {
  const defaultOrigin =
    method !== 'GET' && method !== 'HEAD' && !('Origin' in headers) && !('origin' in headers) && !path.startsWith('/api/agent/') && path !== '/api/telegram/webhook'
      ? { Origin: 'https://master.example.com' }
      : {}
  const req = new Request(`https://master.example.com${path}`, {
    method,
    headers: { 'Content-Type': 'application/json', ...defaultOrigin, ...headers },
    body: body !== undefined ? JSON.stringify(body) : undefined,
  }) as WorkerRequest
  const resp = await handleRequest(req, env)
  const data = (await resp.json().catch(() => ({}))) as Record<string, unknown>
  return { status: resp.status, data, resp }
}

test('Cloudflare native ASN ISP classification', () => {
  const mk = (asn: number, country = 'CN') => Object.assign(new Request('https://master.example.com'), { cf: { asn, country } }) as WorkerRequest
  assert.equal(classifyRequestISP(mk(4134)).group, 'ct')
  assert.equal(classifyRequestISP(mk(4837)).group, 'cu')
  assert.equal(classifyRequestISP(mk(9808)).group, 'cm')
  assert.equal(classifyRequestISP(mk(13335, 'US')).nonMainland, true)
})

test('End-to-end CF Master: auto-init D1, forced edge_full, 307 offload, low-freq heartbeat, keepalive push, TG webhook', async () => {
  const env = makeEnv()

  // 1. Auto-schema & admin setup
  const chk1 = await reqJson(env, 'GET', '/api/auth/check')
  assert.equal(chk1.status, 200)
  assert.equal(chk1.data.needs_setup, true)

  const setup = await reqJson(env, 'POST', '/api/auth/setup', { username: 'admin', password: 'password123' })
  assert.equal(setup.status, 200)
  const cookie = (setup.resp.headers.get('Set-Cookie') || '').split(';')[0]
  assert.ok(cookie.includes('meridian_token='))
  const authHdr = { Cookie: cookie }

  // 2. Reject site creation when no edge nodes exist or when edge_routing_mode=master
  const noEdge = await reqJson(env, 'POST', '/api/sites', { name: 'BadSite', target_url: 'https://origin.example', path_prefix: '/bad' }, authHdr)
  assert.equal(noEdge.status, 400)

  // 3. Create edge node
  const edgeRes = await reqJson(
    env,
    'POST',
    '/api/edge-nodes',
    { name: 'JP-Edge-1', public_host: 'edge1.example.com', public_port: 19090, tls_mode: 'http' },
    authHdr,
  )
  assert.equal(edgeRes.status, 201)
  const edgeId = Number(edgeRes.data.id)
  const installCmd = String(edgeRes.data.install_command || '')
  const tokenMatch = installCmd.match(/--token\s+([a-f0-9]+)/)
  assert.ok(tokenMatch, 'expected token in install command')
  const edgeToken = tokenMatch[1]
  assert.ok(installCmd.includes('--heartbeat-idle 300s'))

  // Reject master mode even after edge exists
  const masterReject = await reqJson(
    env,
    'POST',
    '/api/sites',
    { name: 'MasterForbidden', target_url: 'https://origin.example', path_prefix: '/no', edge_routing_mode: 'master' },
    authHdr,
  )
  assert.equal(masterReject.status, 400)

  // Create valid forced edge_full site + account
  const siteRes = await reqJson(
    env,
    'POST',
    '/api/sites',
    { name: 'EmbyOne', target_url: 'https://origin.example', path_prefix: '/emby', edge_pinned_node_id: edgeId },
    authHdr,
  )
  assert.equal(siteRes.status, 201)
  const siteId = Number(siteRes.data.id)
  assert.equal(siteRes.data.edge_routing_mode, 'edge_full')

  const accRes = await reqJson(
    env,
    'POST',
    `/api/sites/${siteId}/accounts`,
    { account_name: 'Main', username: 'u1', password: 'p1' },
    authHdr,
  )
  assert.equal(accRes.status, 201)

  // 4. Fail-Closed BEFORE edge heartbeat (edge is offline!)
  const offlineResp = await handleRequest(new Request('https://master.example.com/emby/System/Info/Public') as WorkerRequest, env)
  assert.equal(offlineResp.status, 503)

  // 5. Edge sends low-frequency heartbeat with traffic batch -> Master returns 300s/60s intervals
  const hb = await reqJson(
    env,
    'POST',
    '/api/agent/heartbeat',
    {
      version: 'v1.11.0',
      active_streams: 1,
      current_bps: 2048000,
      traffic_batch_id: 'b-1',
      traffic_reports: [{ site_id: siteId, share_user_id: 0, token_hash: '', bytes_in: 1000, bytes_out: 9000, requests: 3, playing: true }],
    },
    { Authorization: `Bearer ${edgeToken}`, 'X-Yundu-Node-ID': String(edgeId) },
  )
  assert.equal(hb.status, 200)
  assert.equal(hb.data.heartbeat_idle_sec, 300)
  assert.equal(hb.data.heartbeat_active_sec, 60)
  assert.equal(hb.data.ack_traffic_batch_id, 'b-1')

  // 6. Emby video playback returns 307 signed ticket pointing directly to Edge VPS (0 bytes through CF!)
  const videoResp = await handleRequest(
    new Request('https://master.example.com/emby/Videos/42/stream.mp4?Static=true&api_key=abc') as WorkerRequest,
    env,
  )
  assert.equal(videoResp.status, 307)
  const loc = videoResp.headers.get('Location') || ''
  assert.ok(loc.startsWith('http://edge1.example.com:19090/_yundu/p/'))
  const sealedPb = loc.split('/_yundu/p/')[1]
  const openedPb = await openEdgePlaybackTicket(edgeToken, sealedPb)
  assert.equal(openedPb.n, edgeId)
  assert.equal(openedPb.s, siteId)
  assert.ok(openedPb.t.includes('https://origin.example/Videos/42/stream.mp4'))

  // 7. Mock global fetch to verify control-plane egress tunnel + keepalive push + Telegram webhook
  const origFetch = globalThis.fetch
  const calls: Array<{ url: string; method: string; headers: Headers; body: string }> = []
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const u = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url
    const h = new Headers(init?.headers || {})
    const b = typeof init?.body === 'string' ? init.body : ''
    calls.push({ url: u, method: init?.method || 'GET', headers: h, body: b })

    if (u.includes('/_yundu/egress')) {
      assert.ok(h.get(EDGE_EGRESS_TICKET_HEADER), 'missing egress ticket')
      return new Response(JSON.stringify({ ServerName: 'MockEmby' }), {
        status: 200,
        headers: { 'Content-Type': 'application/json', [EDGE_EGRESS_MARKER_HEADER]: '1' },
      })
    }
    if (u.includes('/_yundu/ctrl')) {
      const envSealed = h.get(EDGE_CTRL_TICKET_HEADER) || b
      const envOpened = await openEdgeCtrlEnvelope(edgeToken, envSealed)
      assert.equal(envOpened.n, edgeId)
      return new Response(JSON.stringify({ ok: true, action: envOpened.a }), { status: 200 })
    }
    if (u.startsWith('https://api.telegram.org/')) {
      return new Response(JSON.stringify({ ok: true, result: { message_id: 10 } }), { status: 200 })
    }
    throw new Error(`unexpected external fetch: ${u}`)
  }) as typeof fetch

  try {
    // Control-plane API tunnels strictly through edge /_yundu/egress
    const apiResp = await handleRequest(new Request('https://master.example.com/emby/System/Info/Public') as WorkerRequest, env)
    assert.equal(apiResp.status, 200)
    const apiJson = (await apiResp.json()) as { ServerName: string }
    assert.equal(apiJson.ServerName, 'MockEmby')

    // Enable keep-alive & trigger Cron scheduler -> pushes keepalive_run to edge /_yundu/ctrl
    const kaSave = await reqJson(
      env,
      'PUT',
      `/api/sites/${siteId}/keepalive`,
      { enabled: true, mode: 'stream', interval_days: 7, play_minutes: 10, max_rate_kbps: 512 },
      authHdr,
    )
    assert.equal(kaSave.status, 200)
    await env.DB.prepare('UPDATE site_keepalive_settings SET next_run_at=? WHERE site_id=?')
      .bind(new Date(Date.now() - 60_000).toISOString(), siteId)
      .run()

    const cronRes = await runScheduledKeepAlive(env)
    assert.equal(cronRes.dispatched, 1)
    assert.ok(calls.some(c => c.url.includes('/_yundu/ctrl')))

    // Edge reports keepalive completion back to Master
    const repRes = await reqJson(
      env,
      'POST',
      '/api/agent/keepalive-report',
      {
        site_id: siteId,
        status: 'ok',
        message: '从机本地拉流 10 分钟完成',
        accounts: [{ account_id: Number(accRes.data.id), status: 'ok', message: 'OK', item_name: 'Movie 720p', duration_sec: 600, bytes_read: 50_000_000 }],
      },
      { Authorization: `Bearer ${edgeToken}`, 'X-Yundu-Node-ID': String(edgeId) },
    )
    assert.equal(repRes.status, 200)

    // Configure Telegram Webhook & test /start command (auto-derived secret enforced!)
    const tgCfg = await reqJson(
      env,
      'POST',
      '/api/telegram-report',
      { bot_token: '123:test-bot', chat_id: '101', enabled: true, bot: { enabled: true, admin_ids: [101], public_url: 'https://master.example.com' } },
      authHdr,
    )
    assert.equal(tgCfg.status, 200)
    const setWebhookCall = calls.find(c => c.url.includes('/setWebhook'))
    assert.ok(setWebhookCall, 'expected setWebhook call')
    const webhookSecret = String((JSON.parse(setWebhookCall!.body) as { secret_token?: string }).secret_token || '')
    assert.ok(webhookSecret.length >= 32, 'expected derived webhook secret_token in setWebhook')

    const hookUnauthorized = await reqJson(env, 'POST', '/api/telegram/webhook', {
      message: { message_id: 1, from: { id: 101 }, chat: { id: 101, type: 'private' }, text: '/start' },
    })
    assert.equal(hookUnauthorized.status, 403)

    const hook = await reqJson(
      env,
      'POST',
      '/api/telegram/webhook',
      { message: { message_id: 1, from: { id: 101 }, chat: { id: 101, type: 'private' }, text: '/start' } },
      { 'X-Telegram-Bot-Api-Secret-Token': webhookSecret },
    )
    assert.equal(hook.status, 200)
    const sentMsg = calls.find(c => c.url.includes('/sendMessage') && c.body.includes('云渡 CF 主控面板'))
    assert.ok(sentMsg, 'expected Telegram /start dashboard response')
  } finally {
    globalThis.fetch = origFetch
  }
})

test('CF Master client branding: API, share vs all scope, icon intercept & 115 direct offload', async () => {
  const env = makeEnv()
  const setup = await reqJson(env, 'POST', '/api/auth/setup', { username: 'admin', password: 'password123' })
  assert.equal(setup.status, 200)
  const cookie = (setup.resp.headers.get('Set-Cookie') || '').split(';')[0]
  const authHdr = { Cookie: cookie }

  // Create online edge node
  const edgeRes = await reqJson(env, 'POST', '/api/edge-nodes', { name: 'JP-Edge', public_host: 'jp.edge.example', public_port: 18443, tls_mode: 'https' }, authHdr)
  assert.equal(edgeRes.status, 201)
  const edgeId = Number(edgeRes.data.id)
  const edgeToken = String(edgeRes.data.install_command || '').match(/--token\s+([a-f0-9]+)/)?.[1] || ''
  assert.ok(edgeToken.length > 0)
  const hb = await reqJson(
    env,
    'POST',
    '/api/agent/heartbeat',
    { version: 'v1.12.0', active_streams: 0, tls_active: true },
    { Authorization: `Bearer ${edgeToken}`, 'X-Yundu-Node-ID': String(edgeId) },
  )
  assert.equal(hb.status, 200)

  // Create 115 direct site & source account & share user
  const siteRes = await reqJson(
    env,
    'POST',
    '/api/sites',
    { name: 'Rose115', target_url: 'https://origin.emby.test', path_prefix: '/rose', main_video_stream_mode: 'direct', edge_pinned_node_id: edgeId, enabled: true },
    authHdr,
  )
  assert.equal(siteRes.status, 201)
  const siteId = Number(siteRes.data.id)
  await reqJson(env, 'POST', `/api/sites/${siteId}/accounts`, { account_name: 'Src1', username: 'orig', password: 'pw' }, authHdr)
  const shareCreate = await reqJson(
    env,
    'POST',
    '/api/share-users',
    { username: 'alice', password: 'userpass1', route_prefix: '/alice', enabled: true, all_sites: true },
    authHdr,
  )
  assert.equal(shareCreate.status, 201)

  // 1. Default branding config
  const defRes = await reqJson(env, 'GET', '/api/client-branding', undefined, authHdr)
  assert.equal(defRes.status, 200)
  assert.equal(defRes.data.scope, 'share')
  assert.equal(defRes.data.has_icon, false)

  // 2. Upload minimal valid PNG icon
  const pngBytes = new Uint8Array([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x0d])
  const upResp = await handleRequest(
    new Request('https://master.example.com/api/client-branding/icon', {
      method: 'PUT',
      headers: { ...authHdr, Origin: 'https://master.example.com', 'Content-Type': 'image/png' },
      body: pngBytes,
    }) as WorkerRequest,
    env,
  )
  assert.equal(upResp.status, 200)
  const upJson = (await upResp.json()) as { has_icon: boolean; icon_hash: string; icon_content_type: string }
  assert.equal(upJson.has_icon, true)
  assert.equal(upJson.icon_content_type, 'image/png')
  assert.ok(upJson.icon_hash.length > 0)

  // 3. Configure branding: scope="share", server_name="云渡CF影院", override_user_avatar=true
  const putRes = await reqJson(
    env,
    'PUT',
    '/api/client-branding',
    { server_name: '云渡CF影院', scope: 'share', override_user_avatar: true },
    authHdr,
  )
  assert.equal(putRes.status, 200)
  assert.equal(putRes.data.server_name, '云渡CF影院')

  // Mock fetch to emulate edge /_yundu/egress
  const origFetch = globalThis.fetch
  let egressCalls = 0
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const u = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url
    if (u.includes('/_yundu/egress')) {
      egressCalls++
      return new Response(
        JSON.stringify({
          ServerName: 'Origin115Name',
          AccessToken: 'tok-from-origin',
          User: { Id: 'u-1', Name: 'orig' },
        }),
        { status: 200, headers: { 'Content-Type': 'application/json', 'X-Yundu-Edge-Egress': '1' } },
      )
    }
    throw new Error(`unexpected fetch: ${u}`)
  }) as typeof fetch

  try {
    // Share route /alice/favicon.ico served directly by CF Worker (0 edge hops!)
    const shareFav = await handleRequest(new Request('https://master.example.com/alice/favicon.ico') as WorkerRequest, env)
    assert.equal(shareFav.status, 200)
    assert.equal(shareFav.headers.get('Content-Type'), 'image/png')
    assert.equal(egressCalls, 0)

    // Share route /alice/emby/System/Info/Public rewrites ServerName
    const shareInfo = await handleRequest(new Request('https://master.example.com/alice/emby/System/Info/Public') as WorkerRequest, env)
    assert.equal(shareInfo.status, 200)
    const shareInfoJson = (await shareInfo.json()) as { ServerName: string }
    assert.equal(shareInfoJson.ServerName, '云渡CF影院')

    // Share route login injects PrimaryImageTag + rewrites ServerName
    const shareLogin = await handleRequest(
      new Request('https://master.example.com/alice/emby/Users/AuthenticateByName', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ Username: 'alice', Pw: 'userpass1' }),
      }) as WorkerRequest,
      env,
    )
    assert.equal(shareLogin.status, 200)
    const shareLoginJson = (await shareLogin.json()) as { AccessToken: string; ServerName: string; User: { PrimaryImageTag: string } }
    assert.equal(shareLoginJson.ServerName, '云渡CF影院')
    assert.equal(shareLoginJson.User.PrimaryImageTag, upJson.icon_hash)

    // Direct site /rose/emby/System/Info/Public in "share" scope keeps Origin115Name
    const directInfoShare = await handleRequest(new Request('https://master.example.com/rose/emby/System/Info/Public') as WorkerRequest, env)
    assert.equal(((await directInfoShare.json()) as { ServerName: string }).ServerName, 'Origin115Name')

    // Switch scope to "all" -> direct site /rose also gets rewritten name & custom avatar
    await reqJson(env, 'PUT', '/api/client-branding', { server_name: '云渡全站', scope: 'all', override_user_avatar: true }, authHdr)
    const directInfoAll = await handleRequest(new Request('https://master.example.com/rose/emby/System/Info/Public') as WorkerRequest, env)
    assert.equal(((await directInfoAll.json()) as { ServerName: string }).ServerName, '云渡全站')

    const directAvatar = await handleRequest(new Request('https://master.example.com/rose/emby/Users/u-1/Images/Primary') as WorkerRequest, env)
    assert.equal(directAvatar.status, 200)
    assert.equal(directAvatar.headers.get('Content-Type'), 'image/png')

    // 115 video playback on /alice still 307-offloads directly to Edge VPS (authenticated share session)
    const playResp = await handleRequest(
      new Request(`https://master.example.com/alice/emby/Videos/99/stream.mkv?api_key=${encodeURIComponent(shareLoginJson.AccessToken)}`) as WorkerRequest,
      env,
    )
    assert.equal(playResp.status, 307)
    assert.ok(playResp.headers.get('Location')?.startsWith('https://jp.edge.example:18443/_yundu/p/'))
  } finally {
    globalThis.fetch = origFetch
  }
})

test('v1.13.2 CF Master audit hardening: migration, SSRF, opaque share token, kicked 401, danmaku IDOR, ISP routes & analytics', async () => {
  const db = createMockD1()
  // Simulate a pre-v1.13 D1 database missing share_users.isolate_watch_history.
  await db.exec(`CREATE TABLE share_users (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    sort_order INTEGER NOT NULL DEFAULT 0,
    username TEXT NOT NULL UNIQUE,
    password_hash TEXT NOT NULL,
    password_ciphertext TEXT NOT NULL DEFAULT '',
    route_prefix TEXT NOT NULL DEFAULT '',
    note TEXT NOT NULL DEFAULT '',
    enabled INTEGER NOT NULL DEFAULT 1,
    is_admin INTEGER NOT NULL DEFAULT 0,
    all_sites INTEGER NOT NULL DEFAULT 0,
    expires_at TEXT NOT NULL DEFAULT '',
    traffic_quota INTEGER NOT NULL DEFAULT 0,
    traffic_used INTEGER NOT NULL DEFAULT 0,
    max_devices INTEGER NOT NULL DEFAULT 0,
    max_concurrent_streams INTEGER NOT NULL DEFAULT 0,
    speed_limit INTEGER NOT NULL DEFAULT 0,
    traffic_reset_day INTEGER NOT NULL DEFAULT 0,
    portal_token TEXT NOT NULL DEFAULT '',
    danmaku_token TEXT NOT NULL DEFAULT '',
    last_watched_at_ms INTEGER NOT NULL DEFAULT 0,
    created_at TEXT DEFAULT CURRENT_TIMESTAMP,
    updated_at TEXT DEFAULT CURRENT_TIMESTAMP
  )`)
  const env: Env = {
    DB: db,
    JWT_SECRET: 'test-cf-master-jwt-secret-123456',
    PUBLIC_URL: 'https://master.example.com',
  }

  // Malformed cookie must not crash parseCookies / auth check.
  const badCookieRes = await reqJson(env, 'GET', '/api/auth/check', undefined, { Cookie: 'broken=%E0%A4%A; meridian_token=bad' })
  assert.equal(badCookieRes.status, 200)

  const setup = await reqJson(env, 'POST', '/api/auth/setup', { username: 'admin', password: 'password123' })
  const adminCookie = (setup.resp.headers.get('Set-Cookie') || '').split(';')[0]
  const authHdr = { Cookie: adminCookie }

  const edgeRes = await reqJson(env, 'POST', '/api/edge-nodes', { name: 'Edge-A', public_host: 'edge-a.example', public_port: 19090, tls_mode: 'http' }, authHdr)
  const edgeId = Number(edgeRes.data.id)
  const edgeToken = String(edgeRes.data.install_command || '').match(/--token\s+([a-f0-9]+)/)?.[1] || ''
  await reqJson(
    env,
    'POST',
    '/api/agent/heartbeat',
    { version: 'v1.13.2', active_streams: 0 },
    { Authorization: `Bearer ${edgeToken}`, 'X-Yundu-Node-ID': String(edgeId) },
  )

  const siteRes = await reqJson(
    env,
    'POST',
    '/api/sites',
    {
      name: 'SubPathEmby',
      target_url: 'https://origin.example.com/emby',
      path_prefix: '/sub',
      edge_pinned_node_id: edgeId,
      accounts: [{ account_name: 'Primary', username: 'orig', password: 'pw' }],
    },
    authHdr,
  )
  assert.equal(siteRes.status, 201)
  assert.equal(siteRes.data.account_count, 1)
  const siteId = Number(siteRes.data.id)

  // Dashboard analytics includes full UI summary fields (no undefined offload_percent!)
  const analytics = await reqJson(env, 'GET', '/api/dashboard-analytics', undefined, authHdr)
  assert.equal(analytics.status, 200)
  const summary = analytics.data.summary as Record<string, unknown>
  assert.equal(typeof summary.offload_percent, 'number')
  assert.equal(typeof summary.master_traffic, 'number')
  assert.equal(typeof summary.edge_traffic, 'number')
  assert.equal(typeof summary.active_edge_nodes, 'number')

  // ISP routes & ip2region compatibility
  const ip2 = await reqJson(env, 'GET', '/api/ip2region', undefined, authHdr)
  assert.equal(ip2.status, 200)
  const ispGet = await reqJson(env, 'GET', '/api/isp-routes', undefined, authHdr)
  assert.equal(ispGet.status, 200)
  assert.ok(Array.isArray(ispGet.data.groups))
  const ispPut = await reqJson(env, 'PUT', '/api/isp-routes', { group: 'ct', strategy: 'balance' }, authHdr)
  assert.equal(ispPut.status, 200)
  assert.equal((ispPut.data.groups as Array<{ group: string; strategy: string }>).find(g => g.group === 'ct')?.strategy, 'balance')

  // Create danmaku source and share user (auto-generated password + isolate_watch_history works after migration!)
  const dmRes = await reqJson(env, 'POST', '/api/danmaku-sources', { name: 'DM1', upstream_url: 'https://dm.example.com/api', egress_node_id: edgeId }, authHdr)
  assert.equal(dmRes.status, 201)
  const dmId = Number(dmRes.data.id)

  const userRes = await reqJson(
    env,
    'POST',
    '/api/share-users',
    { username: 'bob', password: '', route_prefix: '/bob', isolate_watch_history: true, sites: [{ site_id: siteId, site_account_id: 0 }] },
    authHdr,
  )
  assert.equal(userRes.status, 201)
  const bobId = Number(userRes.data.id)
  const bobPass = String(userRes.data.password || '')
  assert.ok(bobPass.length >= 8)

  // /api/me/login + /api/me/history works (no ReferenceError: action is not defined)
  const meLogin = await reqJson(env, 'POST', '/api/me/login', { username: 'bob', password: bobPass })
  assert.equal(meLogin.status, 200)
  const bobCookie = (meLogin.resp.headers.get('Set-Cookie') || '').split(';')[0]
  const meHist = await reqJson(env, 'GET', '/api/me/history', undefined, { Cookie: bobCookie })
  assert.equal(meHist.status, 200)
  assert.equal(meHist.data.isolate_watch_history, true)

  // Danmaku IDOR block: bob is NOT assigned dmId -> 403!
  const bobRow = await env.DB.prepare('SELECT danmaku_token FROM share_users WHERE id=?').bind(bobId).first<{ danmaku_token: string }>()
  const dmBlocked = await handleRequest(new Request(`https://master.example.com/dm/bob/${bobRow!.danmakuToken}/api/v2/comment/1`) as WorkerRequest, env)
  assert.equal(dmBlocked.status, 403)

  // Protocol-relative //evil.com SSRF must be rejected with 400!
  const ssrfResp = await handleRequest(new Request('https://master.example.com/sub//evil.com/leak') as WorkerRequest, env)
  assert.equal(ssrfResp.status, 400)

  // Share login mints opaque proxy token; kicked session fails closed with 401!
  const origFetch = globalThis.fetch
  let lastEgressTicketTarget = ''
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const u = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url
    if (u.includes('/_yundu/egress')) {
      const h = new Headers(init?.headers || {})
      const sealed = h.get(EDGE_EGRESS_TICKET_HEADER) || ''
      const { openEdgeEgressTicket } = await import('../src/crypto.ts')
      const opened = await openEdgeEgressTicket(edgeToken, sealed)
      lastEgressTicketTarget = opened.t
      return new Response(JSON.stringify({ AccessToken: 'real-upstream-secret', User: { Id: 'u-orig' } }), {
        status: 200,
        headers: { 'Content-Type': 'application/json', [EDGE_EGRESS_MARKER_HEADER]: '1' },
      })
    }
    if (u.includes('/_yundu/ctrl')) {
      return new Response(JSON.stringify({ ok: true }), { status: 200 })
    }
    throw new Error(`unexpected fetch: ${u}`)
  }) as typeof fetch

  try {
    const loginResp = await handleRequest(
      new Request('https://master.example.com/bob/Users/AuthenticateByName', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ Username: 'bob', Pw: bobPass }),
      }) as WorkerRequest,
      env,
    )
    assert.equal(loginResp.status, 200)
    assert.ok(lastEgressTicketTarget.startsWith('https://origin.example.com/emby/Users/AuthenticateByName'), `base path dropped: ${lastEgressTicketTarget}`)
    const loginJson = (await loginResp.json()) as { AccessToken: string }
    assert.notEqual(loginJson.AccessToken, 'real-upstream-secret', 'upstream AccessToken leaked to share user')

    // Valid proxy token works
    const authed = await handleRequest(
      new Request('https://master.example.com/bob/Users/u-orig/Views', { headers: { 'X-Emby-Token': loginJson.AccessToken } }) as WorkerRequest,
      env,
    )
    assert.equal(authed.status, 200)

    // Kick bob -> subsequent requests with the old token fail closed with 401
    const kickRes = await reqJson(env, 'POST', `/api/share-users/${bobId}/kick`, {}, authHdr)
    assert.equal(kickRes.status, 200)
    const afterKick = await handleRequest(
      new Request('https://master.example.com/bob/Users/u-orig/Views', { headers: { 'X-Emby-Token': loginJson.AccessToken } }) as WorkerRequest,
      env,
    )
    assert.equal(afterKick.status, 401)
  } finally {
    globalThis.fetch = origFetch
  }
})

test('v1.13.5 CF Master security audit fixes: CSRF, cross-site token isolation, servers payload, policy enforcement, JWT invalidation, v1.13.4 APIs', async () => {
  const env = makeEnv()

  // Setup admin and check security headers + SameSite=Strict
  const setup = await reqJson(env, 'POST', '/api/auth/setup', { username: 'admin', password: 'password123' })
  assert.equal(setup.status, 200)
  assert.equal(setup.resp.headers.get('X-Frame-Options'), 'DENY')
  assert.equal(setup.resp.headers.get('X-Content-Type-Options'), 'nosniff')
  assert.ok((setup.resp.headers.get('Set-Cookie') || '').includes('SameSite=Strict'))
  const adminCookie = (setup.resp.headers.get('Set-Cookie') || '').split(';')[0]
  const authHdr = { Cookie: adminCookie }

  // 1. CSRF cross-origin POST must be rejected with 403
  const csrfBad = await handleRequest(
    new Request('https://master.example.com/api/edge-nodes', {
      method: 'POST',
      headers: { ...authHdr, Origin: 'https://evil.example', 'Content-Type': 'application/json' },
      body: JSON.stringify({ name: 'Evil' }),
    }) as WorkerRequest,
    env,
  )
  assert.equal(csrfBad.status, 403)

  // 2. Edge node creation returns install_command; list polling omits plaintext token
  const edgeRes = await reqJson(env, 'POST', '/api/edge-nodes', { name: 'E1', public_host: 'e1.example.com', public_port: 19090, tls_mode: 'http' }, authHdr)
  assert.equal(edgeRes.status, 201)
  const edgeId = Number(edgeRes.data.id)
  const edgeToken = String(edgeRes.data.install_command || '').match(/--token\s+([a-f0-9]+)/)?.[1] || ''
  assert.ok(edgeToken.length > 0)

  const listNodes = await reqJson(env, 'GET', '/api/edge-nodes', undefined, authHdr)
  assert.equal(listNodes.status, 200)
  const nodesArr = listNodes.data as unknown as Array<Record<string, unknown>>
  assert.equal(nodesArr[0].install_command, undefined, 'GET /api/edge-nodes must not expose plaintext agent tokens')

  // Reject loopback/metadata edge host & target_url
  const badEdge = await reqJson(env, 'POST', '/api/edge-nodes', { name: 'Bad', public_host: '169.254.169.254' }, authHdr)
  assert.equal(badEdge.status, 400)

  await reqJson(
    env,
    'POST',
    '/api/agent/heartbeat',
    { version: 'v1.13.5', active_streams: 0 },
    { Authorization: `Bearer ${edgeToken}`, 'X-Yundu-Node-ID': String(edgeId) },
  )

  // Create 2 sites: Site A (block_download=true) and Site B
  const siteA = await reqJson(
    env,
    'POST',
    '/api/sites',
    { name: 'SiteA', target_url: 'https://a.emby.example', path_prefix: '/a', edge_pinned_node_id: edgeId, block_download: true, accounts: [{ account_name: 'a', username: 'ua', password: 'pa' }] },
    authHdr,
  )
  const siteB = await reqJson(
    env,
    'POST',
    '/api/sites',
    { name: 'SiteB', target_url: 'https://b.emby.example', path_prefix: '/b', edge_pinned_node_id: edgeId, accounts: [{ account_name: 'b', username: 'ub', password: 'pb' }] },
    authHdr,
  )
  const siteAId = Number(siteA.data.id)
  const siteBId = Number(siteB.data.id)

  // 3. Create share user with all_sites=true
  const uRes = await reqJson(
    env,
    'POST',
    '/api/share-users',
    { username: 'carol', password: 'carol-pass', route_prefix: '/carol', all_sites: true },
    authHdr,
  )
  assert.equal(uRes.status, 201)
  const uId = Number(uRes.data.id)
  const meLogin = await reqJson(env, 'POST', '/api/me/login', { username: 'carol', password: 'carol-pass' })
  assert.equal(meLogin.status, 200)
  const carolCookie = (meLogin.resp.headers.get('Set-Cookie') || '').split(';')[0]

  // 4. Case-insensitive ApiKey query param & download bypass blocks
  const dlBypass = await handleRequest(new Request('https://master.example.com/a/Items/1/%44ownload') as WorkerRequest, env)
  assert.equal(dlBypass.status, 403)
  const dlQuery = await handleRequest(new Request('https://master.example.com/a/Videos/1/stream.mkv?Download=true') as WorkerRequest, env)
  assert.equal(dlQuery.status, 403)

  // 5. Cross-site upstream token isolation on site switch
  const origFetch = globalThis.fetch
  const egressTargets: string[] = []
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const u = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url
    if (u.includes('/_yundu/egress')) {
      const h = new Headers(init?.headers || {})
      const { openEdgeEgressTicket } = await import('../src/crypto.ts')
      const opened = await openEdgeEgressTicket(edgeToken, h.get(EDGE_EGRESS_TICKET_HEADER) || '')
      egressTargets.push(opened.t)
      return new Response(JSON.stringify({ AccessToken: 'secret-site-a-token', User: { Id: 'ua-1' } }), {
        status: 200,
        headers: { 'Content-Type': 'application/json', [EDGE_EGRESS_MARKER_HEADER]: '1' },
      })
    }
    if (u.includes('/_yundu/ctrl')) {
      return new Response(JSON.stringify({ ok: true }), { status: 200 })
    }
    throw new Error(`unexpected fetch: ${u}`)
  }) as typeof fetch

  try {
    // Login on Site A (first site)
    const loginA = await handleRequest(
      new Request('https://master.example.com/carol/Users/AuthenticateByName', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ Username: 'carol', Pw: 'carol-pass' }),
      }) as WorkerRequest,
      env,
    )
    assert.equal(loginA.status, 200)
    const { AccessToken: proxyTok } = (await loginA.json()) as { AccessToken: string }

    // Switch carol's primary site to Site B via PUT /api/me/sites/order -> must return servers array AND respect order for all_sites=1!
    const orderRes = await reqJson(env, 'PUT', '/api/me/sites/order', { site_ids: [siteBId, siteAId] }, { Cookie: carolCookie })
    assert.equal(orderRes.status, 200)
    const servers = orderRes.data.servers as Array<{ site_id: number; active: boolean }>
    assert.ok(Array.isArray(servers) && servers.length === 2, 'PUT /api/me/sites/order must return servers')
    assert.equal(servers[0].site_id, siteBId)
    assert.equal(servers[0].active, true)

    // Using Site A's token (even via mixed-case ?ApiKey=...) after switching to Site B MUST fail with 401 (zero cross-site token leak!)
    const crossSiteReq = await handleRequest(
      new Request(`https://master.example.com/carol/Users/ua-1/Views?ApiKey=${proxyTok}`) as WorkerRequest,
      env,
    )
    assert.equal(crossSiteReq.status, 401)
  } finally {
    globalThis.fetch = origFetch
  }

  // 6. v1.13.4 endpoints exist in CF Master: /api/me/favorites, /api/share-users/{id}/favorites, /api/isp-routes/adaptive-scores & PUT adaptive settings
  const meFav = await reqJson(env, 'GET', '/api/me/favorites', undefined, { Cookie: carolCookie })
  assert.equal(meFav.status, 200)
  assert.ok(Array.isArray(meFav.data.items))
  const admFav = await reqJson(env, 'GET', `/api/share-users/${uId}/favorites`, undefined, authHdr)
  assert.equal(admFav.status, 200)

  const putAdapt = await reqJson(
    env,
    'PUT',
    '/api/isp-routes',
    { user_adaptive_routing: false, adaptive_peak_start: '20:00', adaptive_peak_end: '23:30' },
    authHdr,
  )
  assert.equal(putAdapt.status, 200)
  assert.equal(putAdapt.data.user_adaptive_routing, false)
  assert.equal(putAdapt.data.adaptive_peak_start, '20:00')
  const scoresRes = await reqJson(env, 'GET', '/api/isp-routes/adaptive-scores', undefined, authHdr)
  assert.equal(scoresRes.status, 200)
  const badDelScores = await reqJson(env, 'DELETE', '/api/isp-routes/adaptive-scores?user_id=abc', undefined, authHdr)
  assert.equal(badDelScores.status, 400)

  // 7. Admin password change invalidates old JWT immediately
  const pwChg = await reqJson(env, 'PUT', '/api/account', { current_password: 'password123', new_password: 'newpassword456' }, authHdr)
  assert.equal(pwChg.status, 200)
  const oldJwtCheck = await reqJson(env, 'GET', '/api/sites', undefined, authHdr)
  assert.equal(oldJwtCheck.status, 401)
})
