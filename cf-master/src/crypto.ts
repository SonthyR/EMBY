// Web Crypto utilities — byte-for-byte compatible with Yundu Go Edge Agent
// (edge_nodes.go & edge_agent_ctrl.go AES-256-GCM tickets).

const encoder = new TextEncoder()
const decoder = new TextDecoder()

export function toBase64Url(bytes: Uint8Array): string {
  let binary = ''
  for (let i = 0; i < bytes.length; i++) {
    binary += String.fromCharCode(bytes[i])
  }
  return btoa(binary).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '')
}

export function fromBase64Url(input: string): Uint8Array {
  const normalized = input.replace(/-/g, '+').replace(/_/g, '/')
  const pad = normalized.length % 4 === 0 ? '' : '='.repeat(4 - (normalized.length % 4))
  const binary = atob(normalized + pad)
  const out = new Uint8Array(binary.length)
  for (let i = 0; i < binary.length; i++) {
    out[i] = binary.charCodeAt(i)
  }
  return out
}

export function randomHex(byteLen: number): string {
  const buf = new Uint8Array(byteLen)
  crypto.getRandomValues(buf)
  return Array.from(buf, b => b.toString(16).padStart(2, '0')).join('')
}

export function randomUUIDv4(): string {
  const b = new Uint8Array(16)
  crypto.getRandomValues(b)
  b[6] = (b[6] & 0x0f) | 0x40
  b[8] = (b[8] & 0x3f) | 0x80
  const h = Array.from(b, x => x.toString(16).padStart(2, '0')).join('')
  return `${h.slice(0, 8)}-${h.slice(8, 12)}-${h.slice(12, 16)}-${h.slice(16, 20)}-${h.slice(20)}`
}

export async function sha256Bytes(input: Uint8Array | string): Promise<Uint8Array> {
  const data = typeof input === 'string' ? encoder.encode(input) : input
  const digest = await crypto.subtle.digest('SHA-256', data as BufferSource)
  return new Uint8Array(digest)
}

export async function sha256Hex(input: string): Promise<string> {
  const bytes = await sha256Bytes(input)
  return Array.from(bytes, b => b.toString(16).padStart(2, '0')).join('')
}

export function timingSafeEqual(a: Uint8Array, b: Uint8Array): boolean {
  if (a.length !== b.length) return false
  let diff = 0
  for (let i = 0; i < a.length; i++) {
    diff |= a[i] ^ b[i]
  }
  return diff === 0
}

export function timingSafeEqualString(a: string, b: string): boolean {
  return timingSafeEqual(encoder.encode(a), encoder.encode(b))
}

// ---------------------------------------------------------------------------
// Password hashing (PBKDF2-HMAC-SHA256, 100k iterations)

export async function hashPassword(password: string): Promise<string> {
  const salt = new Uint8Array(16)
  crypto.getRandomValues(salt)
  const key = await crypto.subtle.importKey('raw', encoder.encode(password), 'PBKDF2', false, ['deriveBits'])
  const bits = await crypto.subtle.deriveBits(
    { name: 'PBKDF2', salt, iterations: 100_000, hash: 'SHA-256' },
    key,
    256,
  )
  return `pbkdf2:100000:${toBase64Url(salt)}:${toBase64Url(new Uint8Array(bits))}`
}

export async function verifyPassword(password: string, stored: string): Promise<boolean> {
  const parts = stored.split(':')
  if (parts.length !== 4 || parts[0] !== 'pbkdf2') return false
  const iterations = Number(parts[1])
  if (!Number.isFinite(iterations) || iterations < 10_000 || iterations > 500_000) return false
  const salt = fromBase64Url(parts[2])
  const expected = fromBase64Url(parts[3])
  const key = await crypto.subtle.importKey('raw', encoder.encode(password), 'PBKDF2', false, ['deriveBits'])
  const bits = await crypto.subtle.deriveBits(
    { name: 'PBKDF2', salt: salt as BufferSource, iterations, hash: 'SHA-256' },
    key,
    expected.length * 8,
  )
  return timingSafeEqual(new Uint8Array(bits), expected)
}

