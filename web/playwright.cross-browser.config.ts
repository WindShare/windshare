import { defineConfig } from '@playwright/test'

import { DIRECT_PRODUCT_BUILD_TIMEOUT_MILLISECONDS } from './e2e/fixtures/direct-product-binaries.ts'

const CROSS_BROWSER_TEST_TIMEOUT_MILLISECONDS = 80_000
const CROSS_BROWSER_HARD_TIMEOUT_MILLISECONDS = 180_000

export default defineConfig({
  testDir: './e2e',
  testMatch: [
    'v2-direct-smoke.spec.ts', 'v2-pickup.spec.ts', 'v2-direct-hot-switch.cross-browser.spec.ts', 'v2-relay-burst.spec.ts',
  ],
  outputDir: 'test-results/cross-browser-smoke',
  fullyParallel: false,
  forbidOnly: true,
  retries: 0,
  workers: 1,
  reporter: 'line',
  timeout: CROSS_BROWSER_TEST_TIMEOUT_MILLISECONDS,
  globalSetup: './e2e/fixtures/direct-product-setup.ts',
  // Native preparation has its own budget, outside each product test's timeout.
  globalTimeout: DIRECT_PRODUCT_BUILD_TIMEOUT_MILLISECONDS + CROSS_BROWSER_HARD_TIMEOUT_MILLISECONDS,
  expect: { timeout: 20_000 },
  projects: [
    {
      name: 'firefox',
      use: {
        browserName: 'firefox',
        // Both peers run on this host. Local test origins use literal host
        // candidates so VPN multicast routing cannot replace that topology.
        launchOptions: {
          firefoxUserPrefs: {
            'media.peerconnection.ice.loopback': true,
            'media.peerconnection.ice.obfuscate_host_addresses.blocklist': '127.0.0.1',
          },
        },
      },
    },
    { name: 'webkit', use: { browserName: 'webkit' } },
  ],
  use: {
    locale: 'en-US',
    timezoneId: 'UTC',
    // The smoke navigates through a capability-bearing receiver URL.
    trace: 'off',
    screenshot: 'off',
    video: 'off',
  },
})
