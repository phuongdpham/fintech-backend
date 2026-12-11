# gateway-svc — charter (outbound interbank transfer orchestration)

## Purpose

`gateway-svc` is the external payment orchestration boundary of the platform. It keeps `ledger-svc` free of external bank rail concerns (switch APIs, ambiguous timeouts, manual intervention) while preserving strict double-entry guarantees.

## Scope

`gateway-svc` orchestrates **outbound interbank transfers (`outbound_bank_transfer`)** only.

- **Service boundary:** interacts with `ledger-svc` exclusively via gRPC (`libs/go/proto-gen/fintech/ledger/v1.LedgerService`).
- **2-phase account model:**
  1. Reserve: `USER -> CLEARING` (`{transfer_id}_reserve`)
  2. Commit: `CLEARING -> SETTLEMENT` (`{transfer_id}_commit`)
  3. Compensate: `CLEARING -> USER` (`{transfer_id}_compensate`)
- **Orchestration:** Temporal Go SDK drives the saga (`Reserve -> DispatchToBank -> QueryStatus on ambiguous timeout -> Commit or Compensate, or escalate to MANUAL_REVIEW`).
- **Deterministic identity:** `transfer_id` is UUIDv5 derived from `(tenant_id, idempotency_key)` and used directly as the Temporal `WorkflowID` with `WorkflowIDConflictPolicy=USE_EXISTING` and `WorkflowIDReusePolicy=REJECT_DUPLICATE`.
- **No separate gateway database:** Temporal persists workflow state, timers, signals, and queryable execution history.

## State Machine

```mermaid
stateDiagram-v2
    [*] --> REQUESTED: Start
    REQUESTED --> CANCELLED: Cancel (pre-reserve)
    REQUESTED --> FAILED: Reserve non-retryable error
    REQUESTED --> RESERVED: Reserve OK (USER -> CLEARING)

    RESERVED --> IN_FLIGHT: DispatchToBank

    IN_FLIGHT --> COMMITTING: Switch SUCCESS
    IN_FLIGHT --> COMPENSATING: Switch EXPLICIT_REJECT
    IN_FLIGHT --> IN_FLIGHT: Ambiguous timeout -> QueryStatus retry
    IN_FLIGHT --> COMMITTING: QueryStatus DEBITED
    IN_FLIGHT --> COMPENSATING: QueryStatus NOT_DEBITED
    IN_FLIGHT --> MANUAL_REVIEW: QueryStatus exhausted or UNKNOWN

    MANUAL_REVIEW --> COMMITTING: Signal manual.commit
    MANUAL_REVIEW --> COMPENSATING: Signal manual.compensate

    COMMITTING --> SETTLED: Commit OK (CLEARING -> SETTLEMENT)
    COMMITTING --> MANUAL_REVIEW: Commit non-retryable error

    COMPENSATING --> FAILED: Compensate OK (CLEARING -> USER)
    COMPENSATING --> MANUAL_REVIEW: Compensate non-retryable error

    SETTLED --> [*]
    FAILED --> [*]
    CANCELLED --> [*]
```

## Mock Interbank Switch

`internal/infrastructure/mockswitch` (usable in-process or via `cmd/mockswitch`) supports deterministic fault-injection modes:

- `SUCCESS`
- `EXPLICIT_REJECT`
- `AMBIGUOUS_TIMEOUT_DEBITED`
- `AMBIGUOUS_TIMEOUT_NOT_DEBITED`
- `AMBIGUOUS_TIMEOUT_UNKNOWN` (helper to deterministically trigger `MANUAL_REVIEW`)

## Production Follow-ups

- Add OpenTelemetry `otelgrpc` stats handler + Prometheus metrics listener (`:9101`) for observability parity with `ledger-svc`.
- Enforce mTLS / service-mesh identity validation for forwarded `x-tenant-id` / `x-actor-subject` headers.
