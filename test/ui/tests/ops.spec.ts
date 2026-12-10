import { expect, test, type Page } from '@playwright/test';
import { watchForErrors } from './signup';

// The stack may run the ops view behind basic auth (DRIZZLE_DASHBOARD_OPS_AUTH, user:password); the specs log in with it.
const auth = process.env.DRIZZLE_DASHBOARD_OPS_AUTH ?? '';
if (auth !== '') {
  const at = auth.indexOf(':');
  test.use({ httpCredentials: { username: auth.slice(0, at), password: auth.slice(at + 1) } });
}

const pages = [
  { path: '/ops/days', heading: 'Days' },
  { path: '/ops/money', heading: 'Money' },
  { path: '/ops/exceptions', heading: 'Exceptions' },
  { path: '/ops/timeline', heading: 'Timeline' },
];

for (const { path, heading } of pages) {
  test(`ops page ${path} renders without console errors`, async ({ page }) => {
    const problems = watchForErrors(page);
    await page.goto(path);
    await expect(page.getByRole('heading', { level: 1, name: heading })).toBeVisible();
    await expect(page.getByRole('navigation', { name: 'Ops' })).toBeVisible();
    // A service that is down shows a notice instead of the page's panels.
    await expect(page.getByRole('alert')).toHaveCount(0);
    expect(problems).toEqual([]);
  });
}

// A fresh stack has no blocked day, so the two specs below skip there. A run that seeded one first (for example a close-day
// that blocks on a liquidity shortfall) sets DRIZZLE_UI_EXPECT_BLOCKED_DAY=1, and then a missing blocked day fails them.
const expectBlockedDay = process.env.DRIZZLE_UI_EXPECT_BLOCKED_DAY === '1';

function skipWithoutABlockedDay(date: string | undefined) {
  if (expectBlockedDay) {
    expect(date, 'DRIZZLE_UI_EXPECT_BLOCKED_DAY=1 but /ops/days shows no blocked day').toBeDefined();
  }
  test.skip(date === undefined, 'no blocked day in this stack');
}

// firstResumableDay is the date of a blocked day that offers Resume, or undefined when the stack has none.
async function firstResumableDay(page: Page): Promise<string | undefined> {
  await page.goto('/ops/days');
  const id = await page.locator('button[id^="resume-"]').first().getAttribute('id', { timeout: 1000 }).catch(() => null);
  return id?.slice('resume-'.length);
}

test('a blocked day shows its ways out', async ({ page }) => {
  const date = await firstResumableDay(page);
  skipWithoutABlockedDay(date);
  const row = page.locator(`#day-${date}`);
  await expect(row.getByRole('button', { name: 'Resume' })).toBeVisible();
  const reason = (await row.locator('.status-warn').textContent()) ?? '';
  if (/transfer_failed|transfer_cancelled/.test(reason)) {
    await expect(row.getByRole('button', { name: 'Retry settlement' })).toBeVisible();
  }
  if (/transfer_unverified/.test(reason)) {
    await expect(row.getByRole('button', { name: 'Resolve unverified' })).toBeVisible();
  }
});

test('the confirm step comes before the call, and Cancel goes back', async ({ page }) => {
  const date = await firstResumableDay(page);
  skipWithoutABlockedDay(date);
  const dialogs: string[] = [];
  page.on('dialog', async (d) => {
    dialogs.push(d.message());
    await d.dismiss();
  });
  await page.locator(`#resume-${date}`).click();
  await expect(page.getByRole('heading', { name: `Resume for ${date}?` })).toBeVisible();
  await expect(page.getByRole('button', { name: 'Confirm: Resume' })).toBeVisible();
  await expect(page.locator('#outcome')).toHaveCount(0);
  await page.getByRole('link', { name: 'Cancel' }).click();
  await expect(page).toHaveURL(/\/ops\/days$/);
  expect(dialogs).toEqual([]);
});

// Read-only: it opens the confirm step and cancels, so no day is closed. The schedule line comes from pour's read of
// Temporal, so it names a state rather than saying pour did not answer.
test('Close the day now asks first, and the days page says whether a close is scheduled', async ({ page }) => {
  const problems = watchForErrors(page);
  const dialogs: string[] = [];
  page.on('dialog', async (d) => {
    dialogs.push(d.message());
    await d.dismiss();
  });
  await page.goto('/ops/days');
  await expect(page.locator('#close-schedule')).toHaveText(/^(No daily close is scheduled|A daily close is scheduled)/);
  await page.locator('#close-now').click();
  await expect(page.getByRole('heading', { name: 'Close the day now?' })).toBeVisible();
  await expect(page.getByRole('button', { name: 'Confirm: Close the day now' })).toBeVisible();
  await expect(page.locator('#outcome')).toHaveCount(0);
  await page.getByRole('link', { name: 'Cancel' }).click();
  await expect(page).toHaveURL(/\/ops\/days$/);
  expect(dialogs).toEqual([]);
  expect(problems).toEqual([]);
});

// A fresh stack has no card payment, so the spec below skips there; a run that made one first (an e2e card tap) sets
// DRIZZLE_UI_EXPECT_PAYMENT=1, and then a missing payment fails it.
test('a payment opens from the timeline and names its hops in order', async ({ page }) => {
  const problems = watchForErrors(page);
  await page.goto('/ops/timeline');
  const link = page.locator('a[id^="payment-"]').first();
  const found = (await link.count()) > 0;
  if (process.env.DRIZZLE_UI_EXPECT_PAYMENT === '1') {
    expect(found, 'DRIZZLE_UI_EXPECT_PAYMENT=1 but /ops/timeline lists no payment').toBe(true);
  }
  test.skip(!found, 'no card payment in this stack');
  const lifecycle = (await link.textContent()) ?? '';
  await link.click();
  await expect(page).toHaveURL(new RegExp(`/ops/timeline/${lifecycle}$`));
  await expect(page.getByRole('heading', { level: 1, name: 'Payment' })).toBeVisible();
  const hops = page.locator('li.hop');
  await expect(hops.first()).toContainText('Authorized');
  // A payment refunded on a later day has a second Settled, Paid out and Reconciled, so the order is asserted, not a count.
  const names = await hops.locator('.name').allTextContents();
  const order = ['Authorized', 'Captured', 'Cleared', 'Settled to the network', 'Paid out to the merchant', 'Reconciled'].map((n) => names.indexOf(n));
  expect(order.every((i) => i >= 0), `hops ${names.join(', ')}`).toBe(true);
  expect([...order].sort((a, b) => a - b)).toEqual(order);
  // Compose points the dashboard at network-sim, so the payout hop never says it could not ask.
  await expect(page.locator('main')).not.toContainText(/network-sim did not answer|not connected to network-sim/);
  await page.locator('#back').click();
  await expect(page).toHaveURL(/\/ops\/timeline$/);
  expect(problems).toEqual([]);
});
