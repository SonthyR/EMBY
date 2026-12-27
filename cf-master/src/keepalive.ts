import { decryptSecret, randomUUIDv4, sha256Hex, timingSafeEqualString } from './crypto.ts'
import { pushEdgeCtrl, resolveForcedEdgeNode } from './edges.ts'
import { jsonErr, jsonOK, readJsonBody, requestOrigin } from './http.ts'
import { notifyTelegramFailure } from './telegram.ts'
import type { EdgeNodeRow, Env, KeepAliveSettingsRow, SiteRow, WorkerRequest } from './types.ts'

const VALID_CLIENT_PROFILES = new Set(['auto', 'infuse', 'hills', 'senplayer', 'yamby', 'client', 'web', 'custom'])

function resolveCFKeepAliveClient(row: KeepAliveSettingsRow, site: SiteRow) {
  const profile = VALID_CLIENT_PROFILES.has(String(row.client_profile || 'auto').toLowerCase())
    ? String(row.client_profile || 'auto').toLowerCase()
    : 'auto'
  if (profile === 'custom') {
    const cli = (row.custom_client || '').trim() || 'Infuse'
    const dev = (row.custom_device || '').trim() || 'Desktop'
    const ver = (row.custom_version || '').trim() || '1.0.0'
    const ua = (row.custom_user_agent || '').trim() || 'Infuse-Direct/7.7'
    return { profile, ua, client: cli, device: dev, version: ver, label: `${cli} / ${dev}（自定义）` }
  }
  const presets: Record<string, { ua: string; client: string; device: string; version: string; label: string }> = {
    infuse: { ua: 'Infuse-Direct/7.7', client: 'Infuse', device: 'Apple TV', version: '7.7', label: 'Infuse / Apple TV' },
    hills: { ua: 'Hills/1.7.3', client: 'Hills', device: 'Windows', version: '1.7.3', label: 'Hills / Windows' },
    senplayer: { ua: 'SenPlayer/5.0', client: 'SenPlayer', device: 'iOS', version: '5.0', label: 'SenPlayer / iOS' },
    yamby: { ua: 'Yamby/1.9.0', client: 'Yamby', device: 'Android', version: '1.9.0', label: 'Yamby / Android' },
    client: { ua: 'Emby/4.8.10', client: 'Emby', device: 'Linux', version: '4.8.10', label: 'Emby / Linux' },
    web: {
      ua: 'Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36',
      client: 'Emby Web',
      device: 'Chrome',
      version: '4.8.10.0',
      label: 'Emby Web / Chrome',
    },
  }
  if (profile !== 'auto' && presets[profile]) {
    return { profile, ...presets[profile] }
  }
  if (site.ua_mode && site.ua_mode !== 'passthrough') {
    const cli = site.ua_mode === 'custom' ? 'Custom' : site.ua_mode
    return { profile: 'auto', ua: site.custom_user_agent || '', client: cli, device: 'Desktop', version: '1.0.0', label: `${cli}（跟随站点 UA）` }
  }
  return { profile: 'auto', ...presets.infuse, label: 'Infuse / Apple TV（自动默认）' }
}

function defaultKeepAlive(siteId: number): KeepAliveSettingsRow {
  return {
    site_id: siteId,
    enabled: 0,
    mode: 'stream',
    interval_days: 7,
    play_minutes: 10,
    max_rate_kbps: 512,
    client_profile: 'auto',
    custom_user_agent: '',
    custom_client: '',
    custom_device: '',
    custom_version: '',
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

  const resolvedClient = resolveCFKeepAliveClient(row, site)

  return {
    site_id: site.id,
    site_name: site.name,
    site_enabled: site.enabled === 1,
    enabled: row.enabled === 1,
    mode: row.mode === 'login' ? 'login' : 'stream',
    interval_days: row.interval_days || 7,
    play_minutes: row.play_minutes || 10,
    max_rate_kbps: row.max_rate_kbps || 512,
    client_profile: resolvedClient.profile,
    custom_user_agent: row.custom_user_agent || '',
    custom_client: row.custom_client || '',
    custom_device: row.custom_device || '',
    custom_version: row.custom_version || '',
    resolved_client: resolvedClient.label,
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
  const resolvedClient = resolveCFKeepAliveClient(cfg, site)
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
      client_profile: resolvedClient.profile,
      client_ua: resolvedClient.ua,
      client_name: resolvedClient.client,
      client_device: resolvedClient.device,
      client_version: resolvedClient.version,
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
      const rawProfile = body.client_profile === undefined ? (cur.client_profile || 'auto') : String(body.client_profile || 'auto').trim().toLowerCase()
      if (!VALID_CLIENT_PROFILES.has(rawProfile)) {
        return jsonErr(400, '保活模拟客户端不支持所选类型')
      }
      let customUA = body.custom_user_agent === undefined ? (cur.custom_user_agent || '') : String(body.custom_user_agent || '').trim()
      let customClient = body.custom_client === undefined ? (cur.custom_client || '') : String(body.custom_client || '').trim()
      let customDevice = body.custom_device === undefined ? (cur.custom_device || '') : String(body.custom_device || '').trim()
      let customVersion = body.custom_version === undefined ? (cur.custom_version || '') : String(body.custom_version || '').trim()
      if (rawProfile === 'custom') {
        if (!customUA || !customClient) {
          return jsonErr(400, '自定义保活客户端需要填写 User-Agent 和客户端名称')
        }
      } else {
        customUA = ''
        customClient = ''
        customDevice = ''
        customVersion = ''
      }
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
        `INSERT INTO site_keepalive_settings(site_id, enabled, mode, interval_days, play_minutes, max_rate_kbps, client_profile, custom_user_agent, custom_client, custom_device, custom_version, next_run_at, last_run_at, last_status, last_message, running, running_since)
         VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
         ON CONFLICT(site_id) DO UPDATE SET
           enabled=excluded.enabled, mode=excluded.mode, interval_days=excluded.interval_days,
           play_minutes=excluded.play_minutes, max_rate_kbps=excluded.max_rate_kbps,
           client_profile=excluded.client_profile, custom_user_agent=excluded.custom_user_agent,
           custom_client=excluded.custom_client, custom_device=excluded.custom_device,
           custom_version=excluded.custom_version,
           next_run_at=excluded.next_run_at, updated_at=CURRENT_TIMESTAMP`,
      )
        .bind(
          site.id,
          enabled,
          mode,
          intervalDays,
          playMinutes,
          maxRate,
          rawProfile,
          customUA,
          customClient,
          customDevice,
          customVersion,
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
  if (!node || !timingSafeEqualString(await sha256Hex(bearer), node.token_hash)) {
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
  let origin = (env.PUBLIC_URL || '').trim().replace(/\/+$/, '')
  if (!origin) {
    const tg = await env.DB.prepare('SELECT public_url FROM telegram_settings WHERE id=1').first<{ public_url: string }>()
    origin = (tg?.public_url || '').trim().replace(/\/+$/, '')
  }
  // Auto-release stale running flags (> 45 min) so crashed edge agents never wedge cron runs.
  const staleCutoff = new Date(Date.now() - 45 * 60 * 1000).toISOString()
  await env.DB.prepare(
    `UPDATE site_keepalive_settings SET running=0, running_since='' WHERE running=1 AND (running_since='' OR running_since <= ?)`,
  )
    .bind(staleCutoff)
    .run()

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
