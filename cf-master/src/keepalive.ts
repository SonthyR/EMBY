import { decryptSecret, randomUUIDv4, sha256Hex } from './crypto.ts'
import { pushEdgeCtrl, resolveForcedEdgeNode } from './edges.ts'
import { jsonErr, jsonOK, readJsonBody, requestOrigin } from './http.ts'
import { notifyTelegramFailure } from './telegram.ts'
import type { EdgeNodeRow, Env, KeepAliveSettingsRow, SiteRow, WorkerRequest } from './types.ts'

function defaultKeepAlive(siteId: number): KeepAliveSettingsRow {
  return {
    site_id: siteId,
    enabled: 0,
    mode: 'stream',
    interval_days: 7,
    play_minutes: 10,
    max_rate_kbps: 512,
    next_run_at: '',
    last_run_at: '',
    last_status: '',
    last_message: '',
    running: 0,
    running_since: '',
  }
}

export async function buildSiteKeepAliveStatus(env: Env, site: SiteRow) {
  const row =
    (await env.DB.prepare('SELECT * FROM site_keepalive_settings WHERE site_id=?').bind(site.id).first<KeepAliveSettingsRow>()) ||
    defaultKeepAlive(site.id)
  const accounts = await env.DB.prepare(
    `SELECT a.id AS account_id, a.account_name, a.username, a.password_ciphertext,
            COALESCE(k.device_id, '') AS device_id, COALESCE(k.last_run_at, '') AS last_run_at,
            COALESCE(k.last_status, '') AS last_status, COALESCE(k.last_message, '') AS last_message,
            COALESCE(k.last_item_name, '') AS last_item_name, COALESCE(k.last_duration_sec, 0) AS last_duration_sec,
            COALESCE(k.last_bytes, 0) AS last_bytes
     FROM site_accounts a
     LEFT JOIN site_keepalive_accounts k ON k.account_id=a.id
     WHERE a.site_id=? ORDER BY a.id ASC`,
  )
    .bind(site.id)
    .all<Record<string, unknown>>()

  // Auto-expire stale running flag (> 45 min) in case edge node rebooted mid-run
  let running = row.running === 1
  if (running && row.running_since) {
    const started = Date.parse(row.running_since)
    if (!Number.isNaN(started) && Date.now() - started > 45 * 60 * 1000) {
      running = false
    }
  }

  let eligible = 0
  const accList = accounts.results.map(a => {
    const pwSet = Boolean(a.password_ciphertext)
    if (String(a.username || '').trim() && pwSet) eligible++
    return {
      account_id: Number(a.account_id),
      account_name: String(a.account_name || ''),
      username: String(a.username || ''),
      password_configured: pwSet,
      device_id: String(a.device_id || ''),
      last_run_at: String(a.last_run_at || ''),
      last_status: String(a.last_status || ''),
      last_message: String(a.last_message || ''),
      last_item_name: String(a.last_item_name || ''),
      last_duration_sec: Number(a.last_duration_sec || 0),
      last_bytes: Number(a.last_bytes || 0),
    }
  })

  return {
    site_id: site.id,
    site_name: site.name,
    site_enabled: site.enabled === 1,
    enabled: row.enabled === 1,
    mode: row.mode === 'login' ? 'login' : 'stream',
    interval_days: row.interval_days || 7,
    play_minutes: row.play_minutes || 10,
    max_rate_kbps: row.max_rate_kbps || 512,
    next_run_at: row.next_run_at || '',
    last_run_at: row.last_run_at || '',
    last_status: row.last_status || '',
    last_message: row.last_message || '',
    running,
    running_since: running ? row.running_since : '',
    eligible_accounts: eligible,
    accounts: accList,
  }
}

