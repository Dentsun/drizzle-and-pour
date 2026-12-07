---
status: accepted
---

# The design system and the new dashboard front end

## Context

Asked for by Denton, 2026-12-06: a shared design handoff for Drizzle, Allowance and Shop3 (tokens, two variable fonts, a brand book and screen files for Account, Sub-accounts, Transactions and Log in) is to be ported into each app. The dashboard (ADR 0058) was a bare-bones `templ` and htmx app with a 17-line stylesheet, plain tables and no theme. It keeps its rules: server-rendered, reads only `accounts-api`, embeds its own `static/`, loads nothing from another origin, and sends a CSP with `style-src 'self'` (no inline style).

The screens assume data the backend does not have yet (a display name, a sub-account's last use, card and per-week counts, merchant names, money actions). The port must not invent any of it.

## Considered Options

**Stylesheet**
- **Extend the old `style.css`:** rejected. Its colours, sizes and element selectors fight the tokens, and two sources of truth would drift.
- **Replace it with a small stylesheet on the tokens:** chosen. `tokens.css` is copied unchanged from the handoff and loaded first; `style.css` holds only layout and component classes that read `var(--…)`. The few screen colours without a token (the amber hold tint, the frozen card ground, the segmented-control track) are named once at its top.

**Interactions (shelf sort, activity range and order, filter chips, search, Show more)**
- **Client-side JavaScript (or a framework):** rejected. A second rendering path, a build step, and state the server cannot see; the CSP and ADR 0058 rule it out.
- **htmx fragment requests with query parameters:** chosen. Each control is a plain link (it works without JavaScript) that also carries `hx-get`, `hx-target="#live"`, `hx-push-url` and `hx-sync="#live:replace"`. The handler parses the query against a whitelist and the live box polls that normalised URL, so the 2-second poll keeps the choice. The search box is `hx-preserve`, so a poll does not wipe what is being typed. A history restore gets the whole page.

**Fonts**
- **System fonts only:** rejected. The type scale is set for Inter's metrics.
- **Vendor the two variable `woff2` files:** chosen. Inter and JetBrains Mono are under the SIL Open Font License 1.1; the licence texts sit beside the files in `static/fonts/`. The CSP gains `font-src 'self'`, its only change; without it the browser refuses the fonts.

**Data the screens assume**
- **Fill the gaps with placeholders:** rejected. Never invent data.
- **Leave out what does not exist, compute what can be computed, and file the rest:** chosen. `GET /v1/me` gains the customer's `email` (customer tokens only) for the top bar. Counts, filter, search, sort, paging and the activity range run in the page handlers over data they already read, with `shortcut:` comments. Display name, last use and weekly counts, card last four, merchant names and the money actions are GitHub issues; smaller items are on the next-phase backlog.

## Decision

- `apps/dashboard/internal/web/static/` holds `tokens.css` (copied from the handoff), `fonts/` (Inter and JetBrains Mono variable fonts with their OFL-1.1 texts) and a new `style.css` built on the tokens.
- `<html data-theme="drizzle">`. One `templ` file per page group: `layout`, `auth`, `account`, `subaccounts`, `transactions`.
- Every interaction is an htmx fragment request with query parameters; motion is CSS only, 150 ms ease-out, off under `prefers-reduced-motion`. Icons are inline SVG.
- The brand book's rules win over a screen file where they differ: section titles sit in a header band with an icon chip; status is plain text; money in is green with a plus and money out dark red with U+2212, holds included; one balance equation (posted minus on hold is available); tabular figures throughout; glass only on the top bar and the hero balance card.
- The Account page no longer shows the total held by sub-accounts; sub-account money, holds included, sits in each sub-account's own ledger account and is shown on the Sub-accounts tab.
- Every control a swap replaces has a stable id (`sort-balance`, `range-7d`, `filter-active`, `show-more`), because htmx puts the focus back after a swap only on an element with an id.
- The Account page's poll replaces the hero balance, the activity panel and the cards inside the sub-account shelf (`hx-swap="none"` with `hx-select-oob="#hero,#activity,#shelf:innerHTML"`); the shelf element itself stays, so its sideways scroll survives. A failed call answers `HX-Reswap: outerHTML` with a notice that replaces the whole box, and its poll redraws the whole box once `accounts-api` is back.

## Consequences

- The fonts add about 87 KB to the binary. Their licence travels with them; the files must not be renamed without updating `tokens.css`.
- The fonts are not yet in `docs/deps.md` or the spec's decisions table; that is on the next-phase backlog.
- Pages now read more: the Account page reads activity (up to 5 pages of 200 postings for its range) on every poll.
- The shelf's cards refresh on every poll with the rest of the page; its sideways scroll is kept because only the cards inside it are swapped.
- `GET /v1/me` has a new optional field. Allowance reads `/v1/me` with an API client's token and never gets it, so nothing changes for it.
- Allowance and Shop3 port the same handoff under their own ADRs; the token names are shared, the theme values differ.
