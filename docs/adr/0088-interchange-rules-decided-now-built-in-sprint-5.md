---
status: accepted
---

# Interchange rules (decided now, built in sprint 5)

## Context

Decided by Denton, 2026-12-07: the rule table below, as proposed. It is decided now so the table is settled before the build, which is sprint 5 work. Amends ADR 0059: the rules mode becomes the default once it is built.

Interchange is the fee the issuer earns from the merchant's side of each purchase. ADR 0059 prices every purchase at one flat rate behind a switch. A card network prices by ticket size, merchant category and card presence, and an agent's own card range has its own rate. A flat rate does not show those differences in the net position.

## Considered Options

- **Keep the flat rate as the rule:** rejected. It cannot separate the cases the net position needs to show.
- **A rule table by agent card, ticket size, merchant category and card presence (chosen).**
- **No interchange:** rejected. It hides the issuer's revenue, which the net position is meant to show.

## Decision

- Rules are checked in this order: agent card, small ticket, category, presence. The first rule that matches applies.
- Agent card (the agent's own card range): 2.50% plus $0.10.
- Small ticket (up to $15.00): 1.55% plus $0.04.
- Grocery (MCC 5411): 1.05% plus $0.10.
- Restaurants (MCC 5812 and 5814): 1.19% plus $0.10.
- Fuel (MCC 5541 and 5542): 1.15% plus $0.25, with the total fee capped at $1.10.
- Card present, other: 1.15% plus $0.15.
- Online, other: 1.65% plus $0.15.
- Fees round half up to the cent and never exceed the purchase amount. A refund takes back the interchange on that purchase, pro rata.
- `network-sim` gets a `rules` mode, which is the default once built. `flat` and `off` stay for tests.
- The README says the rates are modelled, not real.

## Consequences

- Net positions change when the rules are built. The default moves from `off` to `rules` in sprint 5.
- How an agent card is recognised, which card range it sits in, is settled when the build starts.
- Sprint-4 code does not change for this decision.
