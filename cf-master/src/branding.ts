import { getKvConfig, setKvConfig } from './db.ts'
import { jsonErr, jsonOK, readJsonBody } from './http.ts'
import type { D1Database, Env } from './types.ts'

export const CLIENT_BRANDING_KV_KEY = 'client_branding'
export const CLIENT_BRANDING_MAX_ICON_BYTES = 512 * 1024
export const CLIENT_BRANDING_MAX_NAME_LEN = 64

export type ClientBrandingScope = 'share' | 'all'

export interface StoredClientBranding {
  server_name: string
  scope: ClientBrandingScope
  override_user_avatar: boolean
  icon_base64: string
  icon_content_type: string
  icon_hash: string
}

export interface ClientBrandingConfig {
  server_name: string
  scope: ClientBrandingScope
  override_user_avatar: boolean
  has_icon: boolean
  icon_hash: string
  icon_content_type: string
}

const DEFAULT_BRANDING: StoredClientBranding = {
  server_name: '',
  scope: 'share',
  override_user_avatar: false,
  icon_base64: '',
  icon_content_type: '',
  icon_hash: '',
}

const CACHE_TTL_MS = 30_000
const brandingCache = new WeakMap<D1Database, { data: StoredClientBranding; fetchedAt: number }>()

function sanitizeStored(raw: Partial<StoredClientBranding> | null | undefined): StoredClientBranding {
  const scope: ClientBrandingScope = raw?.scope === 'all' ? 'all' : 'share'
  const iconBase64 = typeof raw?.icon_base64 === 'string' ? raw.icon_base64 : ''
  const iconCT = typeof raw?.icon_content_type === 'string' ? raw.icon_content_type : ''
  const iconHash = typeof raw?.icon_hash === 'string' ? raw.icon_hash : ''
  return {
    server_name: typeof raw?.server_name === 'string' ? raw.server_name.trim() : '',
    scope,
    override_user_avatar: Boolean(raw?.override_user_avatar),
    icon_base64: iconBase64 && iconCT ? iconBase64 : '',
    icon_content_type: iconBase64 && iconCT ? iconCT : '',
    icon_hash: iconBase64 && iconCT ? iconHash : '',
  }
}

export function toPublicBrandingConfig(stored: StoredClientBranding): ClientBrandingConfig {
  const hasIcon = Boolean(stored.icon_base64 && stored.icon_content_type)
  return {
    server_name: stored.server_name,
    scope: stored.scope,
    override_user_avatar: stored.override_user_avatar,
    has_icon: hasIcon,
    icon_hash: hasIcon ? stored.icon_hash : '',
    icon_content_type: hasIcon ? stored.icon_content_type : '',
  }
}

export async function loadClientBranding(db: D1Database): Promise<StoredClientBranding> {
  const cached = brandingCache.get(db)
  if (cached && Date.now() - cached.fetchedAt < CACHE_TTL_MS) {
    return cached.data
  }
  const raw = await getKvConfig<Partial<StoredClientBranding>>(db, CLIENT_BRANDING_KV_KEY, DEFAULT_BRANDING)
  const data = sanitizeStored(raw)
  brandingCache.set(db, { data, fetchedAt: Date.now() })
  return data
}

async function saveClientBranding(db: D1Database, next: StoredClientBranding): Promise<StoredClientBranding> {
  const clean = sanitizeStored(next)
  await setKvConfig(db, CLIENT_BRANDING_KV_KEY, clean)
  brandingCache.set(db, { data: clean, fetchedAt: Date.now() })
  return clean
}

function bytesToBase64(bytes: Uint8Array): string {
  let binary = ''
  const chunk = 0x8000
  for (let i = 0; i < bytes.length; i += chunk) {
    const slice = bytes.subarray(i, Math.min(i + chunk, bytes.length))
    binary += String.fromCharCode(...slice)
  }
  return btoa(binary)
}

function base64ToBytes(b64: string): Uint8Array {
  const binary = atob(b64)
  const out = new Uint8Array(binary.length)
  for (let i = 0; i < binary.length; i++) {
    out[i] = binary.charCodeAt(i)
  }
  return out
}

