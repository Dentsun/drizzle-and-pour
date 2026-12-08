---
status: accepted
---

# Interchange inputs: presence and the agent flag

## Context

Decided 2026-12-07 as a planning pick under Denton's delegation, approved with the sprint 5 plan. The rule table in ADR 0088 sorts purchases by card presence and by the agent card range. This ADR fixes where each of those two inputs comes from.

## Considered Options

- **Presence from the API route alone:** rejected. A card network reads the entry mode the message carries, not the route the request came in on.
- **A constant presence per route:** rejected. It hides the value the network actually sends, and it needs a change for every new route.
- **Presence from DE22, stored on the authorization at approval (chosen).**
- **Agent flag from an extra call to the policy service:** rejected. It adds a cross-service call to the day cut, for a fact the card number already carries.
- **Agent flag from the card number's range (chosen).**

## Decision

- Presence comes from the entry mode that the simulator already sends in DE22. A tap sends `071`, which is card present. A payment through the acquirer API sends `081`, which is card not present.
- Presence is stored on the authorization when the authorization is approved.
- A force post has no authorization. It is priced as card present, other.
- The agent flag is true when the card number is in the agent range (ADR 0101). The simulator already keeps the card number on each clearing record, so the cut reads the flag from the record. No call is made.
- Cards issued before ADR 0101 are in the main range, so they get no agent flag.
- The order of the rule table (ADR 0088) does not change.

## Consequences

- A migration adds a presence column to authorizations. Rows that already exist are treated as card present.
- Clearing records need no new column for the agent flag.
- The simulator's DE22 value comes from the stored presence, not from a constant.