// ---------------------------------------------------------------------------
// HS256 JWT for admin & share sessions

export interface JwtClaims {
  sub: string
  role: 'admin' | 'share'
  uid?: number
  fp?: string
  exp: number
  iat: number
}

export async function passwordHashFingerprint(passwordHash: string): Promise<string> {
  return (await sha256Hex(`yundu-pw-fp:v1:${passwordHash}`)).slice(0, 16)
}

export async function signJwt(claims: Omit<JwtClaims, 'iat'>, secret: string): Promise<string> {
  const header = toBase64Url(encoder.encode(JSON.stringify({ alg: 'HS256', typ: 'JWT' })))
  const body: JwtClaims = { ...claims, iat: Math.floor(Date.now() / 1000) }
  const payload = toBase64Url(encoder.encode(JSON.stringify(body)))
  const signingInput = `${header}.${payload}`
  const key = await crypto.subtle.importKey('raw', encoder.encode(secret), { name: 'HMAC', hash: 'SHA-256' }, false, ['sign'])
  const sig = await crypto.subtle.sign('HMAC', key, encoder.encode(signingInput))
  return `${signingInput}.${toBase64Url(new Uint8Array(sig))}`
}

export async function verifyJwt(token: string, secret: string): Promise<JwtClaims | null> {
  const parts = token.split('.')
  if (parts.length !== 3) return null
  const [header, payload, sigB64] = parts
  const key = await crypto.subtle.importKey('raw', encoder.encode(secret), { name: 'HMAC', hash: 'SHA-256' }, false, ['sign'])
  const expectedSig = new Uint8Array(await crypto.subtle.sign('HMAC', key, encoder.encode(`${header}.${payload}`)))
  let actualSig: Uint8Array
  try {
    actualSig = fromBase64Url(sigB64)
  } catch {
    return null
  }
  if (!timingSafeEqual(actualSig, expectedSig)) return null
  try {
    const claims = JSON.parse(decoder.decode(fromBase64Url(payload))) as JwtClaims
    if (!claims || typeof claims.exp !== 'number' || claims.exp < Math.floor(Date.now() / 1000)) {
      return null
    }
    return claims
  } catch {
    return null
  }
}

// ---------------------------------------------------------------------------
// AES-256-GCM symmetric sealing (exact Go compatibility: 12-byte nonce || ciphertext+tag)

async function importAesGcmKey(keyBytes: Uint8Array): Promise<CryptoKey> {
  return crypto.subtle.importKey('raw', keyBytes as BufferSource, { name: 'AES-GCM' }, false, ['encrypt', 'decrypt'])
}

export async function sealAesGcm(keyBytes: Uint8Array, plaintext: Uint8Array, aad?: string): Promise<string> {
  const nonce = new Uint8Array(12)
  crypto.getRandomValues(nonce)
  const key = await importAesGcmKey(keyBytes)
  const params: AesGcmParams = aad
    ? { name: 'AES-GCM', iv: nonce, additionalData: encoder.encode(aad) }
    : { name: 'AES-GCM', iv: nonce }
  const encrypted = new Uint8Array(await crypto.subtle.encrypt(params, key, plaintext as BufferSource))
  const combined = new Uint8Array(nonce.length + encrypted.length)
  combined.set(nonce, 0)
  combined.set(encrypted, nonce.length)
  return toBase64Url(combined)
}

export async function openAesGcm(keyBytes: Uint8Array, encoded: string, aad?: string): Promise<Uint8Array> {
  const raw = fromBase64Url(encoded)
  if (raw.length < 28) {
    throw new Error('truncated ciphertext')
  }
  const nonce = raw.slice(0, 12)
  const ciphertext = raw.slice(12)
  const key = await importAesGcmKey(keyBytes)
  const params: AesGcmParams = aad
    ? { name: 'AES-GCM', iv: nonce, additionalData: encoder.encode(aad) }
    : { name: 'AES-GCM', iv: nonce }
  const plain = await crypto.subtle.decrypt(params, key, ciphertext)
  return new Uint8Array(plain)
}

