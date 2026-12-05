---
status: accepted
---

# Agent create, update and close

Decided for M2 task 2.4. The agent path is real from M2 (ADR 0032): `accounts-api` creates an agent with its ledger sub-account, spender record and card, changes its rules, freezes it and closes it. Allocation, return, card replacement, listing agents and agent transactions, and client tokens come with task 2.11. Until then the routes take a customer token.

**Create (`POST /v1/accounts/{id}/agents`)** is keyed by the account and `external_ref`, not by an `Idempotency-Key` header (a header is accepted and ignored). Step 1 inserts the `agents` row as `pending` and commits, with a fingerprint of the normalized request: the same `external_ref` with a different body is 409 `idempotency_conflict`. Steps 2 to 5 then run in one transaction under a row lock on the agent: the ledger's `CreateAccount` for `customer:<account>:agent:<agent>` (keyed by the code), the card, the opening allocation (`PostTransaction` of type `agent_allocate` with key `alloc:<agent>:open`), and the activation with `agent.created` in the outbox. A concurrent request waits on the lock and then sees the finished agent. If the transaction fails (the ledger is down, the commit fails), the pending row stays, nothing else does, and the next request for the same `external_ref` finishes the agent from the start of step 2. Every step is repeatable: the ledger calls are keyed by code and key, and the card and event only exist once the transaction commits.

A refused opening allocation (`INSUFFICIENT_FUNDS` in the ledger's error detail, never the message) is not an error: the agent is created with a zero balance and the reply's `allocation.status` says `refused`. Any other ledger failure is 503 `ledger_unavailable` and rolls the transaction back.

The reply is 201 with the agent and its card, number included. A repeat of a finished agent is 200 with the stored state and the card without a number, the same trade as ADR 0042. The create reply carries the allocation result rather than a balance; `GET /v1/agents/{id}` has the balance.

**Update (`PATCH /v1/agents/{id}`)** changes limits, lists and expiry and freezes or unfreezes. It locks the row, and a patch that changes nothing writes nothing: no version bump and no event, so repeating or racing identical patches is safe. A change raises `version` and writes `agent.updated` in the same transaction. A pending, closing or closed agent is 409 `invalid_state`. Expiry can be moved but not removed (a JSON `null` is not told apart from an absent field by the generated types); removing it is a shortcut to lift when a client needs it.

**Close (`DELETE /v1/agents/{id}`)** marks the agent `closing` (declined like frozen) and writes `agent.updated`; repeating it changes nothing. A `pending` agent is 409 `invalid_state`: a create that failed after the opening allocation posted has no ledger account recorded, so closing it would skip the return and strand the funds. The owner repeats the create, which finishes the agent, and then closes it. A job runs every minute in the service (`Server.CloseAgents`): an agent is ready when its sub-account has no active hold and a balance that is not negative. The job then, in one transaction, posts `agent_return` for the whole posted balance with key `return:<agent>:close` (nothing when the balance is zero), closes the card, marks the agent `closed` (`where status = 'closing'`) and writes `agent.updated` with no card. An agent with active holds or a negative balance stays `closing` and is looked at again; the main balance is never moved automatically. A row another replica is closing is skipped, so any number of replicas give one return and one event.

## Considered Options

- **One transaction for all five steps, no committed pending row:** simpler, but the spec's `pending` state and its resume-from-the-step-reached would never be visible, and the agent ID would have to be derived from the reference. Rejected for the spec's flow with a committed first step.
- **Commit after each step:** a card committed before the opening allocation would lose its number on a crash and publish nothing, and every step would need its own recovery rule. Rejected for one locked transaction over steps 2 to 5.
- **An `Idempotency-Key` header on agent create:** the spec keys it by `external_ref`, which survives a client that forgets its key. Rejected.
- **Close in the request instead of a job:** holds can outlive the request, and the spec has the job. Rejected.

## Consequences

An agent create holds one database connection and the agent row lock for up to two ledger calls (each bounded at 3 seconds). A crash between the allocation and the commit leaves the allocation posted and the agent pending; the retry's allocation replays by key. Same `external_ref` with a retry that changes the opening amount would reuse the first key and be refused by the ledger, which a request fingerprint already prevents. Until 2.11 an owner cannot add funds to an agent after creation. An agent that owes (a clearing took its sub-account below zero) stays `closing` until someone tops it up, which the owner can only do through 2.11's allocation route.
