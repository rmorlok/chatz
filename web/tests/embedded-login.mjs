// TestEmbeddedLogin supplies a new test issuer, account database and invitation.
import { readFileSync } from 'node:fs'
import { chromium, expect, webkit } from '@playwright/test'

const [origin, engine] = process.argv.slice(2)
const invite = readFileSync(0, 'utf8')
const browserType = { chromium, webkit }[engine]
const browser = await browserType.launch(engine === 'chromium' ? { channel: process.env.PLAYWRIGHT_CHANNEL } : {})
try {
  const page = await browser.newPage()
  page.setDefaultTimeout(10000)
  const signIn = page.getByRole('button', { name: 'Sign in', exact: true })
  const signOut = page.getByRole('button', { name: 'Sign out', exact: true })

  // Exercise the API's actual Origin and CSRF checks. In particular, the UI
  // also signs out on 401, which would not prove that logout succeeded.
  async function submit(button, path, status) {
    const response = page.waitForResponse((res) =>
      res.url() === origin + path && res.request().method() === 'POST')
    await button.click()
    expect((await response).status()).toBe(status)
  }

  // A valid provider login alone cannot create an account.
  await page.goto(origin)
  await submit(signIn, '/auth/login', 200)
  await expect(page.getByRole('alert')).toContainText('couldn’t sign you in')
  await expect(page.getByRole('navigation')).toHaveCount(0)

  await page.goto(origin + '/#invite=' + invite)
  await expect(signIn).toBeEnabled()
  expect(new URL(page.url()).hash).toBe('')
  await submit(signIn, '/auth/login', 200)
  await expect(page).toHaveURL(origin + '/chat')
  await expect(page.getByRole('navigation')).toBeVisible()
  await submit(page.getByRole('link', { name: 'Archive' }), '/auth/activity', 204)
  await expect(page).toHaveURL(origin + '/archive')
  await submit(signOut, '/auth/logout', 204)
  await expect(signIn).toBeEnabled()

  // A protected deep link requires a new login, then returns to the link.
  await page.goto(origin + '/archive')
  await submit(signIn, '/auth/login', 200)
  await expect(page).toHaveURL(origin + '/archive')
  await expect(page.getByRole('heading', { name: 'Archive' })).toBeVisible()
  await submit(signOut, '/auth/logout', 204)
  await expect(signIn).toBeEnabled()

  // A spent link is refused. An explicit second click signs the returning
  // user in by identity, with no invitation and no manual reload.
  await page.goto(origin + '/#invite=' + invite)
  await submit(signIn, '/auth/login', 403)
  await expect(page.getByRole('alert')).toContainText('select Sign in again')
  await submit(signIn, '/auth/login', 200)
  await expect(page.getByRole('navigation')).toBeVisible()
} finally {
  await browser.close()
}