export async function dispatchKeepAliveToEdge(
  env: Env,
  site: SiteRow,
  origin: string,
): Promise<{ ok: boolean; error?: string }> {
  const cfg =
    (await env.DB.prepare('SELECT * FROM site_keepalive_settings WHERE site_id=?').bind(site.id).first<KeepAliveSettingsRow>()) ||
    defaultKeepAlive(site.id)

  const accRows = await env.DB.prepare(
    'SELECT id, account_name, username, password_ciphertext FROM site_accounts WHERE site_id=? ORDER BY id ASC',
  )
    .bind(site.id)
    .all<{ id: number; account_name: string; username: string; password_ciphertext: string }>()

  const accounts: Array<{ account_id: number; account_name: string; username: string; password: string; device_id: string }> = []
  for (const acc of accRows.results) {
    if (!acc.username || !acc.password_ciphertext) continue
    const password = await decryptSecret(acc.password_ciphertext, env.JWT_SECRET).catch(() => '')
    if (!password) continue
    const existingKA = await env.DB.prepare('SELECT device_id FROM site_keepalive_accounts WHERE account_id=?')
      .bind(acc.id)
      .first<{ device_id: string }>()
    let deviceId = (existingKA?.device_id || '').trim()
    if (!deviceId) {
      deviceId = randomUUIDv4()
      await env.DB.prepare(
        `INSERT INTO site_keepalive_accounts(account_id, site_id, device_id, updated_at) VALUES(?, ?, ?, CURRENT_TIMESTAMP)
         ON CONFLICT(account_id) DO UPDATE SET device_id=CASE WHEN device_id='' THEN excluded.device_id ELSE device_id END`,
      )
        .bind(acc.id, site.id, deviceId)
        .run()
    }
    accounts.push({
      account_id: acc.id,
      account_name: acc.account_name || acc.username,
      username: acc.username,
      password,
      device_id: deviceId,
    })
  }
  if (accounts.length === 0) {
    return { ok: false, error: '该站点尚未保存带密码的源站账号，无法执行保活' }
  }

  // Strict Fail-Closed: CF Master NEVER touches origin directly — must dispatch to bound edge node!
  const edge = await resolveForcedEdgeNode(env, site.edge_pinned_node_id)
  if (!edge) {
    const msg = '绑定的从机离线或不可用，CF 主控已中止保活（绝不回落 CF IP 直连源站）'
    const nowIso = new Date().toISOString()
    const nextIso = cfg.enabled === 1 ? new Date(Date.now() + cfg.interval_days * 86400_000).toISOString() : ''
    await env.DB.prepare(
      `INSERT INTO site_keepalive_settings(site_id, enabled, mode, interval_days, play_minutes, max_rate_kbps, next_run_at, last_run_at, last_status, last_message, running, running_since)
       VALUES(?, ?, ?, ?, ?, ?, ?, ?, 'failed', ?, 0, '')
       ON CONFLICT(site_id) DO UPDATE SET next_run_at=excluded.next_run_at, last_run_at=excluded.last_run_at, last_status='failed', last_message=excluded.last_message, running=0, running_since=''`,
    )
      .bind(site.id, cfg.enabled, cfg.mode, cfg.interval_days, cfg.play_minutes, cfg.max_rate_kbps, nextIso, nowIso, msg)
      .run()
    await notifyTelegramFailure(env, site.id, site.name, msg)
    return { ok: false, error: msg }
  }

  const callbackURL = origin ? `${origin.replace(/\/+$/, '')}/api/agent/keepalive-report` : ''
  const pushed = await pushEdgeCtrl(env, edge.node.id, 'keepalive_run', {
    ka: {
      site_id: site.id,
      site_name: site.name,
      target_url: site.target_url,
      mode: cfg.mode || 'stream',
      play_minutes: cfg.play_minutes || 10,
      max_rate_kbps: cfg.max_rate_kbps || 512,
      ua_mode: site.ua_mode,
      custom_ua: site.custom_user_agent,
      accounts,
      callback_url: callbackURL,
    },
  })
  if (!pushed.ok) {
    const msg = `派发保活到从机 ${edge.node.name} 失败：${pushed.error || '未知错误'}`
    await notifyTelegramFailure(env, site.id, site.name, msg)
    return { ok: false, error: msg }
  }

  const nowIso = new Date().toISOString()
  await env.DB.prepare(
    `INSERT INTO site_keepalive_settings(site_id, enabled, mode, interval_days, play_minutes, max_rate_kbps, next_run_at, running, running_since)
     VALUES(?, ?, ?, ?, ?, ?, ?, 1, ?)
     ON CONFLICT(site_id) DO UPDATE SET running=1, running_since=excluded.running_since, updated_at=CURRENT_TIMESTAMP`,
  )
    .bind(site.id, cfg.enabled, cfg.mode, cfg.interval_days, cfg.play_minutes, cfg.max_rate_kbps, cfg.next_run_at, nowIso)
    .run()
  return { ok: true }
}

