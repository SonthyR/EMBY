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
  const req = new Request(`https://master.example.com${path}`, {
    method,
    headers: { 'Content-Type': 'application/json', ...headers },
    body: body !== undefined ? JSON.stringify(body) : undefined,
  }) as WorkerRequest
  const resp = await handleRequest(req, env)
  const data = (await resp.json().catch(() => ({}))) as Record<string, unknown>
  return { status: resp.status, data, resp }
}

test('Cloudflare native ASN ISP classification', () => {
  const mk = (asn: number, country = 'CN') => Object.assign(new Request('https://master.example.com'), { cf: { asn, country } }) as WorkerRequest
  assert.equal(classifyRequestISP(mk(4134)).group, 'telecom')
  assert.equal(classifyRequestISP(mk(4837)).group, 'unicom')
  assert.equal(classifyRequestISP(mk(9808)).group, 'mobile')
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

    // Configure Telegram Webhook & test /start command
    const tgCfg = await reqJson(
      env,
      'POST',
      '/api/telegram-report',
      { bot_token: '123:test-bot', chat_id: '101', enabled: true, bot: { enabled: true, admin_ids: [101], public_url: 'https://master.example.com' } },
      authHdr,
    )
    assert.equal(tgCfg.status, 200)
    assert.ok(calls.some(c => c.url.includes('/setWebhook')))

    const hook = await reqJson(env, 'POST', '/api/telegram/webhook', {
      message: { message_id: 1, from: { id: 101 }, chat: { id: 101, type: 'private' }, text: '/start' },
    })
    assert.equal(hook.status, 200)
    const sentMsg = calls.find(c => c.url.includes('/sendMessage') && c.body.includes('云渡 CF 主控面板'))
    assert.ok(sentMsg, 'expected Telegram /start dashboard response')
  } finally {
    globalThis.fetch = origFetch
  }
})
