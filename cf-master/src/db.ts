import type { D1Database } from './types.ts'

// Auto-initializing D1 schema: runs lazily once per Worker isolate with
// CREATE TABLE IF NOT EXISTS so users never need manual SQL migrations!
const SCHEMA_STATEMENTS: string[] = [
  `CREATE TABLE IF NOT EXISTS users (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    username TEXT UNIQUE NOT NULL,
    password_hash TEXT NOT NULL,
    created_at TEXT DEFAULT CURRENT_TIMESTAMP
  )`,
  `CREATE TABLE IF NOT EXISTS edge_nodes (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    sort_order INTEGER NOT NULL DEFAULT 0,
    name TEXT NOT NULL,
    public_port INTEGER NOT NULL DEFAULT 19090,
    public_host TEXT NOT NULL DEFAULT '',
    public_ip TEXT NOT NULL DEFAULT '',
    detected_ip TEXT NOT NULL DEFAULT '',
    tls_mode TEXT NOT NULL DEFAULT 'auto',
    token_hash TEXT NOT NULL,
    token_ciphertext TEXT NOT NULL DEFAULT '',
    enabled INTEGER NOT NULL DEFAULT 1,
    traffic_quota INTEGER NOT NULL DEFAULT 0,
    traffic_used INTEGER NOT NULL DEFAULT 0,
    traffic_reset_day INTEGER NOT NULL DEFAULT 0,
    max_balance_streams INTEGER NOT NULL DEFAULT 2,
    note TEXT NOT NULL DEFAULT '',
    agent_version TEXT NOT NULL DEFAULT '',
    active_streams INTEGER NOT NULL DEFAULT 0,
    current_bps INTEGER NOT NULL DEFAULT 0,
    memory_bytes INTEGER NOT NULL DEFAULT 0,
    uptime_sec INTEGER NOT NULL DEFAULT 0,
    tls_active INTEGER NOT NULL DEFAULT 0,
    isp_health_json TEXT NOT NULL DEFAULT '{}',
    latencies_json TEXT NOT NULL DEFAULT '{}',
    last_seen_at TEXT NOT NULL DEFAULT '',
    created_at TEXT DEFAULT CURRENT_TIMESTAMP,
    updated_at TEXT DEFAULT CURRENT_TIMESTAMP
  )`,
  `CREATE TABLE IF NOT EXISTS sites (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    sort_order INTEGER NOT NULL DEFAULT 0,
    name TEXT NOT NULL,
    path_prefix TEXT NOT NULL DEFAULT '',
    public_host TEXT NOT NULL DEFAULT '',
    ingress_mode TEXT NOT NULL DEFAULT 'path',
    target_url TEXT NOT NULL,
    main_video_stream_mode TEXT NOT NULL DEFAULT 'proxy',
    edge_routing_mode TEXT NOT NULL DEFAULT 'edge_full',
    edge_pinned_node_id INTEGER NOT NULL DEFAULT 0,
    ua_mode TEXT NOT NULL DEFAULT 'passthrough',
    custom_user_agent TEXT NOT NULL DEFAULT '',
    enabled INTEGER NOT NULL DEFAULT 1,
    traffic_quota INTEGER NOT NULL DEFAULT 0,
    traffic_used INTEGER NOT NULL DEFAULT 0,
    speed_limit INTEGER NOT NULL DEFAULT 0,
    max_concurrent_streams INTEGER NOT NULL DEFAULT 0,
    block_download INTEGER NOT NULL DEFAULT 0,
    direct_redirect_cache_sec INTEGER NOT NULL DEFAULT 0,
    created_at TEXT DEFAULT CURRENT_TIMESTAMP,
    updated_at TEXT DEFAULT CURRENT_TIMESTAMP
  )`,
  `CREATE TABLE IF NOT EXISTS site_accounts (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    site_id INTEGER NOT NULL,
    account_name TEXT NOT NULL DEFAULT '',
    username TEXT NOT NULL DEFAULT '',
    password_ciphertext TEXT NOT NULL DEFAULT '',
    security_password_ciphertext TEXT NOT NULL DEFAULT '',
    expires_at TEXT NOT NULL DEFAULT '',
    note TEXT NOT NULL DEFAULT '',
    reminder_days INTEGER,
    created_at TEXT DEFAULT CURRENT_TIMESTAMP,
    updated_at TEXT DEFAULT CURRENT_TIMESTAMP
  )`,
  `CREATE TABLE IF NOT EXISTS site_keepalive_settings (
    site_id INTEGER PRIMARY KEY,
    enabled INTEGER NOT NULL DEFAULT 0,
    mode TEXT NOT NULL DEFAULT 'stream',
    interval_days INTEGER NOT NULL DEFAULT 7,
    play_minutes INTEGER NOT NULL DEFAULT 10,
    max_rate_kbps INTEGER NOT NULL DEFAULT 512,
    client_profile TEXT NOT NULL DEFAULT 'auto',
    custom_user_agent TEXT NOT NULL DEFAULT '',
    custom_client TEXT NOT NULL DEFAULT '',
    custom_device TEXT NOT NULL DEFAULT '',
    custom_version TEXT NOT NULL DEFAULT '',
    next_run_at TEXT NOT NULL DEFAULT '',
    last_run_at TEXT NOT NULL DEFAULT '',
    last_status TEXT NOT NULL DEFAULT '',
    last_message TEXT NOT NULL DEFAULT '',
    running INTEGER NOT NULL DEFAULT 0,
    running_since TEXT NOT NULL DEFAULT '',
    updated_at TEXT DEFAULT CURRENT_TIMESTAMP
  )`,
  `CREATE TABLE IF NOT EXISTS site_keepalive_accounts (
    account_id INTEGER PRIMARY KEY,
    site_id INTEGER NOT NULL,
    device_id TEXT NOT NULL DEFAULT '',
    last_run_at TEXT NOT NULL DEFAULT '',
    last_status TEXT NOT NULL DEFAULT '',
    last_message TEXT NOT NULL DEFAULT '',
    last_item_name TEXT NOT NULL DEFAULT '',
    last_duration_sec INTEGER NOT NULL DEFAULT 0,
    last_bytes INTEGER NOT NULL DEFAULT 0,
    updated_at TEXT DEFAULT CURRENT_TIMESTAMP
  )`,
  `CREATE TABLE IF NOT EXISTS isp_route_rules (
    isp_group TEXT NOT NULL,
    node_id INTEGER NOT NULL,
    sort_order INTEGER NOT NULL DEFAULT 0,
    enabled INTEGER NOT NULL DEFAULT 1,
    PRIMARY KEY(isp_group, node_id)
  )`,
  `CREATE TABLE IF NOT EXISTS isp_group_settings (
    isp_group TEXT PRIMARY KEY,
    block_connect INTEGER NOT NULL DEFAULT 0,
    strategy TEXT NOT NULL DEFAULT 'priority',
    updated_at TEXT DEFAULT CURRENT_TIMESTAMP
  )`,
  `CREATE TABLE IF NOT EXISTS share_users (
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
    isolate_watch_history INTEGER NOT NULL DEFAULT 0,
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
  )`,
  `CREATE TABLE IF NOT EXISTS share_user_sites (
    share_user_id INTEGER NOT NULL,
    site_id INTEGER NOT NULL,
    site_account_id INTEGER NOT NULL DEFAULT 0,
    sort_order INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY(share_user_id, site_id)
  )`,
  `CREATE TABLE IF NOT EXISTS share_user_sessions (
    token_hash TEXT PRIMARY KEY,
    share_user_id INTEGER NOT NULL,
    site_id INTEGER NOT NULL,
    client_token_ciphertext TEXT NOT NULL DEFAULT '',
    upstream_token_ciphertext TEXT NOT NULL DEFAULT '',
    upstream_uid TEXT NOT NULL DEFAULT '',
    egress_node_id INTEGER NOT NULL DEFAULT 0,
    device_id TEXT NOT NULL DEFAULT '',
    device_name TEXT NOT NULL DEFAULT '',
    client TEXT NOT NULL DEFAULT '',
    client_ip TEXT NOT NULL DEFAULT '',
    client_region TEXT NOT NULL DEFAULT '',
    playing INTEGER NOT NULL DEFAULT 0,
    now_playing_title TEXT NOT NULL DEFAULT '',
    current_bps INTEGER NOT NULL DEFAULT 0,
    last_seen_at TEXT NOT NULL DEFAULT '',
    created_at TEXT DEFAULT CURRENT_TIMESTAMP
  )`,
  `CREATE TABLE IF NOT EXISTS share_redeem_codes (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    code TEXT NOT NULL UNIQUE,
    kind TEXT NOT NULL DEFAULT 'renew',
    days INTEGER NOT NULL DEFAULT 30,
    traffic_quota INTEGER NOT NULL DEFAULT 0,
    traffic_reset_day INTEGER NOT NULL DEFAULT 0,
    max_devices INTEGER NOT NULL DEFAULT 0,
    speed_limit INTEGER NOT NULL DEFAULT 0,
    sites_json TEXT NOT NULL DEFAULT '[]',
    expires_at TEXT NOT NULL DEFAULT '',
    note TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'unused',
    used_by_user_id INTEGER NOT NULL DEFAULT 0,
    used_by_username TEXT NOT NULL DEFAULT '',
    used_at TEXT NOT NULL DEFAULT '',
    created_at TEXT DEFAULT CURRENT_TIMESTAMP
  )`,
  `CREATE TABLE IF NOT EXISTS danmaku_sources (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    sort_order INTEGER NOT NULL DEFAULT 0,
    name TEXT NOT NULL,
    upstream_url TEXT NOT NULL,
    egress_node_id INTEGER NOT NULL,
    enabled INTEGER NOT NULL DEFAULT 1,
    note TEXT NOT NULL DEFAULT '',
    created_at TEXT DEFAULT CURRENT_TIMESTAMP,
    updated_at TEXT DEFAULT CURRENT_TIMESTAMP
  )`,
  `CREATE TABLE IF NOT EXISTS share_user_danmaku (
    share_user_id INTEGER NOT NULL,
    danmaku_source_id INTEGER NOT NULL,
    PRIMARY KEY(share_user_id, danmaku_source_id)
  )`,
  `CREATE TABLE IF NOT EXISTS danmaku_id_map (
    vid INTEGER PRIMARY KEY AUTOINCREMENT,
    kind TEXT NOT NULL,
    source_id INTEGER NOT NULL,
    raw_id TEXT NOT NULL,
    created_at TEXT DEFAULT CURRENT_TIMESTAMP,
    UNIQUE(kind, source_id, raw_id)
  )`,
  `CREATE TABLE IF NOT EXISTS telegram_settings (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    report_enabled INTEGER NOT NULL DEFAULT 0,
    bot_enabled INTEGER NOT NULL DEFAULT 0,
    bot_token_ciphertext TEXT NOT NULL DEFAULT '',
    chat_id TEXT NOT NULL DEFAULT '',
    admin_ids_json TEXT NOT NULL DEFAULT '[]',
    public_url TEXT NOT NULL DEFAULT '',
    schedule_time TEXT NOT NULL DEFAULT '20:00',
    frequency TEXT NOT NULL DEFAULT 'daily',
    weekday INTEGER NOT NULL DEFAULT 1,
    updated_at TEXT DEFAULT CURRENT_TIMESTAMP
  )`,
  `INSERT OR IGNORE INTO telegram_settings (id) VALUES (1)`,
  `CREATE TABLE IF NOT EXISTS kv_config (
    key TEXT PRIMARY KEY,
    value TEXT NOT NULL DEFAULT '',
    updated_at TEXT DEFAULT CURRENT_TIMESTAMP
  )`,
  `CREATE TABLE IF NOT EXISTS traffic_daily (
    site_id INTEGER NOT NULL,
    day TEXT NOT NULL,
    bytes_in INTEGER NOT NULL DEFAULT 0,
    bytes_out INTEGER NOT NULL DEFAULT 0,
    requests INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY(site_id, day)
  )`,
  `CREATE TABLE IF NOT EXISTS edge_traffic_batches (
    node_id INTEGER NOT NULL,
    batch_id TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    PRIMARY KEY(node_id, batch_id)
  )`,
  `CREATE TABLE IF NOT EXISTS auth_rate_limits (
    key TEXT PRIMARY KEY,
    failures INTEGER NOT NULL DEFAULT 0,
    first_failure_ms INTEGER NOT NULL DEFAULT 0,
    blocked_until_ms INTEGER NOT NULL DEFAULT 0
  )`,
  `CREATE TABLE IF NOT EXISTS edge_revoked_sessions (
    token_hash TEXT PRIMARY KEY,
    revoked_at_ms INTEGER NOT NULL
  )`,
  `CREATE TABLE IF NOT EXISTS share_favorites (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    share_user_id INTEGER NOT NULL,
    media_key TEXT NOT NULL,
    site_id INTEGER NOT NULL DEFAULT 0,
    site_name TEXT NOT NULL DEFAULT '',
    item_id TEXT NOT NULL DEFAULT '',
    item_type TEXT NOT NULL DEFAULT '',
    title TEXT NOT NULL DEFAULT '',
    series_name TEXT NOT NULL DEFAULT '',
    season_number INTEGER NOT NULL DEFAULT 0,
    episode_number INTEGER NOT NULL DEFAULT 0,
    production_year INTEGER NOT NULL DEFAULT 0,
    favorited_at_ms INTEGER NOT NULL DEFAULT 0,
    UNIQUE(share_user_id, media_key)
  )`,
  `CREATE TABLE IF NOT EXISTS user_node_quality (
    share_user_id INTEGER NOT NULL,
    isp_group TEXT NOT NULL,
    node_id INTEGER NOT NULL,
    time_bucket TEXT NOT NULL,
    score REAL NOT NULL DEFAULT 100,
    avg_rtt_ms INTEGER NOT NULL DEFAULT -1,
    retrans_rate REAL NOT NULL DEFAULT 0,
    avg_bps INTEGER NOT NULL DEFAULT 0,
    good_samples INTEGER NOT NULL DEFAULT 0,
    bad_samples INTEGER NOT NULL DEFAULT 0,
    last_reason TEXT NOT NULL DEFAULT '',
    last_event_ms INTEGER NOT NULL DEFAULT 0,
    updated_at TEXT DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY(share_user_id, isp_group, node_id, time_bucket)
  )`,
]

