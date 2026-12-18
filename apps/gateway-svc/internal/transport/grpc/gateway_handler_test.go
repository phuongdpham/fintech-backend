package grpc

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/phuongdpham/fintech/apps/gateway-svc/internal/config"
	"github.com/phuongdpham/fintech/apps/gateway-svc/internal/domain"
	"github.com/phuongdpham/fintech/apps/gateway-svc/internal/usecase"
	gatewaypb "github.com/phuongdpham/fintech/libs/go/proto-gen/fintech/gateway/v1"
)

type stubAccountResolver struct {
	pair config.AccountPair
}

func (s stubAccountResolver) Resolve(string, domain.Currency) (config.AccountPair, error) {
	return s.pair, nil
}

type stubWorkflowPort struct {
	startID   domain.WorkflowID
	startErr  error
	querySnap domain.Snapshot[domain.OutboundBankTransferState]
	queryErr  error
	signalErr error
	cancelErr error
}

func (s *stubWorkflowPort) Start(context.Context, domain.OutboundBankTransferRequest) (domain.WorkflowID, error) {
	return s.startID, s.startErr
}

func (s *stubWorkflowPort) Signal(context.Context, domain.WorkflowID, domain.Event) error {
	return s.signalErr
}

func (s *stubWorkflowPort) Query(context.Context, domain.WorkflowID) (domain.Snapshot[domain.OutboundBankTransferState], error) {
	return s.querySnap, s.queryErr
}

func (s *stubWorkflowPort) Cancel(context.Context, domain.WorkflowID, string) error {
	return s.cancelErr
}

func TestGatewayHandler_RPCsAndTenantIsolation(t *testing.T) {
	userAcct := uuid.Must(uuid.NewV7())
	clearing := uuid.Must(uuid.NewV7())
	settlement := uuid.Must(uuid.NewV7())
	transferID := domain.OutboundTransferID("tenant-a", "idem-1")

	wf := &stubWorkflowPort{
		startID: domain.WorkflowID{Kind: domain.WorkflowKindOutboundBankTransfer, ID: transferID},
		querySnap: domain.Snapshot[domain.OutboundBankTransferState]{
			ID:        domain.WorkflowID{Kind: domain.WorkflowKindOutboundBankTransfer, ID: transferID},
			State:     domain.OutboundManualReview,
			CreatedAt: time.Now().UTC(),
			UpdatedAt: time.Now().UTC(),
			Details: &domain.OutboundTransferDetails{
				TenantID:       "tenant-a",
				IdempotencyKey: "idem-1",
				UserAccountID:  userAcct,
				Amount:         domain.Amount("100.0000"),
				Currency:       domain.Currency("SGD"),
				Country:        "SG",
				Destination:    domain.OutboundDestination{Kind: "paynow_proxy", Token: "+6591234567"},
			},
		},
	}

	uc := usecase.NewOutboundBankTransferUsecase(wf, stubAccountResolver{
		pair: config.AccountPair{Clearing: clearing, Settlement: settlement},
	})
	h := NewGatewayHandler(uc, nil)

	ctxA := WithClaims(t.Context(), &Claims{Tenant: "tenant-a", Subject: "user-1"})
	ctxOpsA := WithClaims(t.Context(), &Claims{Tenant: "tenant-a", Subject: "ops-1", Roles: []string{RoleOps}})
	ctxB := WithClaims(t.Context(), &Claims{Tenant: "tenant-b", Subject: "ops-2", Roles: []string{RoleOps}})

	// Initiate happy path
	initResp, err := h.InitiateOutboundTransfer(ctxA, &gatewaypb.InitiateOutboundTransferRequest{
		IdempotencyKey:   "idem-1",
		UserAccountId:    userAcct.String(),
		Amount:           "100.0000",
		Currency:         "SGD",
		Country:          "SG",
		DestinationKind:  "paynow_proxy",
		DestinationToken: "+6591234567",
	})
	if err != nil {
		t.Fatalf("InitiateOutboundTransfer: %v", err)
	}
	if initResp.GetTransferId() != transferID.String() {
		t.Fatalf("transfer_id = %q, want %q", initResp.GetTransferId(), transferID)
	}

	// Idempotency conflict maps to AlreadyExists
	wf.startErr = domain.ErrIdempotencyConflict
	_, err = h.InitiateOutboundTransfer(ctxA, &gatewaypb.InitiateOutboundTransferRequest{
		IdempotencyKey:   "idem-1",
		UserAccountId:    userAcct.String(),
		Amount:           "200.0000",
		Currency:         "SGD",
		Country:          "SG",
		DestinationKind:  "paynow_proxy",
		DestinationToken: "+6591234567",
	})
	if status.Code(err) != codes.AlreadyExists {
		t.Fatalf("conflict code = %s, want AlreadyExists", status.Code(err))
	}
	wf.startErr = nil

	// Cross-tenant Get is blocked as NotFound
	_, err = h.GetOutboundTransfer(ctxB, &gatewaypb.GetOutboundTransferRequest{TransferId: transferID.String()})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("cross-tenant Get code = %s, want NotFound", status.Code(err))
	}

	// Same-tenant Get succeeds
	getResp, err := h.GetOutboundTransfer(ctxA, &gatewaypb.GetOutboundTransferRequest{TransferId: transferID.String()})
	if err != nil {
		t.Fatalf("GetOutboundTransfer: %v", err)
	}
	if getResp.GetTransfer().GetState() != gatewaypb.OutboundTransferState_OUTBOUND_TRANSFER_STATE_MANUAL_REVIEW {
		t.Fatalf("state = %v", getResp.GetTransfer().GetState())
	}

	// ResolveManualReview requires ops role
	_, err = h.ResolveManualReview(ctxA, &gatewaypb.ResolveManualReviewRequest{
		TransferId: transferID.String(),
		EventId:    uuid.Must(uuid.NewV7()).String(),
		Resolution: gatewaypb.ManualResolution_MANUAL_RESOLUTION_COMMIT,
		Reason:     "unauthorized caller",
	})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("non-ops ResolveManualReview code = %s, want PermissionDenied", status.Code(err))
	}

	// ResolveManualReview succeeds for owning tenant with ops role
	resResp, err := h.ResolveManualReview(ctxOpsA, &gatewaypb.ResolveManualReviewRequest{
		TransferId: transferID.String(),
		EventId:    uuid.Must(uuid.NewV7()).String(),
		Resolution: gatewaypb.ManualResolution_MANUAL_RESOLUTION_COMMIT,
		Reason:     "verified with bank",
	})
	if err != nil || !resResp.GetAccepted() {
		t.Fatalf("ResolveManualReview: resp=%+v err=%v", resResp, err)
	}

	// Cancel returns FailedPrecondition when ErrCannotCancel
	wf.cancelErr = domain.ErrCannotCancel
	_, err = h.CancelOutboundTransfer(ctxA, &gatewaypb.CancelOutboundTransferRequest{
		TransferId: transferID.String(),
		Reason:     "too late",
	})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("Cancel code = %s, want FailedPrecondition", status.Code(err))
	}
}
