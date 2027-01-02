import { createServer } from 'node:http'
import { once } from 'node:events'
import { expect, test } from '@playwright/test'

const upstream = createServer((req, res) => {
  if (req.url === '/auth/activity' && req.method === 'POST') {
    res.writeHead(204)
    res.end()
    return
  }
  if (req.url === '/auth/login' && req.method === 'GET') {
    res.writeHead(200, { 'Content-Type': 'application/json' })
    res.end(JSON.stringify({ csrfToken: 'csrf' }))
    return
  }
  if (req.url === '/api/conversations/test/events') {
    res.writeHead(200, { 'Content-Type': 'text/event-stream' })
    // Deliberately keep the stream open to detect response buffering.
    res.write('data: connected\n\n')
    return
  }
  res.writeHead(404, { 'Content-Type': 'application/json' })
  res.end(JSON.stringify({ path: req.url, host: req.headers.host }))
})

test.beforeAll(async () => {
  upstream.listen(19090, '127.0.0.1')
  await once(upstream, 'listening')
})

test.afterAll(async () => {
  upstream.close()
  upstream.closeAllConnections()
  await once(upstream, 'close')
})

test('sign-in loads on desktop and mobile, including deep-link reloads', async ({ page }) => {
  const errors: string[] = []
  page.on('pageerror', (error) => errors.push(error.message))
  page.on('response', (response) => {
    if (!response.ok() && response.status() !== 304) errors.push(response.url())
  })
  await page.goto('/')
  const heading = page.getByRole('heading', { name: 'Sign in to Chatz' })
  await expect(heading).toBeVisible()
  await expect(page.getByRole('button', { name: 'Sign in' })).toBeEnabled()
  await page.getByText('How do I get access?').click()
  await expect(page.getByText(/Ask the person/)).toBeVisible()

  await page.setViewportSize({ width: 360, height: 760 })
  await page.goto('/chat/cnv_7Ks9mPqR2xvN3bXY?signedIn=true')
  await expect(heading).toBeVisible()
  await page.reload()
  await expect(heading).toBeVisible()
  await expect(page.getByRole('navigation')).toHaveCount(0)
  expect(await page.evaluate(() => document.body.scrollWidth)).toBe(360)
  expect(errors).toEqual([])
})

test('bare and nested API and auth routes preserve backend errors and Host', async ({ request, baseURL }) => {
  for (const path of ['/api', '/auth', '/api?key=1', '/api/missing', '/auth/callback?code=test']) {
    const response = await request.get(path, { headers: { Accept: 'text/html' } })
    expect(response.status()).toBe(404)
    expect(await response.json()).toEqual({ path, host: new URL(baseURL!).host })
  }
})

test('events reach the browser before the upstream closes', async ({ page }) => {
  await page.goto('/')
  const firstEvent = await page.evaluate(async () => {
    const response = await fetch('/api/conversations/test/events', { signal: AbortSignal.timeout(5000) })
    const reader = response.body!.getReader()
    const { value } = await reader.read()
    await reader.cancel()
    return new TextDecoder().decode(value)
  })
  expect(firstEvent).toBe('data: connected\n\n')
})