function detectIconContentType(bytes: Uint8Array): string | null {
  if (bytes.length === 0 || bytes.length > CLIENT_BRANDING_MAX_ICON_BYTES) return null
  // PNG: 89 50 4E 47 0D 0A 1A 0A
  if (
    bytes.length >= 8 &&
    bytes[0] === 0x89 &&
    bytes[1] === 0x50 &&
    bytes[2] === 0x4e &&
    bytes[3] === 0x47 &&
    bytes[4] === 0x0d &&
    bytes[5] === 0x0a &&
    bytes[6] === 0x1a &&
    bytes[7] === 0x0a
  ) {
    return 'image/png'
  }
  // JPEG: FF D8 FF
  if (bytes.length >= 3 && bytes[0] === 0xff && bytes[1] === 0xd8 && bytes[2] === 0xff) {
    return 'image/jpeg'
  }
  // GIF: GIF8
  if (bytes.length >= 4 && bytes[0] === 0x47 && bytes[1] === 0x49 && bytes[2] === 0x46 && bytes[3] === 0x38) {
    return 'image/gif'
  }
  // WebP: RIFF....WEBP
  if (
    bytes.length >= 12 &&
    bytes[0] === 0x52 &&
    bytes[1] === 0x49 &&
    bytes[2] === 0x46 &&
    bytes[3] === 0x46 &&
    bytes[8] === 0x57 &&
    bytes[9] === 0x45 &&
    bytes[10] === 0x42 &&
    bytes[11] === 0x50
  ) {
    return 'image/webp'
  }
  // ICO: 00 00 01 00
  if (bytes.length >= 6 && bytes[0] === 0x00 && bytes[1] === 0x00 && bytes[2] === 0x01 && bytes[3] === 0x00) {
    return 'image/x-icon'
  }
  return null
}

async function sha256ShortHex(bytes: Uint8Array): Promise<string> {
  const buf = bytes.buffer.slice(bytes.byteOffset, bytes.byteOffset + bytes.byteLength) as ArrayBuffer
  const digest = new Uint8Array(await crypto.subtle.digest('SHA-256', buf))
  let hex = ''
  for (let i = 0; i < 8; i++) {
    hex += digest[i].toString(16).padStart(2, '0')
  }
  return hex
}

// ---------------------------------------------------------------------------
// Path matchers & proxy rewriting

const SITE_ICON_PATHS = new Set([
  '/favicon.ico',
  '/apple-touch-icon.png',
  '/apple-touch-icon-precomposed.png',
  '/web/favicon.ico',
  '/web/touchicon.png',
  '/web/touchicon72.png',
  '/web/touchicon114.png',
  '/web/touchicon144.png',
  '/web/touchicon512.png',
  '/web/assets/img/icon-transparent.png',
  '/web/assets/img/banner-light.png',
  '/web/assets/img/banner-dark.png',
  '/web/assets/img/logo.png',
  '/img/u/default',
])

const RESERVED_USER_SUBPATHS = new Set(['authenticatebyname', 'forgotpassword', 'new', 'query'])

export function normalizeBrandingPath(pathValue: string): string {
  let p = pathValue.trim().toLowerCase()
  if (!p.startsWith('/')) p = '/' + p
  while (p.length > 1 && p.endsWith('/')) p = p.slice(0, -1)
  if (p === '/emby' || p.startsWith('/emby/')) {
    p = p.slice('/emby'.length)
  } else if (p === '/jellyfin' || p.startsWith('/jellyfin/')) {
    p = p.slice('/jellyfin'.length)
  }
  return p || '/'
}

function isBrandingSiteIconPath(pathValue: string): boolean {
  return SITE_ICON_PATHS.has(normalizeBrandingPath(pathValue))
}

function isBrandingUserAvatarPath(pathValue: string): boolean {
  const p = normalizeBrandingPath(pathValue)
  if (!p.startsWith('/users/')) return false
  const rest = p.slice('/users/'.length)
  const slash = rest.indexOf('/')
  if (slash <= 0) return false
  const tail = rest.slice(slash)
  return tail === '/images/primary' || tail.startsWith('/images/primary/')
}

function isSystemInfoPath(pathValue: string): boolean {
  const p = normalizeBrandingPath(pathValue)
  return p === '/system/info' || p === '/system/info/public'
}

function isLoginPath(pathValue: string): boolean {
  return normalizeBrandingPath(pathValue) === '/users/authenticatebyname'
}

