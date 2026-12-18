package domain

import (
	"context"

	"github.com/google/uuid"
)

// LedgerTransferRequest is the gateway-side contract for LedgerService.Transfer.
type LedgerTransferRequest struct {
	TenantID       string
	ActorSubject   string
	IdempotencyKey string
	FromAccountID  uuid.UUID
	ToAccountID    uuid.UUID
	Amount         Amount
	Currency       Currency
}

// LedgerTransferResult captures the committed (or idempotently replayed) ledger tx.
type LedgerTransferResult struct {
	TransactionID string
	Replayed      bool
}

// LedgerClient is the outbound port to ledger-svc over gRPC.
type LedgerClient interface {
	Transfer(ctx context.Context, req LedgerTransferRequest) (LedgerTransferResult, error)
}

// SwitchStatus is the normalized status returned by BankSwitch.QueryStatus.
type SwitchStatus string

const (
	SwitchStatusDebited    SwitchStatus = "DEBITED"
	SwitchStatusNotDebited SwitchStatus = "NOT_DEBITED"
	SwitchStatusUnknown    SwitchStatus = "UNKNOWN"
)

// BankDispatchRequest is the payload sent to the external interbank switch.
type BankDispatchRequest struct {
	TransferID  uuid.UUID
	TenantID    string
	Amount      Amount
	Currency    Currency
	Country     string
	Destination OutboundDestination
}

// BankDispatchResult captures a definitive response from BankSwitch.Dispatch.
type BankDispatchResult struct {
	BankRef       string
	Rejected      bool
	RejectCode    string
	RejectMessage string
}

// BankStatusResult captures the reconciliation result from BankSwitch.QueryStatus.
type BankStatusResult struct {
	Status        SwitchStatus
	BankRef       string
	RejectCode    string
	RejectMessage string
}

// BankSwitch is the outbound port to the interbank payment switch.
type BankSwitch interface {
	Dispatch(ctx context.Context, req BankDispatchRequest) (BankDispatchResult, error)
	QueryStatus(ctx context.Context, transferID uuid.UUID) (BankStatusResult, error)
}
