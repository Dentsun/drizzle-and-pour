import { expect, test } from '@playwright/test';
import { signUp, watchForErrors } from './signup';

// The dashboard cannot create a sub-account or tap a card, so the spec makes the sub-account through accounts-api's public
// REST API with the session's own token and taps the card through network-sim, as a merchant's terminal would.
const accountsURL = process.env.DRIZZLE_UI_ACCOUNTS_URL ?? 'http://127.0.0.1:8090';
const networkSimURL = process.env.DRIZZLE_UI_NETWORK_SIM_URL ?? 'http://127.0.0.1:8091';
// Balances and the card's activity change on the page's 2-second poll and travel through Kafka.
const applied = { timeout: 20_000 };

test('the owner opens a sub-account from the list and sees the hold its card took', async ({ page }) => {
  const problems = watchForErrors(page);
  await signUp(page);
  await page.getByLabel('Amount in dollars').fill('25.00');
  await page.getByRole('button', { name: 'Add funds' }).click();
  await expect(page.locator('#hero .t-figure-xl')).toHaveText('$25.00', applied);
  // The notice that said Pending follows the bank: it turns to Confirmed without a reload.
  await expect(page.locator('#funds-confirmed')).toContainText('Confirmed', applied);
  await expect(page.locator('#funds-pending')).toHaveCount(0);

  const token = (await page.context().cookies()).find((c) => c.name === 'drizzle_session')?.value;
  expect(token, 'no session cookie').toBeTruthy();
  const auth = { Authorization: `Bearer ${token}` };
  const me = await page.request.get(`${accountsURL}/v1/me`, { headers: auth });
  const accountID: string = (await me.json()).account_ids[0];
  const created = await page.request.post(`${accountsURL}/v1/accounts/${accountID}/sub-accounts`, {
    headers: auth,
    data: { name: 'Shopper', reference: `ui-${Date.now()}` },
  });
  expect(created.status()).toBe(201);
  const made = await created.json();
  const { number, expiry, last4 } = made.card;
  const allocated = await page.request.post(`${accountsURL}/v1/sub-accounts/${made.subaccount.id}/allocations`, {
    headers: { ...auth, 'Idempotency-Key': `ui-alloc-${Date.now()}` },
    data: { amount_minor: 1000 },
  });
  expect(allocated.status()).toBe(201);

  // Policy learns the new card over Kafka, so a tap right after the 201 can be declined (response_code 14); retry until it is approved.
  await expect
    .poll(
      async () => {
        const tap = await page.request.post(`${networkSimURL}/v1/authorizations`, {
          headers: { 'Idempotency-Key': `ui-tap-${Date.now()}-${Math.random()}` },
          data: { pan: number, expiry, amount_minor: 500, merchant_id: 'SIMCOFFEE000001' },
        });
        return (await tap.json()).response_code;
      },
      { timeout: 20_000, intervals: [1_000] },
    )
    .toBe('00');

  await page.goto('/sub-accounts');
  await page.getByRole('link', { name: 'Shopper' }).click();
  await expect(page).toHaveURL(/\/sub-accounts\/[0-9a-f-]{36}$/);
  await expect(page.getByRole('heading', { name: 'Shopper' })).toBeVisible();
  await expect(page.locator('.lede')).toContainText(`•••• ${last4}`);
  await expect(page.locator('.setaside')).toContainText('$5.00 on hold', applied);
  await expect(page.locator('.row.is-hold .amount')).toHaveText('−$5.00', applied);
  expect(problems).toEqual([]);
});

test('a sub-account that is not yours is not found', async ({ page }) => {
  await signUp(page);
  const response = await page.goto('/sub-accounts/00000000-0000-4000-8000-000000000000');
  expect(response?.status()).toBe(404);
  await expect(page.getByRole('heading', { name: 'Sub-account not found' })).toBeVisible();
});
