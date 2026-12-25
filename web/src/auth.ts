// index.html removes the fragment before any modules execute. Move the proof
// into this module's memory, never into React state, history or browser storage.
declare global {
  interface Window { chatzInvite?: string }
}

let invite: string | undefined
function takeInvitation() {
  if (window.chatzInvite === undefined) return
  invite = window.chatzInvite || undefined
  delete window.chatzInvite
}
takeInvitation()
window.addEventListener('popstate', takeInvitation)
window.addEventListener('hashchange', takeInvitation)
window.addEventListener('pagehide', () => { invite = undefined })

export function returnPath(pathname: string, search: string): string {
  const query = new URLSearchParams(search)
  const target = pathname === '/' ? query.get('returnTo') : pathname
  if (target && (/^\/(chat|archive|plugins)?$/.test(target) || /^\/chat\/cnv_[A-Za-z0-9]{16}$/.test(target))) {
    return target
  }
  return '/chat'
}

const request = {
  mode: 'same-origin',
  credentials: 'same-origin',
  cache: 'no-store',
  redirect: 'error',
} as const

// WebKit sends Origin: null for same-origin POSTs under the page's
// no-referrer policy. Keep the exception same-origin and omit the page path.
const mutation = {
  ...request,
  method: 'POST',
  referrerPolicy: 'strict-origin',
} as const

export type Session = { csrfToken: string; userId?: string }

export async function readSession(signal: AbortSignal): Promise<Session> {
  const res = await fetch('/auth/login', {
    ...request,
    signal: AbortSignal.any([signal, AbortSignal.timeout(10000)]),
  })
  if (res.status !== 200) throw new Error('Sign-in unavailable')
  const session = await res.json()
  if (typeof session?.csrfToken !== 'string' || !session.csrfToken ||
    (session.userId !== undefined && (typeof session.userId !== 'string' || !session.userId))) {
    throw new Error('Invalid sign-in response')
  }
  if (session.userId) invite = undefined
  return session
}

export async function recordNavigation(csrfToken: string, signal: AbortSignal) {
  const res = await fetch('/auth/activity', {
    ...mutation,
    headers: { 'X-CSRF-Token': csrfToken },
    signal: AbortSignal.any([signal, AbortSignal.timeout(10000)]),
  })
  // A stale tab may now have a different account or no session at all.
  if (res.status === 401 || res.status === 403) return false
  if (res.status !== 204) throw new Error('Session check unavailable')
  return true
}

function local(host: string) {
  return host === 'localhost' || host === '127.0.0.1' || host === '[::1]' || host.endsWith('.local.test')
}

// Only the server chooses the provider. Never navigate to a URL from the query string.
export function authorizationURL(value: unknown): string {
  if (typeof value !== 'string') throw new Error('Missing authorization URL')
  const target = new URL(value)
  const localHTTP = target.protocol === 'http:' && local(target.hostname)
    && location.protocol === 'http:' && local(location.hostname)
  if (target.username || target.password || target.hash || (target.protocol !== 'https:' && !localHTTP)) {
    throw new Error('Invalid authorization URL')
  }
  return target.href
}

export async function signIn(csrfToken: string, returnTo: string) {
  const submitted = invite
  const res = await fetch('/auth/login', {
    ...mutation,
    headers: { 'Content-Type': 'application/json', 'X-CSRF-Token': csrfToken },
    body: JSON.stringify({ invite: submitted, returnTo }),
    signal: AbortSignal.timeout(15000),
  })
  if (res.status === 403) {
    const problem = await res.json().catch(() => null)
    if (problem?.error === 'invalid_csrf') return 'expired'
    if (problem?.error === 'login_denied' && submitted && invite === submitted) {
      invite = undefined
      return 'invalid-invitation'
    }
  }
  if (res.status >= 400 && res.status < 500) return 'denied'
  if (res.status !== 200) throw new Error('Sign-in unavailable')
  const url = authorizationURL((await res.json()).authorizationUrl)
  invite = undefined
  location.assign(url)
}

export async function signOut(csrfToken: string) {
  const res = await fetch('/auth/logout', {
    ...mutation,
    headers: { 'X-CSRF-Token': csrfToken },
    signal: AbortSignal.timeout(15000),
  })
  if (res.status !== 204 && res.status !== 401) throw new Error('Sign-out unavailable')
  location.replace('/')
}
