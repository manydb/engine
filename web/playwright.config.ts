import { defineConfig } from '@playwright/test'

// Browser tests of the web UI: the real webtuidb binary serving the built app, against a SQLite file it creates.
// Build first (`make web build` in the repository root), then `npm run test:e2e` here, or `make web-e2e`.
const PORT = Number(process.env.WEBTUIDB_E2E_PORT ?? 7812)

export default defineConfig({
  testDir: 'e2e',
  testMatch: '*.spec.ts',
  fullyParallel: false, // one server and one database file: the specs run in order
  workers: 1,
  retries: process.env.CI ? 1 : 0,
  timeout: 30_000,
  expect: { timeout: 7_000 },
  reporter: process.env.CI ? [['list'], ['html', { open: 'never' }]] : 'list',
  use: { baseURL: `http://127.0.0.1:${PORT}`, trace: 'retain-on-failure', viewport: { width: 1280, height: 800 } },
  webServer: { command: `node e2e/server.mjs ${PORT}`, url: `http://127.0.0.1:${PORT}/api/meta`, reuseExistingServer: false, timeout: 30_000, stdout: 'pipe', stderr: 'pipe' },
})
