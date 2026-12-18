package infrastructure

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/phuongdpham/fintech/apps/gateway-svc/internal/domain"
	ledgerpb "github.com/phuongdpham/fintech/libs/go/proto-gen/fintech/ledger/v1"
)

type stubLedgerServiceClient struct {
	transferFn func(ctx context.Context, in *ledgerpb.TransferRequest) (*ledgerpb.TransferResponse, error)
}

func (s *stubLedgerServiceClient) Transfer(ctx context.Context, in *ledgerpb.TransferRequest, _ ...grpc.CallOption) (*ledgerpb.TransferResponse, error) {
	return s.transferFn(ctx, in)
}

func (s *stubLedgerServiceClient) GetTransaction(context.Context, *ledgerpb.GetTransactionRequest, ...grpc.CallOption) (*ledgerpb.GetTransactionResponse, error) {
	return nil, status.Error(codes.Unimplemented, "not used")
}

func TestGRPCLedgerClient_Transfer_SuccessAndReplay(t *testing.T) {
	from := uuid.Must(uuid.NewV7())
	to := uuid.Must(uuid.NewV7())
	txID := uuid.Must(uuid.NewV7()).String()

	cases := []struct {
		name      string
		replayed  bool
		actor     string
		wantActor string
	}{
		{"fresh commit default actor", false, "", "gateway-svc"},
		{"idempotent replay custom actor", true, "gateway-svc:ops/alice", "gateway-svc:ops/alice"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotMD metadata.MD
			var gotReq *ledgerpb.TransferRequest
			stub := &stubLedgerServiceClient{
				transferFn: func(ctx context.Context, in *ledgerpb.TransferRequest) (*ledgerpb.TransferResponse, error) {
					gotMD, _ = metadata.FromOutgoingContext(ctx)
					gotReq = in
					return &ledgerpb.TransferResponse{
						Transaction: &ledgerpb.Transaction{Id: txID},
						Replayed:    tc.replayed,
					}, nil
				},
			}

			c := NewGRPCLedgerClient(stub, "gateway-svc", time.Second)
			res, err := c.Transfer(t.Context(), domain.LedgerTransferRequest{
				TenantID:       "tenant-1",
				ActorSubject:   tc.actor,
				IdempotencyKey: from.String() + "_reserve",
				FromAccountID:  from,
				ToAccountID:    to,
				Amount:         domain.Amount("100.0000"),
				Currency:       domain.Currency("SGD"),
			})
			if err != nil {
				t.Fatalf("Transfer: %v", err)
			}
			if res.TransactionID != txID || res.Replayed != tc.replayed {
				t.Fatalf("got %+v, want tx=%s replayed=%v", res, txID, tc.replayed)
			}
			if v := gotMD.Get(headerTenantID); len(v) != 1 || v[0] != "tenant-1" {
				t.Fatalf("x-tenant-id = %v", v)
			}
			if v := gotMD.Get(headerActorSubject); len(v) != 1 || v[0] != tc.wantActor {
				t.Fatalf("x-actor-subject = %v, want %q", v, tc.wantActor)
			}
			if gotReq.GetIdempotencyKey() != from.String()+"_reserve" {
				t.Fatalf("idempotency_key = %q", gotReq.GetIdempotencyKey())
			}
		})
	}
}

func TestGRPCLedgerClient_Transfer_ErrorClassification(t *testing.T) {
	cases := []struct {
		name         string
		code         codes.Code
		msg          string
		nonRetryable bool
	}{
		// Non-retryable ledger errors
		{"fingerprint mismatch", codes.FailedPrecondition, "request fingerprint mismatch", true},
		{"account frozen", codes.FailedPrecondition, "account frozen", true},
		{"idempotency key failed", codes.AlreadyExists, "idempotency key failed", true},
		{"invalid argument", codes.InvalidArgument, "invalid currency", true},
		{"account not found", codes.NotFound, "account not found", true},
		{"tenant mismatch", codes.PermissionDenied, "account tenant mismatch", true},
		{"unauthenticated", codes.Unauthenticated, "missing edge identity headers", true},

		// Retryable ledger errors
		{"transfer in flight", codes.Aborted, "transfer in flight", false},
		{"circuit open", codes.Unavailable, "circuit open", false},
		{"pool starved", codes.ResourceExhausted, "acquire timeout", false},
		{"deadline exceeded", codes.DeadlineExceeded, "deadline exceeded", false},
	}

	req := domain.LedgerTransferRequest{
		TenantID:       "tenant-1",
		IdempotencyKey: "k_reserve",
		FromAccountID:  uuid.Must(uuid.NewV7()),
		ToAccountID:    uuid.Must(uuid.NewV7()),
		Amount:         domain.Amount("50.0000"),
		Currency:       domain.Currency("SGD"),
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := &stubLedgerServiceClient{
				transferFn: func(context.Context, *ledgerpb.TransferRequest) (*ledgerpb.TransferResponse, error) {
					return nil, status.Error(tc.code, tc.msg)
				},
			}
			c := NewGRPCLedgerClient(stub, "gateway-svc", time.Second)
			_, err := c.Transfer(t.Context(), req)
			if err == nil {
				t.Fatal("expected error")
			}
			gotNonRetryable := errors.Is(err, domain.ErrLedgerNonRetryable)
			if gotNonRetryable != tc.nonRetryable {
				t.Fatalf("nonRetryable = %v, want %v (err=%v)", gotNonRetryable, tc.nonRetryable, err)
			}
		})
	}
}
