import type { Page } from '@playwright/test';
import { env, isLabHost } from './env';
import { expect } from './test';

// dexSignIn fills Dex's password form on the current page and submits it.
// It returns Dex's URL and refuses a form outside the lab.
export async function dexSignIn(page: Page, email: string, password: string): Promise<URL> {
  await page.locator('#login').waitFor();
  const dex = new URL(page.url());
  if (!isLabHost(dex.hostname)) {
    throw new Error(`the login form is on ${dex.hostname}, not a lab host`);
  }
  await page.locator('#login').fill(email);
  await page.locator('#password').fill(password);
  await page.locator('#submit-login').click();
  return dex;
}

// loginToBooty opens path on Booty, which sends the browser to Dex, signs in
// and waits until the UI shows the user menu back on Booty. It returns
// Dex's URL.
export async function loginToBooty(
  page: Page,
  bootyURL: string,
  email: string,
  password: string,
  path = '/ui/',
): Promise<URL> {
  const booty = new URL(bootyURL);
  await page.goto(new URL(path, booty).toString());
  const dex = await dexSignIn(page, email, password);
  await expect(page.locator('.user-menu .badge')).toBeVisible();
  expect(new URL(page.url()).origin).toBe(booty.origin);
  return dex;
}

// loginAsAdmin logs in to LAB_BOOTY_URL as phase 2's Dex static admin
// (LAB_DEX_EMAIL, LAB_DEX_PASSWORD) through loginToBooty, landing on path.
// The specs of phases 5 to 7 use it and keep no login code of their own.
export async function loginAsAdmin(page: Page, path = '/ui/'): Promise<URL> {
  return loginToBooty(page, env('LAB_BOOTY_URL'), env('LAB_DEX_EMAIL'), env('LAB_DEX_PASSWORD'), path);
}
