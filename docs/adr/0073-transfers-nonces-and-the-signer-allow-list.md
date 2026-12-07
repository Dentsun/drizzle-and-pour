---
status: accepted
---

# Transfers, nonces and the signer's allow-list

## Context

Decided by Denton, 2026-12-06. `treasury` is the only chain client and `signer` the only key holder. A transfer must happen at most once per intent, and the daily settlement at most once per day (INV-7), through crashes, retries and reorgs.

Ethereum nonces are strict: if a nonce is allocated and then never used, every later transaction from the address waits behind it, and settlement hangs. `signer` can refuse a request (a recipient not on its list, an amount over the cap), so an allocated nonce can end up with nothing signed for it. The HSM's ECDSA signatures are randomized, so signing the same transaction twice gives two different valid signatures and two different hashes.

## Considered Options

**When the nonce is allocated**
- **Write the intent row first, allocate the nonce under a row lock, track every attempt's hash:** chosen. A retry finds the intent and its nonce; a restart looks up receipts by every stored hash.
- **Allocate at submit time from the chain's pending nonce:** rejected. Two submitters race for the same nonce, and a crash after signing loses track of which nonce a signed transaction used.

**What happens to a nonce the signer refused**
- **Cancel it with a zero-value transfer from treasury to itself on the same nonce, and open an exception:** chosen. The nonce is used, the next transfer proceeds, and an operator sees why.
- **Leave the gap:** rejected. Every later transfer would wait forever.

**What the signer may sign**
- **Three decoded shapes only:** chosen. A USDC `transfer` to an approved recipient under the cap; a `transferWithAuthorization` whose authorization pays treasury; the zero-value self-transfer with no data. Anything else is refused.

**A repeated signing request**
- **Idempotent by request key: a repeat returns the stored signature:** chosen. Signing again would give a different hash for the same intent.

## Decision

- `treasury` writes the intent row before signing, allocates the nonce under a row lock, and records every attempt's hash.
- A transfer refused by `signer` is cancelled with a zero-value self-transfer on the same nonce (key `cancel:<intent_key>`), plus an exception.
- `signer` allows three shapes: a USDC `transfer` to an approved recipient under the cap; `transferWithAuthorization` whose authorization pays treasury; the zero-value self-transfer with no data.
- Signing is idempotent by request key (`<intent_key>:<attempt>`): a repeat returns the stored signature and is never signed again.
- `treasury` reports failures as a `transfer.failed` event.

## Consequences

- A restart resubmits the stored raw transaction; it never signs again for the same attempt.
- A refused transfer costs one zero-value transaction's gas.
- The signer stores every signature it returns, keyed by request.
- Only the network keeps other services away from `signer`; mutual TLS or a caller token is backlog.
