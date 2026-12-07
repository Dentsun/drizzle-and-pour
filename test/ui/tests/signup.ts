import { expect, type Page } from '@playwright/test';

// signUp creates a new customer with a unique email through the sign-up page and lands on the account page. The name is the
// optional display name.
export async function signUp(page: Page, name?: string): Promise<void> {
  const email = `ui-${Date.now()}-${Math.random().toString(36).slice(2, 8)}@example.com`;
  await page.goto('/signup');
  if (name) await page.getByLabel('Name').fill(name);
  await page.getByLabel('Email').fill(email);
  await page.getByLabel('Password').fill('a long test password');
  await page.getByRole('button', { name: 'Create account' }).click();
  await expect(page).toHaveURL(/\/account$/);
}

// watchForErrors collects console errors and uncaught page errors for the test to assert on at the end.
export function watchForErrors(page: Page): string[] {
  const problems: string[] = [];
  page.on('console', (msg) => {
    if (msg.type() === 'error') problems.push(`console: ${msg.text()}`);
  });
  page.on('pageerror', (err) => problems.push(`page error: ${err.message}`));
  return problems;
}
