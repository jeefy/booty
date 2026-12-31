import { defineConfig, devices } from '@playwright/test';

// labtest.Playwright runs this inside the pinned Playwright container with
// this directory at /work and <run>/playwright at /results. It sets
// PLAYWRIGHT_JSON_OUTPUT_FILE (read by --reporter=json) and LAB_PW_OUTPUT_DIR
// to a per-call directory under /results.
export default defineConfig({
  testDir: './specs',
  outputDir: process.env.LAB_PW_OUTPUT_DIR ?? '/results/test-results',
  forbidOnly: true,
  retries: 0,
  workers: 1,
  timeout: 120_000,
  reporter: [['json', { outputFile: process.env.PLAYWRIGHT_JSON_OUTPUT_FILE ?? '/results/report.json' }]],
  use: {
    headless: true,
    // ignoreHTTPSErrors is per context in Playwright, not per host. The
    // `test` fixture in lib/test.ts aborts every https request to a host
    // outside *.lab.booty.test, so in practice it only covers lab hosts.
    ignoreHTTPSErrors: true,
    trace: 'retain-on-failure',
    screenshot: 'only-on-failure',
    launchOptions: {
      args: ['--host-resolver-rules=MAP *.lab.booty.test 10.77.0.200'],
    },
  },
  projects: [{ name: 'chromium', use: { ...devices['Desktop Chrome'] } }],
});
