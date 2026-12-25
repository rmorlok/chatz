import { defineConfig } from '@playwright/test'

const previewPort = 14173
const servers = [
  { script: 'dev', port: 15173 },
  { script: 'preview', port: previewPort },
]

export default defineConfig({
  testDir: './tests',
  workers: 1,
  webServer: servers.map(({ script, port }) => ({
    command: `npm run ${script} -- --port ${port}`,
    env: { CHATZ_API_ORIGIN: 'http://127.0.0.1:19090' },
    url: `http://127.0.0.1:${port}`,
  })),
  projects: [
    ...servers.map(({ script, port }) => ({
      name: script,
      use: { baseURL: `http://127.0.0.1:${port}`, channel: process.env.PLAYWRIGHT_CHANNEL },
    })),
    {
      name: 'webkit-preview',
      use: { browserName: 'webkit', baseURL: `http://127.0.0.1:${previewPort}` },
    },
  ],
})
