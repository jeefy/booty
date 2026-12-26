import { env } from '../lib/env';
import { loginToBooty } from '../lib/login';
import { expect, test } from '../lib/test';

// Defect A5: a user without a role must not see operator actions either.
// toBeHidden passes whether a fix hides the buttons with CSS or drops them
// from the DOM. The heading proves the page loaded, and viewer.spec.ts
// keeps toHaveCount(1) as the positive control that the test IDs exist.
test('a user without a role sees no actions', async ({ page }) => {
  await loginToBooty(page, env('LAB_BOOTY_URL'), env('LAB_DEX_EMAIL'), env('LAB_DEX_PASSWORD'), '/ui/#/alerts');
  await expect(page.locator('.user-menu .badge')).toHaveText('none');
  await expect(page.getByRole('heading', { name: 'Alerts & Monitoring' })).toBeVisible();
  for (const id of ['test-all-alerts-btn', 'add-receiver-btn']) {
    await expect(page.getByTestId(id)).toBeHidden();
  }
});