test('an invitation is scrubbed before modules load and submitted only on click', async ({ page }) => {
  const proof = 'one-time-invitation'
  const posted: string[] = []
  page.on('request', (request) => {
    expect(request.url()).not.toContain(proof)
    if (request.method() === 'POST') posted.push(request.url())
  })
  const provider = 'https://identity.example/authorize?state=opaque'
  await page.route(provider, (route) => route.fulfill({ body: 'Test identity provider' }))
  await page.route('**/auth/login', (route) => route.request().method() === 'POST'
    ? route.fulfill({ json: { authorizationUrl: provider } })
    : route.continue())

  let release!: () => void
  const modules = new Promise<void>((resolve) => { release = resolve })
  await page.route('**/*', async (route) => {
    if (route.request().resourceType() === 'script') await modules
    await route.fallback()
  })
  await page.goto('/?returnTo=%2Farchive#invite=' + proof, { waitUntil: 'commit' })
  await expect(page).toHaveURL('/?returnTo=%2Farchive')
  release()
  const signIn = page.getByRole('button', { name: 'Sign in', exact: true })
  await expect(signIn).toBeEnabled()
  expect(posted).toEqual([])
  expect(await page.evaluate(() => JSON.stringify([
    history.state, sessionStorage, localStorage, document.cookie, document.body.innerHTML,
    'chatzInvite' in window && window.chatzInvite,
  ]))).not.toContain(proof)

  const request = page.waitForRequest((req) => req.method() === 'POST' && req.url().endsWith('/auth/login'))
  await signIn.click()
  const login = await request
  expect(login.headers()['x-csrf-token']).toBe('csrf')
  expect(login.headers()['content-type']).toBe('application/json')
  expect(login.postDataJSON()).toEqual({ invite: proof, returnTo: '/archive' })
  await expect(page).toHaveURL(provider)
  expect(posted).toHaveLength(1)
})

test('callback denial and failed login show safe errors and never follow a supplied URL', async ({ page }) => {
  let status = 403
  await page.route('**/auth/login', (route) => route.request().method() === 'POST'
    ? route.fulfill({ status, body: 'private error' })
    : route.continue())
  await page.goto('/?error=login&returnTo=https://evil.example&invite=fake')
  await expect(page.getByRole('alert')).toContainText('couldn’t sign you in')
  await expect(page.getByRole('alert')).toContainText('reopen your invitation link')
  const signIn = page.getByRole('button', { name: 'Sign in' })
  const request = page.waitForRequest((req) => req.method() === 'POST')
  await signIn.click()
  expect((await request).postDataJSON()).toEqual({ returnTo: '/chat' })
  await expect(signIn).toBeEnabled()
  await expect(page.getByRole('alert')).toContainText('couldn’t sign you in')
  status = 503
  await signIn.click()
  await expect(page.getByRole('alert')).toContainText('unavailable')
  await expect(page.locator('body')).not.toContainText('private error')
  await expect(page.getByRole('navigation')).toHaveCount(0)
})

test('an unavailable session check can be retried without trusting page flags', async ({ page }) => {
  await page.route('**/auth/login', (route) => route.fulfill({ status: 503 }))
  await page.goto('/chat?signedIn=true')
  await expect(page.getByRole('alert')).toContainText('unavailable')
  await expect(page.getByRole('navigation')).toHaveCount(0)
  await page.unroute('**/auth/login')
  await page.getByRole('button', { name: 'Try again' }).click()
  await expect(page.getByRole('button', { name: 'Sign in' })).toBeEnabled()
})

for (const status of [204, 401]) {
  test(`logout sends CSRF and clears the workspace on ${status}`, async ({ page }) => {
    let signedIn = true
    await page.route('**/auth/login', (route) => route.fulfill({
      json: { csrfToken: 'authenticated', userId: signedIn ? 'usr_K9mZ3pQ7bR5xV2nL' : undefined },
    }))
    await page.route('**/auth/logout', (route) => {
      signedIn = false
      return route.fulfill({ status })
    })
    await page.goto('/chat/cnv_7Ks9mPqR2xvN3bXY')
    await expect(page.getByRole('heading', { name: 'Conversation' })).toBeVisible()
    const request = page.waitForRequest('**/auth/logout')
    await page.getByRole('button', { name: 'Sign out' }).click()
    const logout = await request
    expect(logout.method()).toBe('POST')
    expect(logout.headers()['x-csrf-token']).toBe('authenticated')
    await expect(page).toHaveURL('/')
    await expect(page.getByRole('button', { name: 'Sign in' })).toBeEnabled()
    await expect(page.getByRole('navigation')).toHaveCount(0)
  })
}

