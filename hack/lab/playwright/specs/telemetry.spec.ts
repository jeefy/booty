import { env } from '../lib/env';
import { loginAsAdmin } from '../lib/login';
import { expect, test } from '../lib/test';

// Phase 7: the fleet page's device panel shows ws1's live telemetry. Before
// this runs, phase 7 writes node_hwmon_temp_celsius LAB_HOT_CELSIUS on ws1
// and waits until `bootyctl fleet health` reports it.
test('the device panel shows live telemetry for ws1', async ({ page }) => {
  const booty = env('LAB_BOOTY_URL');
  const device = env('LAB_WS1_DEVICE');

  // Log in as the Dex static admin from phase 2 and come back to the fleet page.
  await loginAsAdmin(page, '/ui/#/fleet');
  await expect(page).toHaveURL(`${booty}/ui/#/fleet`);
  await expect(page.locator('.user-menu .badge')).toHaveText('admin');

  await page.locator('[data-test="tab-devices"]').click();
  await page
    .locator('tr[data-test="fleet-device"]')
    .getByRole('button', { name: device, exact: true })
    .click();

  // Last report / CPU, memory, disk / battery, temperature.
  const health = page.locator('[data-test="fleet-device-health"] dd');
  await expect(health).toHaveCount(3, { timeout: 30_000 });
  await expect(health.nth(0)).toHaveText(/^\s*\d{4}-\d{2}-\d{2}T\S+\s*$/);
  await expect(health.nth(1)).toHaveText(/^\s*\d+%\s*\/\s*\d+%\s*\/\s*\d+%\s*$/);
  await expect(health.nth(2)).toContainText(`${env('LAB_HOT_CELSIUS')} °C`);
});
