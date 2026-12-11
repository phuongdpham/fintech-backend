# Architecture

Three-level architectural reference for `fintech-backend` (`apps/gateway-svc` + `apps/ledger-svc`), grounded in the implemented Go services, PostgreSQL 19 schema, and Temporal saga definitions.

- [Level 1 — System Context & Bounded Contexts](#level-1--system-context--bounded-contexts)
- [Level 2 — `ledger-svc` Internal & Connection Pool Architecture](#level-2--ledger-svc-internal--connection-pool-architecture)
- [Level 3 — Critical Failure & Recovery Sequence](#level-3--critical-failure--recovery-sequence)
- [Architecture Decision Records](#architecture-decision-records)

---

## Level 1 — System Context & Bounded Contexts

Solid arrows show synchronous request-path hops; dashed arrows show asynchronous background workers and anti-entropy reconciliation.

```mermaid
flowchart LR
    Client["Client / BFF"]

    subgraph gw_ctx["Outbound Transfer Context (apps/gateway-svc)"]
        GW["gateway-svc (:9091) — Stateless gRPC GatewayService + Temporal Worker (no gateway DB)"]
        UUIDv5["Deterministic transfer_id = UUIDv5(tenant_id, idempotency_key) == WorkflowID"]
    end

    Temporal["Temporal Server (:7233) — Workflow State, Timers, Signals, Queries"]
    Switch["mockswitch (:8085) — HTTP / inproc Bank Switch"]

    subgraph ledger_ctx["Core Ledger Context (apps/ledger-svc)"]
        Ledger["ledger-svc (:9090) — gRPC LedgerService (EdgeIdentity, Admission, RateLimit)"]
        OutboxW["OutboxWorker (in-process, 4 goroutines, FOR UPDATE SKIP LOCKED)"]
        AuditW["AuditWorker (in-process, single-writer, batch 1000)"]
        Reconciler["Reconciler (cmd/reconciler, stale > 5m + SUM = 0.0000)"]
    end

    Redis[("Redis 8 — Fail-open SETNX (STARTED 5m / terminal 24h)")]
    PG[("PostgreSQL 19 — Append-only SERIALIZABLE + 96 partitions")]
    Kafka[("Redpanda / Kafka — fintech.ledger.transactions (TransferCommittedV1)")]

    Client -->|"gRPC GatewayService"| GW
    GW --- UUIDv5
    GW <-->|"ExecuteWorkflow / Signal / Query"| Temporal
    GW -->|"HTTP Dispatch / QueryStatus"| Switch
    GW -->|"gRPC LedgerService.Transfer (x-tenant-id, x-actor-subject)"| Ledger

    Ledger -->|"SETNX / GET fast-path"| Redis
    Ledger -->|"1-RTT pgx.SendBatch (SERIALIZABLE)"| PG

    OutboxW -.->|"Poll PENDING (FOR UPDATE SKIP LOCKED)"| PG
    OutboxW -.->|"ProduceBatch (TransferCommittedV1 bytes)"| Kafka
    AuditW -.->|"Drain audit_pending -> SHA-256 audit_log"| PG
    Reconciler -.->|"DrainStale (> 5m) + LedgerSumZeroCheck"| PG
    Reconciler -.->|"Republish stale (x-reconciler: true)"| Kafka
```

**Key Invariants:**
- `gateway-svc` owns zero database state and crosses into `ledger-svc` strictly over gRPC (`fintech.ledger.v1.LedgerService`), eliminating gateway-to-Temporal dual-write failure windows (ADR 002).
- `ledger-svc` never publishes to Kafka on the request path; `transactions`, `journal_entries`, `outbox_events`, and `audit_pending` commit atomically in PostgreSQL, and background workers handle Kafka relay, SHA-256 audit chaining, and global zero-sum verification.

---

## Level 2 — `ledger-svc` Internal & Connection Pool Architecture

Traces `TransferUsecase.Execute` through preflight validation, fail-open Redis idempotency, `LedgerRepo.ExecuteTransfer`, and strict connection pool isolation between the latency-sensitive request path and background workers.

```mermaid
flowchart TB
    Ingress["gRPC LedgerService.Transfer — EdgeIdentity -> Admission (2x MaxConns) -> RateLimit"]
    Validate["TransferUsecase.Execute — validateTransferInput + preflight.AssertBalanced() (apd.Decimal, NUMERIC(19,4))"]
    RedisCheck["RedisIdempotencyStore.Acquire — SETNX ledger:idem:tenant:key (fail-open to PG on error)"]

    RedisHit["Cache Hit — fingerprint check -> COMPLETED: replay() / STARTED: ErrTransferInFlight / FAILED: ErrIdempotencyKeyFailed"]
    Breaker["Per-(tenant, op) Breaker — 5% cap_reached / 20 samples / 30s window / 1s open -> ErrCircuitOpen"]

    subgraph req_pool_box["requestPool (default 120 / load 250 conns, 500ms AcquireTimeout -> ErrAcquireTimeout)"]
        InTx["LedgerRepo.ExecuteTransfer -> InTx (BEGIN ISOLATION LEVEL SERIALIZABLE)"]
        Retry["WithRetryOnSerializationFailure — SQLSTATE 40001, MaxAttempts: 3, 5ms -> 200ms (+/-25% jitter)"]
        Batch["1-RTT tx.SendBatch (5 INSERTs): 1) transactions UNIQUE(tenant_id, idempotency_key), 2-3) 2x journal_entries (3 composite FKs from Migration 003: fk_acct_curr, fk_je_acct_tenant, fk_je_tx_tenant), 4) outbox_events (PENDING), 5) audit_pending"]
        DupReplay["SQLSTATE 23505 -> executeAndReplayOnDup -> GetTransactionByIdempotencyKey + request_fingerprint check"]
    end

    PG[("PostgreSQL 19 — transactions, journal_entries (6mo x 16 hash), outbox_events, audit_pending, audit_log")]
    RedisSet["Best-effort SetState (200ms detached ctx) — COMPLETED / FAILED (24h TTL)"]

    subgraph worker_pool_box["workerPool (16 conns, 30s AcquireTimeout) + Isolated Reconciler Pool (8 conns)"]
        OutboxW["OutboxWorker (4 goroutines, workerPool) — OutboxRepo.Drain (READ COMMITTED, FOR UPDATE SKIP LOCKED, batch 100)"]
        AuditW["AuditWorker (single-writer, workerPool) — AuditDrainRepo.Drain (READ COMMITTED, batch 1000, per-tenant SHA-256 chain -> audit_log)"]
        Rec["Reconciler (cmd/reconciler, 8-conn pool) — DrainStale (PENDING > 5m) + LedgerSumZeroCheck (SUM(amount) = 0.0000)"]
    end

    Kafka[("Redpanda / Kafka — fintech.ledger.transactions")]

    Ingress --> Validate
    Validate --> RedisCheck
    RedisCheck -->|"Duplicate"| RedisHit
    RedisCheck -->|"Acquired or Redis error (fail-open)"| Breaker
    Breaker -->|"Allowed"| InTx
    InTx --> Retry
    Retry --> Batch
    Batch -->|"Commit"| PG
    Batch -->|"SQLSTATE 23505 (stmt 0)"| DupReplay
    DupReplay -->|"Read original tx"| PG
    PG -->|"OK / Replayed"| RedisSet

    OutboxW -.->|"Drain PENDING -> mark PUBLISHED"| PG
    OutboxW -.->|"ProduceBatch (acks=all)"| Kafka
    AuditW -.->|"Claim audit_pending -> INSERT audit_log -> DELETE pending"| PG
    Rec -.->|"Sweep stale > 5m + SUM(amount) check"| PG
    Rec -.->|"Republish stale"| Kafka
```

**Key Invariants:**
- Every transfer executes 5 inserts in 1 RTT (`pgx.SendBatch`) inside `SERIALIZABLE`; Migration `003` drops the 2 redundant single-column FKs so each two-leg transfer runs 6 `FOR KEY SHARE` checks instead of 10 while preserving currency (`fk_acct_curr`) and tenant (`fk_je_acct_tenant`, `fk_je_tx_tenant`) boundaries (ADR 004).
- `requestPool` (`500ms` acquire) fails fast under saturation so hot-path tail latency stays bounded, while `workerPool` (`16` conns, `30s` acquire) and the standalone `cmd/reconciler` (`8` conns) never starve or get starved by request traffic.
- SQLSTATE `23505` on statement 0 aborts the batch before duplicate legs or outbox rows can commit, falling through to `executeAndReplayOnDup` with durable `request_fingerprint` verification.

---

## Level 3 — Critical Failure & Recovery Sequence

Traces `OutboundBankTransferWorkflow` through an **Ambiguous Bank Timeout -> `MANUAL_REVIEW` -> Ops Resolution** path, including deterministic idempotency, non-blind switch dispatch, bounded status polling, deduplicated operator signals, and cancellation-proof finalization.

```mermaid
sequenceDiagram
    participant Client as Client / BFF
    participant GW as gateway-svc
    participant WF as OutboundBankTransferWorkflow
    participant Ledger as ledger-svc
    participant Switch as Bank Switch
    participant Ops as Ops Engineer

    Client->>GW: InitiateOutboundTransfer(idempotency_key, payload)
    Note over GW: transfer_id = UUIDv5(tenant_id, idempotency_key)
    GW->>WF: ExecuteWorkflow(ID=transfer_id, USE_EXISTING + REJECT_DUPLICATE, SHA-256 RequestFingerprint)
    GW->>WF: QueryWorkflow("state")
    WF-->>GW: Snapshot (verify RequestFingerprint, mismatch -> AlreadyExists)
    GW-->>Client: transfer_id, state, replayed

    Note over WF: checkPreReserveCancel(cancelCh) — cancel honored only in REQUESTED

    WF->>Ledger: ReserveFunds (USER -> CLEARING, key "{transfer_id}_reserve", MaximumAttempts=5)
    Ledger-->>WF: ReserveTxID (state: REQUESTED -> RESERVED -> IN_FLIGHT)

    WF->>Switch: DispatchToBank (MaximumAttempts=1, DispatchTimeout=5s, never retried)
    Switch--xWF: ErrSwitchAmbiguousTimeout (HTTP timeout / 5xx)

    loop pollBankStatus (up to 5 attempts, workflow.Sleep exponential 2s -> 30s)
        WF->>Switch: QueryBankStatus(transfer_id)
        Switch-->>WF: DEBITED | NOT_DEBITED | UNKNOWN
    end

    alt Bank outcome resolved as DEBITED
        WF->>Ledger: CommitFunds (CLEARING -> SETTLEMENT, "{transfer_id}_commit", disconnected ctx)
        Ledger-->>WF: CommitTxID (state: COMMITTING -> SETTLED)
    else Bank outcome resolved as NOT_DEBITED
        WF->>Ledger: CompensateFunds (CLEARING -> USER, "{transfer_id}_compensate", disconnected ctx)
        Ledger-->>WF: CompensateTxID (state: COMPENSATING -> FAILED)
    else Exhausted (UNKNOWN)
        Note over WF: state -> MANUAL_REVIEW (funds held safely in CLEARING)
        Ops->>GW: ResolveManualReview(transfer_id, event_id, MANUAL_RESOLUTION_COMMIT)
        GW->>WF: SignalWorkflow(SignalManualResolution "manual_resolution", event_id, manual.commit)
        Note over WF: Dedup event_id in seenManualEvents + ReceiveAsync drain
        Note over WF: state -> COMMITTING inside workflow.NewDisconnectedContext(ctx)
        WF->>Ledger: CommitFunds (CLEARING -> SETTLEMENT, "{transfer_id}_commit", MaximumAttempts=0, 1s -> 60s, SettlementScheduleToCloseTimeout=15m)
        Ledger-->>WF: CommitTxID (state: SETTLED)
    end
```

**Key Invariants:**
- `DispatchToBank` never retries blindly (`MaximumAttempts: 1`), preventing double payouts on ambiguous network timeouts; unresolved transfers park funds safely in `CLEARING` under `MANUAL_REVIEW` until an operator sends a deduplicated `event_id` signal (ADR 003).
- `CommitFunds` and `CompensateFunds` execute inside `workflow.NewDisconnectedContext(ctx)` with `MaximumAttempts: 0` (`1s -> 60s` backoff, `15m` `SettlementScheduleToCloseTimeout`) so workflow cancellations or 1–2 minute PostgreSQL/ledger failovers never strand reserved funds in `CLEARING`.
- Per-step deterministic ledger keys (`{transfer_id}_reserve`, `{transfer_id}_commit`, `{transfer_id}_compensate`, 43–47 bytes) guarantee at-most-once posting across Temporal activity retries and worker crashes.

---

## Architecture Decision Records

- [ADR 001: Double-Entry Locking, Isolation, and Hot-Account Scaling](adr/001-double-entry-locking-and-hot-accounts.md)
- [ADR 002: Temporal Orchestration and Stateless Gateway Idempotency](adr/002-temporal-orchestration-and-stateless-idempotency.md)
- [ADR 003: Ambiguous Bank Timeouts, Disconnected Finalization, and Reconciliation](adr/003-ambiguous-timeouts-and-reconciliation.md)
- [ADR 004: PostgreSQL 19 Upgrade and Hot-Path FK Hygiene](adr/004-postgresql-19-upgrade-and-fk-hygiene.md)
