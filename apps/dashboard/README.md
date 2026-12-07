# dashboard

Demo surface. A bare-bones v0 came in sprint 2 (M2 close-out); the live timeline and the ops view arrive with M5 and M7.

## Job

Server-rendered pages where a customer can sign up, log in and watch an account: a balance moves, a hold appears. It is a thin client of the public REST API and holds no state of its own (ADR 0058).

## Interfaces

- **Serves:** HTTP on `DRIZZLE_DASHBOARD_ADDR` (default `127.0.0.1:8092`; `0.0.0.0:8092` in the services stack).

  | Route | Shows |
  | --- | --- |
  | `GET /signup`, `POST /signup` | Sign-up form. The form carries a hidden `idem` field, minted when the page is drawn and sent as `Idempotency-Key`, so submitting it twice (or from two tabs) makes one customer |
  | `GET /login`, `POST /login`, `POST /logout` | Log in and out. The 15-minute JWT from `POST /v1/sessions` is kept in an HTTP-only, same-site cookie whose lifetime is the token's |
  | `GET /account` | Posted, held and available balance, and the total held by sub-accounts (the sum of every sub-account's held balance) |
  | `GET /sub-accounts` | Each sub-account with its status and its posted, held and available balance |
  | `GET /transactions` | Active holds and posted transactions, newest first |
  | `GET /healthz` | 200 with no session; the image's health check |

  Each data page redraws itself with `hx-trigger="every 2s"`: htmx asks for the same URL with an `HX-Request` header and the server answers with the fragment alone. When the session is gone (no cookie, or `accounts-api` answers 401) a page request gets 303 to `/login`, and a poll gets an `HX-Redirect: /login` header, so the log-in page is never swapped into the fragment. If `accounts-api` is down or refuses a request, the fragment shows a notice and keeps polling.

- **Calls:** `accounts-api` only, over REST (`DRIZZLE_ACCOUNTS_URL`, default `http://127.0.0.1:8090`): `POST /v1/customers`, `POST /v1/sessions`, `GET /v1/me`, `GET /v1/accounts/{id}`, `GET /v1/accounts/{id}/sub-accounts` and `GET /v1/accounts/{id}/transactions`. The pages use their own JSON structs, never the service's generated code.
- **Events:** None yet.

## Data

None. The session is the cookie; every poll asks `accounts-api` again.

## Run it

`make up STACKS="postgres kafka temporal obs services"`, then open `http://localhost:8092`. Fund an account with `drizzlectl fund`, tap a card with `drizzlectl tap`, and the hold appears within 2 seconds. Or on the host: `go run ./apps/dashboard/cmd/dashboard` against a running `accounts-api`.

## Failure modes

- **Session over:** the JWT lasts 15 minutes and there is no refresh in v0, so the next poll after that goes to the log-in page.
- **A lost sign-up reply:** the form's key makes a resubmit replay the stored reply. A fresh form has a fresh key, and an email that is already registered is refused ("already registered").
- **Many sub-accounts:** the pages read at most 4 pages of 50 sub-accounts and say when they stopped short.
- **Amounts** are shown as two-decimal USD from integer cents; no floating point is involved.
- In USD account mode the cardholder view never shows USDC, addresses or transaction hashes.

## Not in v0

Marked with a `shortcut:` comment in `internal/web/web.go` and `client.go`: the Kafka consumer and payment timeline, buttons that drive the simulators, the operations view, "Connect Allowance", and paging of postings and sub-accounts.

## Generated code and the vendored script

`internal/web/views.templ` is the source of the pages. `make gen` runs `templ generate` over every `apps/*/internal/web` and `make check-gen` fails when the committed `views_templ.go` differs. The `templ` CLI is installed by `make tools` at the version in `go.mod` (they must match). `internal/web/static/htmx.min.js` is htmx 2.0.11 (`dist/htmx.min.js` of the npm package `htmx.org`, licence 0BSD), SHA-256 `d6fdc75f204e6bdefa99b69bf1e6d4ac69b8a364f77929f45c13476b4000f717`. Both are embedded in the binary; the pages load nothing from another origin.

## Layout

- `cmd/dashboard/`: the binary's entry point.
- `internal/web/`: routes, the accounts-api client, `views.templ`, the generated `views_templ.go` and `static/`.
