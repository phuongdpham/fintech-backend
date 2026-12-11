# ADR 001: Double-Entry Locking, Isolation, and Hot-Account Scaling

- **Status:** Accepted
- **Date:** 2026-05-02
- **Scope:** `apps/ledger-svc`

## Context

`ledger-svc` records every transfer atomically in PostgreSQL: one `transactions` row, two balanced `journal_entries` legs (`NUMERIC(19,4)`), one `outbox_events` payload, and one `audit_pending` row. Under Pareto-skewed payment traffic (80% of writes targeting 1% of accounts — e.g., clearing, settlement, or merchant accounts), single-node write throughput hits contention well before raw I/O saturation.

## Decision

1. **Append-only double-entry postings without hot mutable balance rows.**
   `journal_entries` is append-only, range-partitioned by month and hash-subpartitioned across 16 `tenant_id` buckets (96 leaf tables per 6-month window), with UUIDv7 primary keys for rightmost B-tree locality. Account currency and tenant boundaries are enforced by composite foreign keys `(account_id, currency)` and `(account_id, tenant_id)`.
2. **Pipeline hot-path writes in one round-trip (`pgx.SendBatch`).**
   `ExecuteTransfer` batches all five `INSERT` statements into a single `tx.SendBatch` inside `BEGIN ISOLATION LEVEL SERIALIZABLE` with bounded SQLSTATE `40001` retries.
3. **Protect hot accounts with admission control and per-tenant circuit breakers rather than larger pools.**
   Bumping `DATABASE_MAX_CONNS` from 250 to 500 regressed sustained TPS (~6.5K → ~5.8K) and increased `40001 cap_reached` (11.9% → 14.4%) by enlarging concurrent write-skew storms. Instead, `ledger-svc` enforces a global in-flight cap (`Admission`), per-tenant token buckets (`RateLimit`), and a per-`(tenant, op)` `40001` circuit breaker.
4. **Preserve explicit locking rules when mutable balance tables are introduced.**
   If sufficient-funds gating adds mutable `materialized_balances` rows in a future tier, transactions must acquire row locks in deterministic `ORDER BY account_id` order (preventing deadlocks) with optimistic version checks or `SELECT ... FOR UPDATE`.
5. **Gate structural scaling on measured tiers.**
   - *Next (Tier 4):* Compliance review to move request-path isolation from `SERIALIZABLE` to `READ COMMITTED`, relying on preflight `domain.AssertBalanced`, composite FKs, and 1-minute per-tenant reconciler checks (no running balance column exists today to read-skew).
   - *After Tier 4 (Tier 3):* Read replica for read offload, then tenant-keyed Citus sharding if single-PG WAL fsync caps throughput.
   - *Contingent (Tier 5 / v2):* Async-commit Kafka command log + Redis Lua balance reservations + shadow-verified batch `COPY` consumer (`apps/ledger-svc/docs/scaling-v2-async-ledger.md`).

## Evidence (2026-05-02 A/B, 4K offered RPS, Pareto 80/1 skew)

- `pgx.SendBatch` (1 RTT) vs. 5 sequential `tx.Exec` calls:
  - Sustained TPS: **1,966 → 2,363 / s (+20.1%)**
  - p50 latency: **351 ms → 297 ms (−54 ms, −15%)**
  - p99 latency: **813 ms → 711 ms (−102 ms, −13%)**
  - Audit lag and drain failures: **0**

## Consequences

- Single-node `ledger-svc` stays strongly consistent and meets the 5K+ TPS project target without distributed-SQL ops overhead.
- Hot accounts remain bounded by PostgreSQL `SERIALIZABLE` conflict rates until Tier 4 (`READ COMMITTED` compliance sign-off) or tenant sharding lands.
