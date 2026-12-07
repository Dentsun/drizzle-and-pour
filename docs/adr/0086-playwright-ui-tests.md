---
status: accepted
---

# Playwright UI tests

## Context

Decided by Denton, 2026-12-07: Playwright tests that can be watched in VS Code. The editor extension and the browser installed on the development machine are for watching runs, not project dependencies.

The dashboard has forms and an ops view whose double-submit and confirm-step behaviour API tests cannot see. Each repository tests its own pages. The cross-app purchase journey lives in the shop's repository.

## Considered Options

- **Playwright, one copy per repository, pinned to an exact version (chosen).** Each repository tests its own pages.
- **One browser suite for all three apps in this repository:** rejected. It makes this repository's suite depend on other apps' pages. The purchase journey crosses the shop, so it lives there.
- **No browser tests:** rejected. Double submits and confirm steps are browser behaviour, and handler tests miss them.

## Decision

- `@playwright/test` is pinned to exactly 1.65.2 in `test/ui`, with the lock file committed. No version range.
- The Chromium build for that version is installed on the development machine, not in the repository.
- `make test-ui` runs the suite. It is not part of `make test`, and it runs at the end-of-stream Docker pass.
- The tests use only the public dashboard URL. They never call internal gRPC or the simulators.
- Each test that needs a customer signs up with a unique email and does not write to a shared database.
- The package is a new dependency. Its entry goes into `docs/deps.md` in the same change, and `docs/environment.md` records the browser and the Node version the lock needs.

## Consequences

- Browser tests are slower than unit tests and need the dashboard running, so they cannot run in `make test`.
- Upgrading Playwright means a new pin, a new browser install and a full run of the suite.
