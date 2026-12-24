// TestEmbeddedLogin supplies a new test issuer, account database and invitation.
import { readFileSync } from 'node:fs'
import { chromium, expect } from '@playwright/test'

const origin = process.argv[2]
const invite = readFileSync(0, 'utf8')
const browser = await chromium.launch({
  channel: process.env.PLAYWRIGHT_CHANNEL,
  args: ['--host-resolver-rules=MAP chatz.local.test 127.0.0.1', '--no-proxy-server'],
})
try {
  const page = await browser.newPage()
  page.setDefaultTimeout(10000)
  const signIn = page.getByRole('button', { name: 'Sign in', exact: true })
  const signOut = page.getByRole('button', { name: 'Sign out', exact: true })

  // A valid provider login alone cannot create an account.
  await page.goto(origin)
  await signIn.click()
  await expect(page.getByRole('alert')).toContainText('couldn’t sign you in')
  await expect(page.getByRole('navigation')).toHaveCount(0)

  await page.goto(origin + '/#invite=' + invite)
  await expect(signIn).toBeEnabled()
  expect(new URL(page.url()).hash).toBe('')
  await signIn.click()
  await expect(page).toHaveURL(origin + '/chat')
  await expect(page.getByRole('navigation')).toBeVisible()
  await signOut.click()
  await expect(signIn).toBeEnabled()

  // A protected deep link requires a new login, then returns to the link.
  await page.goto(origin + '/archive')
  await signIn.click()
  await expect(page).toHaveURL(origin + '/archive')
  await expect(page.getByRole('heading', { name: 'Archive' })).toBeVisible()
} finally {
  await browser.close()
}
