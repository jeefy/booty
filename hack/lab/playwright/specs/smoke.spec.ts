import { env } from '../lib/env';
import { expect, test } from '../lib/test';

test('the Booty UI loads', async ({ page }) => {
  await page.goto(env('LAB_BOOTY_URL'));
  await expect(page).toHaveTitle(/Booty/);
});

test('https outside the lab is blocked', async ({ page }) => {
  await expect(page.goto('https://example.com/')).rejects.toThrow(/ERR_BLOCKED_BY_CLIENT/);
});
