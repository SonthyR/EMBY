import type { Env, WorkerRequest } from './types.ts'
import { APP_DEFAULT_VERSION, DEFAULT_HEARTBEAT_ACTIVE_SEC, DEFAULT_HEARTBEAT_IDLE_SEC } from './types.ts'

export function appVersion(env: Env): string {
  return (env.APP_VERSION || '').trim() || APP_DEFAULT_VERSION
}

export function heartbeatIntervals(env: Env): { idleSec: number; activeSec: number } {
  const idle = Math.min(1800, Math.max(15, Number(env.EDGE_HEARTBEAT_IDLE_SEC) || DEFAULT_HEARTBEAT_IDLE_SEC))
  const active = Math.min(idle, Math.max(10, Number(env.EDGE_HEARTBEAT_ACTIVE_SEC) || DEFAULT_HEARTBEAT_ACTIVE_SEC))
  return { idleSec: idle, activeSec: active }
}

export function jsonOK(data: unknown, status = 200, extraHeaders?: Record<string, string>): Response {
  const headers: Record<string, string> = {
    'Content-Type': 'application/json; charset=utf-8',
    'Cache-Control': 'no-store',
    ...extraHeaders,
  }
  return new Response(JSON.stringify(data), { status, headers })
}

export function jsonErr(status: number, message: string): Response {
  return jsonOK({ error: message }, status)
}

export async function readJsonBody<T = Record<string, unknown>>(req: Request, maxBytes = 512 * 1024): Promise<T> {
  const text = await req.text()
  if (text.length > maxBytes) {
    throw new Error('请求体过大')
  }
  if (!text.trim()) return {} as T
  return JSON.parse(text) as T
}

export function parseCookies(req: Request): Record<string, string> {
  const header = req.headers.get('Cookie') || ''
  const out: Record<string, string> = {}
  for (const part of header.split(';')) {
    const idx = part.indexOf('=')
    if (idx <= 0) continue
    const k = part.slice(0, idx).trim()
    const v = part.slice(idx + 1).trim()
    if (k) {
      try {
        out[k] = decodeURIComponent(v)
      } catch {
        out[k] = v
      }
    }
  }
  return out
}

export function buildCookie(name: string, value: string, maxAgeSec: number, req: Request): string {
  const secure = new URL(req.url).protocol === 'https:'
  const parts = [`${name}=${encodeURIComponent(value)}`, 'Path=/', 'HttpOnly', 'SameSite=Strict', `Max-Age=${maxAgeSec}`]
  if (secure) parts.push('Secure')
  return parts.join('; ')
}

export function isStateChangingMethod(method: string): boolean {
  const m = (method || '').toUpperCase()
  return m === 'POST' || m === 'PUT' || m === 'PATCH' || m === 'DELETE'
}

export function isSameOriginRequest(req: Request, env: Env): boolean {
  const fetchSite = (req.headers.get('Sec-Fetch-Site') || '').trim().toLowerCase()
  if (fetchSite && fetchSite !== 'same-origin' && fetchSite !== 'none') {
    return false
  }
  const reqUrl = new URL(req.url)
  const allowedOrigins = new Set<string>([reqUrl.origin.toLowerCase()])
  if (env.PUBLIC_URL && env.PUBLIC_URL.trim()) {
    try {
      allowedOrigins.add(new URL(env.PUBLIC_URL.trim()).origin.toLowerCase())
    } catch {
      /* ignore invalid PUBLIC_URL */
    }
  }
  const origin = (req.headers.get('Origin') || '').trim()
  if (origin) {
    try {
      const parsed = new URL(origin)
      if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') return false
      if (reqUrl.protocol === 'https:' && parsed.protocol !== 'https:') return false
      return allowedOrigins.has(parsed.origin.toLowerCase())
    } catch {
      return false
    }
  }
  const referer = (req.headers.get('Referer') || '').trim()
  if (referer) {
    try {
      const parsed = new URL(referer)
      if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') return false
      if (reqUrl.protocol === 'https:' && parsed.protocol !== 'https:') return false
      return allowedOrigins.has(parsed.origin.toLowerCase())
    } catch {
      return false
    }
  }
  // If browser cookies are attached with neither Origin nor Referer, reject CSRF unless non-browser Bearer auth is used.
  const hasCookie = Boolean(req.headers.get('Cookie'))
  const hasBearer = Boolean(req.headers.get('Authorization')?.match(/^Bearer\s+/i))
  if (hasCookie && !hasBearer) {
    return false
  }
  return true
}

export function withSecurityHeaders(resp: Response, req: Request): Response {
  const headers = new Headers(resp.headers)
  if (!headers.has('X-Content-Type-Options')) headers.set('X-Content-Type-Options', 'nosniff')
  if (!headers.has('X-Frame-Options')) headers.set('X-Frame-Options', 'DENY')
  if (!headers.has('Referrer-Policy')) headers.set('Referrer-Policy', 'no-referrer')
  if (!headers.has('Permissions-Policy')) headers.set('Permissions-Policy', 'camera=(), microphone=(), geolocation=(), payment=(), usb=()')
  if (!headers.has('Cross-Origin-Opener-Policy')) headers.set('Cross-Origin-Opener-Policy', 'same-origin')
  try {
    if (new URL(req.url).protocol === 'https:' && !headers.has('Strict-Transport-Security')) {
      headers.set('Strict-Transport-Security', 'max-age=31536000; includeSubDomains')
    }
  } catch {
    /* ignore */
  }
  return new Response(resp.body, { status: resp.status, statusText: resp.statusText, headers })
}

