---
status: accepted
---

# Clearing scenarios end to end

## Context

M3 ends with scenarios that run on the real stack: a clearing file goes from `network-sim` to `pour`, and the ledger ends up with the right postings and holds. They need three things the earlier tasks did not give them: a way to close a business day from a test and from an operator's terminal, a way to send an incremental authorization, and a way to run on one stack whose business date every close moves on.

The harness starts the services as host processes (ADR 0048), so `pour` and Temporal join that list.

## Considered Options

**How a test closes a day**
- **An exported `apps/drizzlectl/closeday` package that the command and the harness both call:** chosen. A day close is two calls (network-sim cuts the file, `pour` closes the date) and a wait for the batch, and the scenarios should close a day the way an operator does. The harness already imports `apps/drizzlectl/fund` the same way, and the package imports only `gen/` and the standard library.
- **The harness writes its own HTTP call and gRPC wait:** rejected. It would be a second copy of the helper (AGENTS rule 7).
- **The harness runs the `drizzlectl` binary:** rejected. It adds a build step and parses text output to read what the package returns as values.

**How a test sends an incremental authorization**
- **The harness sends the incremental 0100 (DE48 `INC`) to card-auth over ISO 8583 on its own connection:** chosen. card-auth accepts an incremental on the lifecycle `network-sim` opened, the hold becomes one hold of the new total, and a capture against that lifecycle is still queued through `network-sim`.
- **`network-sim` sends it (`auth_type` `INC` with a `lifecycle_id`):** rejected for this task. Its `authorizations` table holds one row per lifecycle, so it needs a table for increments, a message builder, a decision about a timed-out increment and a running total for the acquirer capture cap. That is a feature of the simulator, not of this task. It is the better home if Shop3 or Allowance need incrementals, and then the harness helper goes away.
- **Leave the incremental scenario out:** rejected. The plan names it, and it is the only scenario where a hold has been raised before it is cleared.

**How scenarios share a stack and a business date**
- **Each test funds its own customer and asserts that customer's balance, holds and records; the interchange switch and the fault switches are put back in `t.Cleanup`:** chosen. A close takes every queued record of the open date, but the tests run one after another and each closes what it queued. The checks of a whole day's net (`_Refund` and `_InterchangeOn`) assume nothing else is queued on the open date, so they fail on a long-lived stack where someone queued a capture and did not close the day.
- **A test that proves order independence by moving the date itself:** chosen for `TestScenario_SplitShipment_AfterSevenDayAdvance`, which closes seven empty days before it runs. It does not rely on `TestScenario_HoldExpiry` having run first, so `-run` on it alone proves the same.
- **One stack per test:** rejected. A stack takes minutes to start.

**The hold-expiry day count**
- **Seven closes keep the hold and the eighth expires it:** ADR 0066's arithmetic, asserted on both sides in `TestScenario_HoldExpiry`. The plan's "seven closes; expired" is one close short.

**A way to clear a tip by hand**
- **`drizzlectl capture`:** chosen. The demo check is that `close-day` posts a coffee with its tip, and nothing else on the command line queues a clearing record. It is `POST /v1/captures` and takes the amount as text, like `tap`.
- **Leave it to `curl`:** rejected. The demo would need a second tool.

## Decision

- `apps/drizzlectl/closeday` holds `CutDay` and `Settle`; `drizzlectl close-day [--days N]` and the harness's `CloseDay` call them.
- The harness starts `pour` (so `make test-e2e` also starts Temporal) and has helpers to queue captures, refunds and force posts, switch faults and interchange, and send an incremental.
- `drizzlectl capture --lifecycle ID --amount 5.40 [--final=false]` queues a purchase record on `network-sim`'s open date.
- The scenarios are `TestScenario_Tip`, `_Incremental`, `_SplitShipment`, `_ForcePost`, `_HoldExpiry`, `_Refund`, `_BadControlTotal`, `_InterchangeOn` and `_SplitShipment_AfterSevenDayAdvance`, plus a trial-balance check (INV-2) after them. `_BadControlTotal` also closes the same date again with the fault off, which is what makes a corrected file for a rejected date runnable.

## Consequences

- A full `make test-e2e` moves the business date on by about 26 days. DE15 carries no year, so card-auth picks the one nearest the real clock (ADR 0063); on a stack that is run again and again without `make down`, the date passes half a year from the real clock after about seven runs and hold expiry then lands in the wrong year. `make down` resets the date.
- `close-day` closes whichever date is open and takes no date, so repeating it after a lost reply closes the next day. `closeday.CutDay` can name the expected date; the command passes it for every cut after the first of a run, so a run cannot close a day it did not expect, but it cannot protect a repeated command.
- The incremental helper builds an ISO 8583 message in test code. It goes when `network-sim` can send incrementals.
- The scenarios run against the services stack too (`DRIZZLE_E2E_EXTERNAL=1`), because the harness only needs `pour` on its published port.
