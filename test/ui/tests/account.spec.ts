import { expect, test } from '@playwright/test';
import { signUp, watchForErrors } from './signup';

// A chain address or hash: 0x and hex digits.
const chainHex = /0x[0-9a-f]{8,}/i;

test('usd mode shows no crypto and offers the deposit-address switch', async ({ page }) => {
  const problems = watchForErrors(page);
  await signUp(page);

  await expect(page.getByRole('button', { name: 'Show deposit address' })).toBeVisible();
  const html = await page.content();
  expect(html).not.toMatch(/usdc/i);
  expect(html).not.toMatch(chainHex);
  await page.goto('/transactions');
  expect(await page.content()).not.toMatch(/usdc/i);
  expect(problems).toEqual([]);
});

test('the switch shows the deposit address and hides it again', async ({ page }) => {
  const problems = watchForErrors(page);
  await signUp(page);

  await page.getByRole('button', { name: 'Show deposit address' }).click();
  await expect(page.locator('#deposit-address')).toHaveText(/^0x[0-9a-fA-F]{40}$/);
  const address = await page.locator('#deposit-address').textContent();

  // The address is the account's own: showing it again gives the same one.
  await page.reload();
  await expect(page.locator('#deposit-address')).toHaveText(address ?? '');

  await page.getByRole('button', { name: 'Hide deposit address' }).click();
  await expect(page.getByRole('button', { name: 'Show deposit address' })).toBeVisible();
  const html = await page.content();
  expect(html).not.toMatch(chainHex);
  expect(html).not.toMatch(/usdc/i);
  expect(problems).toEqual([]);
});
