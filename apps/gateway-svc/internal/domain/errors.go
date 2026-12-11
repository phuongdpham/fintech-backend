package domain

import "errors"

// Sentinel errors shared across usecase, transport, and infrastructure boundaries.
var (
	ErrWorkflowNotFound    = errors.New("gateway: workflow not found")
	ErrIdempotencyConflict = errors.New("gateway: workflow already exists for idempotency key with different payload")
	ErrCannotCancel        = errors.New("gateway: workflow cannot be cancelled in current state")
	ErrInvalidTransition   = errors.New("gateway: invalid state transition")
	ErrInvalidEvent        = errors.New("gateway: event does not apply to current state")

	// Request validation sentinels.
	ErrTenantRequired          = errors.New("gateway: tenant id is required")
	ErrIdempotencyKeyEmpty     = errors.New("gateway: idempotency key is required")
	ErrInvalidCurrency         = errors.New("gateway: currency must be ISO-4217 three-letter code")
	ErrInvalidAmount           = errors.New("gateway: amount must be positive")
	ErrAccountRequired         = errors.New("gateway: user account id is required")
	ErrClearingAccountsMissing = errors.New("gateway: clearing and settlement accounts are required")
	ErrDestinationEmpty        = errors.New("gateway: destination kind and token are required")
	ErrCountryRequired         = errors.New("gateway: country must be ISO-3166 alpha-2 code")
	ErrInvalidEventID          = errors.New("gateway: event id must be a non-nil UUID")
	ErrInvalidResolution       = errors.New("gateway: manual resolution must be commit or compensate")

	// Infrastructure classification sentinels.
	ErrLedgerNonRetryable     = errors.New("gateway: non-retryable ledger error")
	ErrSwitchAmbiguousTimeout = errors.New("gateway: interbank switch ambiguous timeout")
)
