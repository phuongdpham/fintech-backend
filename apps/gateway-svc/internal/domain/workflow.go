// Package domain holds gateway-svc's entities, state machine, and ports.
// It has zero infrastructure dependencies — only stdlib and google/uuid.
package domain

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

// WorkflowKind enumerates business-level workflow categories driven by gateway-svc.
type WorkflowKind string

const (
	WorkflowKindOutboundBankTransfer WorkflowKind = "outbound_bank_transfer"
)

func (k WorkflowKind) Valid() bool {
	return k == WorkflowKindOutboundBankTransfer
}

// WorkflowID is the durable handle to one workflow execution.
type WorkflowID struct {
	Kind WorkflowKind
	ID   uuid.UUID
}

// Fixed UUIDv5 namespace for deriving deterministic outbound transfer IDs.
var outboundTransferNamespace = uuid.MustParse("7c6b9b4f-3b54-4c36-9f6e-5f4a8d2c7e11")

// OutboundTransferID derives a deterministic UUIDv5 from (tenantID, idempotencyKey).
// Used directly as both transfer_id and the Temporal WorkflowID.
func OutboundTransferID(tenantID, idempotencyKey string) uuid.UUID {
	return uuid.NewSHA1(outboundTransferNamespace, []byte(tenantID+"\x00"+idempotencyKey))
}

// Deterministic per-step ledger idempotency keys using '_' to comply with
// ledger-svc's [A-Za-z0-9_-]+ (<=64 byte) validator.
func ReserveIdempotencyKey(transferID uuid.UUID) string {
	return transferID.String() + "_reserve"
}

func CommitIdempotencyKey(transferID uuid.UUID) string {
	return transferID.String() + "_commit"
}

func CompensateIdempotencyKey(transferID uuid.UUID) string {
	return transferID.String() + "_compensate"
}

// PaymentWorkflow is the seam between usecase code and the workflow engine.
// Start is idempotent on (TenantID, IdempotencyKey); Signal is idempotent on Event.ID.
type PaymentWorkflow[Req, State any] interface {
	Start(ctx context.Context, req Req) (WorkflowID, error)
	Signal(ctx context.Context, id WorkflowID, ev Event) error
	Query(ctx context.Context, id WorkflowID) (Snapshot[State], error)
	Cancel(ctx context.Context, id WorkflowID, reason string) error
}

// Event is the signal envelope delivered to a running workflow.
type Event struct {
	ID         uuid.UUID       `json:"id"`
	Kind       string          `json:"kind"`
	OccurredAt time.Time       `json:"occurred_at"`
	Source     string          `json:"source,omitempty"`
	Payload    json.RawMessage `json:"payload,omitempty"`
}

// OutboundTransferDetails carries transfer-specific projection data inside Snapshot.
type OutboundTransferDetails struct {
	TenantID           string
	IdempotencyKey     string
	UserAccountID      uuid.UUID
	Amount             Amount
	Currency           Currency
	Country            string
	Destination        OutboundDestination
	RequestFingerprint string
	ReserveTxID        string
	CommitTxID         string
	CompensateTxID     string
	BankRef            string
}

// Snapshot is the read-side projection of a workflow at a point in time.
type Snapshot[State any] struct {
	ID           WorkflowID
	State        State
	CreatedAt    time.Time
	UpdatedAt    time.Time
	NextActionAt *time.Time
	NextAction   string
	History      []HistoryRecord
	LastError    string
	Details      *OutboundTransferDetails
}

// HistoryRecord is one entry in a workflow's audit trail.
type HistoryRecord struct {
	EventType  string          `json:"event_type"`
	OccurredAt time.Time       `json:"occurred_at"`
	Details    json.RawMessage `json:"details,omitempty"`
}

// RawJSON normalizes empty buffers to nil so json.Marshal never errors on empty json.RawMessage.
func RawJSON(b []byte) json.RawMessage {
	if len(b) == 0 {
		return nil
	}
	return json.RawMessage(b)
}
