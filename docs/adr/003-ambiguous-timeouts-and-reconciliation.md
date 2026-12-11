# ADR 003: Ambiguous Bank Timeouts, Disconnected Finalization, and Reconciliation

- **Status:** Accepted
- **Date:** 2026-12-09
- **Scope:** `apps/gateway-svc`, `apps/ledger-svc`

## Context

When `gateway-svc` calls an external interbank switch (`DispatchToBank`), an HTTP timeout, connection reset, or `504` leaves the remote state unknown: the switch may have debited and forwarded funds (`AMBIGUOUS_TIMEOUT_DEBITED`) or dropped the request before processing (`AMBIGUOUS_TIMEOUT_NOT_DEBITED`). Blindly retrying dispatch risks double-paying the beneficiary; blindly compensating risks refunding the user while the bank also paid out.

## Decision

1. **Never blindly retry `DispatchToBank` (`MaximumAttempts: 1`).**
   `DispatchToBank` executes at most once per workflow. Any timeout, network failure, or `5xx` error is treated as `ErrSwitchAmbiguousTimeout` and routed immediately to status inquiry.
2. **Resolve ambiguity with bounded `QueryBankStatus` polling using exponential backoff.**
   The workflow polls `QueryBankStatus(transfer_id)` up to `QueryStatusMaxAttempts`, doubling `workflow.Sleep` from `QueryStatusPollDelay` (default `2s`) up to `QueryStatusMaxPollDelay` (default `30s`):
   - `DEBITED` → transition to `COMMITTING` and execute `CommitFunds` (`CLEARING -> SETTLEMENT`, key `{transfer_id}_commit`).
   - `NOT_DEBITED` → transition to `COMPENSATING` and execute `CompensateFunds` (`CLEARING -> USER`, key `{transfer_id}_compensate`).
3. **Asymmetric ledger retry budgets (`ReserveFunds` vs. `CommitFunds` / `CompensateFunds`).**
   - `ReserveFunds` stays fast-fail bounded (`MaximumAttempts: 5`, `NonRetryableErrorTypes: ["LedgerNonRetryable"]`) because funds have not left `USER`.
   - `CommitFunds` and `CompensateFunds` run with `MaximumAttempts: 0` (`InitialInterval: 1s`, `BackoffCoefficient: 2.0`, `MaximumInterval: 60s`, `NonRetryableErrorTypes: ["LedgerNonRetryable"]`) bounded by `SettlementScheduleToCloseTimeout` (default `15m`). Transient 1–2 minute PostgreSQL or `ledger-svc` failovers self-heal automatically without waking ops, while non-retryable errors or prolonged outages escalate cleanly to `MANUAL_REVIEW`.
4. **Escalate unresolved transfers to `MANUAL_REVIEW` while keeping funds parked in `CLEARING`.**
   If status inquiries exhaust attempts while returning `UNKNOWN` (or if a final ledger leg hits a non-retryable error or exceeds `SettlementScheduleToCloseTimeout`), the workflow enters `MANUAL_REVIEW` and blocks on `SignalManualResolution`. Operators resolve via `ResolveManualReview` (`manual.commit` or `manual.compensate`), deduplicated by `Event.ID` so duplicate operator clicks produce one ledger leg.
5. **Prevent funds stranding on cancellation via signal-gated cancel + `workflow.NewDisconnectedContext`.**
   - `CancelOutboundTransfer` sends a cancel signal honored only in `REQUESTED` (before `ReserveFunds`). Once funds move to `CLEARING`, cancellation returns `FailedPrecondition`.
   - `CommitFunds` and `CompensateFunds` execute on `workflow.NewDisconnectedContext(ctx)` so even an external Temporal workflow cancellation cannot abort ledger finalization and strand funds in `CLEARING`.
6. **Verify global double-entry integrity continuously with `ledger-svc` reconciler.**
   `apps/ledger-svc/cmd/reconciler` sweeps stale `PENDING` outbox rows and asserts global `SUM(amount) = 0` across `journal_entries`, surfacing any unbalanced transaction ID as a paging-grade alert.

## Consequences

- Eliminates double-debit risk from blind switch retries and prevents stranded clearing balances on timeout or cancellation.
- Transfers that stay `UNKNOWN` across the switch remain safely locked in `CLEARING` until ops confirms ground truth via bank settlement reports and signals resolution.
- All ledger legs remain idempotent under Temporal retries (`{transfer_id}_reserve`, `{transfer_id}_commit`, `{transfer_id}_compensate`).