export async function handleSiteKeepAlive(req: WorkerRequest, env: Env, site: SiteRow, sub: string): Promise<Response> {
  const origin = requestOrigin(req, env)
  if (!sub) {
    if (req.method === 'GET') {
      return jsonOK(await buildSiteKeepAliveStatus(env, site))
    }
    if (req.method === 'PUT') {
      const body = await readJsonBody<Record<string, unknown>>(req)
      const cur =
        (await env.DB.prepare('SELECT * FROM site_keepalive_settings WHERE site_id=?').bind(site.id).first<KeepAliveSettingsRow>()) ||
        defaultKeepAlive(site.id)
      const enabled = body.enabled === undefined ? cur.enabled : body.enabled ? 1 : 0
      const mode = body.mode === 'login' ? 'login' : body.mode === 'stream' ? 'stream' : cur.mode || 'stream'
      const intervalDays = body.interval_days === undefined ? cur.interval_days : Number(body.interval_days)
      const playMinutes = body.play_minutes === undefined ? cur.play_minutes : Number(body.play_minutes)
      const maxRate = body.max_rate_kbps === undefined ? cur.max_rate_kbps : Number(body.max_rate_kbps)
      if (!Number.isInteger(intervalDays) || intervalDays < 1 || intervalDays > 60) {
        return jsonErr(400, '固定保活周期应为 1–60 天')
      }
      if (!Number.isInteger(playMinutes) || playMinutes < 1 || playMinutes > 30) {
        return jsonErr(400, '拉流播放时长应为 1–30 分钟')
      }
      if (!Number.isInteger(maxRate) || maxRate < 64 || maxRate > 4096) {
        return jsonErr(400, '限速上限应为 64–4096 KB/s')
      }
      let nextRun = cur.next_run_at
      if (enabled === 1) {
        if (cur.enabled === 0 || !nextRun || cur.interval_days !== intervalDays) {
          nextRun = new Date(Date.now() + intervalDays * 86400_000).toISOString()
        }
      } else {
        nextRun = ''
      }
      await env.DB.prepare(
        `INSERT INTO site_keepalive_settings(site_id, enabled, mode, interval_days, play_minutes, max_rate_kbps, next_run_at, last_run_at, last_status, last_message, running, running_since)
         VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
         ON CONFLICT(site_id) DO UPDATE SET
           enabled=excluded.enabled, mode=excluded.mode, interval_days=excluded.interval_days,
           play_minutes=excluded.play_minutes, max_rate_kbps=excluded.max_rate_kbps,
           next_run_at=excluded.next_run_at, updated_at=CURRENT_TIMESTAMP`,
      )
        .bind(
          site.id,
          enabled,
          mode,
          intervalDays,
          playMinutes,
          maxRate,
          nextRun,
          cur.last_run_at,
          cur.last_status,
          cur.last_message,
          cur.running,
          cur.running_since,
        )
        .run()
      return jsonOK(await buildSiteKeepAliveStatus(env, site))
    }
    return jsonErr(405, 'method not allowed')
  }

  if (req.method !== 'POST') return jsonErr(405, 'method not allowed')
  if (sub === 'run') {
    const res = await dispatchKeepAliveToEdge(env, site, origin)
    if (!res.ok) return jsonErr(400, res.error || '启动保活失败')
    return jsonOK(await buildSiteKeepAliveStatus(env, site))
  }
  if (sub === 'stop') {
    const edge = await resolveForcedEdgeNode(env, site.edge_pinned_node_id)
    let stopped = false
    if (edge) {
      const pushed = await pushEdgeCtrl(env, edge.node.id, 'keepalive_stop', {
        ka: { site_id: site.id, site_name: site.name, target_url: site.target_url, mode: 'stream', play_minutes: 10, max_rate_kbps: 512 },
      })
      stopped = pushed.ok
    }
    await env.DB.prepare(`UPDATE site_keepalive_settings SET running=0, running_since='' WHERE site_id=?`).bind(site.id).run()
    return jsonOK({ stopped, status: await buildSiteKeepAliveStatus(env, site) })
  }
  return jsonErr(404, 'not found')
}

export async function handleKeepAliveList(req: Request, env: Env): Promise<Response> {
  if (req.method !== 'GET') return jsonErr(405, 'method not allowed')
  const sites = await env.DB.prepare('SELECT * FROM sites ORDER BY sort_order ASC, id ASC').all<SiteRow>()
  const list = await Promise.all(sites.results.map(s => buildSiteKeepAliveStatus(env, s)))
  return jsonOK(list)
}

export async function handleKeepAliveRunAll(req: WorkerRequest, env: Env): Promise<Response> {
  if (req.method !== 'POST') return jsonErr(405, 'method not allowed')
  const origin = requestOrigin(req, env)
  const rows = await env.DB.prepare(
    `SELECT s.* FROM sites s JOIN site_keepalive_settings k ON k.site_id=s.id WHERE k.enabled=1 AND s.enabled=1`,
  ).all<SiteRow>()
  let started = 0
  let skipped = 0
  for (const s of rows.results) {
    const res = await dispatchKeepAliveToEdge(env, s, origin)
    if (res.ok) started++
    else skipped++
  }
  return jsonOK({ started, skipped })
}

