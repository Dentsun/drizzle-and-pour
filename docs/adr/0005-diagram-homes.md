---
status: accepted
---

# Where the diagrams live

The README gained a system overview and the tap and day-close flows, while the working architecture notes already held other Mermaid diagrams. Two homes with no stated split meant a boundary change could update one copy and leave the other stale. The README holds the system overview and the two flows; the architecture notes hold the rest. A change to a service boundary or schema updates whichever diagram shows it, in the same pull request.

## Considered Options

- **README only:** one home, but the README would grow with diagrams most readers don't need.
- **README and the architecture notes, split by diagram:** chosen.
