---
status: accepted
---

# Agent loop: Docker only at checks, not for a task's whole life

Amends ADR 0068, point 5 and its "Stream shape" option: a heavy task no longer holds the machine-wide Docker lock while it is built and reviewed. The same change applies to shop3 and allowance, which follow 0068 through their ADRs 0035 and 0039.

Decided by Denton, 2026-12-06 ("fix this bottleneck ... avoid docker until we actually need to check things"), two hours into the sprint-3 run.

## Context

Under 0068 a task marked heavy took the global Docker lock before its build started and kept it through the gate, both reviews, every fix cycle and the ship step: hours, for a Compose run of minutes. A heavy task waiting for the lock also held one of its stream's lanes, so tasks that never touch Docker sat idle behind it. Two hours into sprint 3, Allowance's two Docker-free tasks were waiting behind three heavy ones, and Drizzle had three heavy tasks queued behind one brief.

## Options considered

- **Keep 0068's shape and raise the lane count:** rejected. More lanes would fill with heavy tasks waiting on the same lock.
- **Take a lane only after the lock:** rejected. That fixes the idle lanes, but it still serializes every heavy task's build and review, which use no Compose stack.
- **Docker only at checks (chosen):** builders, fixers and reviewers never start a Compose stack. They write the Compose-level tests and run only unit tests and focused testcontainers tests. A short "Compose check" step, after the gate, takes the lock, runs just that task's Compose-level tests and tears the stack down. A failure there becomes a blocker for the fix cycle, and the check runs again after the fix. The end-of-stream pass still runs every suite once.

## Decision

1. In `.sprint/workflows/sprint-loop.workflow.js` a task never holds the Docker lock. Only the Compose check of a heavy task and the end-of-stream suites take it.
2. The builder reports which Compose targets and test patterns the check must run. The check runs only those, leaves nothing running, and never deletes a volume it did not create.
3. A task marked `done: true` (shipped in an earlier launch of the same sprint) is skipped and counts as finished for `needs`, `after` and the suites. A stopped run is relaunched with its shipped tasks marked done, not with `resumeFromRunId`.
4. Lanes go from two to three per stream for Drizzle and Allowance.

## Consequences

- More testcontainers runs overlap (up to seven builders at once). If the 12 GB machine starts to swap or tests time out under load, lower the lanes first.
- A fix made after the Compose check passed, for a review finding, is not re-checked in Compose until the end-of-stream pass. A Compose regression from a review fix shows up there, on the stream tip.
- The Compose check trusts the builder's list of targets; a missing entry means that test first runs at the end of the stream.
