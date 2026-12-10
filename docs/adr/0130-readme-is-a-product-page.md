---
status: accepted
---

# The README is a product page; reference material moves to docs/

## Context

The root README had grown into 239 lines. It opened with why the project is interesting, then ran through the layout, what v1 covers, the demo steps, hosting, the checks, the milestones and what is out of scope. All of it was accurate. Most of it was not what a first-time reader needs: what the project is, whether it is safe to run, how it works at a glance and how to start it. The disclaimer that it is testnet and local only was a single sentence in the second paragraph.

On 2026-12-10 Denton asked for the README to read like the page of a polished open-source tool: what it is, how it works at a high level, a few diagrams, simple setup steps and what it can do today.

## Considered Options

1. **Move the reference material to `docs/reference.md` and `docs/development.md` (chosen, Denton 2026-12-10).** The README keeps the product page: a title and tagline, a testnet-and-local-only callout, what it is, the capabilities that work today, how it works with the three diagrams, a quick start, the ecosystem, the documentation links, the stack and the licence. `docs/reference.md` holds what each service, simulator, app, interface and setting is, what v1 covers and what it leaves out, and the notes on what the overview diagram does not draw. `docs/development.md` holds the layout, the tests and checks, the demo script notes, hosting pointers, the contributing rules and the milestone list. Nothing accurate is deleted.
2. **Collapsible sections in the README.** Rejected: `<details>` blocks keep one long file, hide content from search and from anchor links, and the page still opens with a wall of headings.
3. **Trim the README hard and drop the reference.** Rejected: the layout, the check targets and the hosting pointers are true and used, and the docs test covers them only while they exist in a file it reads.

## Decision

- The README follows this order: title and tagline, the callout, what it is, capabilities, how it works (the two-path table, the system overview, the tap and the day close), quick start, the ecosystem, documentation, stack, licence.
- The callout reads: "Testnet and local only. Not for mainnet or real money. Built as a personal experiment: everything runs locally on Anvil and simulated networks today; live testnet deployment is the next phase."
- The system overview, tap and day-close diagrams stay in the README, so ADR 0005 stands. The paragraphs that list what the overview leaves out moved to `docs/reference.md`, and the README links to them.
- The recruiter-style "Why it is interesting" section and the milestone narrative are dropped. The factual milestone table moved to `docs/development.md`.
- `test/docs` reads `docs/reference.md` and `docs/development.md` as well, so every `make` target and `DRIZZLE_` variable they name must exist.

## Consequences

- The README is about 200 lines, most of them diagrams and the quick start. A reader reaches the callout, the capabilities and the first command without scrolling past the layout or the checks.
- The reference pages must be kept current with the code. The docs test catches a stale `make` target or variable in them, not a stale description.
- A link to a README heading that moved now points at the new page. The repository had no such link outside the README itself.
- The capabilities list is a claim about what works today and is edited when a feature lands. The detailed per-feature claims stay in the component READMEs.
