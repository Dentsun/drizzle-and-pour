---
status: accepted
---

# network-sim redials card-auth and never resends what it cannot prove was lost

## Context

`network-sim` dialled card-auth once at start-up. `iso8583-connection` v0.9.0 does not reconnect: after a drop every `Send` returns `ErrConnectionClosed`, so a card-auth restart left every later tap timed out until `network-sim` restarted too. This was the known gap recorded when the simulator was built (ADR 0048). The library has handlers for a closed or failed connection but no redial, and its `Send` can return `ErrConnectionClosed` or a timeout for a message that was already written, so the simulator cannot tell whether the issuer saw it.

## Considered Options

- **A `Redialer` in `platform/iso8583`, dialling on first use and after a drop; the next `Send` uses the new connection:** chosen. No background goroutine and nothing to stop; start-up no longer waits for card-auth.
- **A background loop that redials as soon as the close handler fires:** the same result, with a goroutine, a lifecycle and a race between the loop and `Send`, for a gain of one dial's latency on the first tap after a restart.
- **Redial and resend a failed 0100 in the same call:** rejected. A 0100 that failed because the connection closed may have been placed (a hold exists), so a resend under the same STAN is a duplicate for card-auth to dedupe and a resend under a new STAN is a second hold.
- **Leave the timeout reversal to one attempt:** rejected. After a drop the first attempt usually meets a closed connection, so the reversal that releases a hold placed just before the drop would be lost whenever card-auth is down for a moment.

## Decision

`iso8583.Redialer` has the `Send` of `Client`. It dials on the first `Send` and on the first `Send` after the connection closed, and returns `ErrClosed` (also for a refused dial) without resending. `network-sim` uses it in place of the start-up dial, which is deleted.

A 0100 in flight at a drop ends as it ends after any lost reply: the authorization is stored `timed_out`, the API stores that reply, and the timeout reversal follows. The reversal's retry loop now treats a closed connection like a timeout: the same 0400 (same STAN and DE7) is sent again, up to the same three attempts, with `Options.RetryPause` (default one second) between attempts after a closed connection. If every attempt fails the reversal stays `unanswered`, as before, and card-auth's own deadline void is the backstop. Nothing is ever resent under a new STAN, and an explicit merchant reversal with no live connection now also ends as an unanswered reversal instead of an error.

## Consequences

card-auth can restart under a running simulator. A tap sent while card-auth is down, or racing the drop, ends as a stored `timed_out` reply and the next one after the restart succeeds; the race with the first tap after a restart is the library's, not closed by this change. A call during an outage takes up to two retry pauses longer. Concurrent callers queue on one mutex: a dial that succeeds is shared, but after a failed dial each waiting caller dials in turn, and the library's connect timeout is a fixed 10 seconds that ignores the caller's context. A caller whose context has already ended when its turn comes returns without dialling, so a blackholed address delays at most the callers that are still within their deadline. `Close` takes the same mutex, so a `Close` during a dial in progress waits for it, up to the same 10 seconds. `Send` forgets a connection that returned `ErrClosed`, because the library marks a connection closing before its `Done` channel closes and the next `Send` would otherwise be handed the dying connection. The control API no longer returns `issuer_unavailable` (503), since no simulator path reports a closed connection to it any more; a repeat of `POST /v1/reversals` under the same key replays the stored `timed_out` reply and sends nothing. The fake issuer in `networksimtest` gains `Stop` and `Restart` on the same address for tests.
