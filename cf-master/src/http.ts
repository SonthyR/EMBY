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
  const parts = [`${name}=${encodeURIComponent(value)}`, 'Path=/', 'HttpOnly', 'SameSite=Lax', `Max-Age=${maxAgeSec}`]
  if (secure) parts.push('Secure')
  return parts.join('; ')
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
  if (!parsed.hostname) {
    throw new Error('目标地址缺少主机名')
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