function parseIPv4Octets(host: string): [number, number, number, number] | null {
  const parts = host.split('.')
  if (parts.length !== 4) return null
  const out: number[] = []
  for (const part of parts) {
    if (!/^\d{1,3}$/.test(part)) return null
    const n = Number(part)
    if (n < 0 || n > 255) return null
    out.push(n)
  }
  return [out[0], out[1], out[2], out[3]]
}

function isBlockedIPv4(octets: [number, number, number, number]): boolean {
  const [a, b, c] = octets
  if (a === 0 || a === 10 || a === 127) return true
  if (a === 100 && b >= 64 && b <= 127) return true
  if (a === 169 && b === 254) return true
  if (a === 172 && b >= 16 && b <= 31) return true
  if (a === 192 && b === 168) return true
  if (a === 192 && b === 0 && c === 0) return true
  if (a >= 224) return true
  return false
}

function expandIPv6Groups(raw: string): number[] | null {
  let addr = raw.toLowerCase()
  const zoneIdx = addr.indexOf('%')
  if (zoneIdx >= 0) addr = addr.slice(0, zoneIdx)
  // Handle IPv4-mapped suffix like ::ffff:127.0.0.1
  if (addr.includes('.')) {
    const lastColon = addr.lastIndexOf(':')
    if (lastColon < 0) return null
    const v4 = parseIPv4Octets(addr.slice(lastColon + 1))
    if (!v4) return null
    addr = `${addr.slice(0, lastColon)}:${((v4[0] << 8) | v4[1]).toString(16)}:${((v4[2] << 8) | v4[3]).toString(16)}`
  }
  const halves = addr.split('::')
  if (halves.length > 2) return null
  const left = halves[0] ? halves[0].split(':') : []
  const right = halves.length === 2 && halves[1] ? halves[1].split(':') : []
  const missing = 8 - (left.length + right.length)
  if ((halves.length === 1 && missing !== 0) || (halves.length === 2 && missing < 0)) return null
  const parts = halves.length === 2 ? [...left, ...Array(missing).fill('0'), ...right] : left
  if (parts.length !== 8) return null
  const groups: number[] = []
  for (const p of parts) {
    if (!/^[0-9a-f]{1,4}$/.test(p)) return null
    groups.push(parseInt(p, 16))
  }
  return groups
}

export function isBlockedInternalHostname(host: string): boolean {
  let h = (host || '').trim().toLowerCase().replace(/^\[|\]$/g, '')
  if (!h) return true
  if (h === 'localhost' || h.endsWith('.localhost') || h === 'metadata.google.internal' || h === 'metadata.goog') return true
  // Canonicalize alternate IPv4 encodings (e.g. decimal 2130706433, hex 0x7f000001, octal 0177.0.0.1) via URL parser
  try {
    const parsed = new URL(h.includes(':') ? `http://[${h}]/` : `http://${h}/`)
    h = parsed.hostname.toLowerCase().replace(/^\[|\]$/g, '')
  } catch {
    return true
  }
  if (h === 'localhost' || h.endsWith('.localhost') || h === 'metadata.google.internal' || h === 'metadata.goog') return true
  const v4 = parseIPv4Octets(h)
  if (v4) return isBlockedIPv4(v4)
  if (h.includes(':')) {
    const g = expandIPv6Groups(h)
    if (!g) return true
    const allZero = g.every(x => x === 0)
    const isLoopback = g.slice(0, 7).every(x => x === 0) && g[7] === 1
    if (allZero || isLoopback) return true
    // IPv4-mapped ::ffff:a.b.c.d
    if (g.slice(0, 5).every(x => x === 0) && g[5] === 0xffff) {
      return isBlockedIPv4([(g[6] >> 8) & 0xff, g[6] & 0xff, (g[7] >> 8) & 0xff, g[7] & 0xff])
    }
    // IPv4-compatible ::a.b.c.d
    if (g.slice(0, 6).every(x => x === 0)) {
      return isBlockedIPv4([(g[6] >> 8) & 0xff, g[6] & 0xff, (g[7] >> 8) & 0xff, g[7] & 0xff])
    }
    // Unique local fc00::/7 (includes fd00:ec2::254 AWS IMDS)
    if ((g[0] & 0xfe00) === 0xfc00) return true
    // Link-local fe80::/10
    if ((g[0] & 0xffc0) === 0xfe80) return true
    // Multicast ff00::/8
    if ((g[0] & 0xff00) === 0xff00) return true
  }
  return false
}

