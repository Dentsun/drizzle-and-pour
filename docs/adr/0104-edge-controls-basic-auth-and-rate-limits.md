---
status: accepted
---

# Edge controls: basic auth and rate limits

## Context

Decided 2026-12-07 as the lead's picks under Denton's delegation, approved with the sprint 5 plan. Once the apps are public, some control paths must not answer without a password. The sign-up and log-in routes need a limit that behaves the same on the VM and on a laptop.

## Considered Options

- **Traefik basic auth in front of the gRPC ports:** rejected. The in-app check works the same for `drizzlectl` on the VM and on a laptop, and Compose needs no proxy for it.
- **Traefik rate limit:** rejected. Caddy has no built-in rate limit, so Compose and the cluster would behave differently.
- **Checks and limits in the services themselves (chosen).**
- **Basic auth on the acquirer API:** rejected. The payment flow calls that API from the shop's browser page, so it stays public.

## Decision

- Traefik basic auth (a middleware) covers Temporal UI and network-sim's control paths. Those are every `/v1/` route except `/v1/acquirer/`.
- The acquirer API stays public.
- The ops gRPC of `pour` and `recon` has no ingress. The service checks basic auth itself (`platform/opsauth`). It compares the password in constant time against a stored SHA-256 digest. If auth is required and no password is set, the service refuses to start.
- `make hosted-secrets` prints the generated basic-auth password once, to the operator's terminal. It is written nowhere else.
- Sign-up is limited by a token bucket per client IP. Log-in is limited per client IP and per email address.
- The client IP comes from `X-Forwarded-For` only when the request comes from a trusted proxy. Otherwise the peer address is used.
- The dashboard's ops pages keep their own basic auth (ADR 0095). The hosted setup must set it.

## Consequences

- Each service that holds a limiter runs as one replica, because the counts live in memory.
- The limits are tested in the code, so they hold the same way on Compose and on the cluster.
- The digest is unsalted SHA-256. That is acceptable only because `make hosted-secrets` generates a random password. A password a person chooses would need a slow hash.
- The public limit values are not yet tested against real traffic. `docs/hosting.md` lists them as untested.
