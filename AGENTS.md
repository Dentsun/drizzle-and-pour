# Rules for coding agents

These rules apply to every change, by a person or an agent.

1. The design spec is kept outside this repository (ADR 0003). The invariants below, the ADRs and the component READMEs are its public record: if the code must differ from them, update them in the same pull request and say why.
2. Regression rule: when you hit a bug, first write a test that fails because of it, then fix it, then keep the test. The pull request names that test.
3. Never weaken, skip or delete an invariant test (INV-1 to INV-9) to make a change pass.
4. One milestone task per pull request. A task is done when its tests pass, lint and tests are green, and the component README is current.
5. Every new mutating endpoint ships with a duplicate-request test and a concurrent-request test.
6. No new dependency or container without an ADR in `docs/adr/`.
7. Before writing a helper, test harness or fake, search `platform/` and the sibling packages. A second copy goes into `platform/` with the differences as parameters (`platform/pgtest` is the example); never copy another service's helper.

## Money invariants

Each holds at all times and has a test and a runtime check.

| ID | Invariant |
| --- | --- |
| INV-1 | Every ledger transaction balances: total debits equal total credits. |
| INV-2 | Across all accounts, total debit balances equal total credit balances (the trial balance is zero). |
| INV-3 | Ledger entries are append-only. A mistake is corrected by a new reversing transaction, never by an update or delete. |
| INV-4 | The authorization path can never take available funds below zero. Only clearing and ACH returns can. |
| INV-5 | The same idempotency key always yields the same result and at most one effect, in every service. |
| INV-6 | A hold ends in exactly one final state: captured, reversed or expired. Captured amounts are posted exactly once. |
| INV-7 | There is at most one on-chain transfer per transfer intent, and at most one confirmed settlement transfer per business day. |
| INV-8 | Customer balances are fully backed: total customer liabilities are at or below USDC held plus bank funds plus funds in transit. |
| INV-9 | Ledger asset balances equal the outside world (chain and bank) after each reconciliation, or an exception exists that explains the gap. |

## Boundaries

- A service imports only `platform/`, `gen/` and its own `internal/`. Services never import each other; they talk by gRPC or events.
- Simulators (`sims/`) and apps (`apps/`) never import a service's code. They use its public interfaces like any outside client.
- A service reads only its own database.
- Money is `int64` minor units with a currency code. No floats.

## Context and command output

Each agent works from its brief and the code it touches. The brief is the stream brief plus the task's section of the plan, and a separate task brief only when the task opts in (ADRs 0053 and 0068).

- Coders do not read the shared sprint log or the whole spec. They read the stream brief (at most 8 KB) and their task's section of the plan; the spec only through that section or an excerpt in a task brief.
- Reviewers judge a change from `git diff --stat`, the changed files and the task's section of the plan (or its task brief, if it has one).
- Search before reading: grep for the name or line, then read only the range needed with an offset and limit. Do not `cat` a file longer than about 300 lines.
- Run `go test` quietly. Use `-v` only to inspect a failure. Tail or filter long logs, for example `docker compose logs --tail 200` and errors only.
- Review a diff with `git diff --stat` first, then per-file diffs. Do not run `git log -p` over a whole history.
