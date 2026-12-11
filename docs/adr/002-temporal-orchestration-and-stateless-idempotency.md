# ADR 002: Temporal Orchestration and Stateless Gateway Idempotency

- **Status:** Accepted
- **Date:** 2026-12-09
- **Scope:** `apps/gateway-svc`, `apps/ledger-svc`

## Context

Outbound interbank transfers span two internal ledger phases (`USER -> CLEARING`, then `CLEARING -> SETTLEMENT` or `CLEARING -> USER`) and an unreliable external bank switch that may time out ambiguously or require operator intervention hours later. `gateway-svc` must stay decoupled from `ledger-svc` (gRPC-only boundary) and guarantee at-most-once execution under concurrent client retries and post-completion replays.

## Decision

1. **Use Temporal Go SDK for outbound transfer sagas instead of pure Kafka choreography.**
   Bank payouts have linear control flow, bounded retry timers (`workflow.Sleep`), conditional branching on bank status, and human-in-the-loop signals (`MANUAL_REVIEW`). Expressing this as a single Temporal workflow keeps state transitions, timers, and execution history inspectable in one place rather than scattered across Kafka topics, consumer groups, and ad-hoc polling tables.
2. **Derive `transfer_id` deterministically as UUIDv5 and use it directly as Temporal `WorkflowID`.**
   - `transfer_id = UUIDv5(namespace, tenant_id + "\x00" + idempotency_key)`
   - `ExecuteWorkflow` sets both `WorkflowIDConflictPolicy: USE_EXISTING` (reuses an active run) and `WorkflowIDReusePolicy: REJECT_DUPLICATE` (blocks restarting after termination).
   - On both `WorkflowExecutionAlreadyStarted` and `USE_EXISTING`, `gateway-svc` queries the workflow's `state` handler and compares `RequestFingerprint` (SHA-256 of canonical payload): matching payload replays idempotently; mismatched payload returns `AlreadyExists`.
   - Per-step ledger idempotency keys (`{transfer_id}_reserve`, `{transfer_id}_commit`, `{transfer_id}_compensate`) are 43–47 bytes and match `ledger-svc`'s `[A-Za-z0-9_-]+` (64-byte) contract without modifying `ledger-svc`.
3. **Eliminate a separate gateway Postgres database in v1 (avoiding UUIDv7 + DB dual-write).**
   Generating random UUIDv7 IDs in a gateway DB before starting Temporal creates a classic dual-write failure window (DB row committed, Temporal start fails or times out, requiring an outbox/poller just to start workflows). Deterministic UUIDv5 + Temporal conflict/reuse policies make Temporal the single source of truth for workflow state and `GetOutboundTransfer(transfer_id)` a direct lookup.
4. **Keep Transactional Outbox in `ledger-svc`.**
   Temporal orchestrates *commands* for bank payouts, while `ledger-svc` owns the financial book of record in PostgreSQL. `ledger-svc` retains its Transactional Outbox (`outbox_events` drained via `FOR UPDATE SKIP LOCKED` into Kafka) so downstream subscribers receive `TransferCommittedV1` events atomically with journal commits without coupling ledger writes to broker availability.

## Consequences

- Zero dual-write failure modes between `gateway-svc` and Temporal; no gateway database migrations or schema drift to manage.
- Temporal history retention must cover the required replay/query horizon; long-term analytical reporting can project completed workflows out-of-band later without changing the API contract.
- `ledger-svc` remains rail-agnostic and untouched.
