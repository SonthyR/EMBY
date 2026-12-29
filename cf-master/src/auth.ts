import { hashPassword, passwordHashFingerprint, signJwt, timingSafeEqualString, verifyJwt, verifyPassword, type JwtClaims } from './crypto.ts'
import { appVersion, buildCookie, clientIPFromRequest, jsonErr, jsonOK, parseCookies, readJsonBody } from './http.ts'
import type { Env, WorkerRequest } from './types.ts'

export const ADMIN_COOKIE_NAME = 'meridian_token'
export const SHARE_COOKIE_NAME = 'yundu_share_token'
const SESSION_TTL_SEC = 7 * 24 * 3600
const RATE_LIMIT_MAX_FAILURES = 5
const RATE_LIMIT_WINDOW_MS = 60_000
const RATE_LIMIT_LOCKOUT_MS = 60_000

export async function checkAuthRateLimit(env: Env, key: string): Promise<{ allowed: boolean; retryAfterSec: number }> {
  const now = Date.now()
  const row = await env.DB.prepare('SELECT failures, first_failure_ms, blocked_until_ms FROM auth_rate_limits WHERE key=?')
    .bind(key)
    .first<{ failures: number; first_failure_ms: number; blocked_until_ms: number }>()
    .catch(() => null)
  if (!row) return { allowed: true, retryAfterSec: 0 }
  if (row.blocked_until_ms > now) {
    return { allowed: false, retryAfterSec: Math.max(1, Math.ceil((row.blocked_until_ms - now) / 1000)) }
  }
  return { allowed: true, retryAfterSec: 0 }
}

export async function recordAuthFailure(env: Env, key: string): Promise<{ blocked: boolean; retryAfterSec: number }> {
  const now = Date.now()
  const row = await env.DB.prepare('SELECT failures, first_failure_ms FROM auth_rate_limits WHERE key=?')
    .bind(key)
    .first<{ failures: number; first_failure_ms: number }>()
    .catch(() => null)
  let failures = 1
  let firstMs = now
  if (row && now - Number(row.first_failure_ms) < RATE_LIMIT_WINDOW_MS) {
    failures = Number(row.failures || 0) + 1
    firstMs = Number(row.first_failure_ms)
  }
  const blockedUntil = failures >= RATE_LIMIT_MAX_FAILURES ? now + RATE_LIMIT_LOCKOUT_MS : 0
  await env.DB.prepare(
    `INSERT INTO auth_rate_limits(key, failures, first_failure_ms, blocked_until_ms) VALUES(?, ?, ?, ?)
     ON CONFLICT(key) DO UPDATE SET failures=excluded.failures, first_failure_ms=excluded.first_failure_ms, blocked_until_ms=excluded.blocked_until_ms`,
  )
    .bind(key, failures, firstMs, blockedUntil)
    .run()
    .catch(() => {})
  if (blockedUntil > now) {
    return { blocked: true, retryAfterSec: Math.ceil(RATE_LIMIT_LOCKOUT_MS / 1000) }
  }
  return { blocked: false, retryAfterSec: 0 }
}

export async function resetAuthRateLimit(env: Env, key: string): Promise<void> {
  await env.DB.prepare('DELETE FROM auth_rate_limits WHERE key=?').bind(key).run().catch(() => {})
}

export function requireJwtSecret(env: Env): string {
  const secret = (env.JWT_SECRET || '').trim()
  if (!secret || secret.length < 16) {
    throw new Error('请先在 Cloudflare Worker Secrets 中配置至少 16 位的 JWT_SECRET')
  }
  return secret
}

export async function getAdminClaims(req: Request, env: Env): Promise<JwtClaims | null> {
  const secret = (env.JWT_SECRET || '').trim()
  if (!secret) return null
  const authHeader = (req.headers.get('Authorization') || '').trim()
  let token = ''
  if (/^Bearer\s+/i.test(authHeader)) {
    // When Bearer auth is supplied (which relaxes cookie CSRF checks), never fall back to cookies.
    token = authHeader.replace(/^Bearer\s+/i, '').trim()
  } else {
    const cookies = parseCookies(req)
    token = cookies[ADMIN_COOKIE_NAME] || ''
  }
  if (!token) return null
  const claims = await verifyJwt(token, secret)
  if (!claims || claims.role !== 'admin') return null
  const user = await env.DB.prepare('SELECT username, password_hash FROM users WHERE username=?')
    .bind(claims.sub)
    .first<{ username: string; password_hash: string }>()
  if (!user) return null
  const expectedFp = await passwordHashFingerprint(user.password_hash)
  if (!claims.fp || !timingSafeEqualString(claims.fp, expectedFp)) return null
  return claims
}

