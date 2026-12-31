import { env } from '../lib/env';
import { loginAsAdmin } from '../lib/login';
import { expect, test } from '../lib/test';

// Phase 6 (checklist §6): the home page's Flight Control card shows the
// status Booty reads from flightctl with its own OIDC client
// (web/src/components/FleetCard.vue, GET /api/fleet/status).
test('the home page shows the Flight Control status', async ({ page }) => {
  await loginAsAdmin(page);

  // The Hosts panel uses the same test id, so pick the card by its heading.
  const card = page
    .getByTestId('fleet-card')
    .filter({ has: page.getByRole('heading', { name: 'Flight Control', exact: true }) });
  await expect(card).toBeVisible({ timeout: 30_000 });
  await expect(card.getByTestId('fleet-load-error')).toHaveCount(0);
  await expect(card.getByTestId('fleet-error')).toHaveCount(0);
  await expect(card.getByTestId('fleet-api')).toHaveText(env('LAB_FLEET_API'));
  await expect(card.getByTestId('fleet-version')).not.toHaveText('—');
  await expect(card.getByTestId('fleet-devices')).toHaveText(/^\s*\d+\s*$/);
});
