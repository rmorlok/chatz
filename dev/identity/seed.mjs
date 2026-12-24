import assert from 'node:assert/strict'

const issuer = 'http://oauth.local.test:8088'
const marketplace = 'http://marketplace.local.test:8080'
const discovery = await fetch(issuer + '/.well-known/openid-configuration').then(r => r.json())
assert.equal(discovery.issuer, issuer)
assert.equal(discovery.jwks_uri, issuer + '/v1/oauth/jwks')
assert.ok((await fetch(discovery.jwks_uri).then(r => r.json())).keys.length)
assert.equal((await fetch(issuer + '/test/health')).status, 404)
assert.equal((await fetch(marketplace + '/api/v1/marketplace/config')).status, 200)

async function register(type, data) {
  const response = await fetch('http://provider:8088/test/' + type, {
    method: 'POST',
    headers: { 'content-type': 'application/json' },
    body: JSON.stringify(data),
  })
  if (response.status === 201) return
  // These are create-only endpoints. Never suppress a different validation error.
  const duplicate = type === 'clients' ? 'Client ID taken' : 'Username taken'
  if (response.status === 400 && (await response.json()).error === duplicate) return
  throw new Error('Failed to create ' + type + ' (' + response.status + ')')
}

const client = { token_endpoint_auth_method: 'client_secret_basic', require_pkce: true }
await register('clients', {
  ...client,
  key: 'chatz',
  scope: 'openid profile email',
  secret: process.env.CHATZ_OIDC_CLIENT_SECRET,
  redirect_uri: 'http://chatz.local.test:5173/auth/callback',
})
await register('clients', {
  ...client,
  key: 'chatz-connector',
  scope: 'read',
  secret: process.env.CONNECTOR_SECRET,
  redirect_uri: marketplace + '/oauth2/callback',
})

for (const name of ['alice', 'bob', 'unverified', 'uninvited']) {
  const email = name + '@example.test'
  await register('users', {
    username: email,
    password: process.env.FIXTURE_PASSWORD,
    email,
    email_verified: name !== 'unverified',
    display_name: name,
    sub: 'local-' + name,
  })
}
console.log('Local OIDC identities and clients are ready.')