function isUserDetailPath(pathValue: string): boolean {
  const p = normalizeBrandingPath(pathValue)
  if (p === '/users/me' || p === '/users/public') return true
  if (!p.startsWith('/users/')) return false
  const rest = p.slice('/users/'.length)
  if (!rest || rest.includes('/')) return false
  return !RESERVED_USER_SUBPATHS.has(rest)
}

function brandingApplies(branding: StoredClientBranding, isShareScoped: boolean): boolean {
  return branding.scope === 'all' || isShareScoped
}

function hasIcon(branding: StoredClientBranding): boolean {
  return Boolean(branding.icon_base64 && branding.icon_content_type)
}

export function shouldRewriteBrandingMetadata(
  strippedPath: string,
  branding: StoredClientBranding,
  isShareScoped: boolean,
): boolean {
  if (!brandingApplies(branding, isShareScoped)) return false
  const wantName = branding.server_name !== ''
  const wantAvatar = branding.override_user_avatar && hasIcon(branding) && branding.icon_hash !== ''
  if (!wantName && !wantAvatar) return false
  if (isSystemInfoPath(strippedPath)) return wantName
  if (isLoginPath(strippedPath)) return wantName || wantAvatar
  if (isUserDetailPath(strippedPath)) return wantAvatar
  return false
}

export function tryServeBrandingIcon(
  req: Request,
  url: URL,
  strippedPath: string,
  branding: StoredClientBranding,
  isShareScoped: boolean,
): Response | null {
  if (req.method !== 'GET' && req.method !== 'HEAD') return null
  if (!hasIcon(branding)) return null

  let matched = false
  if (isBrandingSiteIconPath(strippedPath)) {
    matched = brandingApplies(branding, isShareScoped)
  } else if (branding.override_user_avatar && isBrandingUserAvatarPath(strippedPath)) {
    const queryTag = (url.searchParams.get('tag') || '').trim().toLowerCase()
    if (brandingApplies(branding, isShareScoped) || (branding.icon_hash && queryTag === branding.icon_hash.toLowerCase())) {
      matched = true
    }
  }
  if (!matched) return null

  const etag = branding.icon_hash ? `"${branding.icon_hash}"` : ''
  const headers = new Headers({
    'Content-Type': branding.icon_content_type,
    'X-Content-Type-Options': 'nosniff',
    'Cache-Control': 'public, max-age=3600',
  })
  if (etag) {
    headers.set('ETag', etag)
    if ((req.headers.get('If-None-Match') || '').trim() === etag) {
      return new Response(null, { status: 304, headers })
    }
  }
  const bytes = base64ToBytes(branding.icon_base64)
  headers.set('Content-Length', String(bytes.byteLength))
  return new Response(req.method === 'HEAD' ? null : (bytes.buffer as ArrayBuffer), { status: 200, headers })
}

export function rewriteBrandingJsonText(
  rawText: string,
  strippedPath: string,
  branding: StoredClientBranding,
  isShareScoped: boolean,
): { text: string; changed: boolean } {
  if (!rawText || !shouldRewriteBrandingMetadata(strippedPath, branding, isShareScoped)) {
    return { text: rawText, changed: false }
  }
  let parsed: unknown
  try {
    parsed = JSON.parse(rawText)
  } catch {
    return { text: rawText, changed: false }
  }

  const isSysInfo = isSystemInfoPath(strippedPath)
  const isLogin = isLoginPath(strippedPath)
  const isUserDetail = !isLogin && isUserDetailPath(strippedPath)
  const wantAvatar = branding.override_user_avatar && hasIcon(branding) && branding.icon_hash !== ''
  let changed = false

  if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
    const obj = parsed as Record<string, unknown>
    if (isSysInfo && branding.server_name && obj.ServerName !== branding.server_name) {
      obj.ServerName = branding.server_name
      changed = true
    }
    if (isLogin) {
      if (branding.server_name && 'ServerName' in obj && obj.ServerName !== branding.server_name) {
        obj.ServerName = branding.server_name
        changed = true
      }
      if (wantAvatar && obj.User && typeof obj.User === 'object' && !Array.isArray(obj.User)) {
        const userObj = obj.User as Record<string, unknown>
        if (userObj.PrimaryImageTag !== branding.icon_hash) {
          userObj.PrimaryImageTag = branding.icon_hash
          changed = true
        }
      }
    }
    if (isUserDetail && wantAvatar && obj.PrimaryImageTag !== branding.icon_hash) {
      obj.PrimaryImageTag = branding.icon_hash
      changed = true
    }
  } else if (Array.isArray(parsed) && isUserDetail && wantAvatar) {
    for (const item of parsed) {
      if (item && typeof item === 'object' && !Array.isArray(item)) {
        const userObj = item as Record<string, unknown>
        if (userObj.PrimaryImageTag !== branding.icon_hash) {
          userObj.PrimaryImageTag = branding.icon_hash
          changed = true
        }
      }
    }
  }

  if (!changed) return { text: rawText, changed: false }
  return { text: JSON.stringify(parsed), changed: true }
}

