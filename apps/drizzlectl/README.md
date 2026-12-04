# drizzlectl

Operator CLI. Milestones M2 onward, polished in M7.

## Job

A thin client over the public API, the simulators' control APIs and the ops gRPC of `pour` and `recon` (`CloseDay`, `ResumeDay`, `ResolveException`). It holds no logic of its own.

## Interfaces

- **Serves:** Commands: sign up, issue card, fund, every card scenario, close day, status.
- **Calls:** `accounts-api`, `network-sim`, `bank-sim`, `pour` and `recon` ops gRPC (behind basic auth when hosted).
- **Events:** None.

## Data

None.

## Failure modes

- Every acceptance scenario is also a `drizzlectl scenario <name>` command.

## Layout

- `cmd/drizzlectl/`: the binary's entry point.
- `internal/`: code private to this component. Nothing outside this folder can import it.
