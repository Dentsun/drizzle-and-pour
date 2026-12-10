import { expect, test, type Page } from '@playwright/test';
import { signUp, watchForErrors } from './signup';

// Balances change on the page's 2-second poll; Add funds also waits for bank-sim's webhook.
const applied = { timeout: 20_000 };

async function addFunds(page: Page, amount: string, shown: string): Promise<void> {
  await page.getByLabel('Amount in dollars').fill(amount);
  await page.getByRole('button', { name: 'Add funds' }).click();
  await expect(page.locator('#hero .t-figure-xl')).toHaveText(shown, applied);
}

test('the strip shows Available, Total and Pending, and Total follows the sub-accounts', async ({ page }) => {
  const problems = watchForErrors(page);
  await signUp(page);
  await expect(page.locator('#hero .t-figure-xl')).toHaveText('$0.00');
  await expect(page.locator('#strip-total')).toHaveText('$0.00');
  await expect(page.locator('#strip-pending')).toHaveText('$0.00');
  // The 14-day line is inline SVG inside #hero, so it draws with no CSP error and each poll redraws it.
  await expect(page.locator('#hero').getByRole('img', { name: 'Main balance over the last 14 days' })).toBeVisible();
  await expect(page.locator('#move-money-link')).toHaveAttribute('href', '/sub-accounts');

  await addFunds(page, '25.00', '$25.00');
  await expect(page.locator('#strip-total')).toHaveText('$25.00', applied);

  // Money moved into a sub-account leaves Available and stays in Total.
  await page.goto('/sub-accounts/new');
  await page.getByLabel('Name').fill('Groceries');
  await page.getByLabel('Opening amount in dollars').fill('10.50');
  await page.getByRole('button', { name: 'Create sub-account' }).click();
  await expect(page).toHaveURL(/\?notice=created$/);
  await page.goto('/account');
  await expect(page.locator('#hero .t-figure-xl')).toHaveText('$14.50', applied);
  await expect(page.locator('#strip-total')).toHaveText('$25.00');
  await expect(page.locator('#tip-total')).toHaveText(/main balance and 1 sub-account, including payments not cleared yet/);
  expect(problems).toEqual([]);
});

for (const name of ['available', 'total', 'pending', 'setaside']) {
  test(`the ${name} i control opens and closes with the mouse and the keyboard, with no CSP error`, async ({ page }) => {
    const problems = watchForErrors(page);
    await signUp(page);
    const button = page.locator(`#info-${name}`);
    const tip = page.locator(`#tip-${name}`);
    await expect(tip).toBeHidden();

    await button.click();
    await expect(tip).toBeVisible();
    await button.click();
    await expect(tip).toBeHidden();

    await button.focus();
    await page.keyboard.press('Enter');
    await expect(tip).toBeVisible();
    await page.keyboard.press('Escape');
    await expect(tip).toBeHidden();

    await button.focus();
    await page.keyboard.press('Space');
    await expect(tip).toBeVisible();
    await page.mouse.click(1, 1); // a click elsewhere closes it too
    await expect(tip).toBeHidden();
    expect(problems).toEqual([]);
  });
}

test('an open popover survives the 2-second poll', async ({ page }) => {
  await signUp(page);
  await page.locator('#info-total').click();
  await expect(page.locator('#tip-total')).toBeVisible();
  await page.waitForTimeout(4500); // two polls replace #hero
  await expect(page.locator('#tip-total')).toBeVisible();
});
