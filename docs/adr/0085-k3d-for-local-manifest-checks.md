---
status: accepted
---

# k3d for local manifest checks

## Context

Decided by Denton, 2026-12-07, when he approved adding k3d. Extends ADR 0004, since the local guard hook changes.

The Kubernetes manifests (ADR 0094) need a check that runs on the development machine. Compose does not exercise pods, Secrets, probes or rollouts. The hosted target is k3s, and k3d runs k3s inside Docker, so a local k3d cluster checks the same distribution.

The local guard hook (`scripts/hooks/guard.js`, kept local by ADR 0004) denies `kubectl` as a cloud CLI, so it needs an exception for the local cluster.

## Considered Options

- **Render the overlays only with `kubectl kustomize`:** kept as a step, but not enough. It proves the YAML builds, not that the pods start or that the Secrets resolve.
- **A cluster in the cloud for checks:** rejected. It needs money, an account and cloud commands, which need Denton.
- **k3d, a local k3s cluster in Docker (chosen).** It is the same distribution as the hosted target and runs on the machine that already runs Compose.

## Decision

- k3d is a tool on the development machine. Its cluster is named `drizzle`, so its kubeconfig context is `k3d-drizzle`. k3d names every local cluster's context `k3d-<cluster>`.
- The local guard hook allows `kubectl` only when the command is `kubectl kustomize`, which renders offline, or every `kubectl` call in the command names a context `k3d-<cluster>` with `--context`. Only k3d local clusters carry that prefix, so no cloud cluster matches it.
- The hook also refuses the flags and variables that could point a call at another cluster: `--kubeconfig`, `--server`, `--cluster`, `--user`, `--token`, `-s`, the `KUBECONFIG` variable, and `kubectl config`.
- Every other cloud CLI stays denied, including `helm`.
- The hook change stays local, like the hook itself. Denton installs it: the auto-mode classifier refuses agent edits to safety hooks. Until it is installed, manifest checks render offline with `kubectl kustomize`.

## Consequences

- The hook reads only the command text it is given. A make target that calls `kubectl` must pass `--context k3d-drizzle` on every call; the hook does not read the Makefile.
- The hook is a guard against mistakes, not a security boundary.
- Renaming the cluster changes only the make targets and the context they pass; the hook matches the `k3d-` prefix and needs no edit.
