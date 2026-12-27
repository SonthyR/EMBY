import { hashPassword, signJwt, timingSafeEqualString, verifyJwt, verifyPassword, type JwtClaims } from './crypto.ts'
import { appVersion, buildCookie, jsonErr, jsonOK, parseCookies, readJsonBody } from './http.ts'
import type { Env } from './types.ts'

export const ADMIN_COOKIE_NAME = 'meridian_token'
export const SHARE_COOKIE_NAME = 'yundu_share_token'
const SESSION_TTL_SEC = 7 * 24 * 3600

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
  const cookies = parseCookies(req)
  const bearer = req.headers.get('Authorization')?.replace(/^Bearer\s+/i, '').trim()
  const token = cookies[ADMIN_COOKIE_NAME] || bearer || ''
  if (!token) return null
  const claims = await verifyJwt(token, secret)
  if (!claims || claims.role !== 'admin') return null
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
  return claims
}

export async function handleAuthCheck(req: Request, env: Env): Promise<Response> {
  const row = await env.DB.prepare('SELECT COUNT(*) AS cnt FROM users').first<{ cnt: number }>()
  const needsSetup = !row || Number(row.cnt) === 0
  const claims = needsSetup ? null : await getAdminClaims(req, env)
  return jsonOK({
    needs_setup: needsSetup,
    authenticated: Boolean(claims),
    username: claims?.sub || '',
    jwt_secret_ephemeral: !(env.JWT_SECRET && env.JWT_SECRET.trim().length >= 16),
    mode: 'cf-master',
    app_version: appVersion(env),
  })
}

export async function handleSetup(req: Request, env: Env): Promise<Response> {
  if (req.method !== 'POST') return jsonErr(405, 'method not allowed')
  const secret = requireJwtSecret(env)
  const existing = await env.DB.prepare('SELECT COUNT(*) AS cnt FROM users').first<{ cnt: number }>()
  if (existing && Number(existing.cnt) > 0) {
    return jsonErr(409, '管理员已完成初始化')
  }
  const body = await readJsonBody<{ username?: string; password?: string; setup_token?: string }>(req)
  if (env.SETUP_TOKEN && env.SETUP_TOKEN.trim() !== '') {
    if (!timingSafeEqualString((body.setup_token || '').trim(), env.SETUP_TOKEN.trim())) {
      return jsonErr(403, '初始化令牌无效')
    }
  }
  const username = (body.username || '').trim()
  const password = body.password || ''
  if (!username || username.length > 64) return jsonErr(400, '用户名长度应为 1–64 字符')
  if (password.length < 6 || password.length > 128) return jsonErr(400, '密码至少需要 6 位')

  const pwHash = await hashPassword(password)
  await env.DB.prepare('INSERT INTO users(username, password_hash) VALUES(?, ?)').bind(username, pwHash).run()
  const token = await signJwt({ sub: username, role: 'admin', exp: Math.floor(Date.now() / 1000) + SESSION_TTL_SEC }, secret)
  return jsonOK({ username }, 200, {
    'Set-Cookie': buildCookie(ADMIN_COOKIE_NAME, token, SESSION_TTL_SEC, req),
  })
}

export async function handleLogin(req: Request, env: Env): Promise<Response> {
  if (req.method !== 'POST') return jsonErr(405, 'method not allowed')
  const secret = requireJwtSecret(env)
  const body = await readJsonBody<{ username?: string; password?: string }>(req)
  const username = (body.username || '').trim()
  const password = body.password || ''
  if (!username || !password) return jsonErr(400, '请填写用户名和密码')

  const user = await env.DB.prepare('SELECT username, password_hash FROM users WHERE username=?').bind(username).first<{
    username: string
    password_hash: string
  }>()
  if (!user || !(await verifyPassword(password, user.password_hash))) {
    return jsonErr(401, '用户名或密码错误')
  }
  const token = await signJwt({ sub: user.username, role: 'admin', exp: Math.floor(Date.now() / 1000) + SESSION_TTL_SEC }, secret)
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
  const body = await readJsonBody<{ current_password?: string; new_password?: string; username?: string }>(req)
  const user = await env.DB.prepare('SELECT id, username, password_hash FROM users WHERE username=?')
    .bind(claims.sub)
    .first<{ id: number; username: string; password_hash: string }>()
  if (!user) return jsonErr(404, '管理员账号不存在')
  if (!(await verifyPassword(body.current_password || '', user.password_hash))) {
    return jsonErr(401, '当前密码不正确')
  }
  const nextUser = (body.username || '').trim() || user.username
  const nextHash = body.new_password ? await hashPassword(body.new_password) : user.password_hash
  if (body.new_password && body.new_password.length < 6) {
    return jsonErr(400, '新密码至少 6 位')
  }
  await env.DB.prepare('UPDATE users SET username=?, password_hash=? WHERE id=?').bind(nextUser, nextHash, user.id).run()
  const secret = requireJwtSecret(env)
  const token = await signJwt({ sub: nextUser, role: 'admin', exp: Math.floor(Date.now() / 1000) + SESSION_TTL_SEC }, secret)
  return jsonOK({ username: nextUser }, 200, {
    'Set-Cookie': buildCookie(ADMIN_COOKIE_NAME, token, SESSION_TTL_SEC, req),
  })
}
