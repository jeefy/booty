import { env } from '../lib/env';
import { expect, test } from '../lib/test';

// Checklist §1, the web half of the Alertmanager proxy item: the Alerts
// view lists Alertmanager's active alerts, and its "Silence 2h" and
// "Remove" buttons create and delete a silence. node1's Booty runs without
// auth in phase 1, so the UI acts as admin. Each click only starts the
// request, and a reload cancels it while Booty still waits on Alertmanager
// (pkg/server/alerts.go:166,187 use the request's context), so the spec
// waits for each answer before it reloads. Alertmanager may take a moment
// to report a new silence as active, so the checks reload the page until
// they hold.
test('the Alerts view silences Watchdog and removes the silence', async ({ page }) => {
  test.setTimeout(5 * 60_000);
  await page.goto(new URL('/ui/#/alerts', env('LAB_BOOTY_URL')).toString());
  await expect(page.getByRole('heading', { name: 'Alerts & Monitoring' })).toBeVisible();
  const watchdog = page
    .getByTestId('active-alerts-panel')
    .locator('.list-group-item')
    .filter({ has: page.locator('strong', { hasText: /^Watchdog$/ }) });
  const silence = page
    .locator('.section-title:has-text("Active Silences") + .panel .list-group-item')
    .filter({ has: page.locator('.fw-semibold', { hasText: /^Watchdog$/ }) });
  const reloadUntil = async (check: () => Promise<void>) => {
    await expect(async () => {
      await page.reload();
      await check();
    }).toPass({ timeout: 2 * 60_000 });
  };

  await expect(watchdog).toHaveCount(1);
  await expect(silence).toHaveCount(0);
  const created = page.waitForResponse(
    (r) => r.request().method() === 'POST' && new URL(r.url()).pathname === '/alerts/silences',
  );
  await watchdog.getByRole('button', { name: 'Silence 2h' }).click();
  expect((await created).status()).toBe(201);
  await reloadUntil(async () => {
    await expect(watchdog.getByText('Silenced', { exact: true })).toBeVisible({ timeout: 5_000 });
    await expect(silence).toHaveCount(1, { timeout: 5_000 });
  });

  const removed = page.waitForResponse(
    (r) => r.request().method() === 'DELETE' && new URL(r.url()).pathname.startsWith('/alerts/silences/'),
  );
  await silence.getByRole('button', { name: 'Remove' }).click();
  expect((await removed).status()).toBe(200);
  // The view loads alerts and silences together, so once the button is
  // back the silence list is current too.
  await reloadUntil(async () => {
    await expect(watchdog.getByRole('button', { name: 'Silence 2h' })).toBeVisible({ timeout: 5_000 });
    await expect(silence).toHaveCount(0, { timeout: 5_000 });
  });
});
