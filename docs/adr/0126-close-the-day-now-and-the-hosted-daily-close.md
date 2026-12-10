---
status: accepted
---

# Close the day now, and the hosted demo's daily close

## Context

Decided by the lead, 2026-12-09, with the implementation choices below made in the task. Today a day closes through `drizzlectl close-day` (which cuts the day at network-sim, then calls `CloseDay`) or through the `daily-close` Temporal schedule, which is off unless `DRIZZLE_POUR_CLOSE_SCHEDULE` is set ([ADR 0076](0076-operator-actions-and-the-scheduled-close.md)). The dashboard's ops view ([ADR 0095](0095-ops-view-and-dashboard-basic-auth.md)) can resume and retry a day but cannot close one, and nothing says whether the schedule is on. The hosted demo runs no schedule, so its days stay open until someone closes them.

The schedule's action, `ScheduledClose`, reads its nominal time from the `TemporalScheduledStartTime` search attribute and fails without it, so it cannot be started by hand.

## Considered Options

**How Close the day now runs**
- **A `CloseNow` workflow that shares `ScheduledClose`'s steps, started by a pour ops RPC under `close-now-<nominal time>`:** chosen. Both call one function that cuts the day under `close-day:<nominal time>` and starts `DailyClose` as `daily-close-<date>`. The workflow ID makes the nominal time the idempotency key in Temporal, so concurrent or repeated calls join one run and network-sim is asked once.
- **The RPC cuts the day over HTTP and then calls `CloseDay`:** rejected. The gRPC server would need network-sim's URL and a second copy of the steps, and a cut that has to retry would hold the RPC with nothing to join.
- **Trigger the `daily-close` schedule now:** rejected. There is no schedule where it is off (Compose), and a trigger carries no caller key, so a double click would trigger twice.

**What the ops page shows about the schedule**
- **Pour's `GetCloseSchedule` describes the schedule: none, paused, or on with its next close time:** chosen. It reads Temporal, so it is right even after the setting was removed and the schedule stayed (ADR 0076).
- **The cron string:** rejected. Temporal stores a cron spec as structured calendars and does not hand the string back; pour's own setting may not match what Temporal runs.

**The hosted demo's hour**
- **02:00 UTC:** rejected. The demo reset runs at 02:00: it scales pour to zero, drops the databases and deletes every workflow, so a close at 02:00 would race it and be lost.
- **01:00 UTC, before the reset:** rejected. The settled day would be wiped an hour later.
- **05:00 UTC, after the reset (02:00), Allowance's reset (03:00) and the nightly load (04:00, at most 15 minutes):** chosen. The close settles the load's traffic and the settled day stays on show until the next reset.

## Decision

- Pour gets two ops RPCs behind the ops authentication ([ADR 0104](0104-edge-controls-basic-auth-and-rate-limits.md)). `CloseNow(nominal_time)` starts the `CloseNow` workflow under `close-now-<nominal time>` (whole seconds, UTC, rerun only after a failed run) and waits for the date; it returns the date and `daily-close-<date>` once the close has started. A close of that date already started (an operator's `CloseDay`) counts as done. A call whose deadline passes first answers Unavailable and the run goes on; a retry with the same nominal time joins it. `GetCloseSchedule` answers `scheduled`, `paused` and `next_close_time`.
- `DailyClose`, as a child of either workflow, runs on its parent's task queue.
- The dashboard's `/ops/days` has a Close the day now button whose form carries the nominal time minted when the page was drawn. `POST /ops/days/close` shows the confirm step first (no browser dialog); the confirmed post calls `CloseNow` under the dashboard's in-memory key `ops:close:<nominal time>`, so a double click or 20 concurrent clicks make one call. The page says whether a daily close is scheduled; a failed read says so and the page still renders.
- The hosted deploy files set `DRIZZLE_POUR_CLOSE_SCHEDULE` to `0 5 * * *`: a patch in `deploy/k8s/overlays/hosted` (the VM overlay builds on it) and the `pour` block of the Compose fallback. Not `deploy/k8s/base`, which the local cluster and the hosted check on k3d share, and not `deploy/compose`: their tests and scenarios close days themselves.
- `drizzlectl close-day` keeps its own path.

## Consequences

- An operator closes a day from the browser, and a reload of the page mints a new nominal time, which is a new close of whatever day is then open.
- A page left open shows a nominal time that may already have closed a day: clicking it later returns that day again instead of closing the next one. The outcome names the date, so the operator sees it.
- The hosted demo closes one day a night with no operator.
- Tests: `TestCloseNow_CutsThenStartsDailyClose_ReturnsTheDate`, `TestCloseNow_Twice_OneCutKeyAndOneClose`, `TestCloseNow_CloseAlreadyStartedByAnOperator_CountsAsDone` (Temporal's test suite); `TestCloseNow_StartsTheRunKeyedByTheNominalTime`, `TestGetCloseSchedule_ReportsTheSchedule`, `TestCloseNowAndSchedule_RefuseWithoutCredentials`; `TestCloseNow_Duplicate`, `TestCloseNow_Concurrent`, `TestCloseNow_AfterCloseDay_ReturnsTheSameClose` (integration, against Temporal); `TestOps_CloseNow_Duplicate`, `TestOps_CloseNow_Concurrent`, `TestOps_CloseNow_ConfirmStepCallsNothing`, `TestOps_Days_SayWhetherTheCloseIsScheduled`; `TestHostedOverlay_SchedulesTheDailyCloseAfterTheNightlyJobs`.
