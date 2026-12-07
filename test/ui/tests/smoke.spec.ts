import { expect, test } from '@playwright/test';

test('sign-in page renders without console errors or chain addresses', async ({ page }) => {
  const problems: string[] = [];
  page.on('console', (msg) => {
    if (msg.type() === 'error') problems.push(`console: ${msg.text()}`);
  });
  page.on('pageerror', (err) => problems.push(`page error: ${err.message}`));

  await page.goto('/login');

  await expect(page.getByRole('heading', { name: 'Log in' })).toBeVisible();
  await expect(page.getByLabel('Email')).toBeVisible();
  await expect(page.getByLabel('Password')).toBeVisible();
  await expect(page.getByRole('button', { name: 'Log in' })).toBeVisible();

  // A visitor must never see a chain address or hash.
  expect(await page.content()).not.toMatch(/0x[0-9a-f]{8,}/i);
  expect(problems).toEqual([]);
});
