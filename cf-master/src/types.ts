export interface D1Result<T = Record<string, unknown>> {
  results: T[]
  success: boolean
  meta?: {
    changes?: number
    last_row_id?: number
    duration?: number
  }
}

export interface D1PreparedStatement {
  bind(...values: unknown[]): D1PreparedStatement
  first<T = Record<string, unknown>>(colName?: string): Promise<T | null>
  all<T = Record<string, unknown>>(): Promise<D1Result<T>>
  run(): Promise<D1Result>
}

export interface D1Database {
  prepare(query: string): D1PreparedStatement
  batch<T = Record<string, unknown>>(statements: D1PreparedStatement[]): Promise<D1Result<T>[]>
  exec(query: string): Promise<{ count: number; duration: number }>
}

export interface AssetsFetcher {
  fetch(request: Request | string): Promise<Response>
}

export interface CfProperties {
  asn?: number
  asOrganization?: string
  country?: string
  region?: string
  city?: string
  colo?: string
}

export type WorkerRequest = Request & { cf?: CfProperties }

export interface Env {
  DB: D1Database
  ASSETS?: AssetsFetcher
  JWT_SECRET: string
  SETUP_TOKEN?: string
  TG_WEBHOOK_SECRET?: string
  APP_VERSION?: string
  EDGE_HEARTBEAT_IDLE_SEC?: string
  EDGE_HEARTBEAT_ACTIVE_SEC?: string
  PUBLIC_URL?: string
}

export interface ExecutionContextLike {
  waitUntil(promise: Promise<unknown>): void
  passThroughOnException?(): void
}

export interface SiteRow {
  id: number
  sort_order: number
  name: string
  path_prefix: string
  public_host: string
  ingress_mode: string
  target_url: string
  main_video_stream_mode: string
  edge_routing_mode: string
  edge_pinned_node_id: number
  ua_mode: string
  custom_user_agent: string
  enabled: number
  traffic_quota: number
  traffic_used: number
  speed_limit: number
  max_concurrent_streams: number
  block_download: number
  direct_redirect_cache_sec: number
  created_at: string
  updated_at: string
}

export interface EdgeNodeRow {
  id: number
  sort_order: number
  name: string
  public_port: number
  public_host: string
  public_ip: string
  detected_ip: string
  tls_mode: string
  token_hash: string
  token_ciphertext: string
  enabled: number
  traffic_quota: number
  traffic_used: number
  traffic_reset_day: number
  max_balance_streams: number
  note: string
  agent_version: string
  active_streams: number
  current_bps: number
  memory_bytes: number
  uptime_sec: number
  tls_active: number
  isp_health_json: string
  latencies_json: string
  last_seen_at: string
  created_at: string
  updated_at: string
}

export interface ShareUserRow {
  id: number
  sort_order: number
  username: string
  password_hash: string
  password_ciphertext: string
  route_prefix: string
  note: string
  enabled: number
  is_admin: number
  all_sites: number
  isolate_watch_history?: number
  expires_at: string
  traffic_quota: number
  traffic_used: number
  max_devices: number
  max_concurrent_streams: number
  speed_limit: number
  traffic_reset_day: number
  portal_token: string
  danmaku_token: string
  last_watched_at_ms: number
  created_at: string
  updated_at: string
}

export interface KeepAliveSettingsRow {
  site_id: number
  enabled: number
  mode: string
  interval_days: number
  play_minutes: number
  max_rate_kbps: number
  client_profile?: string
  custom_user_agent?: string
  custom_client?: string
  custom_device?: string
  custom_version?: string
  next_run_at: string
  last_run_at: string
  last_status: string
  last_message: string
  running: number
  running_since: string
}

export const APP_DEFAULT_VERSION = 'v1.13.5'
export const DEFAULT_HEARTBEAT_IDLE_SEC = 300
export const DEFAULT_HEARTBEAT_ACTIVE_SEC = 60
export const EDGE_EGRESS_PATH = '/_yundu/egress'
export const EDGE_TICKET_PATH_PREFIX = '/_yundu/p/'
export const EDGE_CTRL_PATH = '/_yundu/ctrl'
export const EDGE_EGRESS_TICKET_HEADER = 'X-Yundu-Egress-Ticket'
export const EDGE_EGRESS_MARKER_HEADER = 'X-Yundu-Egress'
export const EDGE_CTRL_TICKET_HEADER = 'X-Yundu-Ctrl-Ticket'
