import { expect, test } from '@playwright/test';
import { signUp, watchForErrors } from './signup';

test('a client is created with its secret shown once, then revoked', async ({ page }) => {
  const problems = watchForErrors(page);
  await signUp(page);

  await page.getByRole('navigation', { name: 'Main' }).getByRole('link', { name: 'API clients' }).click();
  await expect(page).toHaveURL(/\/api-clients$/);
  await expect(page.getByText('No API clients yet.')).toBeVisible();

  // A double click sends one create: the second click is dropped, or repeats the same key.
  await page.getByRole('button', { name: 'Create API client' }).dblclick();
  const secret = page.locator('#client-secret');
  await expect(secret).not.toBeEmpty();
  const id = (await page.locator('#client-created-id').textContent()) ?? '';
  await expect(page.getByText('The secret is never shown again.')).toBeVisible();
  await expect(page.locator('#client-list .row')).toHaveCount(1);
  await expect(page.locator('#client-list')).toContainText(id);

  // The secret is in no URL, and a reload lists the client without it.
  expect(page.url()).not.toContain((await secret.textContent()) ?? 'x');
  await page.reload();
  await expect(page.locator('#client-secret')).toHaveCount(0);
  await expect(page.locator('#client-list')).toContainText(id);

  await page.getByRole('button', { name: 'Revoke' }).click();
  await expect(page).toHaveURL(/\/api-clients$/);
  await expect(page.locator('#client-list')).toContainText('Revoked');
  await expect(page.getByRole('button', { name: 'Revoke' })).toHaveCount(0);
  // Swapping the create reply in must not write a style attribute, which the page's style-src blocks and logs as a console error.
  expect(problems).toEqual([]);
});