test('a failed logout never claims the session ended', async ({ page }) => {
  await page.route('**/auth/login', (route) => route.fulfill({
    json: { csrfToken: 'authenticated', userId: 'usr_K9mZ3pQ7bR5xV2nL' },
  }))
  await page.route('**/auth/logout', (route) => route.fulfill({ status: 503, body: 'private error' }))
  await page.goto('/archive')
  const signOut = page.getByRole('button', { name: 'Sign out' })
  await signOut.click()
  await expect(page.getByRole('alert')).toContainText('couldn’t sign you out')
  await expect(page.locator('body')).not.toContainText('private error')
  await expect(signOut).toBeEnabled()
})

test('an invitation pasted on the open page survives a CSRF refresh until another click', async ({ page }) => {
  const provider = 'https://identity.example/authorize'
  const submissions: string[] = []
  await page.route(provider, (route) => route.fulfill({ body: 'Test identity provider' }))
  await page.route('**/auth/login', (route) => {
    const req = route.request()
    if (req.method() === 'GET') {
      return route.fulfill({ json: { csrfToken: submissions.length === 0 ? 'stale' : 'fresh' } })
    }
    expect(req.postDataJSON()).toEqual({ invite: 'private-proof', returnTo: '/chat' })
    submissions.push(req.headers()['x-csrf-token']!)
    if (submissions.length === 1) return route.fulfill({ status: 403, json: { error: 'invalid_csrf' } })
    return route.fulfill({ json: { authorizationUrl: provider } })
  })

  await page.goto('/')
  const signIn = page.getByRole('button', { name: 'Sign in' })
  await expect(signIn).toBeEnabled()
  await page.evaluate(() => { location.hash = 'invite=private-proof' })
  await expect(page).toHaveURL('/')
  await page.goBack()
  await expect(page).toHaveURL('/')
  await page.goForward()
  await expect(page).toHaveURL('/')
  expect(await page.evaluate(() => JSON.stringify(history.state))).not.toContain('private-proof')
  await signIn.click()
  await expect(page.getByRole('alert')).toContainText('expired')
  await expect(signIn).toBeEnabled()
  expect(submissions).toEqual(['stale'])
  await signIn.click()
  await expect(page).toHaveURL(provider)
  expect(submissions).toEqual(['stale', 'fresh'])
})

for (const change of ['expired', 'switched']) {
  test(`the workspace locks during a tab recheck after the session ${change}`, async ({ page }) => {
    let changed = false
    let release!: () => void
    const wait = new Promise<void>((resolve) => { release = resolve })
    await page.route('**/auth/login', async (route) => {
      if (!changed) return route.fulfill({ json: { csrfToken: 'a', userId: 'usr_K9mZ3pQ7bR5xV2nL' } })
      await wait
      const userId = change === 'switched' ? 'usr_k9mZ3pQ7bR5xV2nL' : undefined
      await route.fulfill({ json: { csrfToken: 'b', userId } })
    })
    await page.goto('/chat/cnv_7Ks9mPqR2xvN3bXY')
    await expect(page.getByRole('heading', { name: 'Conversation' })).toBeVisible()
    changed = true
    await page.evaluate(() => document.dispatchEvent(new Event('visibilitychange')))
    await expect(page.getByText('Checking your session…')).toBeVisible()
    await expect(page.getByRole('navigation')).toHaveCount(0)
    await expect(page.getByRole('heading', { name: 'Conversation' })).toHaveCount(0)
    release()
    if (change === 'expired') {
      await expect(page).toHaveURL('/')
      await expect(page.getByRole('button', { name: 'Sign in' })).toBeEnabled()
    } else {
      await expect(page).toHaveURL('/chat')
      // A different owner lands in a fresh composer without the original transcript.
      await expect(page.getByRole('heading', { name: 'New chat' })).toBeVisible()
    }
  })
}

