package usecase

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"

	"github.com/phuongdpham/fintech/apps/gateway-svc/internal/config"
	"github.com/phuongdpham/fintech/apps/gateway-svc/internal/domain"
	gwtemporal "github.com/phuongdpham/fintech/apps/gateway-svc/internal/temporal"
)

// AccountResolver resolves per-(tenant, currency) clearing and settlement account IDs.
type AccountResolver interface {
	Resolve(tenantID string, currency domain.Currency) (config.AccountPair, error)
}

// starterWithResult is optionally implemented by workflow adapters that return
// both the snapshot and replay flag in one round-trip.
type starterWithResult interface {
	StartWithResult(ctx context.Context, req domain.OutboundBankTransferRequest) (gwtemporal.StartResult, error)
}

// InitiateOutput is returned by OutboundBankTransferUsecase.Initiate.
type InitiateOutput struct {
	TransferID uuid.UUID
	State      domain.OutboundBankTransferState
	Replayed   bool
}

// OutboundBankTransferUsecase orchestrates gateway-svc outbound transfer commands and queries.
type OutboundBankTransferUsecase struct {
	workflows domain.OutboundBankTransferWorkflow
	accounts  AccountResolver
	now       func() time.Time
}

func NewOutboundBankTransferUsecase(wf domain.OutboundBankTransferWorkflow, accounts AccountResolver) *OutboundBankTransferUsecase {
	return &OutboundBankTransferUsecase{
		workflows: wf,
		accounts:  accounts,
		now:       func() time.Time { return time.Now().UTC() },
	}
}

func (u *OutboundBankTransferUsecase) Initiate(ctx context.Context, req domain.OutboundBankTransferRequest) (InitiateOutput, error) {
	if err := req.Validate(); err != nil {
		return InitiateOutput{}, err
	}

	pair, err := u.accounts.Resolve(req.TenantID, req.Currency)
	if err != nil {
		return InitiateOutput{}, err
	}
	req.ClearingAccountID = pair.Clearing
	req.SettlementAccountID = pair.Settlement

	if sr, ok := u.workflows.(starterWithResult); ok {
		res, err := sr.StartWithResult(ctx, req)
		if err != nil {
			return InitiateOutput{}, err
		}
		return InitiateOutput{
			TransferID: res.WorkflowID.ID,
			State:      res.Snapshot.State,
			Replayed:   res.Replayed,
		}, nil
	}

	wfID, err := u.workflows.Start(ctx, req)
	if err != nil {
		return InitiateOutput{}, err
	}
	return InitiateOutput{
		TransferID: wfID.ID,
		State:      domain.OutboundRequested,
	}, nil
}

func (u *OutboundBankTransferUsecase) Get(ctx context.Context, transferID uuid.UUID) (domain.Snapshot[domain.OutboundBankTransferState], error) {
	return u.workflows.Query(ctx, domain.WorkflowID{
		Kind: domain.WorkflowKindOutboundBankTransfer,
		ID:   transferID,
	})
}

func (u *OutboundBankTransferUsecase) ResolveManualReview(
	ctx context.Context,
	transferID uuid.UUID,
	eventID uuid.UUID,
	kind string,
	actor string,
	reason string,
) error {
	if eventID == uuid.Nil {
		return domain.ErrInvalidEventID
	}
	if kind != domain.EventKindManualCommit && kind != domain.EventKindManualCompensate {
		return domain.ErrInvalidResolution
	}
	var payload []byte
	if reason != "" {
		payload, _ = json.Marshal(map[string]string{"reason": reason})
	}
	return u.workflows.Signal(ctx, domain.WorkflowID{
		Kind: domain.WorkflowKindOutboundBankTransfer,
		ID:   transferID,
	}, domain.Event{
		ID:         eventID,
		Kind:       kind,
		OccurredAt: u.now(),
		Source:     actor,
		Payload:    domain.RawJSON(payload),
	})
}

func (u *OutboundBankTransferUsecase) Cancel(ctx context.Context, transferID uuid.UUID, reason string) error {
	return u.workflows.Cancel(ctx, domain.WorkflowID{
		Kind: domain.WorkflowKindOutboundBankTransfer,
		ID:   transferID,
	}, reason)
}