export function normalizeEdgeHost(raw: string): string {
  const trimmed = (raw || '').trim().toLowerCase()
  if (!trimmed) return ''
  if (/[\s/\\?#]/.test(trimmed) || trimmed.includes('://')) {
    throw new Error('从机地址只能填写主机名或 IP，不能包含协议或路径')
  }
  let canonical = ''
  try {
    const parsed = new URL(trimmed.includes(':') && !trimmed.startsWith('[') ? `http://[${trimmed}]/` : `http://${trimmed}/`)
    canonical = parsed.hostname.toLowerCase().replace(/^\[|\]$/g, '')
  } catch {
    throw new Error('主机名或 IP 格式无效')
  }
  if (!canonical || isBlockedInternalHostname(canonical)) {
    throw new Error('从机地址不能使用本地回环、内网或元数据地址')
  }
  return canonical
}

export function normalizePathPrefix(raw: string): string {
  const trimmed = (raw || '').trim()
  if (!trimmed) return ''
  let p = trimmed.startsWith('/') ? trimmed : '/' + trimmed
  p = p.replace(/\/+$/, '')
  if (!/^\/[A-Za-z0-9_-]{1,64}$/.test(p)) {
    throw new Error('路径前缀只能包含英文字母、数字、连字符和下划线（1–64 位）')
  }
  const lower = p.toLowerCase()
  if (['/api', '/dm', '/app', '/legacy', '/assets', '/_yundu', '/_meridian'].includes(lower)) {
    throw new Error('路径前缀不能使用系统保留路径')
  }
  return p
}

export function normalizeTargetUrl(raw: string): string {
  const trimmed = (raw || '').trim()
  let parsed: URL
  try {
    parsed = new URL(trimmed)
  } catch {
    throw new Error('目标地址格式无效，请填写完整的 http:// 或 https:// 地址')
  }
  if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') {
    throw new Error('目标地址仅支持 http 或 https')
  }
  if (parsed.username || parsed.password) {
    throw new Error('目标地址不允许包含内嵌用户名或密码')
  }
  if (!parsed.hostname) {
    throw new Error('目标地址缺少主机名')
  }
  if (isBlockedInternalHostname(parsed.hostname)) {
    throw new Error('目标地址不能使用本地回环、内网或云元数据地址')
  }
  return parsed.toString().replace(/\/+$/, '')
}

export function joinOriginPath(baseUrl: string, relPath: string, search = ''): URL {
  const originBase = new URL(baseUrl)
  const raw = (relPath || '/').trim()
  if (raw.startsWith('//') || raw.includes('\\') || raw.includes('\r') || raw.includes('\n')) {
    throw new Error('请求路径不合法')
  }
  const cleanRel = raw.startsWith('/') ? raw : '/' + raw
  for (const seg of cleanRel.split('/')) {
    if (seg === '..') throw new Error('请求路径不允许上级目录穿越')
    try {
      const dec = decodeURIComponent(seg)
      if (dec === '..' || dec.includes('/') || dec.includes('\\')) {
        throw new Error('请求路径不允许上级目录穿越')
      }
    } catch (err) {
      if (err instanceof Error && err.message.includes('穿越')) throw err
    }
  }
  const basePath = originBase.pathname.replace(/\/+$/, '')
  const target = new URL(originBase.origin)
  target.pathname = basePath ? `${basePath}${cleanRel}` : cleanRel
  target.search = search || ''
  if (target.origin !== originBase.origin) {
    throw new Error('目标源站不匹配')
  }
  return target
}

export function requestOrigin(req: Request, env: Env): string {
  if (env.PUBLIC_URL && env.PUBLIC_URL.trim()) {
    return env.PUBLIC_URL.trim().replace(/\/+$/, '')
  }
  const u = new URL(req.url)
  return `${u.protocol}//${u.host}`
}

export function clientIPFromRequest(req: WorkerRequest): string {
  return (
    req.headers.get('CF-Connecting-IP')?.trim() ||
    req.headers.get('X-Forwarded-For')?.split(',')[0]?.trim() ||
    '127.0.0.1'
  )
}

export function clientRegionFromRequest(req: WorkerRequest): string {
  const cf = req.cf
  if (!cf) return ''
  const parts = [cf.country, cf.region, cf.city].filter(Boolean)
  return parts.join(' · ')
}

export function formatBytes(n: number): string {
  if (!Number.isFinite(n) || n <= 0) return '0 B'
  const units = ['B', 'KB', 'MB', 'GB', 'TB']
  let v = n
  let i = 0
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024
    i++
  }
  return i === 0 ? `${Math.round(v)} B` : `${v.toFixed(2)} ${units[i]}`
}

export function formatRate(bps: number): string {
  if (!Number.isFinite(bps) || bps <= 0) return ''
  const mb = bps / (1024 * 1024)
  if (mb >= 0.1) return `${mb.toFixed(1)} MB/s`
  const kb = bps / 1024
  if (kb >= 1) return `${Math.round(kb)} KB/s`
  return `${Math.round(bps)} B/s`
}

export function isIsoOnline(lastSeenAt: string, maxAgeSec: number): boolean {
  if (!lastSeenAt) return false
  const ts = Date.parse(lastSeenAt)
  if (Number.isNaN(ts)) return false
  return Date.now() - ts <= maxAgeSec * 1000
}
