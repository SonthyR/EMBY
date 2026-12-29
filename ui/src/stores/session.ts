import { reactive } from 'vue'
import { ApiError, authApi, meApi, setUnauthorizedHandler } from '@/api'

type Phase = 'checking' | 'setup' | 'login' | 'ready' | 'error'
type Role = 'admin' | 'share'

export const session = reactive({
  phase: 'checking' as Phase,
  role: 'admin' as Role,
  mode: 'single_admin' as string,
  username: '',
  ephemeralSecret: false,
  appVersion: 'v1.13.8',
})

export async function checkSession() {
  session.phase = 'checking'
  try {
    const status = await authApi.check()
    session.ephemeralSecret = !!status.jwt_secret_ephemeral
    if (status.mode) session.mode = status.mode
    if (status.app_version) session.appVersion = status.app_version
    if (status.needs_setup) {
      session.phase = 'setup'
      return
    }
    if (status.authenticated) {
      session.role = 'admin'
      session.username = status.username || ''
      session.phase = 'ready'
      return
    }
    try {
      const me = await meApi.get()
      session.role = 'share'
      session.username = me.username
      session.phase = 'ready'
    } catch {
      session.phase = 'login'
    }
  } catch {
    session.phase = 'error'
  }
}

export interface LoginResult {
  mfaRequired: boolean
  mfaToken?: string
  username?: string
}

/** One login form for both roles: share accounts first, then the administrator. */
export async function login(username: string, password: string): Promise<LoginResult> {
  try {
    const result = await meApi.login(username, password)
    session.role = 'share'
    session.username = result.username || username
    session.phase = 'ready'
    return { mfaRequired: false, username: session.username }
  } catch (error) {
    if (!(error instanceof ApiError) || error.status !== 404) throw error
  }
  const result = await authApi.login(username, password)
  if (result.mfa_required && result.mfa_token) {
    return { mfaRequired: true, mfaToken: result.mfa_token, username: result.username || username }
  }
  session.role = 'admin'
  session.username = result.username || username
  session.phase = 'ready'
  return { mfaRequired: false, username: session.username }
}

export async function complete2FALogin(mfaToken: string, payload: { code?: string; recovery_code?: string }) {
  const result = await authApi.login2FA(mfaToken, payload)
  session.role = 'admin'
  session.username = result.username || ''
  session.phase = 'ready'
  return result
}

export async function setup(username: string, password: string, token: string) {
  await authApi.setup(username, password, token)
  await checkSession()
  if (session.phase !== 'ready') session.phase = 'login'
}

export async function logout() {
  try {
    if (session.role === 'share') await meApi.logout()
    else await authApi.logout()
  } finally {
    session.username = ''
    session.phase = 'login'
  }
}

setUnauthorizedHandler(() => {
  if (session.phase === 'ready') {
    session.username = ''
    session.phase = 'login'
  }
})
