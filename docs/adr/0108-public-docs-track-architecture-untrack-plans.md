---
status: accepted
---

# Public docs: track the architecture note, untrack the old milestone plans

## Context

The repository is public. ADR 0005 and `DECISIONS_AND_ARCHITECTURE.md` name `docs/architecture.md` as the home of the diagrams that are not in the README. That file was gitignored and never committed, so the reference was dangling in the public repository.

Two milestone plans, `docs/m1-ledger-plan.md` and `docs/m2-authorization-plan.md`, were tracked. They are working plans for milestones that have shipped. Their steps are unticked and no longer describe the code, so a reader who opens them is misled.

The ADRs, `AGENTS.md`, `GLOSSARY.md`, the design notes under `docs/` and the demo and hosting pages are the public record of the private design spec (ADR 0003). Code comments and component READMEs cite ADR numbers, so the record has to stay readable.

## Considered Options

- **Hide all process documents, including the ADRs.** Rejected. Code and READMEs cite ADR numbers, and the ADRs are the only public account of why the system is built as it is.
- **Keep everything as it is.** Rejected. It leaves a dangling link to `docs/architecture.md` and stale plans in a public repository.
- **Track the architecture note, untrack the two stale plans, keep the rest.** Chosen.

## Decision

- `docs/architecture.md` is tracked. Its diagrams are checked against the code, and its milestone-order and decision-ID sections are removed, because committed files do not cite spec IDs (ADR 0003).
- `docs/m1-ledger-plan.md` and `docs/m2-authorization-plan.md` are untracked and added to `.gitignore` and `.dockerignore` beside the other working plans.
- Every other tracked document stays tracked: `docs/adr/`, `AGENTS.md`, `GLOSSARY.md`, `DECISIONS_AND_ARCHITECTURE.md`, `docs/ledger-design.md`, `docs/scenarios.md`, `docs/hosting.md` and `docs/demo-script.md`.
- The README, `DECISIONS_AND_ARCHITECTURE.md` and `docs/architecture.md` do not link to or tell a reader to open a gitignored file. Accepted ADRs that still name such a file are left as written, because their decisions are unchanged; they are listed for a follow-up.

## Consequences

- Readers get the diagrams and the decision log from the repository alone.
- The two plans stay in git history but are no longer tracked. Their decisions are recorded in the ADRs and the decision log.
- A new working plan needs its own line in `.gitignore` and `.dockerignore`; the ignore files match by name.
