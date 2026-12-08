---
status: accepted
---

# Caddy as the Compose fallback's front

## Context

Decided by Denton, 2026-12-07. If k3s does not fit on the VM, the same Compose stack runs behind Caddy (ADR 0084). This ADR records the Caddy container itself. AGENTS.md rule 6 needs an ADR for every new container.

## Considered Options

- **Standalone Traefik:** rejected. It does the same job, but its auth and TLS configuration is longer than Caddy's for one host.
- **Caddy (chosen).** Automatic HTTPS and `basic_auth` in a short configuration file.

## Decision

- Caddy runs as a pinned container in front of the Compose stack. The image tag is pinned in the Compose file. It is never `latest`.
- Caddy provides automatic HTTPS for the hosted name, and `basic_auth` for the same control paths the cluster protects (ADR 0104). The acquirer path stays public.
- The list of protected paths is written once. A test checks that the Caddy file and the cluster's ingress list the same paths.
- On the Compose host, the system cron runs the nightly reset and load.

## Consequences

- Caddy has no rate limit, so the limits stay in the services (ADR 0104).
- The path list must be kept in step with the cluster's ingress. The test catches a drift.
- HTTPS certificate issuance for the hosted name is untested until it runs on the VM.
- The container needs a line in the local environment file.
