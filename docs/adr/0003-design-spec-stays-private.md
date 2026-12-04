---
status: accepted
---

# The design spec stays private

The PRD and v1 spec live outside the repository. The committed files cited it by section number and by its decision, requirement and scenario IDs, so a public reader met references they could not follow. We keep the spec private and make the committed files stand alone: `AGENTS.md` lists the nine money invariants (INV-1 to INV-9), and the ADRs and component READMEs carry the rest of the public record. Committed files cite no other spec IDs.

## Considered Options

- **Commit the spec:** every reference resolves, and the spec and code change in the same pull request. Rejected: the spec stays a private working document.
- **Keep it private and strip the references:** chosen.

## Consequences

When the code must differ from the design, the pull request updates the invariants, ADRs or README it contradicts. The private spec is updated separately, so the public docs and the spec can drift; the component READMEs are what a reader of this repository can rely on.
