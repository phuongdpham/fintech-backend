package infrastructure

import (
	"context"
	"fmt"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/phuongdpham/fintech/apps/gateway-svc/internal/domain"
	ledgerpb "github.com/phuongdpham/fintech/libs/go/proto-gen/fintech/ledger/v1"
)

// Edge identity header keys expected by ledger-svc's EdgeIdentity interceptor.
const (
	headerTenantID     = "x-tenant-id"
	headerActorSubject = "x-actor-subject"
)

// GRPCLedgerClient adapts ledgerpb.LedgerServiceClient to domain.LedgerClient.
type GRPCLedgerClient struct {
	client       ledgerpb.LedgerServiceClient
	actorSubject string
	callTimeout  time.Duration
}

func NewGRPCLedgerClient(client ledgerpb.LedgerServiceClient, actorSubject string, callTimeout time.Duration) *GRPCLedgerClient {
	if actorSubject == "" {
		actorSubject = "gateway-svc"
	}
	if callTimeout <= 0 {
		callTimeout = 5 * time.Second
	}
	return &GRPCLedgerClient{
		client:       client,
		actorSubject: actorSubject,
		callTimeout:  callTimeout,
	}
}

// Transfer executes an idempotent double-entry transfer against ledger-svc.
//
// ledger-svc response mapping (verified against apps/ledger-svc/internal/usecase/transfer.go
// and apps/ledger-svc/internal/transport/grpc/errors.go):
//   - codes.OK (fresh or Replayed=true): success, returns original Transaction.Id.
//   - codes.Aborted (ErrTransferInFlight): retryable — prior attempt still in-flight.
//   - codes.Unavailable / ResourceExhausted / DeadlineExceeded / Canceled: retryable.
//   - codes.FailedPrecondition (ErrRequestFingerprintMismatch, ErrAccountClosed, ErrAccountFrozen):
//     non-retryable — wrapped with domain.ErrLedgerNonRetryable.
//   - codes.AlreadyExists (ErrIdempotencyKeyFailed / ErrDuplicateIdempotencyKey):
//     non-retryable — prior attempt recorded FAILED under this key in Redis.
//   - codes.InvalidArgument / NotFound / PermissionDenied / Unauthenticated: non-retryable.
func (c *GRPCLedgerClient) Transfer(ctx context.Context, req domain.LedgerTransferRequest) (domain.LedgerTransferResult, error) {
	callCtx, cancel := context.WithTimeout(ctx, c.callTimeout)
	defer cancel()

	actor := req.ActorSubject
	if actor == "" {
		actor = c.actorSubject
	}
	callCtx = metadata.AppendToOutgoingContext(
		callCtx,
		headerTenantID, req.TenantID,
		headerActorSubject, actor,
	)

	resp, err := c.client.Transfer(callCtx, &ledgerpb.TransferRequest{
		IdempotencyKey: req.IdempotencyKey,
		FromAccountId:  req.FromAccountID.String(),
		ToAccountId:    req.ToAccountID.String(),
		Amount:         req.Amount.String(),
		Currency:       req.Currency.String(),
	})
	if err != nil {
		return domain.LedgerTransferResult{}, classifyLedgerError(err)
	}
	if resp.GetTransaction() == nil || resp.GetTransaction().GetId() == "" {
		return domain.LedgerTransferResult{}, fmt.Errorf("ledger transfer returned empty transaction")
	}

	return domain.LedgerTransferResult{
		TransactionID: resp.GetTransaction().GetId(),
		Replayed:      resp.GetReplayed(),
	}, nil
}

func classifyLedgerError(err error) error {
	st, ok := status.FromError(err)
	if !ok {
		return fmt.Errorf("ledger transfer: %w", err)
	}

	switch st.Code() {
	case codes.InvalidArgument,
		codes.FailedPrecondition,
		codes.NotFound,
		codes.PermissionDenied,
		codes.Unauthenticated,
		codes.AlreadyExists:
		return fmt.Errorf("%w: [%s] %s", domain.ErrLedgerNonRetryable, st.Code(), st.Message())
	default:
		// Aborted (ErrTransferInFlight), Unavailable (circuit open / network),
		// ResourceExhausted (pool acquire timeout), DeadlineExceeded, Internal: retryable.
		return fmt.Errorf("ledger transfer [%s]: %w", st.Code(), err)
	}
}
