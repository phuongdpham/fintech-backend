# fintech-backend

Go monorepo for a double-entry core ledger (`apps/ledger-svc`) and outbound interbank transfer orchestration (`apps/gateway-svc`) over gRPC and Temporal.

## Architecture

```mermaid
flowchart LR
    Client["Client / BFF"] -->|gRPC| GW["gateway-svc (:9091)"]
    GW <-->|Workflows / Signals / Queries| Temporal["Temporal (:7233)"]
    GW -->|HTTP Dispatch / QueryStatus| Switch["mockswitch (:8085)"]
    GW -->|gRPC LedgerService| Ledger["ledger-svc (:9090)"]

    Ledger -->|SERIALIZABLE tx + SendBatch| PG[("PostgreSQL 19")]
    Ledger -->|Idempotency SETNX| Redis[("Redis 8")]
    Ledger -->|Outbox relay| Kafka[("Redpanda / Kafka")]
    Reconciler["ledger-svc reconciler"] -->|Sum-zero + stale outbox| PG
    Reconciler -->|Republish stale| Kafka
```

See [docs/architecture.md](docs/architecture.md) for detailed 3-level system context, connection-pool, and failure-recovery diagrams.

| Path | Responsibility |
| --- | --- |
| `apps/ledger-svc` | Double-entry book of record (`LedgerService`), PostgreSQL postings + hash-chained audit log, Redis idempotency, in-process outbox relay, anti-entropy reconciler |
| `apps/gateway-svc` | Outbound interbank transfer saga via Temporal (`GatewayService`), 2-phase ledger gRPC client (`USER -> CLEARING -> SETTLEMENT / USER`), deterministic fault-injecting mock switch |
| `shared/proto` | Buf-managed protobuf contracts (`fintech.ledger.v1`, `fintech.gateway.v1`) |
| `libs/go/proto-gen` | Committed generated Go gRPC stubs |
| `tests/e2e` | End-to-end and fault-injection suite (`//go:build e2e`) against live local infra |

## Core Financial Invariants

- **Zero-sum double-entry:** Every transaction balances to zero (`NUMERIC(19,4)`, decimal-as-string wire format). Checked in preflight (`domain.AssertBalanced`), committed atomically in PostgreSQL, and verified globally by the reconciler (`SUM(amount) = 0`).
- **Deterministic locking & hot-account isolation:** Append-only postings avoid mutable hot balance rows; 5 hot-path inserts pipeline in one `pgx.SendBatch` round-trip inside `SERIALIZABLE` with bounded `40001` retries, per-tenant circuit breakers, and admission/rate limits. Future mutable balance rows require deterministic `ORDER BY account_id` locking.
- **Stateless end-to-end idempotency:** `gateway-svc` derives `transfer_id` deterministically as UUIDv5 from `(tenant_id, idempotency_key)` and uses it directly as Temporal `WorkflowID` (`USE_EXISTING` + `REJECT_DUPLICATE`) with SHA-256 `RequestFingerprint` verification. Each ledger leg uses a deterministic key (`{transfer_id}_reserve`, `{transfer_id}_commit`, `{transfer_id}_compensate`) backed by Redis `SETNX` and PostgreSQL `UNIQUE(tenant_id, idempotency_key)`.
- **Transactional outbox:** `ledger-svc` commits `transactions`, `journal_entries`, `outbox_events`, and `audit_pending` in one PostgreSQL transaction; workers drain `outbox_events` with `FOR UPDATE SKIP LOCKED` to Kafka.
- **Non-blind retry on ambiguous timeouts:** `DispatchToBank` runs with `MaximumAttempts: 1`. Timeouts route to bounded `QueryBankStatus` polling, then `CommitFunds` or `CompensateFunds` under `workflow.NewDisconnectedContext`, or escalate to `MANUAL_REVIEW` (funds held safely in `CLEARING`) for deduplicated operator signals.

## Quickstart & Verification

Prerequisites: Go 1.27+, Docker (with Compose), `pnpm` 10+, and a C compiler (for `CGO_ENABLED=1` / `confluent-kafka-go`).

