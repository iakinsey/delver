import { test as base, expect } from "@playwright/test";
export const test = base.extend({
  page: async ({ page }, use) => {
    // HTTP installations provide getRandomValues but not randomUUID. Exercise
    // every ordinary UI path with the same API availability as those hosts.
    await page.addInitScript(() => {
      Object.defineProperty(window.crypto, "randomUUID", {
        value: undefined,
        configurable: true,
      });
    });
    await use(page);
  },
  baseURL: async ({}, use) => use(process.env.DELVER_E2E_BASE_URL),
});
export { expect };