const OPTIONAL_ALTER_STATEMENTS: string[] = [
  `ALTER TABLE site_keepalive_settings ADD COLUMN client_profile TEXT NOT NULL DEFAULT 'auto'`,
  `ALTER TABLE site_keepalive_settings ADD COLUMN custom_user_agent TEXT NOT NULL DEFAULT ''`,
  `ALTER TABLE site_keepalive_settings ADD COLUMN custom_client TEXT NOT NULL DEFAULT ''`,
  `ALTER TABLE site_keepalive_settings ADD COLUMN custom_device TEXT NOT NULL DEFAULT ''`,
  `ALTER TABLE site_keepalive_settings ADD COLUMN custom_version TEXT NOT NULL DEFAULT ''`,
  `ALTER TABLE share_users ADD COLUMN isolate_watch_history INTEGER NOT NULL DEFAULT 0`,
  `UPDATE OR IGNORE isp_route_rules SET isp_group='ct' WHERE isp_group='telecom'`,
  `UPDATE OR IGNORE isp_route_rules SET isp_group='cu' WHERE isp_group='unicom'`,
  `UPDATE OR IGNORE isp_route_rules SET isp_group='cm' WHERE isp_group='mobile'`,
  `UPDATE OR IGNORE isp_group_settings SET isp_group='ct' WHERE isp_group='telecom'`,
  `UPDATE OR IGNORE isp_group_settings SET isp_group='cu' WHERE isp_group='unicom'`,
  `UPDATE OR IGNORE isp_group_settings SET isp_group='cm' WHERE isp_group='mobile'`,
]

const initializedDBs = new WeakSet<object>()

export async function ensureSchema(db: D1Database): Promise<void> {
  if (initializedDBs.has(db as unknown as object)) return
  await db.batch(SCHEMA_STATEMENTS.map(sql => db.prepare(sql)))
  for (const sql of OPTIONAL_ALTER_STATEMENTS) {
    try {
      await db.prepare(sql).run()
    } catch {
      /* column already exists on fresh or migrated databases */
    }
  }
  initializedDBs.add(db as unknown as object)
}

export async function getKvConfig<T>(db: D1Database, key: string, fallback: T): Promise<T> {
  const row = await db.prepare('SELECT value FROM kv_config WHERE key=?').bind(key).first<{ value: string }>()
  if (!row || !row.value) return fallback
  try {
    return JSON.parse(row.value) as T
  } catch {
    return fallback
  }
}

export async function setKvConfig(db: D1Database, key: string, value: unknown): Promise<void> {
  await db
    .prepare(
      `INSERT INTO kv_config(key, value, updated_at) VALUES(?, ?, CURRENT_TIMESTAMP)
       ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=CURRENT_TIMESTAMP`,
    )
    .bind(key, JSON.stringify(value))
    .run()
}
