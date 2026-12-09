package temporal

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"

	"github.com/phuongdpham/fintech/apps/gateway-svc/internal/domain"
)

// WorkflowClient is the minimal Temporal client surface used by WorkflowAdapter.
type WorkflowClient interface {
	ExecuteWorkflow(ctx context.Context, options client.StartWorkflowOptions, workflow any, args ...any) (client.WorkflowRun, error)
	QueryWorkflow(ctx context.Context, workflowID, runID, queryType string, args ...any) (converter.EncodedValue, error)
	SignalWorkflow(ctx context.Context, workflowID, runID, signalName string, arg any) error
}

// WorkflowAdapter implements domain.OutboundBankTransferWorkflow backed by Temporal.
type WorkflowAdapter struct {
	client    WorkflowClient
	taskQueue string
	policy    SagaPolicy
}

func NewWorkflowAdapter(c WorkflowClient, taskQueue string, policy SagaPolicy) *WorkflowAdapter {
	return &WorkflowAdapter{
		client:    c,
		taskQueue: taskQueue,
		policy:    policy.withDefaults(),
	}
}

// StartResult captures the outcome of StartWithResult, including whether an
// existing workflow was reused idempotently.
type StartResult struct {
	WorkflowID domain.WorkflowID
	Snapshot   domain.Snapshot[domain.OutboundBankTransferState]
	Replayed   bool
}

// Start implements domain.PaymentWorkflow.Start.
func (a *WorkflowAdapter) Start(ctx context.Context, req domain.OutboundBankTransferRequest) (domain.WorkflowID, error) {
	res, err := a.StartWithResult(ctx, req)
	if err != nil {
		return domain.WorkflowID{}, err
	}
	return res.WorkflowID, nil
}

// StartWithResult starts the workflow using deterministic UUIDv5(tenant_id, idempotency_key)
// as WorkflowID with USE_EXISTING + REJECT_DUPLICATE, and verifies RequestFingerprint on any
// reused running or terminated execution.
func (a *WorkflowAdapter) StartWithResult(ctx context.Context, req domain.OutboundBankTransferRequest) (StartResult, error) {
	if err := req.Validate(); err != nil {
		return StartResult{}, err
	}
	if req.ClearingAccountID == uuid.Nil || req.SettlementAccountID == uuid.Nil {
		return StartResult{}, domain.ErrClearingAccountsMissing
	}

	transferID := domain.OutboundTransferID(req.TenantID, req.IdempotencyKey)
	wfID := domain.WorkflowID{
		Kind: domain.WorkflowKindOutboundBankTransfer,
		ID:   transferID,
	}
	fingerprint := req.RequestFingerprint()

	opts := client.StartWorkflowOptions{
		ID:                       transferID.String(),
		TaskQueue:                a.taskQueue,
		WorkflowIDConflictPolicy: enumspb.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING,
		WorkflowIDReusePolicy:    enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE,
	}

	input := OutboundTransferInput{
		TransferID:          transferID,
		TenantID:            req.TenantID,
		IdempotencyKey:      req.IdempotencyKey,
		UserAccountID:       req.UserAccountID,
		ClearingAccountID:   req.ClearingAccountID,
		SettlementAccountID: req.SettlementAccountID,
		Amount:              req.Amount,
		Currency:            req.Currency,
		Country:             req.Country,
		Destination:         req.Destination,
		RequestFingerprint:  fingerprint,
		Policy:              a.policy,
	}

	_, err := a.client.ExecuteWorkflow(ctx, opts, OutboundBankTransferWorkflowName, input)
	replayed := false
	if err != nil {
		var alreadyStarted *serviceerror.WorkflowExecutionAlreadyStarted
		if !errors.As(err, &alreadyStarted) {
			return StartResult{}, fmt.Errorf("temporal: start workflow: %w", err)
		}
		replayed = true
	}

	// Query state on both conflict (closed workflow rejected by REJECT_DUPLICATE) and
	// nil error (fresh start OR running workflow linked by USE_EXISTING) to verify fingerprint.
	snap, qErr := a.Query(ctx, wfID)
	if qErr != nil {
		return StartResult{}, fmt.Errorf("temporal: verify started workflow state: %w", qErr)
	}
	if snap.Details != nil && snap.Details.RequestFingerprint != "" && snap.Details.RequestFingerprint != fingerprint {
		return StartResult{}, domain.ErrIdempotencyConflict
	}

	return StartResult{
		WorkflowID: wfID,
		Snapshot:   snap,
		Replayed:   replayed,
	}, nil
}

// Query reads the current workflow snapshot from Temporal's state query handler.
func (a *WorkflowAdapter) Query(ctx context.Context, id domain.WorkflowID) (domain.Snapshot[domain.OutboundBankTransferState], error) {
	if id.ID == uuid.Nil {
		return domain.Snapshot[domain.OutboundBankTransferState]{}, domain.ErrWorkflowNotFound
	}
	val, err := a.client.QueryWorkflow(ctx, id.ID.String(), "", QueryNameState)
	if err != nil {
		var notFound *serviceerror.NotFound
		if errors.As(err, &notFound) {
			return domain.Snapshot[domain.OutboundBankTransferState]{}, domain.ErrWorkflowNotFound
		}
		return domain.Snapshot[domain.OutboundBankTransferState]{}, fmt.Errorf("temporal: query workflow: %w", err)
	}
	var snap domain.Snapshot[domain.OutboundBankTransferState]
	if err := val.Get(&snap); err != nil {
		return domain.Snapshot[domain.OutboundBankTransferState]{}, fmt.Errorf("temporal: decode snapshot: %w", err)
	}
	return snap, nil
}

// Signal delivers a manual resolution event to a workflow in MANUAL_REVIEW state.
func (a *WorkflowAdapter) Signal(ctx context.Context, id domain.WorkflowID, ev domain.Event) error {
	if ev.ID == uuid.Nil {
		return domain.ErrInvalidEventID
	}
	if ev.Kind != domain.EventKindManualCommit && ev.Kind != domain.EventKindManualCompensate {
		return domain.ErrInvalidResolution
	}

	snap, err := a.Query(ctx, id)
	if err != nil {
		return err
	}
	if snap.State != domain.OutboundManualReview {
		return domain.ErrInvalidEvent
	}

	if err := a.client.SignalWorkflow(ctx, id.ID.String(), "", SignalManualResolution, ev); err != nil {
		var notFound *serviceerror.NotFound
		if errors.As(err, &notFound) {
			return domain.ErrWorkflowNotFound
		}
		return fmt.Errorf("temporal: signal workflow: %w", err)
	}
	return nil
}

// Cancel requests cancellation via a cancel signal; only legal while state == REQUESTED.
func (a *WorkflowAdapter) Cancel(ctx context.Context, id domain.WorkflowID, reason string) error {
	snap, err := a.Query(ctx, id)
	if err != nil {
		return err
	}
	if !snap.State.Cancellable() {
		return domain.ErrCannotCancel
	}
	if err := a.client.SignalWorkflow(ctx, id.ID.String(), "", SignalCancel, CancelSignal{Reason: reason}); err != nil {
		var notFound *serviceerror.NotFound
		if errors.As(err, &notFound) {
			return domain.ErrWorkflowNotFound
		}
		return fmt.Errorf("temporal: cancel signal: %w", err)
	}
	return nil
}
