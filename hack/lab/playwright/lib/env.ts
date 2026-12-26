// Specs take their inputs from environment variables, which
// labtest.Playwright passes to the container with -e.

export const LAB_DOMAIN = 'lab.booty.test';

// env returns a required variable and fails the test when it is unset.
export function env(name: string): string {
  const value = process.env[name];
  if (!value) {
    throw new Error(`${name} is not set; pass it in the env map of labtest.Playwright`);
  }
  return value;
}

// isLabHost reports whether hostname is lab.booty.test or one of its subdomains.
export function isLabHost(hostname: string): boolean {
  return hostname === LAB_DOMAIN || hostname.endsWith(`.${LAB_DOMAIN}`);
}
