---
status: accepted
---

# Hosted deployment on one k3s node

## Context

Decided 2026-12-07 as the lead's picks under Denton's delegation, approved with the sprint 5 plan. The target and its fallback are set in ADR 0084. This ADR records how the hosted stack is installed and kept running. Denton supplies the VM, the keys and the accounts. Agents test the install with a dry run and stubs. They never run it against a real host.

## Considered Options

- **A container registry (GHCR):** rejected. It needs a registry token, and agents must not handle a token.
- **Helm charts:** rejected. The local guard denies `helm`. Kustomize keeps the layout that ADR 0094 chose.
- **One umbrella Kustomize root that lists the other repos as remote bases:** rejected. Kustomize refuses paths outside its root without a load flag. Each repo owns its manifests, and the install script applies them in order.
- **Redeploy from scratch each night:** rejected. A redeploy wipes persistent volumes and needs the whole stack back. A guarded reset keeps the cluster and the connectors.
- **Build the images on the VM and import them (chosen).**

## Decision

- One k3s node on the VM. The install script downloads the pinned k3s binary and checks its sha256 before it runs. It refuses an unverified binary.
- The images are built on the VM from the three repository checkouts and imported into containerd. There is no registry.
- The Drizzle overlay (`deploy/hosted`) sits on the base in `deploy/k8s` (ADR 0094). Each other repo ships its own overlay. The convention (namespace, host names, Secret names, ingress path ownership) is in `docs/hosting.md`.
- The install script applies the Drizzle overlay first, then each app's overlay, then waits for the pods to be ready.
- `make hosted-secrets` generates the secret values into a gitignored file on the operator's machine. The install copies that file to the VM with mode 0600, and creates the Kubernetes Secrets from it. No secret value appears in a manifest.
- The nightly demo reset and the nightly load run as CronJobs. The reset refuses to run without its confirm value, and it drops only the demo databases.
- The host name is one input to the install script. The default host name is set in ADR 0084.

## Consequences

- Nothing is pushed to a registry, so no registry token exists. Image builds take place on the VM.
- The VM install is the one step agents cannot test. Everything before it is tested on k3d.
- A failed CronJob shows in the Job logs on the VM.
