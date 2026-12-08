---
status: accepted
---

# Acquirer token retry resends the stored 0100

## Context

Decided by Denton, 2026-12-07. The acquirer authorize path spends a one-time payment token and stores the authorization in one transaction (ADRs 0050 and 0106). If the request reaches the network but the caller never sees the reply, a retry under the same idempotency key finds the token already spent and answers 422 `token_rejected`, although the sale may have been approved. The sale cannot be retried.

## Considered Options

1. Store the 0100 bytes in the same transaction as the token spend. A retry under the same key while the authorization is `sent` resends the stored 0100 and answers the stored reply. `card-auth` dedupes the resend by STAN (INV-5).
2. Keep 422 `token_rejected`. Rejected: an approved sale becomes unretryable.
3. Reverse on retry. Rejected: it reverses a sale that may have been approved.

## Decision

Option 1. The resend uses the stored bytes, never a rebuilt message, so the STAN and every field match the first send.

## Consequences

- An approved sale can be retried to its stored reply, and a retry never creates a second hold.
- The acquirer response shapes do not change, so the outside merchants' copy of the OpenAPI file needs no update.
- The network-sim README states that the sent message is stored with the token spend.