export async function getShareClaims(req: Request, env: Env): Promise<JwtClaims | null> {
  const secret = (env.JWT_SECRET || '').trim()
  if (!secret) return null
  const cookies = parseCookies(req)
  const token = cookies[SHARE_COOKIE_NAME] || ''
  if (!token) return null
  const claims = await verifyJwt(token, secret)
  if (!claims || claims.role !== 'share' || !claims.uid) return null
  const user = await env.DB.prepare('SELECT password_hash FROM share_users WHERE id=?')
    .bind(claims.uid)
    .first<{ password_hash: string }>()
  if (!user) return null
  const expectedFp = await passwordHashFingerprint(user.password_hash)
  if (!claims.fp || !timingSafeEqualString(claims.fp, expectedFp)) return null
  return claims
}

export async function handleAuthCheck(req: Request, env: Env): Promise<Response> {
  const row = await env.DB.prepare('SELECT COUNT(*) AS cnt FROM users').first<{ cnt: number }>()
  const needsSetup = !row || Number(row.cnt) === 0
  const claims = needsSetup ? null : await getAdminClaims(req, env)
  return jsonOK({
    needs_setup: needsSetup,
    setup_token_required: Boolean(env.SETUP_TOKEN && env.SETUP_TOKEN.trim() !== ''),
    authenticated: Boolean(claims),
    username: claims?.sub || '',
    jwt_secret_ephemeral: !(env.JWT_SECRET && env.JWT_SECRET.trim().length >= 16),
    mode: 'cf-master',
    app_version: appVersion(env),
  })
}

export async function handleSetup(req: WorkerRequest, env: Env): Promise<Response> {
  if (req.method !== 'POST') return jsonErr(405, 'method not allowed')
  const rlKey = `setup|${clientIPFromRequest(req)}`
  const rl = await checkAuthRateLimit(env, rlKey)
  if (!rl.allowed) return jsonOK({ error: '尝试次数过多，请稍后再试', retry_after_seconds: rl.retryAfterSec }, 429)

  const secret = requireJwtSecret(env)
  const existing = await env.DB.prepare('SELECT COUNT(*) AS cnt FROM users').first<{ cnt: number }>()
  if (existing && Number(existing.cnt) > 0) {
    return jsonErr(409, '管理员已完成初始化')
  }
  const body = await readJsonBody<{ username?: string; password?: string; setup_token?: string }>(req)
  if (env.SETUP_TOKEN && env.SETUP_TOKEN.trim() !== '') {
    if (!timingSafeEqualString((body.setup_token || '').trim(), env.SETUP_TOKEN.trim())) {
      await recordAuthFailure(env, rlKey)
      return jsonErr(403, '初始化令牌无效')
    }
  }
  const username = (body.username || '').trim()
  const password = body.password || ''
  if (!username || username.length > 64) return jsonErr(400, '用户名长度应为 1–64 字符')
  if (password.length < 6 || password.length > 128) return jsonErr(400, '密码至少需要 6 位')

  const pwHash = await hashPassword(password)
  const ins = await env.DB.prepare('INSERT INTO users(username, password_hash) SELECT ?, ? WHERE NOT EXISTS (SELECT 1 FROM users)')
    .bind(username, pwHash)
    .run()
  if (Number(ins.meta?.changes ?? 0) !== 1) {
    return jsonErr(409, '管理员已完成初始化')
  }
  await resetAuthRateLimit(env, rlKey)
  const fp = await passwordHashFingerprint(pwHash)
  const token = await signJwt({ sub: username, role: 'admin', fp, exp: Math.floor(Date.now() / 1000) + SESSION_TTL_SEC }, secret)
  return jsonOK({ username }, 200, {
    'Set-Cookie': buildCookie(ADMIN_COOKIE_NAME, token, SESSION_TTL_SEC, req),
  })
}

