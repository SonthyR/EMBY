import assert from 'node:assert/strict'
import test from 'node:test'
import { ensureSchema } from '../src/db.ts'
import { handleRequest } from '../src/index.ts'
import type { Env, WorkerRequest } from '../src/types.ts'
import { createMockD1 } from './d1-mock.ts'

async function reqJson(env: Env, method: string, path: string, body?: unknown, headers: Record<string, string> = {}) {
  const req = new Request(`https://master.example.com${path}`, {
    method,
    headers: {
      Origin: 'https://master.example.com',
      ...(body !== undefined ? { 'Content-Type': 'application/json' } : {}),
      ...headers,
    },
    body: body !== undefined ? JSON.stringify(body) : undefined,
  }) as WorkerRequest
  const resp = await handleRequest(req, env)
  const data = await resp.json().catch(() => ({})) as Record<string, unknown>
  return { status: resp.status, resp, data }
}

test('v1.13.9 CF Master unified danmaku: slug route, legacy 404, POST match failover, search aggregation, virtual IDs, reorder & allowlist', async () => {
  const db = createMockD1()
  const env: Env = { DB: db, JWT_SECRET: 'test-jwt-secret-must-be-at-least-32-chars-long-v1139' }
  await ensureSchema(db)

  const setup = await reqJson(env, 'POST', '/api/auth/setup', { username: 'admin', password: 'password1234' })
  assert.equal(setup.status, 200)
  const login = await reqJson(env, 'POST', '/api/auth/login', { username: 'admin', password: 'password1234' })
  const cookie = (login.resp.headers.get('Set-Cookie') || '').split(';')[0]
  const authHdr = { Cookie: cookie }

  const edgeRes = await reqJson(env, 'POST', '/api/edge-nodes', { name: 'E1', public_port: 19090, public_ip: '198.51.100.1', tls_mode: 'http' }, authHdr)
  assert.equal(edgeRes.status, 201)
  const edgeId = Number(edgeRes.data.id)
  await env.DB.prepare('UPDATE edge_nodes SET enabled=1, last_seen_at=? WHERE id=?').bind(new Date().toISOString(), edgeId).run()

  const siteRes = await reqJson(env, 'POST', '/api/sites', { name: 'S1', path_prefix: '/s1', target_url: 'https://emby.example.com', edge_node_id: edgeId }, authHdr)
  const siteId = Number(siteRes.data.id)

  const dm1Res = await reqJson(env, 'POST', '/api/danmaku-sources', { name: '源一', upstream_url: 'https://dm1.example.com', egress_node_id: edgeId }, authHdr)
  const dm2Res = await reqJson(env, 'POST', '/api/danmaku-sources', { name: '源二', upstream_url: 'https://dm2.example.com', egress_node_id: edgeId }, authHdr)
  const dm1Id = Number(dm1Res.data.id)
  const dm2Id = Number(dm2Res.data.id)

  const userRes = await reqJson(
    env,
    'POST',
    '/api/share-users',
    { username: 'alice', password: 'password123', route_prefix: '/alice', sites: [{ site_id: siteId }], danmaku_source_ids: [dm1Id, dm2Id] },
    authHdr,
  )
  assert.equal(userRes.status, 201)
  const aliceToken = (await env.DB.prepare('SELECT danmaku_token FROM share_users WHERE username=?').bind('alice').first<{ danmaku_token: string }>())!.danmaku_token
  assert.ok(String(userRes.data.danmaku_url).endsWith(`/dm/alice/${aliceToken}`))

  // Legacy numeric route rejected with 404
  const legacyResp = await handleRequest(new Request(`https://master.example.com/dm/${dm1Id}/${aliceToken}/api/v2/comment/1`) as WorkerRequest, env)
  assert.equal(legacyResp.status, 404)

  // Disallowed sensitive path blocked with 403
  const logsResp = await handleRequest(new Request(`https://master.example.com/dm/alice/${aliceToken}/api/logs`) as WorkerRequest, env)
  assert.equal(logsResp.status, 403)

  // Mock edge egress fetch
  const origFetch = globalThis.fetch
  const edgeRow = await env.DB.prepare('SELECT token_ciphertext FROM edge_nodes WHERE id=?').bind(edgeId).first<{ token_ciphertext: string }>()
  assert.ok(edgeRow)
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const reqUrl = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url
    if (reqUrl.includes('/_yundu/egress')) {
      const headers = new Headers(init?.headers)
      const ticket = headers.get('X-Yundu-Egress-Ticket') || ''
      const { openEdgeEgressTicket } = await import('../src/crypto.ts')
      const { decryptSecret } = await import('../src/crypto.ts')
      const plainToken = await decryptSecret(edgeRow.token_ciphertext, env.JWT_SECRET)
      const payload = await openEdgeEgressTicket(plainToken, ticket)
      const target = new URL(String(payload?.t || ''))
      if (target.hostname === 'dm1.example.com' && target.pathname === '/api/v2/match') {
        return new Response('{"error":"rate limit"}', { status: 429, headers: { 'Content-Type': 'application/json' } })
      }
      if (target.hostname === 'dm2.example.com' && target.pathname === '/api/v2/match') {
        return new Response(
          JSON.stringify({ errorCode: 0, success: true, isMatched: true, matches: [{ animeId: 20, episodeId: 202, animeTitle: 'DM2 Hit' }] }),
          { status: 200, headers: { 'Content-Type': 'application/json', 'Set-Cookie': 'evil=1' } },
        )
      }
      if (target.hostname === 'dm1.example.com' && target.pathname === '/api/v2/search/anime') {
        return new Response(JSON.stringify({ errorCode: 0, success: true, animes: [{ animeId: 10, animeTitle: '片A' }] }), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
      }
      if (target.hostname === 'dm2.example.com' && target.pathname === '/api/v2/search/anime') {
        return new Response(JSON.stringify({ errorCode: 0, success: true, animes: [{ animeId: 20, animeTitle: '片B' }] }), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
      }
      if (target.hostname === 'dm2.example.com' && target.pathname === '/api/v2/comment/202') {
        return new Response(JSON.stringify({ count: 1, comments: [{ p: '1,1,25,16777215', m: 'from-dm2' }] }), {
          status: 200,
          headers: { 'Content-Type': 'application/json', 'Content-Encoding': 'gzip', 'Content-Length': '99999' },
        })
      }
      if (target.pathname === '/api/v2/comment/900') {
        return new Response('<html><script>alert(1)</script></html>', {
          status: 200,
          headers: { 'Content-Type': 'text/html; charset=utf-8' },
        })
      }
      if (target.hostname === 'dm2.example.com' && target.pathname === '/api/v2/bangumi/555') {
        return new Response(JSON.stringify({ errorCode: 0, success: true, note: 'no-bangumi-key' }), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
      }
    }
    return new Response('not found', { status: 404 })
  }) as typeof fetch

  try {
    // 1. POST /api/v2/match now works (no 405!) and fails over dm1(429) -> dm2(200)
    const matchResp = await handleRequest(
      new Request(`https://master.example.com/dm/alice/${aliceToken}/api/v2/match`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ fileName: 'Test.E01.mkv' }),
      }) as WorkerRequest,
      env,
    )
    assert.equal(matchResp.status, 200)
    assert.equal(matchResp.headers.get('Set-Cookie'), null)
    const matchJson = (await matchResp.json()) as { matches: Array<{ episodeId: number; animeTitle: string }> }
    assert.equal(matchJson.matches[0].animeTitle, 'DM2 Hit')
    assert.ok(matchJson.matches[0].episodeId > 100_000_000)

    // 2. Virtual episode ID routes back to dm2 and strips stale Content-Encoding/Content-Length
    const cResp = await handleRequest(
      new Request(`https://master.example.com/dm/alice/${aliceToken}/api/v2/comment/${matchJson.matches[0].episodeId}?format=json`) as WorkerRequest,
      env,
    )
    assert.equal(cResp.status, 200)
    assert.equal(cResp.headers.get('Content-Encoding'), null)
    assert.equal(cResp.headers.get('Content-Length'), null)
    assert.ok((await cResp.text()).includes('from-dm2'))

    // 2b. Trailing slash on /api/v2/match/ works
    const matchSlashResp = await handleRequest(
      new Request(`https://master.example.com/dm/alice/${aliceToken}/api/v2/match/`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ fileName: 'Test.E01.mkv' }),
      }) as WorkerRequest,
      env,
    )
    assert.equal(matchSlashResp.status, 200)

    // 2c. Non-danmaku text/html response rejected with 502; bangumi JSON without bangumi key returns 200 cleanly
    await reqJson(env, 'PUT', '/api/danmaku-sources/reorder', { source_ids: [dm2Id, dm1Id] }, authHdr)
    const htmlResp = await handleRequest(
      new Request(`https://master.example.com/dm/alice/${aliceToken}/api/v2/comment/900`) as WorkerRequest,
      env,
    )
    assert.equal(htmlResp.status, 502)
    const bgNoKey = await handleRequest(
      new Request(`https://master.example.com/dm/alice/${aliceToken}/api/v2/bangumi/555`) as WorkerRequest,
      env,
    )
    assert.equal(bgNoKey.status, 200)
    assert.ok((await bgNoKey.text()).includes('no-bangumi-key'))
    await reqJson(env, 'PUT', '/api/danmaku-sources/reorder', { source_ids: [dm1Id, dm2Id] }, authHdr)

    // 3. Concurrent search aggregation preserves order and adds source labels
    const sResp = await handleRequest(
      new Request(`https://master.example.com/dm/alice/${aliceToken}/api/v2/search/anime?keyword=test`) as WorkerRequest,
      env,
    )
    assert.equal(sResp.status, 200)
    const sJson = (await sResp.json()) as { animes: Array<{ animeTitle: string }> }
    assert.deepEqual(sJson.animes.map(a => a.animeTitle), ['片A [源一]', '片B [源二]'])

    // 4. Reorder API reverses priority order immediately
    const roRes = await reqJson(env, 'PUT', '/api/danmaku-sources/reorder', { source_ids: [dm2Id, dm1Id] }, authHdr)
    assert.equal(roRes.status, 200)
    assert.deepEqual(roRes.data.source_ids, [dm2Id, dm1Id])
    const sResp2 = await handleRequest(
      new Request(`https://master.example.com/dm/alice/${aliceToken}/api/v2/search/anime?keyword=test`) as WorkerRequest,
      env,
    )
    const sJson2 = (await sResp2.json()) as { animes: Array<{ animeTitle: string }> }
    assert.deepEqual(sJson2.animes.map(a => a.animeTitle), ['片B [源二]', '片A [源一]'])
  } finally {
    globalThis.fetch = origFetch
  }
})
