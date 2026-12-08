---
status: accepted
---

# Hosting target

## Context

Decided by Denton, 2026-12-07: k3s on Oracle's free ARM VM, with the same Compose file behind Caddy as the fallback, and a Hetzner ARM VPS only if Oracle fails within a week of trying. Denton approves that spend at the point it arises. Vercel is rejected.

The hosted demo has to run Postgres, Kafka, Temporal, the chain scanner and the signer. Serverless functions cannot hold those long-running processes or their disks, and the other two repositories also need long-running workers. The hosted build is sprint 5 work. This ADR records the target and its fallbacks now, so the sprint-4 manifests are written for the right platform.

## Considered Options

- **Vercel:** rejected. Serverless functions cannot run Postgres, Kafka, Temporal, the scanner or the signer.
- **k3s on Oracle's free ARM VM (chosen):** no running cost, one node, Kubernetes manifests in `deploy/k8s`, and ingress and TLS from k3s's built-in Traefik.
- **The same Compose file on the Oracle VM behind Caddy:** the fallback if k3s does not fit. It runs the same images with less machinery.
- **A Hetzner ARM VPS:** the second fallback, used only if Oracle fails within a week of trying. It costs money, so Denton approves it when the point arrives.

## Decision

- The hosted demo runs on k3s on Oracle's free ARM VM.
- If k3s does not fit, the same Compose file runs on the VM behind Caddy.
- A Hetzner ARM VPS is used only if Oracle fails within a week of trying, and only with Denton's approval of the spend.
- Vercel is not used.
- Denton creates the cloud account during sprint 4. The hosted build is sprint 5 work; nothing is deployed in sprint 4.
- The hosted hostname defaults to an `sslip.io` name built from the VM's address. A domain can replace it later.

## Consequences

- Sprint-4 manifests are verified locally on k3d (ADR 0085), and the hosted overlay is a placeholder until sprint 5 (ADR 0094).
- Any cloud command needs Denton's go-ahead. The local guard keeps cloud CLIs denied.
- The free VM's availability is outside the project's control, which is why the fallbacks are written down now.
