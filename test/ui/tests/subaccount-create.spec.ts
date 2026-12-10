import { expect, test, type Page } from '@playwright/test';
import { signUp, watchForErrors } from './signup';

// Balances change on the page's 2-second poll; Add funds also waits for bank-sim's webhook.
const applied = { timeout: 20_000 };

async function addFunds(page: Page, amount: string, shown: string): Promise<void> {
  await page.getByLabel('Amount in dollars').fill(amount);
  await page.getByRole('button', { name: 'Add funds' }).click();
  await expect(page.locator('#hero .t-figure-xl')).toHaveText(shown, applied);
}

async function openForm(page: Page): Promise<void> {
  await page.goto('/sub-accounts');
  await page.locator('#new-subaccount').click();
  await expect(page).toHaveURL(/\/sub-accounts\/new$/);
}

test('a sub-account is created from the dashboard with a card and an opening amount', async ({ page }) => {
  const problems = watchForErrors(page);
  await signUp(page);
  await addFunds(page, '25.00', '$25.00');

  await openForm(page);
  await page.getByLabel('Name').fill('Groceries');
  await page.getByLabel('Opening amount in dollars').fill('10.50');
  // A double click sends one create: the second click is dropped, or repeats the same key.
  await page.getByRole('button', { name: 'Create sub-account' }).dblclick();

  await expect(page).toHaveURL(/\/sub-accounts\/[0-9a-f-]{36}\?notice=created$/);
  await expect(page.locator('#subaccount-notice')).toContainText('Created');
  await expect(page.getByRole('heading', { level: 1, name: 'Groceries' })).toBeVisible();
  await expect(page.locator('.lede .t-code')).toHaveText(/•••• \d{4}/);
  await expect(page.locator('.setaside .t-figure-lg')).toHaveText('$10.50', applied);
  // The notice stays through the page's polls.
  await page.waitForTimeout(2500);
  await expect(page.locator('#subaccount-notice')).toContainText('Created');

  await page.goto('/sub-accounts');
  await expect(page.locator('.trow', { hasText: 'Groceries' })).toHaveCount(1);
  await page.goto('/account');
  await expect(page.locator('#hero .t-figure-xl')).toHaveText('$14.50', applied);
  expect(problems).toEqual([]);
});

test('a sub-account with no opening amount is created empty', async ({ page }) => {
  await signUp(page);
  await openForm(page);
  await page.getByLabel('Name').fill('Empty');
  await page.getByRole('button', { name: 'Create sub-account' }).click();
  await expect(page).toHaveURL(/\?notice=created$/);
  await expect(page.locator('.setaside .t-figure-lg')).toHaveText('$0.00');
});

test('an opening amount the main balance cannot cover keeps the sub-account and says why', async ({ page }) => {
  await signUp(page);
  await openForm(page);
  await page.getByLabel('Name').fill('Broke');
  await page.getByLabel('Opening amount in dollars').fill('5.00');
  await page.getByRole('button', { name: 'Create sub-account' }).click();

  await expect(page).toHaveURL(/\?notice=move_no_funds$/);
  await expect(page.locator('#subaccount-notice')).toContainText('insufficient_funds');
  await expect(page.getByRole('heading', { level: 1, name: 'Broke' })).toBeVisible();
  await expect(page.locator('.setaside .t-figure-lg')).toHaveText('$0.00');
});

test('a form with a bad amount stays and keeps what was typed', async ({ page }) => {
  await signUp(page);
  await openForm(page);
  await page.getByLabel('Name').fill('Typo');
  await page.getByLabel('Opening amount in dollars').fill('10.005');
  await page.getByRole('button', { name: 'Create sub-account' }).click();

  await expect(page.getByRole('alert')).toContainText('Enter an amount');
  await expect(page.getByLabel('Name')).toHaveValue('Typo');
  await expect(page.getByLabel('Opening amount in dollars')).toHaveValue('10.005');
});

test('the Account page offers New sub-account too', async ({ page }) => {
  await signUp(page);
  await page.locator('#new-subaccount').click();
  await expect(page).toHaveURL(/\/sub-accounts\/new$/);
  await expect(page.getByRole('heading', { level: 1, name: 'New sub-account' })).toBeVisible();
});

test('the same form sent twice makes one sub-account', async ({ page }) => {
  await signUp(page);
  await openForm(page);
  const idem = await page.locator('input[name="idem"]').inputValue();
  const form = { idem, name: 'Twice' };
  const first = await page.request.post('/sub-accounts/new', { form, maxRedirects: 0 });
  const second = await page.request.post('/sub-accounts/new', { form, maxRedirects: 0 });
  expect(first.status()).toBe(303);
  expect(second.headers()['location']).toBe(first.headers()['location']);

  await page.goto('/sub-accounts');
  await expect(page.locator('.trow', { hasText: 'Twice' })).toHaveCount(1);
});
