import { test as base, expect } from '@playwright/test';
import { isLabHost } from './env';

// test is Playwright's test with a context that aborts every https request to
// a host outside *.lab.booty.test. The config sets ignoreHTTPSErrors, which
// Playwright only offers per context; with this route the relaxed
// certificate check can only matter for lab hosts. Specs import test and
// expect from here, never from @playwright/test.
export const test = base.extend({
  context: async ({ context }, use) => {
    await context.route(
      (url) => url.protocol === 'https:' && !isLabHost(url.hostname),
      (route) => route.abort('blockedbyclient'),
    );
    await use(context);
  },
});

export { expect };
