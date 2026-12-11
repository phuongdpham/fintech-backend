## Summary

<!-- Link the issue/ticket (e.g. Closes #123) and explain why this change is needed in 1–2 sentences. -->

## Changes

<!-- Key changes and non-obvious tradeoffs. Don't restate the diff. -->

- 

## Risk & Rollout

<!-- Delete if N/A. Note schema migrations, proto/event contract changes, new env vars, or rollback steps. -->

## Verification

<!-- Commands run, test coverage added, or manual checks performed. -->

- 

## Checklist

- [ ] Tests pass with race detector (`make test-race`) and lint is clean
- [ ] New or changed behavior has tests (happy path, error branches, edge cases)
- [ ] No secrets, credentials, or sensitive PII added to logs, errors, or commits

### If applicable

<!-- Delete items (or this whole section) for areas this PR doesn't touch. -->

- [ ] **Ledger / transfer paths**: Double-entry zero-sum, decimal money, and idempotency semantics preserved
- [ ] **`shared/proto/` or events**: Backwards-compatible and stubs regenerated (`make proto-gen`)
- [ ] **`migrations/` or config**: Backwards-compatible and safe to roll back
