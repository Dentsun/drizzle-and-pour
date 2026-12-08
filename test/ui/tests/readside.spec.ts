import { expect, test } from '@playwright/test';
import { signUp, watchForErrors } from './signup';

// The dashboard cannot create a sub-account or tap a card, so the spec makes the sub-account through accounts-api's public
// REST API with the session's own token and taps the card through network-sim, as a merchant's terminal would.
const accountsURL = process.env.DRIZZLE_UI_ACCOUNTS_URL ?? 'http://127.0.0.1:8090';
const networkSimURL = process.env.DRIZZLE_UI_NETWORK_SIM_URL ?? 'http://127.0.0.1:8091';
// Balances and the card's activity change on the page's 2-second poll and travel through Kafka.
const applied = { timeout: 20_000 };

test('the top bar names the customer and the shelf shows the card, last use and the week count', async ({ page }) => {
  const problems = watchForErrors(page);
  await signUp(page, 'Ada');
  await expect(page.locator('.who-name')).toHaveText('Ada');

  await page.getByLabel('Amount in dollars').fill('25.00');
  await page.getByRole('button', { name: 'Add funds' }).click();
  await expect(page.locator('#hero .t-figure-xl')).toHaveText('$25.00', applied);

  const token = (await page.context().cookies()).find((c) => c.name === 'drizzle_session')?.value;
  expect(token, 'no session cookie').toBeTruthy();
  const auth = { Authorization: `Bearer ${token}` };
  const me = await page.request.get(`${accountsURL}/v1/me`, { headers: auth });
  expect(me.ok()).toBeTruthy();
  expect((await me.json()).display_name).toBe('Ada');
  const accountID: string = (await me.json()).account_ids[0];

  const created = await page.request.post(`${accountsURL}/v1/accounts/${accountID}/sub-accounts`, {
    headers: auth,
    data: { name: 'Shopper', reference: `ui-${Date.now()}` },
  });
  expect(created.status()).toBe(201);
  const made = await created.json();
  const subaccountID: string = made.subaccount.id;
  const { number, expiry, last4 } = made.card;

  const allocated = await page.request.post(`${accountsURL}/v1/sub-accounts/${subaccountID}/allocations`, {
    headers: { ...auth, 'Idempotency-Key': `ui-alloc-${Date.now()}` },
    data: { amount_minor: 1000 },
  });
  expect(allocated.status()).toBe(201);

  // Policy learns the new card from subaccount.created over Kafka, so a tap sent right after the 201 can be declined
  // (response_code 14). Each retry is a new lifecycle and declines are not counted, so the count stays 1.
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

  await page.goto('/account');
  const card = page.locator('.shelf-card', { hasText: 'Shopper' });
  await expect(card).toContainText(`•••• ${last4}`);
  await expect(card).toContainText(/Used Today, \d\d:\d\d/, applied);

  await page.getByRole('link', { name: 'Most active' }).click();
  await expect(card).toContainText('1 transaction this week');

  await page.goto('/sub-accounts');
  const recent = page.getByRole('link', { name: 'Recently used' });
  await expect(recent).toBeVisible();
  await recent.click();
  await expect(page.locator('.trow .name').first()).toHaveText('Shopper');
  expect(problems).toEqual([]);
});