// POST /api/agent/keepalive-report — Edge Agent reports completion/preemption/failure
export async function handleAgentKeepAliveReport(req: Request, env: Env): Promise<Response> {
  if (req.method !== 'POST') return jsonErr(405, 'method not allowed')
  const nodeId = Number(req.headers.get('X-Yundu-Node-ID') || '0')
  const bearer = (req.headers.get('Authorization') || '').replace(/^Bearer\s+/i, '').trim()
  if (nodeId <= 0 || !bearer) return jsonErr(401, 'unauthorized')
  const node = await env.DB.prepare('SELECT * FROM edge_nodes WHERE id=?').bind(nodeId).first<EdgeNodeRow>()
  if (!node || (await sha256Hex(bearer)) !== node.token_hash) {
    return jsonErr(401, 'invalid node credentials')
  }

  const body = await readJsonBody<{
    site_id: number
    status: string
    message: string
    finished_at?: string
    accounts?: Array<{
      account_id: number
      device_id?: string
      status: string
      message: string
      item_name?: string
      duration_sec?: number
      bytes_read?: number
    }>
  }>(req)

  const site = await env.DB.prepare('SELECT * FROM sites WHERE id=?').bind(body.site_id).first<SiteRow>()
  if (!site) return jsonErr(404, 'site not found')
  const cfg =
    (await env.DB.prepare('SELECT * FROM site_keepalive_settings WHERE site_id=?').bind(site.id).first<KeepAliveSettingsRow>()) ||
    defaultKeepAlive(site.id)

  const finishedAt = body.finished_at || new Date().toISOString()
  let nextRun = ''
  if (cfg.enabled === 1) {
    if (body.status === 'preempted') {
      nextRun = new Date(Date.now() + 3600_000).toISOString()
    } else {
      nextRun = new Date(Date.now() + (cfg.interval_days || 7) * 86400_000).toISOString()
    }
  }

  const stmts = [
    env.DB.prepare(
      `INSERT INTO site_keepalive_settings(site_id, enabled, mode, interval_days, play_minutes, max_rate_kbps, next_run_at, last_run_at, last_status, last_message, running, running_since)
       VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, '')
       ON CONFLICT(site_id) DO UPDATE SET
         next_run_at=excluded.next_run_at, last_run_at=excluded.last_run_at,
         last_status=excluded.last_status, last_message=excluded.last_message,
         running=0, running_since='', updated_at=CURRENT_TIMESTAMP`,
    ).bind(
      site.id,
      cfg.enabled,
      cfg.mode,
      cfg.interval_days,
      cfg.play_minutes,
      cfg.max_rate_kbps,
      nextRun,
      finishedAt,
      body.status || 'ok',
      (body.message || '').slice(0, 512),
    ),
  ]

  for (const acc of body.accounts || []) {
    if (!acc.account_id) continue
    stmts.push(
      env.DB.prepare(
        `INSERT INTO site_keepalive_accounts(account_id, site_id, device_id, last_run_at, last_status, last_message, last_item_name, last_duration_sec, last_bytes, updated_at)
         VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
         ON CONFLICT(account_id) DO UPDATE SET
           device_id=CASE WHEN excluded.device_id<>'' THEN excluded.device_id ELSE device_id END,
           last_run_at=excluded.last_run_at, last_status=excluded.last_status,
           last_message=excluded.last_message, last_item_name=excluded.last_item_name,
           last_duration_sec=excluded.last_duration_sec, last_bytes=excluded.last_bytes,
           updated_at=CURRENT_TIMESTAMP`,
      ).bind(
        acc.account_id,
        site.id,
        acc.device_id || '',
        finishedAt,
        acc.status || 'ok',
        (acc.message || '').slice(0, 512),
        (acc.item_name || '').slice(0, 256),
        Number(acc.duration_sec || 0),
        Number(acc.bytes_read || 0),
      ),
    )
  }
  await env.DB.batch(stmts)

  if (body.status === 'failed') {
    await notifyTelegramFailure(env, site.id, site.name, body.message || '从机保活执行失败')
  }
  return jsonOK({ ok: true })
}

// Scheduled Cloudflare Cron entry (runs every 30 min — fixed schedule, never skips recent human watch!)
export async function runScheduledKeepAlive(env: Env): Promise<{ dispatched: number; failed: number }> {
  const origin = (env.PUBLIC_URL || '').trim()
  const nowIso = new Date().toISOString()
  const due = await env.DB.prepare(
    `SELECT s.* FROM sites s
     JOIN site_keepalive_settings k ON k.site_id=s.id
     WHERE s.enabled=1 AND k.enabled=1 AND k.running=0 AND (k.next_run_at='' OR k.next_run_at <= ?)`,
  )
    .bind(nowIso)
    .all<SiteRow>()

  let dispatched = 0
  let failed = 0
  for (const site of due.results) {
    const res = await dispatchKeepAliveToEdge(env, site, origin)
    if (res.ok) dispatched++
    else failed++
  }
  return { dispatched, failed }
}
