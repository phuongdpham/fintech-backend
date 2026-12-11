# ADR 004: PostgreSQL 19 Upgrade and Hot-Path FK Hygiene (Same-Tier Hardening)

- **Status:** Accepted
- **Date:** 2026-12-11
- **Scope:** `apps/ledger-svc`, root Postgres compose & configs (`docker-compose.yml`, `postgresql*.conf`)
- **Reference:** [PostgreSQL 19 Release Notes](https://www.postgresql.org/docs/19/release-19.html)

## Context

`ledger-svc` meets its 5K+ TPS target on a single synchronous PostgreSQL node (Tier 2: `pgx.SendBatch`, `6.5K` TPS ramping / `2,363` TPS constant-arrival Pareto 80/1). Before taking on the compliance or operational cost of Tier 4 (`READ COMMITTED`) or Tier 3 (sharding), PostgreSQL 19 (released 2026-11-19) lands engine-level fixes directly targeting our hottest write paths, MultiXact contention on skewed accounts, and high-churn outbox maintenance — all within the same synchronous single-node tier.

Separately, auditing `001_init_ledger.up.sql` showed that `journal_entries` enforced five foreign keys per inserted leg (10 FK trigger checks per two-leg transfer), two of which (`journal_entries_transaction_id_fkey`, `journal_entries_account_id_fkey`) are strictly implied by the `NOT NULL` composite foreign keys (`fk_je_tx_tenant`, `fk_je_acct_tenant`, `fk_acct_curr`).

## Decision

1. **Upgrade PostgreSQL from `18-alpine` to `19-alpine` (`docker-compose.yml`).**
   - **64-bit `MultiXactOffset`:** Eliminates the 32-bit member-offset wraparound failure mode (`multixact "members" limit exceeded`) caused by concurrent `FOR KEY SHARE` FK locks on hot `CLEARING`, `SETTLEMENT`, and top-1% merchant accounts, with `pg_get_multixact_stats()` for monitoring.
   - **Faster core FK checks:** Reduces per-leg FK validation overhead inside `ExecuteTransfer`'s `SERIALIZABLE` `pgx.SendBatch` window.
   - **Auto-scaling AIO workers:** Replaces removed PG 18 `io_workers` with `io_min_workers` / `io_max_workers` (`2..4` in `postgresql.conf`; `4..16` with `io_worker_idle_timeout=1min` and `io_worker_launch_interval=100ms` in `postgresql-load.conf`).
   - **High-churn maintenance:** Enables `autovacuum_max_parallel_workers = 2` in `postgresql-load.conf` (keeping `wal_compression = off` on CPU-bound single-host runs after measuring `zstd` CPU regression in `load-test-2026-12-11.md`; use `lz4` in I/O-bound prod), backed by PG 19's autovacuum priority scoring (`pg_stat_autovacuum_scores`) and online `REPACK (CONCURRENTLY)` for `outbox_events`.
   - **Observability & Tier 3 readiness:** Unlocks `pg_stat_lock` (cumulative lock-wait telemetry), `WAIT FOR LSN` (exact read-your-writes on future Tier 3 read replicas), online logical replication from `wal_level=replica`, and `pg_enable_data_checksums()`.
2. **Drop the two redundant single-column foreign keys via migration `003_drop_redundant_journal_fks`.**
   - Keeps `fk_acct_curr`, `fk_je_acct_tenant`, and `fk_je_tx_tenant` intact.
   - Cuts FK trigger executions and `FOR KEY SHARE` lock acquisitions per transfer by 40% (`10 -> 6`) with zero weakening of referential, currency, or tenant-isolation invariants.
3. **Explicit non-goals (guardrails):**
   - **Do NOT replace `ExecuteTransfer`'s `23505` abort-and-replay path with PG 19's `INSERT ... ON CONFLICT DO SELECT`.** Inside the 5-statement `pgx.SendBatch`, aborting on `UNIQUE(tenant_id, idempotency_key)` is what prevents duplicate `journal_entries` and `outbox_events` inserts. Reserve `ON CONFLICT DO SELECT` for single-statement get-or-create paths.
   - **Do NOT treat PG 19 as a replacement for Tier 4.** Shorter snapshot windows help tail latency and lower conflict odds, but structural hot-account `40001` storms under `SERIALIZABLE` remain governed by `scaling-roadmap-10k.md`.

## Aligned Task Plan

- [x] Bump `docker-compose.yml` to `postgres:19-alpine` and migrate `postgresql.conf` / `postgresql-load.conf` off removed `io_workers` to `io_min_workers` / `io_max_workers`, `autovacuum_max_parallel_workers`, and `wal_compression = off` (tuned after measuring `zstd` CPU overhead).
- [x] Ship reversible migration `003_drop_redundant_journal_fks.{up,down}.sql` and align `README.md`, `architecture.md`, `scaling-roadmap-10k.md`, and `.claude/CLAUDE.md`.
- [x] Run live `make test-e2e` (`-race`) and a back-to-back PG 18.3 vs. PG 19.0 + migration `003` A/B benchmark (`transfer-bench.js`, 4K offered RPS, 4 min, Pareto 80/1), recording `pg_stat_lock`, `pg_get_multixact_stats()`, and reconciler zero-drift results in `apps/ledger-svc/docs/load-test-2026-12-11.md`.
- [ ] Add `pg_stat_lock` + `pg_get_multixact_stats()` panels to `apps/ledger-svc/load/grafana-provisioning/` for future load runs.
- [ ] Production runbook: enable page checksums (`pg_enable_data_checksums()`), schedule `REPACK (CONCURRENTLY) outbox_events` if bloat exceeds threshold, and use `WAIT FOR LSN` when Tier 3 Option A (`replicaPool`) lands.

## Consequences

- `io_workers` is removed in PG 19; local dev environments upgrading from PG 18 must recreate the dev volume (`make stack-down && make up`), while production clusters use `pg_upgrade --link` (already supported by our `/var/lib/postgresql` parent mount).
- Hot-path FK work drops 40% immediately without sacrificing any schema invariant, and MultiXact member exhaustion is eliminated on hot clearing/settlement accounts.
- Back-to-back A/B on the same host (`apps/ledger-svc/docs/load-test-2026-12-11.md`, 4K offered RPS, 4 min, Pareto 80/1, `DATABASE_MAX_CONNS=250`, `GRPC_ADMISSION_MAX_INFLIGHT=1000`, `wal_compression=off`) confirmed **+24.5 % sustained TPS** (`1,445 -> 1,800 / s`, `346,915 -> 431,969` committed txs), **−41.3 % k6 errors**, **−29 ms p50** (`376 -> 347 ms`), **−104 ms p95** (`724 -> 620 ms`), **−88 ms p99** (`906 -> 818 ms`), **0 `pg_stat_lock` waits**, and `reconciler --once` confirming `ledger_sum = 0.0000`. All 6 E2E `-race` tests pass (`11.64 s`).
