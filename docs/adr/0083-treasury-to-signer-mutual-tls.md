---
status: accepted
---

# Treasury-to-signer mutual TLS

## Context

Decided by Denton, 2026-12-07. Only the treasury-to-signer link uses mutual TLS, the dev CA comes from a make target, and the code uses the standard library only. Closes the backlog item in ADR 0073 for this link.

`treasury` asks `signer` to sign transactions, and `signer` holds the keys. Neither side presented transport credentials. ADR 0073 listed mutual TLS or a caller token as backlog. Signing requests move money, so anyone who can reach the signer's port can ask for a signature, and the signer's allow-list is the only check.

## Considered Options

- **Keep the link plaintext and rely on the private network:** rejected. Anything on that network can reach the signer, and the backlog item stays open.
- **A shared caller token over TLS:** rejected. TLS alone does not prove who is calling. A bearer token travels with each request and can leak through logs or configuration.
- **Mutual TLS on this link only (chosen).** Both ends present certificates from one dev CA, and the signer accepts only a client certificate whose name is `treasury`.
- **A service mesh:** rejected. It brings a control plane and its own dependency, for one link.

## Decision

- Only the treasury-to-signer link is mutual. Other internal links stay plaintext inside the private network, and the top-level README says so.
- `platform/mtls` uses the standard library only. The signer requires and verifies a client certificate. The treasury client verifies the signer's certificate against the CA. The signer accepts a client whose DNS name is `treasury`.
- `tools/devca` is a Go command using the standard library. It creates the CA and the leaf certificates. `make certs` writes them to `deploy/certs/dev`, which is git-ignored, and it refuses to overwrite an existing CA.
- Hosted certificates are Kubernetes Secrets, created by the same make target and rotated by hand.
- A plaintext connection is refused, not downgraded. Health probes present the certificates too.

## Consequences

- A certificate that expires, or a CA that is replaced, stops signing until it is renewed. Rotation is manual.
- No new dependency. `tools/devca` is code in this repository.
- The Go tests cover the verification rules. A Compose check proves that a plaintext connection to the signer is refused.
