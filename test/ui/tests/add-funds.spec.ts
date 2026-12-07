import { expect, test } from '@playwright/test';
import { signUp, watchForErrors } from './signup';

// The balance moves when bank-sim's webhook is applied, which the page sees on its 2-second poll.
const applied = { timeout: 20_000 };

test('a double click sends one bank transfer, pending until the bank confirms it', async ({ page }) => {
  const problems = watchForErrors(page);
  await signUp(page);
  const available = page.locator('#hero .t-figure-xl');
  await expect(available).toHaveText('$0.00');

  await page.getByLabel('Amount in dollars').fill('25.00');
  await page.getByRole('button', { name: 'Add funds' }).dblclick();

  const pending = page.locator('#funds-pending');
  await expect(pending).toContainText('Pending');
  await expect(pending).toContainText('$25.00');
  // Once sent, the form is gone, so nothing is left to click twice.
  await expect(page.getByRole('button', { name: 'Add funds' })).toHaveCount(0);

  await expect(available).toHaveText('$25.00', applied);
  await expect(page.locator('#activity .row', { hasText: 'Bank deposit' })).toHaveCount(1);
  // A second transfer would land within a few polls; the balance must stay at one.
  await page.waitForTimeout(5_000);
  await expect(available).toHaveText('$25.00');
  await expect(page.locator('#activity .row', { hasText: 'Bank deposit' })).toHaveCount(1);
  expect(problems).toEqual([]);
});

test('add another transfer gets a fresh form and adds again', async ({ page }) => {
  await signUp(page);
  const available = page.locator('#hero .t-figure-xl');

  await page.getByLabel('Amount in dollars').fill('25');
  await page.getByRole('button', { name: 'Add funds' }).click();
  await expect(page.locator('#funds-pending')).toContainText('Pending');
  await expect(available).toHaveText('$25.00', applied);

  await page.getByRole('link', { name: 'Add another transfer' }).click();
  await page.getByLabel('Amount in dollars').fill('10.50');
  await page.getByRole('button', { name: 'Add funds' }).click();
  await expect(page.locator('#funds-pending')).toContainText('$10.50');
  await expect(available).toHaveText('$35.50', applied);
});

test('a bad amount is refused on the page and sends nothing', async ({ page }) => {
  await signUp(page);
  await page.getByLabel('Amount in dollars').fill('1.234');
  await page.getByRole('button', { name: 'Add funds' }).click();
  await expect(page.getByRole('alert')).toContainText('Enter an amount');
  await expect(page.locator('#funds-pending')).toHaveCount(0);
  await expect(page.locator('#hero .t-figure-xl')).toHaveText('$0.00');
});