test('a visible focus check keeps the first sign-out click and the same workspace', async ({ page }) => {
  let checking = false
  let signedIn = true
  let release!: () => void
  const wait = new Promise<void>((resolve) => { release = resolve })
  await page.route('**/auth/login', async (route) => {
    if (signedIn && checking) await wait
    await route.fulfill({ json: { csrfToken: 'csrf', userId: signedIn ? 'usr_K9mZ3pQ7bR5xV2nL' : undefined } })
  })
  await page.route('**/auth/logout', (route) => {
    signedIn = false
    return route.fulfill({ status: 204 })
  })
  const initial = page.waitForResponse('**/auth/activity')
  await page.goto('/archive')
  await initial
  const signOut = page.getByRole('button', { name: 'Sign out' })
  await expect(signOut).toBeEnabled()
  const original = await signOut.elementHandle()

  // Reproduce a refocus between pointer down and pointer up. A normal
  // locator.click() would retry if React detached the original button.
  await signOut.hover()
  await page.mouse.down()
  checking = true
  const check = page.waitForRequest('**/auth/login')
  await page.evaluate(() => window.dispatchEvent(new Event('focus')))
  await check
  try {
    await expect(signOut).toBeEnabled()
    expect(await original.evaluate((button) => button.isConnected)).toBe(true)
    const logout = page.waitForResponse('**/auth/logout')
    await page.mouse.up()
    await logout
  } finally {
    release()
  }
  await expect(page.getByRole('button', { name: 'Sign in' })).toBeEnabled()
  await expect(page.getByRole('navigation')).toHaveCount(0)
})

test('navigation reports activity, focus stays passive and an expired session closes the workspace', async ({ page }) => {
  let expired = false
  const activity: string[] = []
  await page.route('**/auth/login', (route) => route.fulfill({
    json: { csrfToken: 'authenticated', userId: expired ? undefined : 'usr_K9mZ3pQ7bR5xV2nL' },
  }))
  await page.route('**/auth/activity', (route) => {
    const req = route.request()
    expect(req.method()).toBe('POST')
    activity.push(req.headers()['x-csrf-token']!)
    return route.fulfill({ status: expired ? 401 : 204 })
  })
  await page.goto('/chat')
  await expect.poll(() => activity.length).toBe(1)
  const nav = await page.getByRole('navigation').elementHandle()
  const check = page.waitForResponse('**/auth/login')
  await page.evaluate(() => window.dispatchEvent(new Event('focus')))
  await check
  await page.getByRole('link', { name: 'Archive' }).click()
  await expect.poll(() => activity.length).toBe(2)
  expect(activity).toEqual(['authenticated', 'authenticated'])
  expect(await nav.evaluate((element) => element.isConnected)).toBe(true)

  expired = true
  await page.getByRole('link', { name: 'Plugins' }).click()
  await expect(page.getByRole('button', { name: 'Sign in' })).toBeEnabled()
  await expect(page).toHaveURL('/')
  await expect(page.getByRole('navigation')).toHaveCount(0)
})

test('a denied invitation is dropped only for the next explicit sign-in', async ({ page }) => {
  const bodies: unknown[] = []
  const provider = 'https://identity.example/authorize'
  await page.route(provider, (route) => route.fulfill({ body: 'Test identity provider' }))
  await page.route('**/auth/login', (route) => {
    if (route.request().method() === 'GET') return route.continue()
    bodies.push(route.request().postDataJSON())
    if (bodies.length === 1) return route.fulfill({ status: 403, json: { error: 'login_denied' } })
    return route.fulfill({ json: { authorizationUrl: provider } })
  })
  await page.goto('/?returnTo=%2Farchive#invite=used-invite')
  const button = page.getByRole('button', { name: 'Sign in' })
  await button.click()
  await expect(page.getByRole('alert')).toContainText('select Sign in again')
  expect(bodies).toEqual([{ invite: 'used-invite', returnTo: '/archive' }])
  await button.click()
  await expect(page).toHaveURL(provider)
  expect(bodies[1]).toEqual({ returnTo: '/archive' })
})
