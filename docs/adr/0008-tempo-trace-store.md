---
status: accepted
---

# Tempo as the trace store

Traces are stored in Grafana Tempo. It sits in the same Grafana stack as the metrics and dashboards, and it fits the memory budget of about 512 MB shared with Prometheus and Grafana.

## Considered Options

- **Jaeger:** a standalone UI and one more thing to run beside Grafana. Rejected.

## Consequences

The memory measurement in the observability step can reopen this: if the stack does not fit the 12 GB node, Tempo is the first thing dropped on the hosted node, and a new ADR supersedes this one.
