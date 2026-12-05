---
status: accepted
---

# ISO 8583 profile conventions: lifecycle ID, sign-on, reversals, merchant IDs

Decided by Denton, 2026-12-04, within Drizzle's own ISO 8583 profile (built clean-room on `moov-io/iso8583`).

- **Match key.** `network-sim` assigns a 15-digit lifecycle ID, carried in DE62 on every message of a card transaction and on every clearing record. `pour` matches clearing records to holds by it in M3.
- **Sign-on and echo.** `0800` messages (DE70 `001` sign-on, `301` echo) get a `0810` with code `00`. Sign-on is not required before a `0100`. This is a deliberate shortcut: it is marked in the code with the trigger for upgrading it.
- **Reversals.** A `0400` that cannot be parsed gets a `0410` with code `30` (format error). A parseable `0400` always gets `0410` `00`, which keeps reversals idempotent.
- **Merchant IDs.** DE42 is 15 characters, padded with spaces. It is compared trimmed, against the allowed-merchants list and against the acquirer API's merchant IDs.

## Considered Options

- **Match on card, amount and approval code:** needs no custom field, but two same-amount purchases at one merchant are indistinguishable, and incrementals and reversals break it. Rejected.
- **Require sign-on before `0100`:** realistic, and a skipped sign-on after a reconnect would be a chaos case. But it adds per-connection state and a decline code the profile does not define. Deferred.
- **Always answer `0410` with `00`, even for garbage:** one rule, but it acknowledges a message that was never understood. Rejected.
- **Compare merchant IDs with their padding:** exact, but padding mismatches are noise. Rejected.

## Consequences

The profile in `platform/iso8583` gains a `0400` and `0800` spec, pack helpers and length-header framing. `network-sim` and `card-auth` both honour the same profile, so an unmodified third-party message is not a goal.
