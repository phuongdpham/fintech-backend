package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/google/uuid"
)

// Signal event kinds accepted by OutboundBankTransferWorkflow.
const (
	EventKindManualCommit     = "manual.commit"
	EventKindManualCompensate = "manual.compensate"
	EventKindCancel           = "cancel"
)

// OutboundBankTransferRequest is the rail-agnostic input for an outbound interbank transfer.
type OutboundBankTransferRequest struct {
	TenantID            string
	InitiatedBy         string
	IdempotencyKey      string
	UserAccountID       uuid.UUID
	ClearingAccountID   uuid.UUID
	SettlementAccountID uuid.UUID
	Amount              Amount
	Currency            Currency
	Country             string
	Destination         OutboundDestination
}

// OutboundDestination identifies the recipient bank destination.
type OutboundDestination struct {
	Kind  string
	Token string
}

// Validate checks caller-supplied request fields before orchestration begins.
func (r OutboundBankTransferRequest) Validate() error {
	if r.TenantID == "" {
		return ErrTenantRequired
	}
	if r.IdempotencyKey == "" {
		return ErrIdempotencyKeyEmpty
	}
	if r.UserAccountID == uuid.Nil {
		return ErrAccountRequired
	}
	if !r.Currency.Valid() {
		return ErrInvalidCurrency
	}
	if !r.Amount.IsPositive() {
		return ErrInvalidAmount
	}
	if len(r.Country) != 2 {
		return ErrCountryRequired
	}
	if r.Destination.Kind == "" || r.Destination.Token == "" {
		return ErrDestinationEmpty
	}
	return nil
}

// RequestFingerprint computes a deterministic SHA-256 hex digest of the canonical request payload.
func (r OutboundBankTransferRequest) RequestFingerprint() string {
	canonical := strings.Join([]string{
		r.TenantID,
		r.IdempotencyKey,
		r.UserAccountID.String(),
		r.Amount.Canonical(),
		r.Currency.String(),
		r.Country,
		r.Destination.Kind,
		r.Destination.Token,
	}, "|")
	sum := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(sum[:])
}

// OutboundBankTransferState encodes the saga lifecycle and money location invariant:
//   - REQUESTED / CANCELLED / pre-reserve FAILED: funds in USER
//   - RESERVED / IN_FLIGHT / COMMITTING / COMPENSATING / MANUAL_REVIEW: funds in CLEARING
//   - SETTLED: funds in SETTLEMENT
//   - post-compensation FAILED: funds returned to USER
type OutboundBankTransferState string

const (
	OutboundRequested    OutboundBankTransferState = "REQUESTED"
	OutboundReserved     OutboundBankTransferState = "RESERVED"
	OutboundInFlight     OutboundBankTransferState = "IN_FLIGHT"
	OutboundCommitting   OutboundBankTransferState = "COMMITTING"
	OutboundCompensating OutboundBankTransferState = "COMPENSATING"
	OutboundManualReview OutboundBankTransferState = "MANUAL_REVIEW"
	OutboundSettled      OutboundBankTransferState = "SETTLED"
	OutboundFailed       OutboundBankTransferState = "FAILED"
	OutboundCancelled    OutboundBankTransferState = "CANCELLED"
)

var validOutboundTransitions = map[OutboundBankTransferState]map[OutboundBankTransferState]struct{}{
	OutboundRequested:    {OutboundReserved: {}, OutboundFailed: {}, OutboundCancelled: {}},
	OutboundReserved:     {OutboundInFlight: {}},
	OutboundInFlight:     {OutboundCommitting: {}, OutboundCompensating: {}, OutboundManualReview: {}},
	OutboundManualReview: {OutboundCommitting: {}, OutboundCompensating: {}},
	OutboundCommitting:   {OutboundSettled: {}, OutboundManualReview: {}},
	OutboundCompensating: {OutboundFailed: {}, OutboundManualReview: {}},
	// Terminal: SETTLED, FAILED, CANCELLED.
}

// CanTransitionTo reports whether moving from s to next is legal.
func (s OutboundBankTransferState) CanTransitionTo(next OutboundBankTransferState) bool {
	allowed, ok := validOutboundTransitions[s]
	if !ok {
		return false
	}
	_, ok = allowed[next]
	return ok
}

// Terminal reports whether s has no outgoing transitions.
func (s OutboundBankTransferState) Terminal() bool {
	_, hasNext := validOutboundTransitions[s]
	return !hasNext
}

// Cancellable reports whether Cancel is allowed (only prior to ledger reservation).
func (s OutboundBankTransferState) Cancellable() bool {
	return s == OutboundRequested
}

// OutboundBankTransferWorkflow is the workflow port specialized to outbound bank transfers.
type OutboundBankTransferWorkflow = PaymentWorkflow[OutboundBankTransferRequest, OutboundBankTransferState]
