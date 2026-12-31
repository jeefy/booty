import { env } from '../lib/env';
import { loginToBooty } from '../lib/login';
import { expect, test } from '../lib/test';

// Checklist §2: a viewer sees no actions, and a mutation gets 403.
test('a viewer sees no actions and cannot mint a fleet token', async ({ page }) => {
  const booty = env('LAB_BOOTY_URL');
  await loginToBooty(page, booty, env('LAB_DEX_EMAIL'), env('LAB_DEX_PASSWORD'), '/ui/#/alerts');
  await expect(page.locator('.user-menu .badge')).toHaveText('viewer');
  await expect(page.locator('#main-content')).toHaveClass(/\bbooty-role-viewer\b/);
  await expect(page.getByRole('heading', { name: 'Alerts & Monitoring' })).toBeVisible();
  for (const id of ['test-all-alerts-btn', 'add-receiver-btn']) {
    await expect(page.getByTestId(id)).toHaveCount(1);
    await expect(page.getByTestId(id)).toBeHidden();
  }

  const cookies = await page.context().cookies(booty);
  const csrf = cookies.find((c) => c.name === 'booty_csrf')?.value ?? '';
  expect(csrf).not.toBe('');
  const res = await page.request.post(new URL('/fleet/token', booty).toString(), {
    headers: { 'X-CSRF-Token': csrf },
    data: {},
  });
  expect(res.status()).toBe(403);
  expect(await res.json()).toEqual({ error: 'requires role operator (you are viewer)' });
});
