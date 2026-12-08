---
status: accepted
---

# Parallel test binaries: a bounded pool close and a token image per build

## Context

Two test-harness failures showed up in the sprint-4 release CI.

- **Pool close.** `pgtest.Pool` closes each pool with `t.Cleanup(p.Close)`. In puddle v2.2.3, `Pool.Close` waits until every acquired connection is returned. A test that fails because its pool deadlocked (ADR 0106) therefore hung in cleanup for the rest of the test timeout, and the failure never reached the report.
- **Token image.** `platform/anviltest` builds `drizzle-anviltest-contracts:latest` in each test binary. `make test-int` runs `go test -p 4`, so several binaries build the same tag on one daemon at the same time. In the failing run, `platform/anviltest` built the image and its container create then answered `No such image: drizzle-anviltest-contracts:latest`. The other binaries that build it passed and print nothing when they pass, so the CI log shows only the failing one.

The hypothesis that testcontainers' Ryuk reaper removes the image is refuted by the module source (v0.44.0). With `KeepImage` set, testcontainers applies no session labels to a built image, so Ryuk has nothing to match. The only image removal is in `Terminate`, and only when `KeepImage` is off. The exact trigger of the missing tag is not confirmed. Three binaries built the image concurrently on a local daemon and passed, but that image already existed.

## Considered Options

For the pool close:

1. Bound the wait: close in a goroutine and stop waiting after 10 seconds (chosen). A passing test waits as before. A deadlocked one reports its failure.
2. Build a pool outside `pgtest` for the one deadlock test. That copies a helper, which AGENTS.md forbids.
3. Make every pool close asynchronous. That changes every service's tests for a case only deadlocks produce.

For the token image:

1. A tag per build, `drizzle-anviltest-contracts:<uuid>`, with `KeepImage` off, so the build's own container's `Terminate` removes its image (chosen).
2. Keep the shared `latest` tag and `KeepImage` on (the old code). Parallel builds share one tag and nothing removes images, so the tag is only moved, not removed, by any code path in this repo.
3. A shared tag with `KeepImage` off. Rejected: `Terminate` would untag the image another binary is using, which is the hazard in the report.
4. A file lock around the build. Another moving part for a build that already caches its layers.

## Decision

Option 1 for the pool close and option 1 for the token image.

## Consequences

- A test whose pool is still held at cleanup fails in at most 10 seconds plus the cleanup, not at the package timeout. The close goroutine may outlive the test; it has nothing left to wait for.
- Each run leaves no image behind on a normal exit, so local disk stays bounded. A crashed run can leave one image; that is the only growth.
- The layers that download solc and compile are kept by the build cache, which is expected to keep rebuilds quick. This is not measured.
- Whether the shared tag caused the missing-image failure is unconfirmed. The change removes the only state the parallel binaries shared on that path.
- Regression test: `TestBuildTag_IsUniquePerBuild` (platform/anviltest). With a constant `latest` tag it fails with `builds share the tag "latest" and "latest"`. The pool-close bound is exercised by `TestAcquirer_Authorize_TwoKeysOneToken_OneWinsOnTwoConnections`, which fails within 40 seconds on the old code instead of hanging.
