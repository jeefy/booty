import type { Locator, Page } from '@playwright/test';
import { env } from '../lib/env';
import { loginAsAdmin } from '../lib/login';
import { expect, test } from '../lib/test';

// Checklist §5, web ZFS section (web/src/views/ZFSView.vue). One phase 5
// item of e2e/lab/phase5_zfsapi_test.go runs each test and names it in
// LAB_ZFS_UI; the other tests skip. Every title starts with that name and
// ": ", which zfslab.RanOne checks.

function only(name: string): void {
  test.skip(process.env.LAB_ZFS_UI !== name, 'LAB_ZFS_UI selects another test');
}

function byTest(scope: Page | Locator, id: string): Locator {
  return scope.locator(`[data-test="${id}"]`);
}

// openZFS signs in through Dex as phase 2's admin (loginAsAdmin, lib/login.ts),
// lands on Booty's ZFS page and opens tab.
async function openZFS(page: Page, tab: string): Promise<void> {
  await loginAsAdmin(page, '/ui/#/zfs');
  await expect(page).toHaveURL(new URL('/ui/#/zfs', env('LAB_BOOTY_URL')).toString());
  await expect(page.locator('.user-menu .badge')).toHaveText('admin');
  await byTest(page, `tab-${tab}`).click();
}

// poolCard is the pools tab's card of pool.
function poolCard(page: Page, pool: string): Locator {
  return byTest(page, 'zfs-pool').filter({ has: page.getByText(pool, { exact: true }) });
}

// openSnapshots lists the snapshots of LAB_ZFS_DATASET on the snapshots tab.
async function openSnapshots(page: Page): Promise<Locator> {
  await openZFS(page, 'snapshots');
  await byTest(page, 'snap-dataset').fill(env('LAB_ZFS_DATASET'));
  await byTest(page, 'snap-list').click();
  return byTest(page, 'snap-row');
}

test('pools: the pool card shows the pool, its node, health and usage', async ({ page }) => {
  only('pools');
  const pool = env('LAB_ZFS_POOL');
  await openZFS(page, 'pools');
  const card = poolCard(page, pool);
  await expect(card).toHaveCount(1);
  await expect(card.locator('strong')).toHaveText(pool);
  await expect(card).toContainText(env('LAB_ZFS_NODE'));
  await expect(card.locator('.badge')).toHaveText('ONLINE');
  await expect(card.getByRole('progressbar')).toBeVisible();
});

// Z9: the card prints v.type, but the CRD field is layout.
test('pool-vdevs: each vdev line of the pool card names its layout and devices', async ({ page }) => {
  only('pool-vdevs');
  const card = poolCard(page, env('LAB_ZFS_POOL'));
  await openZFS(page, 'pools');
  await expect(card).toHaveCount(1);
  await expect(card.locator('li')).toHaveText(JSON.parse(env('LAB_ZFS_VDEVS')) as string[]);
});

test('disks: every ZFSBlockDevice has one row with its by-id path', async ({ page }) => {
  only('disks');
  const paths = JSON.parse(env('LAB_ZFS_DEVICES')) as string[];
  await openZFS(page, 'devices');
  const rows = byTest(page, 'zfs-device');
  await expect(rows).toHaveCount(paths.length);
  for (const p of paths) {
    await expect(rows.filter({ has: page.getByRole('cell', { name: p, exact: true }) })).toHaveCount(1);
  }
});

test('snapshots: the snapshot list of a dataset shows both lab snapshots', async ({ page }) => {
  only('snapshots');
  const snaps = await openSnapshots(page);
  for (const name of [env('LAB_ZFS_SNAP_A'), env('LAB_ZFS_SNAP_B')]) {
    await expect(snaps.getByRole('link', { name, exact: true })).toHaveCount(1);
  }
});

// Z11: the agent answers browse with 409 "is not mounted" and diff with 500.
test('snapshots-browse: browse a snapshot and diff two snapshots of a dataset', async ({ page }) => {
  only('snapshots-browse');
  const ds = env('LAB_ZFS_DATASET');
  const a = env('LAB_ZFS_SNAP_A');
  const b = env('LAB_ZFS_SNAP_B');
  const dir = env('LAB_ZFS_DIR');
  const snaps = await openSnapshots(page);
  await snaps.getByRole('link', { name: a, exact: true }).click();
  const where = byTest(page, 'snap-path');
  await expect(where).toHaveText(`${ds}@${a}:/`);
  await byTest(page, 'snap-entry').getByRole('link', { name: `${dir}/`, exact: true }).click();
  await expect(where).toHaveText(`${ds}@${a}:/${dir}`);
  const entries = byTest(page, 'snap-entry');
  await expect(entries).toHaveCount(4);
  for (const name of ['hello.txt', 'rand.bin', 'removed.txt', 'sub/']) {
    await expect(entries.getByRole('link', { name, exact: true })).toHaveCount(1);
  }
  await page.getByPlaceholder('from snapshot').fill(a);
  await page.getByPlaceholder('to (empty: live)').fill(b);
  await byTest(page, 'snap-diff').click();
  const diff = byTest(page, 'snap-diff-row');
  for (const [file, change] of [
    ['new.txt', 'created'],
    ['removed.txt', 'removed'],
    ['hello.txt', 'modified'],
    ['big.bin', 'created'],
  ]) {
    const row = diff.filter({ hasText: `/${dir}/${file}` });
    await expect(row).toHaveCount(1);
    await expect(row.getByRole('cell').first()).toHaveText(change);
  }
});

test('destructive-confirm: a rollback runs only after the dataset is typed', async ({ page }) => {
  only('destructive-confirm');
  const ds = env('LAB_ZFS_DATASET');
  const a = env('LAB_ZFS_SNAP_A');
  await openZFS(page, 'jobs');
  const form = page.locator('section').filter({ has: byTest(page, 'job-preview') });
  await form.locator('select').first().selectOption('ZFSDataset');
  await byTest(form, 'job-target').selectOption(env('LAB_ZFS_DATASET_OBJECT'));
  await byTest(form, 'job-action').selectOption('dataset.rollback');
  await form.getByPlaceholder('key=value, ...').fill(`snapshot=${a}`);
  await byTest(form, 'job-preview').click();
  const preview = byTest(page, 'zfs-preview');
  await expect(preview.locator('.badge')).toHaveText('destructive');
  await expect(byTest(preview, 'zfs-cli')).toContainText(`zfs rollback ${ds}@${a}`);
  const run = byTest(preview, 'zfs-confirm');
  const typed = byTest(preview, 'zfs-confirm-input');
  await expect(run).toBeDisabled();
  await typed.fill(env('LAB_ZFS_WRONG_CONFIRM'));
  await expect(run).toBeDisabled();
  await typed.fill(ds);
  await expect(run).toBeEnabled();
  await preview.getByRole('button', { name: 'Cancel', exact: true }).click();
  await expect(preview).toHaveCount(0);
});

// Z10: the jobs table prints status.progress; the field is progressPct.
test('job-progress: a running job shows its progress', async ({ page }) => {
  only('job-progress');
  const job = env('LAB_ZFS_JOB');
  await openZFS(page, 'jobs');
  const row = byTest(page, 'zfs-job').filter({ has: page.getByRole('cell', { name: job, exact: true }) });
  await expect(row).toHaveCount(1);
  // Columns: Job, Action, Target, Phase, Progress, By.
  await expect(row.getByRole('cell').nth(4)).toHaveText(/\d/);
});
