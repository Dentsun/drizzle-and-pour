# dashboard

Demo surface. A bare-bones v0 came in sprint 2 (M2 close-out); the live timeline and the ops view arrive with M5 and M7.

## Job

Server-rendered pages where a customer can sign up, log in, add funds by a simulated bank transfer, choose the account mode and watch an account: a balance moves, a hold appears. It is a thin client of the public REST API and of bank-sim, and holds no state of its own (ADR 0058). The look is the shared design system's Drizzle theme (ADR 0079).

## Interfaces

- **Serves:** HTTP on `DRIZZLE_DASHBOARD_ADDR` (default `127.0.0.1:8092`; `0.0.0.0:8092` in the services stack).

  | Route | Shows |
  | --- | --- |
  | `GET /signup`, `POST /signup` | Sign-up form. The form carries a hidden `idem` field, minted when the page is drawn and sent as `Idempotency-Key`, so submitting it twice (or from two tabs) makes one customer |
  | `GET /login`, `POST /login`, `POST /logout` | Log in and out. The 15-minute JWT from `POST /v1/sessions` is kept in an HTTP-only, same-site cookie whose lifetime is the token's |
  | `GET /account` | Available, with posted minus on hold under it; the Add funds form; the deposit-address switch (and in `usdc_visible` mode the address); a shelf of up to six sub-accounts with the set-aside total; recent activity. Query: `sort` (`newest`, `balance`), `range` (`today`, `7d`, `30d`), `order` (`newest`, `oldest`) |
  | `POST /account/add-funds` | Add funds: `amount` in dollars ($0.01 to $1,000,000.00, two decimals at most) and the hidden `idem` minted when the form was drawn. Sends `POST /v1/transfers` to bank-sim with `Idempotency-Key: addfunds:<idem>`, so a double click, a resubmit or two tabs make one bank transfer, and answers the panel with the transfer as Pending. The page never changes the balance: bank-sim's webhook to accounts-api does, and the next poll shows it. A form without a valid `idem` is 400; a bad amount or a bank that does not answer shows the form again with the same key |
  | `POST /account/mode` | `deposit_address=show` sets `usdc_visible`, `hide` sets `usd` (`PATCH /v1/accounts/{id}`), then 303 to `/account`. The form names the mode it wants, never a toggle |
  | `GET /sub-accounts` | The set-aside total, All, Active and Frozen counts, and each sub-account's Available with its on-hold amount where there is one. Query: `filter` (`all`, `active`, `frozen`), `q` (name contains, up to 100 characters), `sort` (`newest`, `balance`), `show` (20 more per "Show more", up to 200) |
  | `GET /transactions` | Active holds and posted transactions, newest first. Query: `filter` (`all`, `hold`, `done`, `refunds`) |
  | `GET /healthz` | 200 with no session; the image's health check |

  Each data page redraws itself with `hx-trigger="every 2s"`: htmx asks for the page's own URL, query normalised, with an `HX-Request` header and the server answers with the fragment alone. The page's controls are links that htmx turns into the same fragment request (`hx-get`, `hx-target="#live"`, `hx-push-url`), so a choice survives the next poll and a reload. Unknown query values fall back to the defaults. A history restore (`HX-History-Restore-Request`) gets the whole page. When the session is gone (no cookie, or `accounts-api` answers 401) a page request gets 303 to `/login`, and a poll gets an `HX-Redirect: /login` header, so the log-in page is never swapped into the fragment. If `accounts-api` is down or refuses a request, the fragment shows a notice and keeps polling. The Account page's poll replaces only the balance and the activity (`hx-select-oob`), so the sub-account shelf keeps its scroll; the shelf refreshes when a control is used. Every control has a stable id so htmx keeps the keyboard focus across a swap (ADR 0079).

- **Calls:** `accounts-api` over REST (`DRIZZLE_ACCOUNTS_URL`, default `http://127.0.0.1:8090`): `POST /v1/customers`, `POST /v1/sessions`, `GET /v1/me` (the account and the email the top bar shows), `GET` and `PATCH /v1/accounts/{id}`, `GET /v1/accounts/{id}/deposit-address` (in `usdc_visible` mode only), `GET /v1/accounts/{id}/sub-accounts` and `GET /v1/accounts/{id}/transactions`. bank-sim for Add funds only (`DRIZZLE_DASHBOARD_BANK_SIM_URL`, default `http://127.0.0.1:9161`): `POST /v1/transfers`, for the signed-in customer's own account from `/v1/me`, never an ID from the form. The pages use their own JSON structs, never the services' generated code.
- **Events:** None yet.

