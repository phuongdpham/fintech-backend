package temporal

import (
	"context"
	"errors"

	"github.com/google/uuid"
	sdktemporal "go.temporal.io/sdk/temporal"

	"github.com/phuongdpham/fintech/apps/gateway-svc/internal/domain"
)

// Application error types used by Temporal retry policies.
const (
	ErrTypeLedgerNonRetryable     = "LedgerNonRetryable"
	ErrTypeSwitchAmbiguousTimeout = "SwitchAmbiguousTimeout"
)

// Activities holds the side-effecting steps executed by Temporal workers.
type Activities struct {
	Ledger domain.LedgerClient
	Switch domain.BankSwitch
}

type LedgerLegInput struct {
	TransferID    uuid.UUID
	TenantID      string
	ActorSubject  string
	FromAccountID uuid.UUID
	ToAccountID   uuid.UUID
	Amount        domain.Amount
	Currency      domain.Currency
}

type DispatchInput struct {
	TransferID  uuid.UUID
	TenantID    string
	Amount      domain.Amount
	Currency    domain.Currency
	Country     string
	Destination domain.OutboundDestination
}

type QueryStatusInput struct {
	TransferID uuid.UUID
}

// ReserveFunds moves USER -> CLEARING with deterministic key "{transfer_id}_reserve".
func (a *Activities) ReserveFunds(ctx context.Context, in LedgerLegInput) (domain.LedgerTransferResult, error) {
	return a.executeLedgerLeg(ctx, domain.ReserveIdempotencyKey(in.TransferID), in)
}

// CommitFunds moves CLEARING -> SETTLEMENT with deterministic key "{transfer_id}_commit".
func (a *Activities) CommitFunds(ctx context.Context, in LedgerLegInput) (domain.LedgerTransferResult, error) {
	return a.executeLedgerLeg(ctx, domain.CommitIdempotencyKey(in.TransferID), in)
}

// CompensateFunds moves CLEARING -> USER with deterministic key "{transfer_id}_compensate".
func (a *Activities) CompensateFunds(ctx context.Context, in LedgerLegInput) (domain.LedgerTransferResult, error) {
	return a.executeLedgerLeg(ctx, domain.CompensateIdempotencyKey(in.TransferID), in)
}

func (a *Activities) executeLedgerLeg(ctx context.Context, idemKey string, in LedgerLegInput) (domain.LedgerTransferResult, error) {
	res, err := a.Ledger.Transfer(ctx, domain.LedgerTransferRequest{
		TenantID:       in.TenantID,
		ActorSubject:   in.ActorSubject,
		IdempotencyKey: idemKey,
		FromAccountID:  in.FromAccountID,
		ToAccountID:    in.ToAccountID,
		Amount:         in.Amount,
		Currency:       in.Currency,
	})
	if err != nil {
		if errors.Is(err, domain.ErrLedgerNonRetryable) {
			return domain.LedgerTransferResult{}, sdktemporal.NewNonRetryableApplicationError(
				err.Error(), ErrTypeLedgerNonRetryable, err,
			)
		}
		return domain.LedgerTransferResult{}, err
	}
	return res, nil
}

// DispatchToBank sends the transfer to the external interbank switch.
// Executed with MaximumAttempts=1 so timeouts trigger QueryBankStatus instead of blind retries.
func (a *Activities) DispatchToBank(ctx context.Context, in DispatchInput) (domain.BankDispatchResult, error) {
	res, err := a.Switch.Dispatch(ctx, domain.BankDispatchRequest{
		TransferID:  in.TransferID,
		TenantID:    in.TenantID,
		Amount:      in.Amount,
		Currency:    in.Currency,
		Country:     in.Country,
		Destination: in.Destination,
	})
	if err != nil {
		if errors.Is(err, domain.ErrSwitchAmbiguousTimeout) {
			return domain.BankDispatchResult{}, sdktemporal.NewNonRetryableApplicationError(
				err.Error(), ErrTypeSwitchAmbiguousTimeout, err,
			)
		}
		return domain.BankDispatchResult{}, err
	}
	return res, nil
}

// QueryBankStatus polls the interbank switch to resolve an ambiguous DispatchToBank timeout.
func (a *Activities) QueryBankStatus(ctx context.Context, in QueryStatusInput) (domain.BankStatusResult, error) {
	return a.Switch.QueryStatus(ctx, in.TransferID)
}
