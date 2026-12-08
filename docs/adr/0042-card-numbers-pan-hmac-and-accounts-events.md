---
status: accepted (the single card prefix superseded in part by ADR 0101)
---

# Card numbers, the PAN HMAC and the accounts events

Decided for M2 task 2.4, on Denton's delegation of dependency and design picks. `accounts-api` issues cards and publishes what `policy` needs to know about them (ADR 0031), so the card number, its stored form and the event shapes have to be fixed here, because `card-auth` and `pour` must compute the same bytes.

**Card numbers.** 16 digits: the synthetic prefix `999942`, nine random digits and a Luhn check digit, drawn from `crypto/rand` (`platform/pan`). The number appears only in the reply that issued the card. Expiry is `YYMM`, the issue month plus three years. A number that collides with another card's HMAC is replaced by a new draw (`insert ... on conflict (pan_hmac) do nothing`).

**What is stored.** `HMAC-SHA256(key, number)` and the last four digits, nothing else. The key is `DRIZZLE_PAN_HMAC_KEY` (required, at least 32 bytes), used as the variable's own bytes, not hex- or base64-decoded. The message is the 16 digits as ASCII. The stored and published value is the 32 raw bytes (`bytea`, protobuf `bytes`); hex is only for people. `card-auth` and `pour` hash the number they read from a message or a clearing record with `platform/pan.Hash` and the same key, and look the result up as raw bytes. The test vector in `platform/pan` came from an independent HMAC implementation.

**A replay never has the number.** An idempotency key stores the reply that was sent, so storing a card issue's reply would store the number. The stored reply omits it: the first reply carries the number and a replay (or a duplicate that waited on the key) returns the same card without it. A client that loses the first reply issues another card. Agents behave the same way (ADR 0043).

**Idempotency scope.** `idempotency_keys` gains a `scope` column and its primary key becomes `(scope, key)`. Sign-up uses the scope `signup`. An authenticated route uses the token's customer, the route and the resource it names, so one customer's key never meets another's, and no sign-up key can be made to equal a scoped key (a prefix on the key string could). The claim, the work and the stored reply still share one transaction (ADR 0040).

**Events.** Payloads are in `proto/drizzle/events/v1/accounts.proto`, inside the `drizzle.events.v1` package with the other events, wrapped in the Envelope by `platform/outbox.Enveloped`, written in the same transaction as the change.

| Event | Topic aggregate | Key |
| --- | --- | --- |
| `account.created` (sign-up) | `account` | account ID |
| `card.created`, `card.updated` (customer cards only) | `card` | card ID |
| `agent.created`, `agent.updated` | `agent` | account ID |

`card.created` and `card.updated` carry the whole card: its account ID, the ledger account ID, the HMAC, last four, expiry, status, both limits and the blocked categories, so `policy` builds its spender from the event alone. The limits are set when the card is issued (50000 per transaction and 200000 per day, in minor units) and change only through `PATCH`, so `policy` need not invent defaults. An agent's card never publishes a card event: the agent events carry the card's HMAC and expiry, which keeps one spender per card number. The card routes answer 404 for an agent's card. `traceparent` comes from the request's span (a `traceparent` header on the request is joined, else a new trace starts), so the Kafka header carries the trace.

**Connector.** `deploy/compose/debezium/outbox-accounts.json` captures `public.outbox` of the `accounts` database with its own slot (`debezium_accounts`), publication and topic prefix. `make connector` takes `CONNECTOR_NAME` and `CONNECTOR_FILE`; `make connectors` registers both. The outbox table must exist before the connector is registered, so run the migrations first.

## Considered Options

- **Store the card number encrypted (or in the stored reply) so a replay can return it:** a recoverable number needs a data key and a PCI-style review for a portfolio project. Rejected; a lost number costs one more card.
- **Hex or base64 for the stored and published HMAC:** easier to read, but every consumer would have to agree on a text form and compare strings. Rejected for raw bytes, which both Go and Postgres compare directly.
- **Prefix the idempotency key with the customer instead of a scope column:** no migration of the primary key, but a crafted sign-up key could equal a scoped key. Rejected.
- **Defaults set in `policy` on `card.created`:** the event would carry no limits, and `PATCH` changes would need a second event shape. Rejected; the event carries the limits.
- **An `Idempotency-Key` on `PATCH /v1/cards/{id}`:** the rule is that every mutating endpoint takes one, but a patch is naturally idempotent (a patch that changes nothing writes no event) and a key would cost a stored reply per call. Rejected, with a known trade-off: a late retry of patch A that arrives after patch B applies A again and reverts B.
- **Card events for agent cards as well:** two spenders for one number. Rejected (ADR 0031).

## Consequences

Anyone who rotates `DRIZZLE_PAN_HMAC_KEY` makes every issued card unfindable, so rotation needs a re-hash with the old numbers, which are not kept; v1 has one key for the life of the demo. The key is shared by three services through the environment, so a copy error shows as "card unknown" (code 14) on every tap. A client that times out after the server committed a card issue or an agent create has no way to read the number again. Old idempotency keys are never deleted (the shortcut from ADR 0040 stands).
