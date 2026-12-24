import { createServer } from 'node:http'
import { once } from 'node:events'
import { expect, test } from '@playwright/test'

const upstream = createServer((req, res) => {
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
  await expect(page.getByRole('button', { name: 'Sign in' })).toBeDisabled()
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
