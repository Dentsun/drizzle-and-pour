import { defineConfig } from '@playwright/test';

const baseURL = process.env.DRIZZLE_UI_BASE_URL ?? 'http://127.0.0.1:8092';

// PW_HEADED=1 opens the browser so a run can be watched (VS Code extension or a terminal).
//
// The dashboard shows times in the browser's time zone, which static/tz.js reports in a tz cookie and then loads the page
// again. Every test starts a fresh context, so without that cookie the first page would load twice and the second load
// could wipe a form the test had just filled. The browser runs in UTC and starts with the cookie already set, so the
// suite is the same on every machine and no page loads twice.
export default defineConfig({
  testDir: './tests',
  retries: 0,
  reporter: 'list',
  use: {
    baseURL,
    headless: process.env.PW_HEADED !== '1',
    trace: 'retain-on-failure',
    timezoneId: 'UTC',
    storageState: {
      cookies: [
        { name: 'tz', value: 'UTC', domain: new URL(baseURL).hostname, path: '/', expires: -1, httpOnly: false, secure: false, sameSite: 'Lax' },
      ],
      origins: [],
    },
  },
});