// ---------------------------------------------------------------------------
// Admin API Handler (/api/client-branding & /api/client-branding/icon)

export async function handleClientBranding(req: Request, env: Env, sub: string): Promise<Response> {
  const cleanSub = sub.replace(/^\/+|\/+$/g, '')

  if (cleanSub === '') {
    if (req.method === 'GET') {
      const stored = await loadClientBranding(env.DB)
      return jsonOK(toPublicBrandingConfig(stored))
    }
    if (req.method === 'PUT') {
      const body = await readJsonBody<{
        server_name?: string
        scope?: string
        override_user_avatar?: boolean
      }>(req)
      const serverName = typeof body.server_name === 'string' ? body.server_name.trim() : ''
      if ([...serverName].length > CLIENT_BRANDING_MAX_NAME_LEN) {
        return jsonErr(400, `服务器名称不能超过 ${CLIENT_BRANDING_MAX_NAME_LEN} 个字符`)
      }
      const rawScope = typeof body.scope === 'string' ? body.scope.trim().toLowerCase() : 'share'
      if (rawScope !== '' && rawScope !== 'share' && rawScope !== 'all') {
        return jsonErr(400, '生效范围仅支持 share 或 all')
      }
      const scope: ClientBrandingScope = rawScope === 'all' ? 'all' : 'share'
      const current = await loadClientBranding(env.DB)
      const saved = await saveClientBranding(env.DB, {
        ...current,
        server_name: serverName,
        scope,
        override_user_avatar: Boolean(body.override_user_avatar),
      })
      return jsonOK(toPublicBrandingConfig(saved))
    }
    return jsonErr(405, 'method not allowed')
  }

  if (cleanSub === 'icon') {
    if (req.method === 'GET' || req.method === 'HEAD') {
      const stored = await loadClientBranding(env.DB)
      if (!hasIcon(stored)) {
        return jsonErr(404, '尚未上传客户端图标')
      }
      const bytes = base64ToBytes(stored.icon_base64)
      return new Response(req.method === 'HEAD' ? null : (bytes.buffer as ArrayBuffer), {
        status: 200,
        headers: {
          'Content-Type': stored.icon_content_type,
          'X-Content-Type-Options': 'nosniff',
          'Cache-Control': 'no-store',
          'Content-Length': String(bytes.byteLength),
        },
      })
    }
    if (req.method === 'PUT') {
      const buf = await req.arrayBuffer()
      const bytes = new Uint8Array(buf)
      if (bytes.byteLength === 0 || bytes.byteLength > CLIENT_BRANDING_MAX_ICON_BYTES) {
        return jsonErr(400, '图片大小需在 512 KB 以内')
      }
      const contentType = detectIconContentType(bytes)
      if (!contentType) {
        return jsonErr(400, '仅支持 PNG / JPG / GIF / WebP / ICO 格式图片')
      }
      const iconHash = await sha256ShortHex(bytes)
      const current = await loadClientBranding(env.DB)
      const saved = await saveClientBranding(env.DB, {
        ...current,
        icon_base64: bytesToBase64(bytes),
        icon_content_type: contentType,
        icon_hash: iconHash,
      })
      return jsonOK(toPublicBrandingConfig(saved))
    }
    if (req.method === 'DELETE') {
      const current = await loadClientBranding(env.DB)
      const saved = await saveClientBranding(env.DB, {
        ...current,
        icon_base64: '',
        icon_content_type: '',
        icon_hash: '',
      })
      return jsonOK(toPublicBrandingConfig(saved))
    }
    return jsonErr(405, 'method not allowed')
  }

  return jsonErr(404, 'not found')
}