// Stored secrets in D1 (passwords, edge tokens, TG bot token)
export async function encryptSecret(plain: string, masterSecret: string): Promise<string> {
  if (!plain) return ''
  const key = await sha256Bytes(`yundu-cf-secret:v1:${masterSecret}`)
  return 'v1:' + (await sealAesGcm(key, encoder.encode(plain), 'yundu-cf-secret:v1'))
}

export async function decryptSecret(cipher: string, masterSecret: string): Promise<string> {
  if (!cipher) return ''
  if (!cipher.startsWith('v1:')) throw new Error('unsupported ciphertext format')
  const key = await sha256Bytes(`yundu-cf-secret:v1:${masterSecret}`)
  const plain = await openAesGcm(key, cipher.slice(3), 'yundu-cf-secret:v1')
  return decoder.decode(plain)
}

// ---------------------------------------------------------------------------
// Go Edge Agent Ticket Sealing (byte-for-byte compatible with edge_nodes.go & edge_agent_ctrl.go)

export interface EdgeEgressTicket {
  v?: number
  n: number
  t: string
  h?: string
  exp: number
}

export async function sealEdgeEgressTicket(token: string, ticket: EdgeEgressTicket): Promise<string> {
  const key = await sha256Bytes(`yundu-edge-egress:v1:${token}`)
  const payload = encoder.encode(JSON.stringify({ ...ticket, v: 1 }))
  return sealAesGcm(key, payload)
}

export async function openEdgeEgressTicket(token: string, encoded: string): Promise<EdgeEgressTicket> {
  const key = await sha256Bytes(`yundu-edge-egress:v1:${token}`)
  const plain = await openAesGcm(key, encoded)
  return JSON.parse(decoder.decode(plain)) as EdgeEgressTicket
}

export interface EdgePlaybackTicket {
  v?: number
  n: number
  s: number
  u?: number
  th?: string
  cip?: string
  icm?: string
  sp?: number
  t: string
  h?: Record<string, string>
  cm?: string
  fr?: boolean
  exp: number
  iat?: number
}

export async function sealEdgePlaybackTicket(token: string, ticket: EdgePlaybackTicket): Promise<string> {
  const key = await sha256Bytes(`yundu-edge-ticket:v1:${token}`)
  const payload = encoder.encode(JSON.stringify({ ...ticket, v: 1 }))
  return sealAesGcm(key, payload)
}

export async function openEdgePlaybackTicket(token: string, encoded: string): Promise<EdgePlaybackTicket> {
  const key = await sha256Bytes(`yundu-edge-ticket:v1:${token}`)
  const plain = await openAesGcm(key, encoded)
  return JSON.parse(decoder.decode(plain)) as EdgePlaybackTicket
}

export interface EdgeCtrlEnvelope {
  v?: number
  n: number
  a: 'ping' | 'probe_isp' | 'upgrade' | 'keepalive_run' | 'keepalive_stop' | 'set_enabled' | 'revoke_session'
  exp: number
  up?: { version: string; request_id: string }
  ka?: {
    site_id: number
    site_name: string
    target_url: string
    mode: string
    play_minutes: number
    max_rate_kbps: number
    ua_mode?: string
    custom_ua?: string
    client_profile?: string
    client_ua?: string
    client_name?: string
    client_device?: string
    client_version?: string
    accounts?: Array<{
      account_id: number
      account_name?: string
      username: string
      password: string
      device_id: string
    }>
    callback_url?: string
  }
  en?: boolean
  rv?: string
}

export async function sealEdgeCtrlEnvelope(token: string, env: EdgeCtrlEnvelope): Promise<string> {
  const key = await sha256Bytes(`yundu-edge-ctrl:v1:${token}`)
  const payload = encoder.encode(JSON.stringify({ ...env, v: 1 }))
  return sealAesGcm(key, payload)
}

export async function openEdgeCtrlEnvelope(token: string, encoded: string): Promise<EdgeCtrlEnvelope> {
  const key = await sha256Bytes(`yundu-edge-ctrl:v1:${token}`)
  const plain = await openAesGcm(key, encoded)
  return JSON.parse(decoder.decode(plain)) as EdgeCtrlEnvelope
}
