import { env, isLabHost } from '../lib/env';
import { dexSignIn } from '../lib/login';
import { expect, test } from '../lib/test';

// Checklist §2: approve the device code `bootyctl login` printed on node1.
test('the device code of bootyctl login is approved', async ({ page }) => {
  const url = new URL(env('LAB_DEVICE_URL'));
  if (!isLabHost(url.hostname)) {
    throw new Error(`the device URL is on ${url.hostname}, not a lab host`);
  }
  await page.goto(url.toString());
  await page.locator('#user_code').fill(env('LAB_USER_CODE'));
  await page.locator('#submit-login').click();
  await dexSignIn(page, env('LAB_DEX_EMAIL'), env('LAB_DEX_PASSWORD'));
  await expect(page.locator('h2.theme-heading')).toHaveText('Login Successful for bootyctl');
});