export async function handleLogin(req: WorkerRequest, env: Env): Promise<Response> {
  if (req.method !== 'POST') return jsonErr(405, 'method not allowed')
  const rlKey = `admin|${clientIPFromRequest(req)}`
  const rl = await checkAuthRateLimit(env, rlKey)
  if (!rl.allowed) return jsonOK({ error: '登录失败次数过多，请稍后再试', retry_after_seconds: rl.retryAfterSec }, 429)

  const secret = requireJwtSecret(env)
  const body = await readJsonBody<{ username?: string; password?: string }>(req)
  const username = (body.username || '').trim()
  const password = body.password || ''
  if (!username || !password) return jsonErr(400, '请填写用户名和密码')

  const user = await env.DB.prepare('SELECT username, password_hash FROM users WHERE username=?').bind(username).first<{
    username: string
    password_hash: string
  }>()
  if (!user) {
    await hashPassword(password)
    const fail = await recordAuthFailure(env, rlKey)
    if (fail.blocked) return jsonOK({ error: '登录失败次数过多，请稍后再试', retry_after_seconds: fail.retryAfterSec }, 429)
    return jsonErr(401, '用户名或密码错误')
  }
  if (!(await verifyPassword(password, user.password_hash))) {
    const fail = await recordAuthFailure(env, rlKey)
    if (fail.blocked) return jsonOK({ error: '登录失败次数过多，请稍后再试', retry_after_seconds: fail.retryAfterSec }, 429)
    return jsonErr(401, '用户名或密码错误')
  }
  await resetAuthRateLimit(env, rlKey)
  const fp = await passwordHashFingerprint(user.password_hash)
  const token = await signJwt({ sub: user.username, role: 'admin', fp, exp: Math.floor(Date.now() / 1000) + SESSION_TTL_SEC }, secret)
  return jsonOK({ username: user.username }, 200, {
    'Set-Cookie': buildCookie(ADMIN_COOKIE_NAME, token, SESSION_TTL_SEC, req),
  })
}

export async function handleLogout(req: Request): Promise<Response> {
  if (req.method !== 'POST') return jsonErr(405, 'method not allowed')
  return jsonOK({ logged_out: true }, 200, {
    'Set-Cookie': buildCookie(ADMIN_COOKIE_NAME, '', 0, req),
  })
}

export async function handleAccount(req: Request, env: Env, claims: JwtClaims): Promise<Response> {
  if (req.method === 'GET') {
    return jsonOK({ username: claims.sub })
  }
  if (req.method !== 'PUT') return jsonErr(405, 'method not allowed')
  const rlKey = `admin_cred|${clientIPFromRequest(req)}`
  const rl = await checkAuthRateLimit(env, rlKey)
  if (!rl.allowed) return jsonOK({ error: '尝试次数过多，请稍后再试', retry_after_seconds: rl.retryAfterSec }, 429)
  const body = await readJsonBody<{ current_password?: string; new_password?: string; username?: string }>(req)
  const user = await env.DB.prepare('SELECT id, username, password_hash FROM users WHERE username=?')
    .bind(claims.sub)
    .first<{ id: number; username: string; password_hash: string }>()
  if (!user) return jsonErr(404, '管理员账号不存在')
  if (!(await verifyPassword(body.current_password || '', user.password_hash))) {
    const fail = await recordAuthFailure(env, rlKey)
    if (fail.blocked) return jsonOK({ error: '尝试次数过多，请稍后再试', retry_after_seconds: fail.retryAfterSec }, 429)
    return jsonErr(403, '当前密码不正确')
  }
  await resetAuthRateLimit(env, rlKey)
  const nextUser = (body.username || '').trim() || user.username
  if (body.new_password && (body.new_password.length < 6 || body.new_password.length > 128)) {
    return jsonErr(400, '新密码长度应为 6–128 位')
  }
  const nextHash = body.new_password ? await hashPassword(body.new_password) : user.password_hash
  await env.DB.prepare('UPDATE users SET username=?, password_hash=? WHERE id=?').bind(nextUser, nextHash, user.id).run()
  const secret = requireJwtSecret(env)
  const fp = await passwordHashFingerprint(nextHash)
  const token = await signJwt({ sub: nextUser, role: 'admin', fp, exp: Math.floor(Date.now() / 1000) + SESSION_TTL_SEC }, secret)
  return jsonOK({ username: nextUser }, 200, {
    'Set-Cookie': buildCookie(ADMIN_COOKIE_NAME, token, SESSION_TTL_SEC, req),
  })
}
