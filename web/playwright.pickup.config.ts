import { defineConfig } from '@playwright/test'

// Keep real-time waits opt-in. The short run still has to outlive a lease.
const PRINT_SHOP_DELAY_MS = 30 * 60_000
const SCENARIO_BUDGET_MS = 120_000
const hold = process.env.WINDSHARE_PICKUP_SOAK === 'true' ? PRINT_SHOP_DELAY_MS : 0

export default defineConfig({
  testDir: './e2e',
  testMatch: 'v2-pickup.cloudflare.spec.ts',
  outputDir: 'test-results/cloudflare-pickup',
  workers: 1,
  retries: 0,
  forbidOnly: true,
  reporter: 'line',
  timeout: SCENARIO_BUDGET_MS + hold,
  globalTimeout: 2 * SCENARIO_BUDGET_MS + hold,
  metadata: { hold },
  expect: { timeout: 20_000 },
  use: {
    browserName: 'chromium', locale: 'en-US',
    trace: 'off', screenshot: 'off', video: 'off',
  },
})
