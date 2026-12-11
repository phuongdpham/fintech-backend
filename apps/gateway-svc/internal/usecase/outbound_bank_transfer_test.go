package usecase

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/phuongdpham/fintech/apps/gateway-svc/internal/config"
	"github.com/phuongdpham/fintech/apps/gateway-svc/internal/domain"
)

type stubAccounts struct {
	pair config.AccountPair
	err  error
}

func (s stubAccounts) Resolve(string, domain.Currency) (config.AccountPair, error) {
	return s.pair, s.err
}

type stubWorkflow struct {
	lastReq    domain.OutboundBankTransferRequest
	lastSignal domain.Event
	startID    domain.WorkflowID
	startErr   error
	signalErr  error
	cancelErr  error
	querySnap  domain.Snapshot[domain.OutboundBankTransferState]
	queryErr   error
}

func (s *stubWorkflow) Start(_ context.Context, req domain.OutboundBankTransferRequest) (domain.WorkflowID, error) {
	s.lastReq = req
	return s.startID, s.startErr
}

func (s *stubWorkflow) Signal(_ context.Context, _ domain.WorkflowID, ev domain.Event) error {
	s.lastSignal = ev
	return s.signalErr
}

func (s *stubWorkflow) Query(context.Context, domain.WorkflowID) (domain.Snapshot[domain.OutboundBankTransferState], error) {
	return s.querySnap, s.queryErr
}

func (s *stubWorkflow) Cancel(context.Context, domain.WorkflowID, string) error {
	return s.cancelErr
}

func TestOutboundBankTransferUsecase_InitiateAndResolve(t *testing.T) {
	clearing := uuid.Must(uuid.NewV7())
	settlement := uuid.Must(uuid.NewV7())
	user := uuid.Must(uuid.NewV7())
	expectedID := domain.OutboundTransferID("tenant-1", "idem-1")

	wf := &stubWorkflow{
		startID: domain.WorkflowID{Kind: domain.WorkflowKindOutboundBankTransfer, ID: expectedID},
	}
	uc := NewOutboundBankTransferUsecase(wf, stubAccounts{
		pair: config.AccountPair{Clearing: clearing, Settlement: settlement},
	})

	out, err := uc.Initiate(context.Background(), domain.OutboundBankTransferRequest{
		TenantID:       "tenant-1",
		IdempotencyKey: "idem-1",
		UserAccountID:  user,
		Amount:         domain.Amount("100.0000"),
		Currency:       domain.Currency("SGD"),
		Country:        "SG",
		Destination:    domain.OutboundDestination{Kind: "paynow_proxy", Token: "+6591234567"},
	})
	if err != nil {
		t.Fatalf("Initiate: %v", err)
	}
	if out.TransferID != expectedID {
		t.Fatalf("TransferID = %s, want %s", out.TransferID, expectedID)
	}
	if wf.lastReq.ClearingAccountID != clearing || wf.lastReq.SettlementAccountID != settlement {
		t.Fatalf("accounts not resolved into workflow request")
	}

	evID := uuid.Must(uuid.NewV7())
	if err := uc.ResolveManualReview(context.Background(), expectedID, evID, domain.EventKindManualCommit, "ops-1", "bank confirmed"); err != nil {
		t.Fatalf("ResolveManualReview: %v", err)
	}
	if wf.lastSignal.ID != evID || wf.lastSignal.Kind != domain.EventKindManualCommit {
		t.Fatalf("unexpected signal: %+v", wf.lastSignal)
	}

	if err := uc.ResolveManualReview(context.Background(), expectedID, uuid.Nil, domain.EventKindManualCommit, "ops-1", ""); !errors.Is(err, domain.ErrInvalidEventID) {
		t.Fatalf("expected ErrInvalidEventID, got %v", err)
	}
}
