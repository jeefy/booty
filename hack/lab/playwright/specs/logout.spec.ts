import { env } from '../lib/env';
import { loginToBooty } from '../lib/login';
import { expect, test } from '../lib/test';

// Defect A2: Log out in the UI must end the session.
test('log out ends the session', async ({ page }) => {
  const booty = env('LAB_BOOTY_URL');
  await loginToBooty(page, booty, env('LAB_DEX_EMAIL'), env('LAB_DEX_PASSWORD'));
  const authenticated = async (): Promise<boolean> => {
    const res = await page.request.get(new URL('/auth/me', booty).toString());
    return (await res.json()).authenticated === true;
  };
  expect(await authenticated()).toBe(true);
  await page.locator('.user-menu').getByText('Log out').click();
  await expect.poll(authenticated, { timeout: 15_000 }).toBe(false);
});
