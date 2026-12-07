---
status: accepted
---

# Kustomize layout and Secrets

## Context

Decided by Denton, 2026-12-07: the Kustomize manifests move into this sprint and are verified on k3d (ADR 0085). The layout and the Secrets approach are the planner's detail, approved with the plan on the same day.

The hosted target runs the same images as Compose. The manifests need one copy of each workload, plus two environments that differ in a few places: the local cluster includes Anvil, and the hosted one does not. Secret values must never reach a file that could be committed.

## Considered Options

- **Helm charts:** rejected. A templating language on top of YAML that the Compose file does not need. Kustomize patches stay plain YAML.
- **A separate manifest set per environment:** rejected. The copies drift apart.
- **A base with two overlays, `local` and `hosted` (chosen).**
- **Sealed Secrets:** rejected. It adds a controller to the cluster and a dependency that would need its own ADR.
- **Secrets created by a make target from the environment and the dev certificates (chosen).**

## Decision

- `deploy/k8s/base` holds every workload, with images pinned to the tags Compose uses.
- `deploy/k8s/overlays/local` targets k3d. It includes Anvil and the token deployment job.
- `deploy/k8s/overlays/hosted` targets k3s. It has no Anvil and is a placeholder until the hosted sprint.
- `make k8s-secrets` creates Secrets with `kubectl create secret` from environment variables and the dev certificates. No secret value appears in a manifest.
- Certificates are Secrets created by the same target (ADR 0083).

## Consequences

- The local overlay is verified on k3d in this sprint. The hosted overlay is not applied until sprint 5.
- A test greps `deploy/k8s` for secret values, and another checks that the local overlay renders.
- The operator sets the Secret values in the environment before running `make k8s-secrets`.
