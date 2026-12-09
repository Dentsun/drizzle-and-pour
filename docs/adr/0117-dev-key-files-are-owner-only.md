---
status: accepted
---

# Dev key files are owner-only

## Context

Decided by Denton, 2026-12-07. `tools/devca` writes certificates and keys with mode 0644 (a `shortcut:` comment marks it), so any local user can read a service's private key. The keys are dev-only, but a key file should not be world-readable.

## Considered Options

1. Write certificates and keys 0600 in 0700 directories. Containers read them through a one-shot Compose service that copies them into a named volume owned by each service's user, using an image already in the stack.
2. Keep 0644. Rejected: the shortcut is what this record removes.
3. Run containers as the host user. Rejected: it changes every image.

## Decision

Option 1. Windows bind mounts do not enforce POSIX modes, so the mode check runs inside the container, not on the host path.

## Consequences

- Each service's volume holds only its own key and the CA, except that the signer's volume also holds treasury's pair: its health check must present a treasury certificate, because the signer accepts only a client named `treasury`. That is no wider than before, when the signer mounted the whole directory, and a separate probe certificate would still need the `treasury` name.
- A fresh `make up` has one more short-lived container, which exits before the services start.
- The `shortcut:` comment in `tools/devca` is removed.
