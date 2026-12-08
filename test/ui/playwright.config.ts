import { defineConfig } from '@playwright/test';

// PW_HEADED=1 opens the browser so a run can be watched (VS Code extension or a terminal).
export default defineConfig({
  testDir: './tests',
  retries: 0,
  reporter: 'list',
  use: {
    baseURL: process.env.DRIZZLE_UI_BASE_URL ?? 'http://127.0.0.1:8092',
    headless: process.env.PW_HEADED !== '1',
    trace: 'retain-on-failure',
  },
});
