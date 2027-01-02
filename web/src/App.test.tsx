import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { StrictMode } from 'react'
import { MemoryRouter } from 'react-router'
import { afterEach, expect, test, vi } from 'vitest'
import { App } from './App'
import { authorizationURL, returnPath } from './auth'

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

/** Serve a session independently of the empty sidebar and unavailable deep link. */
function show(path: string, session: unknown) {
  const fetch = vi.fn(async (url: string) => {
    if (url === '/auth/activity') return new Response(null, { status: 204 })
    if (url.startsWith('/api/conversations?')) return Response.json({ conversations: [], nextCursor: null })
    if (url.startsWith('/api/')) return Response.json({ error: 'conversation_not_found' }, { status: 404 })
    return Response.json(session)
  })
  vi.stubGlobal('fetch', fetch)
  render(
    <MemoryRouter initialEntries={[path]}>
      <App />
    </MemoryRouter>,
  )
  return fetch
}

const conversation = '/chat/cnv_7Ks9mPqR2xvN3bXY'
const signedOut = { csrfToken: 'csrf' }
const signedIn = { csrfToken: 'csrf', userId: 'usr_K9mZ3pQ7bR5xV2nL' }

test('Strict Mode requests only one anonymous login cookie on mount', async () => {
  const fetch = vi.fn(async () => Response.json(signedOut))
  vi.stubGlobal('fetch', fetch)
  render(<StrictMode><MemoryRouter><App /></MemoryRouter></StrictMode>)
  await waitFor(() => expect(screen.getByRole('button', { name: 'Sign in' }).hasAttribute('disabled')).toBe(false))
  expect(fetch).toHaveBeenCalledTimes(1)
})

test.each(['/', '/chat', conversation, '/archive', '/plugins', '/chat?signedIn=true&userId=fake'])(
  'signed-out visits to %s reveal only the sign-in screen',
  async (path) => {
    const fetch = show(path, signedOut)
    expect(screen.queryByRole('navigation')).toBeNull()
    await waitFor(() => expect(screen.getByRole('button', { name: 'Sign in' }).hasAttribute('disabled')).toBe(false))
    expect(fetch).toHaveBeenCalledWith('/auth/login', expect.objectContaining({ cache: 'no-store' }))
    expect(screen.getByRole('heading').textContent).toBe('Sign in to Chatz')
    expect(screen.queryByRole('navigation')).toBeNull()
    expect(document.body.textContent).not.toContain('cnv_')
  },
)

test('only a server-confirmed session enables the private navigation', async () => {
  // The private navigation appears only after the server confirms the session.
  show(conversation, signedIn)
  expect(screen.queryByRole('navigation')).toBeNull()
  await screen.findByRole('navigation')
  expect(screen.getByRole('link', { name: 'New chat' }).getAttribute('href')).toBe('/chat')

  // Switching panels keeps the signed-in navigation and selected route in sync.
  for (const name of ['Archive', 'Plugins', 'Chats']) {
    const link = screen.getByRole('link', { name })
    fireEvent.click(link)
    expect(link.getAttribute('aria-current')).toBe('page')
    if (name !== 'Chats') expect(screen.getByRole('heading').textContent).toBe(name)
  }
})

test.each([{ userId: signedIn.userId }, { csrfToken: 'x', userId: true }, null])(
  'malformed session data fails closed',
  async (session) => {
    show('/archive', session)
    await screen.findByRole('alert')
    expect(screen.queryByRole('navigation')).toBeNull()
  },
)

test('an unknown URL offers a route back to the sign-in screen', async () => {
  show('/missing', signedOut)
  fireEvent.click(screen.getByRole('link', { name: 'Back to Chatz' }))
  await waitFor(() => expect(screen.getByRole('button', { name: 'Sign in' }).hasAttribute('disabled')).toBe(false))
})

test.each(['/', '/chat', '/archive', '/plugins', conversation])('allows the exact return path %s', (path) => {
  expect(returnPath('/', '?returnTo=' + encodeURIComponent(path))).toBe(path)
  if (path !== '/') expect(returnPath(path, '?returnTo=/plugins')).toBe(path)
})

test.each([
  'https://other.example', '//other.example', '/auth/login', '/chat/../plugins',
  '/plugins?returnTo=https://other.example', '/archive#invite=secret', '/chat/cnv_short',
  '/chat/usr_7Ks9mPqR2xvN3bXY', '/chat/%2F%2Fexample', '/CHAT', '/chat/',
])('rejects the unsafe return path %s', (path) => {
  expect(returnPath('/', '?returnTo=' + encodeURIComponent(path))).toBe('/chat')
  expect(returnPath(path, '')).toBe('/chat')
})

test('provider navigation rejects unsafe server responses', () => {
  expect(authorizationURL('https://accounts.example/authorize?state=123')).toBe('https://accounts.example/authorize?state=123')
  for (const target of [undefined, '//evil.test', 'javascript:alert(1)', 'http://example.org', 'https://a:b@example.org', 'https://example.org/#secret']) {
    expect(() => authorizationURL(target)).toThrow()
  }
})
