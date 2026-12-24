import react from '@vitejs/plugin-react'
import { defineConfig } from 'vitest/config'

// Match the bare paths and query strings as well as nested routes. Proxy
// middleware runs ahead of SPA fallback and pipes SSE responses as they arrive.
const server = {
  host: '127.0.0.1',
  port: 5173,
  strictPort: true,
  allowedHosts: ['chatz.local.test'],
  proxy: {
    '^/(api|auth)(/|[?]|$)': {
      target: process.env.CHATZ_API_ORIGIN || 'http://127.0.0.1:8090',
      changeOrigin: false,
    },
  },
}

export default defineConfig({
  plugins: [react()],
  server,
  preview: server,
  build: { license: { fileName: 'assets/licenses.md' } },
  test: { environment: 'jsdom', include: ['src/**/*.test.tsx'] },
})
