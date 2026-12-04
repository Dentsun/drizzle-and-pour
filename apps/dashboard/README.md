# dashboard

Demo surface. Milestone M7.

## Job

Server-rendered web pages: the cardholder view and the ops view.

## Interfaces

- **Serves:** HTTP pages with live updates over server-sent events.
- **Calls:** Cardholder view: the public REST API. Ops view: read-only gRPC on `ledger`, `pour`, `recon`, plus the `pour` and `recon` ops actions.
- **Events:** Consumes events from Kafka to push live updates to the browser.

## Data

None of its own.

## Failure modes

- In USD account mode the cardholder view never shows USDC, addresses or transaction hashes.

## Layout

- `cmd/dashboard/`: the binary's entry point.
- `internal/`: code private to this component. Nothing outside this folder can import it.
