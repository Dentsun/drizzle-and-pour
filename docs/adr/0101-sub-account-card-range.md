---
status: accepted
---

# Sub-account card range

## Context

Decided 2026-12-07 as a planning pick under Denton's delegation, approved with the sprint 5 plan. The rule table (ADR 0088) prices an agent's card at its own rate. The network has to know that card from the card number alone. ADR 0042 gave every card the same prefix, `999942`. This ADR gives sub-account cards a second prefix.

## Considered Options

- **A flag that the policy service sets on each clearing record:** rejected. It needs a call on the day cut, and it is state that must survive a restart. A card-number range needs neither.
- **A second prefix of the same shape (chosen).**

## Decision

- Sub-account cards are issued from the prefix `999943`. The number is 16 digits with a Luhn check digit, the same shape as a `999942` card.
- Main cards keep the prefix `999942`.
- Cards already issued keep the main range. They are not agent cards and use the ordinary rules.
- No migration is needed. The demo resets every night, and dev databases are reset, so no old card has to be moved.
- This ADR supersedes the single-prefix part of ADR 0042. The rest of ADR 0042 stands, including the HMAC rule for stored card numbers and the one-time reply that carries the number.

## Consequences

- The network recognises an agent's card from its number alone, with no extra call.
- A card issued before this change stays in the main range and is priced as an ordinary card. This is accepted because the demo data resets.
- The range is a constant in the platform PAN package. The Luhn check and the HMAC are unchanged.