```sh
# 1. Install workspace tooling (Nx) and copy local env templates
pnpm install
cp .env.example .env
cp apps/ledger-svc/.env.example apps/ledger-svc/.env
cp apps/gateway-svc/.env.example apps/gateway-svc/.env

# 2. Boot PostgreSQL, Redis, Redpanda, and Temporal + apply migrations
make up

# 3. Run all Go unit tests with the race detector
make test-race

# 4. Run end-to-end & chaos verification (requires live Docker stack from step 2)
make test-e2e
```

## Benchmark Summary (`ledger-svc`)

Measured on a single workstation (i7-11700K, 32GB RAM; PostgreSQL, Redis, Redpanda, `ledger-svc`, and k6 co-located). Full methodology and caveats live in [apps/ledger-svc/docs/load-test-2026-05-02.md](apps/ledger-svc/docs/load-test-2026-05-02.md).

**Tier 2 A/B — `pgx.SendBatch` (1 RTT) vs. 5 sequential `tx.Exec` calls** (constant-arrival-rate 4K offered RPS for 4 min, Pareto 80% writes → 1% accounts):

| Metric | Unbatched (5 RTTs) | `pgx.SendBatch` (1 RTT) | Delta |
| --- | ---: | ---: | ---: |
| Server-side ok | 472,000 | 567,194 | +20.1 % |
| Sustained TPS | 1,966 / s | 2,363 / s | +397 / s |
| 40001 `cap_reached` | 5,420 (1.13 %) | 6,158 (1.07 %) | unchanged at this load |
| p50 latency | 351 ms | 297 ms | −54 ms (−15 %) |
| p95 latency | 672 ms | 540 ms | −132 ms (−20 %) |
| p99 latency | 813 ms | 711 ms | −102 ms (−13 %) |
| Audit lag / drain failures | 0 s / 0 | 0 s / 0 | — |

In ramping runs on the same host, `DATABASE_MAX_CONNS=250` sustained 6.5K TPS (`11.9 %` `40001 cap_reached`), while bumping the pool to 500 regressed to ~5.8K TPS (`14.4 %` `cap_reached`) due to hot-account contention.

**Tier 2.5 A/B — PostgreSQL 19.0 + Migration `003` (3 composite FKs/leg) vs. PostgreSQL 18.3 (5 FKs/leg)** (same-day back-to-back 4K offered RPS for 4 min, Pareto 80/1, `250` conns; [load-test-2026-12-11.md](apps/ledger-svc/docs/load-test-2026-12-11.md)):
- Sustained committed TPS: **1,445 → 1,800 / s (+24.5 %)** (`346,915 → 431,969` txs); k6 wire-side errors **−41.3 %** (`83,010 → 48,715`).
- Latency (`kind:ok`): p50 **376 → 347 ms (−29 ms)**, p95 **724 → 620 ms (−104 ms)**, p99 **906 → 818 ms (−88 ms)**.
- Telemetry & integrity: **0 `pg_stat_lock` waits**, **0 s** audit/outbox lag, `reconciler --once` confirmed `ledger_sum = 0.0000`.

## Architecture Decision Records

- [ADR 001: Double-Entry Locking, Isolation, and Hot-Account Scaling](docs/adr/001-double-entry-locking-and-hot-accounts.md)
- [ADR 002: Temporal Orchestration and Stateless Gateway Idempotency](docs/adr/002-temporal-orchestration-and-stateless-idempotency.md)
- [ADR 003: Ambiguous Bank Timeouts, Disconnected Finalization, and Reconciliation](docs/adr/003-ambiguous-timeouts-and-reconciliation.md)
- [ADR 004: PostgreSQL 19 Upgrade and Hot-Path FK Hygiene](docs/adr/004-postgresql-19-upgrade-and-fk-hygiene.md)

## Engineering Guardrails

- Repo instructions and review standards are versioned in `AGENTS.md` and `.claude/` so humans and coding agents share the same architecture and invariant boundaries.
- CI (`.github/workflows/ci.yml`, backed by reusable actions under `.github/actions/`) gates every push and PR on `buf lint` + `buf generate` + `git diff --exit-code libs/go/proto-gen`, `golangci-lint`, `CGO_ENABLED=1 go test -race -count=1` for both services, and `govulncheck`.
- No `os.Getenv` outside `internal/config`; generated proto stubs under `libs/go/proto-gen` are checked in and verified against `shared/proto`.

## License

Apache License 2.0 — see [LICENSE](./LICENSE).
