import { expect, test, type Page } from '@playwright/test';
import { signUp, watchForErrors } from './signup';

// The dashboard cannot create a sub-account, so the spec makes one through accounts-api's public REST API with the
// session's own token.
const accountsURL = process.env.DRIZZLE_UI_ACCOUNTS_URL ?? 'http://127.0.0.1:8090';
// Balances change on the page's 2-second poll; Add funds also waits for bank-sim's webhook.
const applied = { timeout: 20_000 };

// fundedSubaccount signs up, adds $25.00 through Add funds, creates an empty sub-account named Shopper and opens the
// Sub-accounts tab.
async function fundedSubaccount(page: Page): Promise<void> {
  await signUp(page);
  await page.getByLabel('Amount in dollars').fill('25.00');
  await page.getByRole('button', { name: 'Add funds' }).click();
  await expect(page.locator('#hero .t-figure-xl')).toHaveText('$25.00', applied);

  const token = (await page.context().cookies()).find((c) => c.name === 'drizzle_session')?.value;
  expect(token, 'no session cookie').toBeTruthy();
  const auth = { Authorization: `Bearer ${token}` };
  const me = await page.request.get(`${accountsURL}/v1/me`, { headers: auth });
  expect(me.ok()).toBeTruthy();
  const accountID: string = (await me.json()).account_ids[0];
  const created = await page.request.post(`${accountsURL}/v1/accounts/${accountID}/sub-accounts`, {
    headers: auth,
    data: { name: 'Shopper', reference: `ui-${Date.now()}` },
  });
  expect(created.status()).toBe(201);
  await page.goto('/sub-accounts');
}

function shopper(page: Page) {
  return page.locator('.trow', { hasText: 'Shopper' }).locator('.amount');
}

async function move(page: Page, amount: string, button: 'Move to sub-account' | 'Move back') {
  await page.getByLabel('Amount in dollars').fill(amount);
  await page.getByRole('button', { name: button }).click();
}

test('move money to a sub-account and back', async ({ page }) => {
  const problems = watchForErrors(page);
  await fundedSubaccount(page);
  await expect(shopper(page)).toHaveText('$0.00');

  await move(page, '10.50', 'Move to sub-account');
  await expect(page.locator('#move-done')).toContainText('Moved $10.50 to the sub-account');
  await expect(shopper(page)).toHaveText('$10.50', applied);
  await expect(page.locator('.setaside .t-figure-lg')).toHaveText('$10.50', applied);

  await page.getByRole('link', { name: 'Move more money' }).click();
  await move(page, '4', 'Move back');
  await expect(page.locator('#move-done')).toContainText('Moved $4.00 back to your main balance');
  await expect(shopper(page)).toHaveText('$6.50', applied);

  await page.goto('/account');
  await expect(page.locator('#hero .t-figure-xl')).toHaveText('$18.50', applied);
  expect(problems).toEqual([]);
});

test('a double submit moves the money once', async ({ page }) => {
  await fundedSubaccount(page);
  await page.getByLabel('Amount in dollars').fill('10.00');
  await page.getByRole('button', { name: 'Move to sub-account' }).dblclick();

  await expect(page.locator('#move-done')).toContainText('$10.00');
  // Once moved, the form is gone, so nothing is left to click twice.
  await expect(page.getByRole('button', { name: 'Move to sub-account' })).toHaveCount(0);
  await expect(shopper(page)).toHaveText('$10.00', applied);
  // A second movement would show within a few polls; the balance must stay at one.
  await page.waitForTimeout(5_000);
  await expect(shopper(page)).toHaveText('$10.00');
  await expect(page.locator('.setaside .t-figure-lg')).toHaveText('$10.00');
});

test('more than the main balance holds is refused with its reason and moves nothing', async ({ page }) => {
  await fundedSubaccount(page);
  // Enter submits with the form's first button, Move to sub-account.
  await page.getByLabel('Amount in dollars').fill('100.00');
  await page.getByLabel('Amount in dollars').press('Enter');
  await expect(page.getByRole('alert')).toContainText('insufficient_funds');
  // The form stays with what was typed, ready for a smaller amount.
  await expect(page.getByLabel('Amount in dollars')).toHaveValue('100.00');
  await page.waitForTimeout(3_000);
  await expect(shopper(page)).toHaveText('$0.00');
  await expect(page.getByRole('alert')).toContainText('insufficient_funds');
});