## Data

None. The session is the cookie; every poll asks `accounts-api` again. The Add funds key lives in the form.

## Run it

`make up STACKS="postgres kafka temporal obs services"`, then open `http://localhost:8092`. Fund an account with Add funds (the balance moves once bank-sim's webhook is applied) or `drizzlectl fund`, tap a card with `drizzlectl tap`, and the hold appears within 2 seconds. Or on the host: `go run ./apps/dashboard/cmd/dashboard` against a running `accounts-api`.

## Failure modes

- **Session over:** the JWT lasts 15 minutes and there is no refresh in v0, so the next poll after that goes to the log-in page.
- **A lost sign-up reply:** the form's key makes a resubmit replay the stored reply. A fresh form has a fresh key, and an email that is already registered is refused ("already registered").
- **Many sub-accounts:** the pages read at most 4 pages of 50 sub-accounts and say when they stopped short. Counts, filter, search, sort and paging run over those.
- **Busy accounts:** the Account page reads at most 5 pages of 200 postings back to the start of its range and says "at least" when it stops short; the Transactions page shows the newest 200.
- **Times** are shown in UTC, and the pages say so.
- **Amounts** are shown as two-decimal USD from integer cents; no floating point is involved.
- **Account mode** (ADR 0090): in `usd` the cardholder view never shows USDC, an address or a transaction hash: the switch reads "Show deposit address", a chain deposit is titled "Deposit", and the deposit address is never asked for. Only the exact mode `usdc_visible` shows the address; a missing or unknown mode counts as `usd`. If the address cannot be loaded the rest of the page still shows. Tests: `TestAccountView_USDMode_NoCryptoFields`, `TestAccountView_UnknownMode_IsTreatedAsUSD`, `TestAccountView_USDCVisible_ShowsTheAddress`, `TestModeSwitch_PatchesTheModeTheFormNames`, `TestModeSwitch_Duplicate`, `TestModeSwitch_Concurrent`.
- **Add funds is one bank transfer per form.** Once bank-sim has the transfer the panel drops the form, so a late second click has nothing to send; "Add another transfer" reloads the page for a new key. The same key with another amount is bank-sim's 409, shown as a message with a fresh key. Tests: `TestAddFunds_Duplicate_OneBankTransfer`, `TestAddFunds_Concurrent_OneBankTransfer`, `TestAddFunds_BalanceUnchangedUntilWebhook`, `TestAddFunds_BankDown_KeepsTheKeyForARetry`, and the Playwright specs in `test/ui/tests/` (`account.spec.ts`, `add-funds.spec.ts`).
- **bank-sim down:** only Add funds is affected; it says the bank did not confirm and keeps the form's key, so sending again cannot make a second transfer.

## Not in v0

Marked with a `shortcut:` comment in `internal/web/`: the Kafka consumer and payment timeline, the operations view, "Connect Allowance", paging of postings, and server-side filtering of sub-accounts. The design's display name, last-used time and weekly counts, card last four, merchant names, and the Connect and Move money buttons wait for the backend (GitHub issues 109 to 113); the page leaves them out rather than show made-up values.

## Generated code and the vendored script

The `internal/web/*.templ` files (`layout`, `auth`, `account`, `subaccounts`, `transactions`) are the source of the pages. `make gen` runs `templ generate` over every `apps/*/internal/web` and `make check-gen` fails when a committed `*_templ.go` differs. The `templ` CLI is installed by `make tools` at the version in `go.mod` (they must match). `internal/web/static/htmx.min.js` is htmx 2.0.11 (`dist/htmx.min.js` of the npm package `htmx.org`, licence 0BSD), SHA-256 `d6fdc75f204e6bdefa99b69bf1e6d4ac69b8a364f77929f45c13476b4000f717`. `static/tokens.css` is the design system's compiled tokens, copied unchanged from the design handoff; `static/style.css` is built on them. `static/fonts/` holds Inter and JetBrains Mono variable fonts under the SIL Open Font License 1.1, with each licence text beside them (`Inter-OFL.txt`, `JetBrainsMono-OFL.txt`). All of it is embedded in the binary; the pages load nothing from another origin. The CSP allows scripts, styles and fonts from the dashboard itself only, and no inline style, so markup carries classes, never `style` attributes.

## Layout

- `cmd/dashboard/`: the binary's entry point.
- `internal/web/`: routes (`web.go`), the accounts-api and bank-sim client (`client.go`), Add funds and the mode switch (`funds.go`), one Go file and one `templ` file per page, shared formatting (`format.go`), the generated `*_templ.go` and `static/`.
