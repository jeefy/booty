import { env } from '../lib/env';
import { loginToBooty } from '../lib/login';
import { expect, test } from '../lib/test';

// Checklist §2: browser login through Dex, then the role badge.
test('the admin logs in through Dex and gets the admin role', async ({ page }) => {
  const email = env('LAB_DEX_EMAIL');
  const dex = await loginToBooty(page, env('LAB_BOOTY_URL'), email, env('LAB_DEX_PASSWORD'));
  expect(dex.origin).toBe(new URL(env('LAB_DEX_ISSUER')).origin);
  await expect(page.locator('.user-menu .text-light')).toHaveText(email);
  await expect(page.locator('.user-menu .badge')).toHaveText('admin');
  await expect(page.locator('#main-content')).toHaveClass(/\bbooty-role-admin\b/);
});
