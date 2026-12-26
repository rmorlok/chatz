// Run from the disposable project created by scripts/test-access.sh.
import { execFileSync } from 'node:child_process'
import { readFileSync } from 'node:fs'
import { parseEnv } from 'node:util'
import { chromium, expect } from '@playwright/test'

// This exercise issues a real revocation. Run it only on a disposable stack.
if (!/^chatz-access-[a-f0-9]{12}$/.test(process.env.COMPOSE_PROJECT_NAME)) {
  throw new Error('Run ./scripts/test-access.sh to create an isolated project.')
}

const origin = 'http://chatz.local.test:5173'
const issuer = 'http://oauth.local.test:8088'
const chats = '/api/conversations'
const { FIXTURE_PASSWORD } = parseEnv(readFileSync('.local/identity/users.env', 'utf8'))
function invitation(user) {
  const link = readFileSync(`.local/${user}.invite`, 'utf8').trim().split('\n').at(-1)
  expect(link.startsWith(origin + '/#invite=')).toBe(true)
  return link
}

let step = 'launch Chromium'
const browser = await chromium.launch({
  channel: process.env.PLAYWRIGHT_CHANNEL,
  headless: process.env.HEADED !== '1',
  args: ['--host-resolver-rules=MAP *.local.test 127.0.0.1', '--no-proxy-server'],
})
try {
  // Use one tab and cookie jar throughout, including the account switch.
  const page = await browser.newPage()
  page.setDefaultTimeout(15000)
  const signIn = page.getByRole('button', { name: 'Sign in', exact: true })
  const workspace = page.getByRole('navigation', { name: 'Workspace' })

  async function submit(button, path, status) {
    const [response] = await Promise.all([
      page.waitForResponse(r => r.url() === origin + path && r.request().method() === 'POST'),
      button.click(),
    ])
    expect(response.status()).toBe(status)
    return response
  }

  async function api(method, path, status, body) {
    const result = await page.evaluate(async ({ method, path, body }) => {
      const headers = {}
      if (body) {
        const session = await (await fetch('/auth/login')).json()
        headers['X-CSRF-Token'] = session.csrfToken
        headers['Content-Type'] = 'application/json'
        if (path === '/api/conversations') headers['Idempotency-Key'] = 'first-chat'
      }
      const response = await fetch(path, {
        method, headers, body: JSON.stringify(body), redirect: 'error', referrerPolicy: 'strict-origin',
      })
      return { status: response.status, data: await response.json() }
    }, { method, path, body })
    expect(result.status).toBe(status)
    return result.data
  }

  async function login(user, invited, allowed) {
    step = 'start ' + user + (invited ? ' invited login' : ' login without an invitation')
    // Chatz sign-out leaves the provider's own session intact. Force its
    // account chooser without deleting or replacing any Chatz cookies.
    await page.context().clearCookies({ domain: 'oauth.local.test' })
    const target = invited ? invitation(user) : origin
    await page.goto(target)
    await expect(signIn).toBeEnabled()
    await expect(page).toHaveURL(origin + '/')
    const response = await submit(signIn, '/auth/login', 200)
    // The unverified test must present its valid invitation. Losing the
    // fragment would otherwise exercise the uninvited case twice.
    const proof = new URLSearchParams(new URL(target).hash.slice(1)).get('invite')
    expect((response.request().postDataJSON().invite ?? null) === proof).toBe(true)

    step = 'provider login and consent for ' + user
    await page.waitForURL(issuer + '/web/login?**')
    await page.getByLabel('Email address').fill(user + '@example.test')
    await page.getByLabel('Password').fill(FIXTURE_PASSWORD)
    await signIn.click()
    const [callback] = await Promise.all([
      page.waitForResponse(r => r.url().startsWith(origin + '/auth/callback?')),
      page.getByRole('button', { name: 'Allow access' }).click(),
    ])
    step = 'verify Chatz callback for ' + user
    expect(new URL(callback.url()).searchParams.has('code')).toBe(true)
    expect(callback.status()).toBe(303)
    if (!allowed) {
      await expect(page.getByRole('alert')).toContainText('couldn’t sign you in')
      await api('GET', chats, 401)
      return
    }
    await expect(workspace).toBeVisible()
    const { userId } = await api('GET', '/auth/login', 200)
    expect(userId).toMatch(/^usr_[a-zA-Z0-9]{16}$/)
    return userId
  }

  async function logout() {
    step = 'sign out and verify access is closed'
    await submit(page.getByRole('button', { name: 'Sign out' }), '/auth/logout', 204)
    await expect(signIn).toBeEnabled()
    await api('GET', chats, 401)
  }

  await login('uninvited', false, false)
  await login('unverified', true, false)
  console.log('Chatz rejected uninvited and unverified identities after consent.')

  const alice = await login('alice', true, true)
  step = 'create a private conversation'
  const title = 'Alice’s private conversation'
  const { conversationId, branchId } = await api('POST', chats, 201, { title })
  const path = chats + '/' + conversationId
  const original = await api('GET', path, 200)
  expect(original.conversation.title).toBe(title)
  expect(original.branchId).toBe(branchId)

  step = 'repeat bootstrap and resume the same chat after reload'
  execFileSync('./scripts/bootstrap.sh', ['--access'], { stdio: 'ignore' })
  await page.reload()
  await expect(workspace).toBeVisible()
  expect(await api('GET', path, 200)).toEqual(original)
  console.log('The signed-in session and conversation survived a second bootstrap.')
  await logout()

  step = 'reject the spent invitation'
  await page.goto(invitation('alice'))
  await expect(page).toHaveURL(origin + '/')
  const rejection = await submit(signIn, '/auth/login', 403)
  expect(await rejection.json()).toEqual({ error: 'login_denied' })
  step = 'show the spent invitation error without granting access'
  await expect(page.getByRole('alert')).toContainText('invitation is no longer valid')
  await api('GET', chats, 401)

  const bob = await login('bob', true, true)
  step = 'check cross-account conversation isolation'
  expect(bob).not.toBe(alice)
  expect((await api('GET', chats, 200)).conversations).toEqual([])
  await api('GET', path, 404)
  await api('PATCH', path, 404, { title: 'Bob', revision: original.conversation.revision })
  await api('POST', path + '/seen', 404, { branchId, through: original.through })
  console.log('Bob could not list, read, rename or acknowledge Alice’s chat.')
  await logout()

  expect(await login('alice', false, true)).toBe(alice)
  step = 'resume the original conversation without an invite'
  expect(await api('GET', path, 200)).toEqual(original)
  step = 'revoke the active owner through the CLI'
  execFileSync('./scripts/local-users.sh', ['revoke', alice], { stdio: 'ignore' })
  await api('GET', path, 401)
  await page.reload()
  await expect(signIn).toBeEnabled()
  await expect(workspace).toHaveCount(0)
  console.log('Returning Alice resumed her chat, then CLI revocation invalidated her session.')
} catch {
  // Browser exceptions can include callback URLs, invitations or form values.
  throw new Error('Access check failed during ' + step)
} finally {
  await browser.close()
}
