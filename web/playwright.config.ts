import { defineConfig } from '@playwright/test'

const servers = [
  { script: 'dev', port: 15173 },
  { script: 'preview', port: 14173 },
]

export default defineConfig({
  testDir: './tests',
  workers: 1,
  use: { channel: process.env.PLAYWRIGHT_CHANNEL },
  webServer: servers.map(({ script, port }) => ({
    command: `npm run ${script} -- --port ${port}`,
    env: { CHATZ_API_ORIGIN: 'http://127.0.0.1:19090' },
    url: `http://127.0.0.1:${port}`,
  })),
  projects: servers.map(({ script, port }) => ({
    name: script,
    use: { baseURL: `http://127.0.0.1:${port}` },
  })),
})
