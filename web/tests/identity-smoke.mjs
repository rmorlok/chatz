// Standalone test for scripts/bootstrap-identity.sh. No running Chatz API needed.
import assert from 'node:assert/strict'
import {createHash, createPublicKey, randomBytes, sign, verify} from 'node:crypto'
import {readFileSync} from 'node:fs'
import {parseEnv} from 'node:util'
import {chromium} from '@playwright/test'

const issuer = 'http://oauth.local.test:8088'
const callback = 'http://chatz.local.test:5173/auth/callback'
const marketplace = 'http://marketplace.local.test:8080'
const file = name => readFileSync(new URL('../../.local/identity/' + name, import.meta.url), 'utf8')
const {CHATZ_OIDC_CLIENT_SECRET} = parseEnv(file('chatz.env'))
const {FIXTURE_PASSWORD} = parseEnv(file('users.env'))
const encode = obj => Buffer.from(JSON.stringify(obj)).toString('base64url')
const random = () => randomBytes(32).toString('base64url')

// Stand in for a host application's one-time handoff. Use a disposable actor.
function handoff() {
  const id = () => randomBytes(8).toString('hex')
  const sub = 'usr_' + id()
  const namespace = 'root.chatz'
  const actor = {
    apiVersion: 'authproxy.net/v1alpha1', kind: 'Actor',
    metadata: {name: sub, namespace},
    spec: {externalId: sub, permissions: [
      {namespace, resources: ['connectors'], verbs: ['list']},
      {namespace: namespace + '.' + sub, resources: ['connections'],
        verbs: ['create', 'list', 'get', 'update', 'disconnect']},
    ]},
  }
  const iat = Math.floor(Date.now() / 1000)
  const payload = encode({sub, actor, namespace, aud: ['public'], iat, exp: iat + 60,
    jti: 'jti_' + id(), nonce: 'non_' + id()})
  const value = encode({alg: 'RS256', typ: 'JWT'}) + '.' + payload
  return value + '.' + sign('RSA-SHA256', Buffer.from(value), file('host.pem')).toString('base64url')
}

async function consent(page, user, client) {
  await page.waitForURL(issuer + '/web/login?**')
  const query = new URL(page.url()).searchParams
  assert.equal(query.get('code_challenge_method'), 'S256')
  assert.ok(query.get('code_challenge'))
  assert.equal(query.get('client_id'), client)
  if (client === 'chatz-connector') {
    assert.equal(query.get('redirect_uri'), marketplace + '/oauth2/callback')
    assert.equal(query.get('scope'), 'read')
  } else {
    assert.equal(query.get('redirect_uri'), callback)
    assert.equal(query.get('scope'), 'openid profile email')
  }
  await page.getByLabel('Email address').fill(user + '@example.test')
  await page.getByLabel('Password').fill(FIXTURE_PASSWORD)
  await page.getByRole('button', {name: 'Sign in'}).click()
  await page.getByRole('button', {name: 'Allow access'}).click()
}

async function login(page, user, metadata, jwks) {
  const verifier = random(), nonce = random(), state = random()
  const params = new URLSearchParams({
    response_type: 'code', redirect_uri: callback, scope: 'openid profile email',
    client_id: 'chatz', state, nonce, code_challenge_method: 'S256',
    code_challenge: createHash('sha256').update(verifier).digest('base64url')
  })
  await page.route(callback + '?**', route => route.fulfill({status: 200, body: 'Callback received'}))
  await page.goto(metadata.authorization_endpoint + '?' + params)
  await consent(page, user, 'chatz')
  await page.waitForURL(callback + '?**')
  const query = new URL(page.url()).searchParams
  assert.equal(query.get('state'), state)
  assert.equal(metadata.token_endpoint, issuer + '/v1/oauth/tokens')
  const credential = Buffer.from('chatz:' + CHATZ_OIDC_CLIENT_SECRET).toString('base64')
  const response = await fetch('http://127.0.0.1:8088/v1/oauth/tokens', {
    method: 'POST', headers: {Authorization: 'Basic ' + credential},
    body: new URLSearchParams({grant_type: 'authorization_code', redirect_uri: callback,
      code: query.get('code'), code_verifier: verifier}),
  })
  assert.equal(response.status, 200)
  const [header, body, signature] = (await response.json()).id_token.split('.')
  const {alg, kid} = JSON.parse(Buffer.from(header, 'base64url'))
  assert.equal(alg, 'RS256')
  const key = createPublicKey({key: jwks.keys.find(key => key.kid === kid), format: 'jwk'})
  assert.ok(verify('RSA-SHA256', Buffer.from(header + '.' + body), key, Buffer.from(signature, 'base64url')))
  const claims = JSON.parse(Buffer.from(body, 'base64url'))
  assert.equal(claims.iss, issuer)
  assert.deepEqual([claims.aud].flat(), ['chatz'])
  assert.ok(claims.exp > Date.now() / 1000)
  assert.equal(claims.nonce, nonce)
  assert.equal(claims.sub, 'local-' + user)
  assert.equal(claims.email_verified, user !== 'unverified')
  assert.equal(claims.email, user + '@example.test')
  console.log('OIDC consent and verified token for ' + user)
}

async function connect(page) {
  await page.addInitScript(({origin, token}) => {
    if (location.origin === origin && location.pathname === '/connectors') {
      window.AUTHPROXY_AUTH_TOKEN = token
    }
  }, {origin: marketplace, token: handoff()})
  await page.goto(marketplace + '/connectors')
  await page.getByText('Local Sample', {exact: true}).waitFor()
  const card = page.locator('.MuiCard-root').filter({hasText: 'Local OAuth'})
  await card.getByRole('button', {name: 'Connect', exact: true}).click()
  await consent(page, 'alice', 'chatz-connector')
  await page.waitForURL(marketplace + '/connections**')
  await page.getByText('Local OAuth', {exact: true}).first().waitFor()
  const states = await page.evaluate(async () => {
    const response = await fetch('/api/v1/connections')
    const {items} = await response.json()
    return items.map(item => item.status.lifecycle.state)
  })
  assert.deepEqual(states, ['configured'])
  console.log('AuthProxy configured a Local OAuth connection')
}

const browser = await chromium.launch({
  channel: process.env.PLAYWRIGHT_CHANNEL,
  headless: process.env.HEADED !== '1',
  args: ['--host-resolver-rules=MAP *.local.test 127.0.0.1', '--no-proxy-server'],
})
try {
  const page = await browser.newPage()
  const metadata = await (await page.goto(issuer + '/.well-known/openid-configuration')).json()
  assert.equal(metadata.issuer, issuer)
  assert.equal(metadata.authorization_endpoint, issuer + '/web/authorize')
  assert.equal(metadata.jwks_uri, issuer + '/v1/oauth/jwks')
  const jwks = await (await page.goto(metadata.jwks_uri)).json()
  assert.equal((await page.goto(issuer + '/test/health')).status(), 404)
  assert.equal((await page.goto(issuer + '/css/web.css')).status(), 200)
  await page.close()
  for (const user of ['alice', 'bob', 'unverified', 'uninvited']) {
    const loginPage = await browser.newPage()
    await login(loginPage, user, metadata, jwks)
    await loginPage.close()
  }
  const market = await browser.newPage()
  market.setDefaultTimeout(15000)
  await connect(market)
} finally {
  await browser.close()
}
