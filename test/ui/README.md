# UI tests

Browser tests for the dashboard, written with Playwright (ADR 0086). They load the same pages a visitor sees and fail the way a visitor would notice: a page that does not render, a console error, a chain address on screen.

## Rules

- Tests use the public dashboard URL, and accounts-api's public REST API only for what the dashboard cannot do yet (creating a sub-account), with the signed-in customer's own token. They never call internal gRPC. The simulators are called only for what a visitor never does (a merchant tapping a card: `readside.spec.ts`).
- A test that needs a customer signs up with a unique email. No test writes to a shared database.
- Each repository tests its own pages. The cross-app purchase journey lives in the shop's repository.

## Run

The dashboard must be running (the services stack serves it on port 8092):

```sh
make up STACKS=chain
DRIZZLE_CHAIN_RPC_URL=http://anvil:8545 make up STACKS="postgres kafka temporal obs chain services"
make test-ui
make down STACKS="postgres kafka temporal obs chain services"
```

`make test-ui` runs `npm ci` and then `npx playwright test` in this folder. It is not part of `make test`; it runs at the end-of-stream Docker pass.

| Variable | Effect |
| --- | --- |
| `DRIZZLE_UI_BASE_URL` | Dashboard address. Default `http://127.0.0.1:8092`. |
| `DRIZZLE_UI_ACCOUNTS_URL` | accounts-api address, for the sub-account `move-money.spec.ts` creates. Default `http://127.0.0.1:8090`. |
| `DRIZZLE_UI_NETWORK_SIM_URL` | network-sim address, for the card tap `readside.spec.ts` sends. Default `http://127.0.0.1:8091`. |
| `DRIZZLE_UI_EXPECT_BLOCKED_DAY` | `1` makes the ops specs fail, not skip, when `/ops/days` shows no blocked day. Unset by default. |
| `DRIZZLE_UI_EXPECT_PAYMENT` | `1` makes the ops payment spec fail, not skip, when `/ops/timeline` lists no card payment. Unset by default. |
| `PW_HEADED=1` | Open the browser so the run can be watched. |
| `DRIZZLE_DASHBOARD_OPS_AUTH` | `user:password` the ops specs send as basic auth; the same value the dashboard was started with. |

A failed test keeps a trace in `test-results/`; open it with `npx playwright show-trace <trace.zip>`.

## Setup

- `@playwright/test` is pinned to 1.65.2 (no range) and `package-lock.json` is committed. Node 20 or newer (the `engines` field of the lock and of `package.json`; tested on 24.13.1).
- The browser is not installed by the repo. On a new machine run `npx playwright install chromium` once in this folder; the build must match the pinned version.

## Tests

| File | Checks |
| --- | --- |
| `tests/smoke.spec.ts` | The sign-in page renders, logs no console error and shows no chain address or hash (`0x` followed by 8 or more hex digits). |
| `tests/account.spec.ts` | A new customer in `usd` mode sees no USDC word and no chain address or hash on the account and transactions pages, and the "Show deposit address" switch. Showing it shows a `0x` address (the same one after a reload); hiding it removes it. Needs treasury and the signer (the chain and services stacks). |
| `tests/add-funds.spec.ts` | Add funds: a double click shows one Pending transfer, the balance rises by the amount once when bank-sim's webhook is applied, and stays there; "Add another transfer" gives a fresh form that adds again; a bad amount is refused and sends nothing. Needs bank-sim. |
| `tests/subaccount-create.spec.ts` | New sub-account from Sub-accounts and from the Account shelf: a sub-account made with $10.50 moved in (a double click makes one, the Created notice survives the page's polls, Available falls to $14.50); an empty one; an opening amount the main balance cannot cover keeps the sub-account and says `insufficient_funds`; a bad amount keeps the form; the same form posted twice makes one sub-account. Needs bank-sim. |
| `tests/balance-strip.spec.ts` | The Account balance strip: Available, Total and Pending from the summary, with the 14-day sparkline in the hero and the Move money link beside Add funds (Total stays $25.00 when $10.50 moves into a sub-account and Available falls to $14.50); each "i" (Available, Total, Pending, set aside) opens and closes with a click, Enter, Space, Escape and a click elsewhere with no console (CSP) error; an open popover survives two polls. Needs bank-sim. |
| `tests/move-money.spec.ts` | Move money on the Sub-accounts tab, after Add funds and a sub-account created through accounts-api: $10.50 in and $4.00 back leave the sub-account at $6.50 and Available at $18.50; a double click moves once (the sub-account and the set-aside total stay at $10.00 across later polls); more than the main balance holds shows `insufficient_funds`, keeps the typed amount across polls and moves nothing. Needs bank-sim. |
| `tests/readside.spec.ts` | What accounts-api learns from card events: sign-up with the name Ada shows "Ada" in the top bar (`.who-name`); after Add funds, a sub-account created through accounts-api and $10.00 allocated, a card tap through network-sim (retried until approved, since policy learns the card over Kafka) shows `•••• <last four>` and "Used Today, hh:mm" on the Shopper shelf card within 20 s, "1 transaction this week" under Most active, and the Sub-accounts tab's "Recently used" link keeps Shopper first. Needs the services stack with Kafka and network-sim. |
| `tests/ops.spec.ts` | The four ops pages (`/ops/days`, `/money`, `/exceptions`, `/timeline`) render with their tabs, no notice and no console error. When the stack has a blocked day: its row offers Resume (and Retry or Resolve unverified for a transfer block), and Resume opens an in-page confirm step that calls nothing until confirmed, with Cancel going back. Without a blocked day those two are skipped and say so, unless `DRIZZLE_UI_EXPECT_BLOCKED_DAY=1`, which makes a missing blocked day a failure (set it when the run seeded one first). A card payment on the timeline opens its page (`/ops/timeline/<lifecycle>`), which names Authorized first and then the settled, paid-out and reconciled hops, and Back returns to the timeline; skipped on a stack with no payment unless `DRIZZLE_UI_EXPECT_PAYMENT=1`. Logs in with `DRIZZLE_DASHBOARD_OPS_AUTH` when it is set. |
| `tests/signup.ts` | Not a spec: signs up a customer with a unique email (and an optional display name), and collects console errors. |
