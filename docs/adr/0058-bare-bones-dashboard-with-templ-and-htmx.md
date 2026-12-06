---
status: accepted
---

# Bare-bones dashboard with `templ` and htmx

Decided by Denton, 2026-12-05 (sprint 2 planning). It adds two dependencies, recorded below, and follows Allowance's page stack (allowance ADR 0020).

## Context

Denton wants to see a card payment happen: a balance moves, a hold appears. The first dashboard has to be very simple and cheap, and be replaced later by something richer. Allowance already renders its pages with `templ` and htmx, and Shop3 will use the same for its own pages, so one stack serves three repositories.

## Options considered

- **No dashboard, `drizzlectl status` only:** cheapest, but nothing to look at during a demo. Rejected; both are wanted.
- **A single-page app (React or similar):** richer, but adds a Node toolchain, a build step and a second language for a page that shows three numbers. Rejected.
- **Plain `html/template` with a meta refresh:** no new dependency, but a different stack from Allowance and Shop3, and no partial updates. Rejected.
- **`templ` and htmx, polling every 2 seconds:** the stack the other two repositories use; server-rendered, no build step beyond `templ generate`. Chosen.
- **A Kafka consumer and live timeline now:** the right end state, but a database, a consumer and a read model for a first page. Deferred.

## Decision

`apps/dashboard` serves server-rendered pages: sign up and log in, the account (posted, held, available, and the total held by agents), the agents with each sub-account's balance and status, and a list of holds and postings, newest first. Pages refresh with `hx-trigger="every 2s"`. The dashboard reads only `accounts-api` over REST and holds no state of its own; one login per session.

Not in this version, and marked with a `shortcut:` comment: the Kafka consumer and payment timeline, buttons that drive the simulators, the operations view, and "Connect Allowance".

**Dependencies this ADR brings in:**

- `github.com/a-h/templ`, library and code generator. The CLI is pinned at v0.3.1020 and installed by `make tools` into `./bin`; the library in `go.mod` is the same version, because templ requires the two to match. v0.3.1020 is the newest release that declares Go 1.25 (as chosen in allowance ADR 0020). `make gen` runs `templ generate`, and the generated `_templ.go` files are committed.
- htmx 2.0.11, vendored as `apps/dashboard/internal/web/static/htmx.min.js` (`dist/htmx.min.js` of the npm package `htmx.org`, licence 0BSD), SHA-256 `d6fdc75f204e6bdefa99b69bf1e6d4ac69b8a364f77929f45c13476b4000f717`, the same file Allowance vendors. It is embedded with `go:embed`; no page loads anything from another origin.

Both get a row in `docs/deps.md` when the dashboard task lands.

## Consequences

- Polling every 2 seconds is simple and a little wasteful; it is acceptable for a demo and not for many users.
- The dashboard cannot show anything `accounts-api` does not expose. A timeline needs the consumer that was deferred.
- Three repositories now share a page stack and one pinned `templ` version; a Go toolchain bump moves all three.

## Revisit when

The payment timeline, the operations view or the Allowance connection is built (M5 or M7), or the workspace moves to a newer Go version and `templ` can be bumped.
