package temporal

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	sdktemporal "go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"github.com/phuongdpham/fintech/apps/gateway-svc/internal/domain"
)

const (
	OutboundBankTransferWorkflowName = "OutboundBankTransferWorkflow"

	QueryNameState         = "state"
	SignalManualResolution = "manual_resolution"
	SignalCancel           = "cancel"
)

// SagaPolicy tunes workflow activity timeouts and status polling behavior.
type SagaPolicy struct {
	DispatchTimeout                  time.Duration
	QueryStatusMaxAttempts           int
	QueryStatusPollDelay             time.Duration
	QueryStatusMaxPollDelay          time.Duration
	SettlementScheduleToCloseTimeout time.Duration
	// PreReserveDelay is optional (0 in production); allows deterministic pre-reserve cancellation tests.
	PreReserveDelay time.Duration
}

func (p SagaPolicy) withDefaults() SagaPolicy {
	if p.DispatchTimeout <= 0 {
		p.DispatchTimeout = 5 * time.Second
	}
	if p.QueryStatusMaxAttempts < 1 {
		p.QueryStatusMaxAttempts = 5
	}
	if p.QueryStatusPollDelay <= 0 {
		p.QueryStatusPollDelay = 2 * time.Second
	}
	if p.QueryStatusMaxPollDelay <= 0 {
		p.QueryStatusMaxPollDelay = 30 * time.Second
	}
	if p.QueryStatusMaxPollDelay < p.QueryStatusPollDelay {
		p.QueryStatusMaxPollDelay = p.QueryStatusPollDelay
	}
	if p.SettlementScheduleToCloseTimeout <= 0 {
		p.SettlementScheduleToCloseTimeout = 15 * time.Minute
	}
	return p
}

// OutboundTransferInput is the serializable argument to OutboundBankTransferWorkflow.
type OutboundTransferInput struct {
	TransferID          uuid.UUID
	TenantID            string
	InitiatedBy         string
	IdempotencyKey      string
	UserAccountID       uuid.UUID
	ClearingAccountID   uuid.UUID
	SettlementAccountID uuid.UUID
	Amount              domain.Amount
	Currency            domain.Currency
	Country             string
	Destination         domain.OutboundDestination
	RequestFingerprint  string
	Policy              SagaPolicy
}

// CancelSignal is delivered via SignalCancel while the workflow is in REQUESTED state.
type CancelSignal struct {
	Reason string
}

// OutboundBankTransferWorkflow orchestrates the 2-phase interbank transfer saga:
// Reserve (USER->CLEARING) -> DispatchToBank -> QueryStatus on ambiguous timeout
// -> Commit (CLEARING->SETTLEMENT) or Compensate (CLEARING->USER), or MANUAL_REVIEW.
func OutboundBankTransferWorkflow(ctx workflow.Context, in OutboundTransferInput) (domain.Snapshot[domain.OutboundBankTransferState], error) {
	policy := in.Policy.withDefaults()
	now := workflow.Now(ctx)

	snap := domain.Snapshot[domain.OutboundBankTransferState]{
		ID: domain.WorkflowID{
			Kind: domain.WorkflowKindOutboundBankTransfer,
			ID:   in.TransferID,
		},
		State:      domain.OutboundRequested,
		CreatedAt:  now,
		UpdatedAt:  now,
		NextAction: "reserve",
		Details: &domain.OutboundTransferDetails{
			TenantID:           in.TenantID,
			IdempotencyKey:     in.IdempotencyKey,
			UserAccountID:      in.UserAccountID,
			Amount:             in.Amount,
			Currency:           in.Currency,
			Country:            in.Country,
			Destination:        in.Destination,
			RequestFingerprint: in.RequestFingerprint,
		},
	}

	record := func(eventType string, payload any) {
		var raw json.RawMessage
		if payload != nil {
			if b, err := json.Marshal(payload); err == nil {
				raw = domain.RawJSON(b)
			}
		}
		ts := workflow.Now(ctx)
		snap.UpdatedAt = ts
		snap.History = append(snap.History, domain.HistoryRecord{
			EventType:  eventType,
			OccurredAt: ts,
			Details:    raw,
		})
	}

	transition := func(next domain.OutboundBankTransferState, nextAction, eventType string, payload any) error {
		if !snap.State.CanTransitionTo(next) {
			return fmt.Errorf("%w: %s -> %s", domain.ErrInvalidTransition, snap.State, next)
		}
		snap.State = next
		snap.NextAction = nextAction
		record(eventType, payload)
		return nil
	}

	record("workflow.started", map[string]string{
		"tenant_id":       in.TenantID,
		"idempotency_key": in.IdempotencyKey,
	})

	// Register live state query handler immediately so Start/Get/Cancel can inspect state.
	if err := workflow.SetQueryHandler(ctx, QueryNameState, func() (domain.Snapshot[domain.OutboundBankTransferState], error) {
		return cloneSnapshot(snap), nil
	}); err != nil {
		return snap, err
	}

	cancelCh := workflow.GetSignalChannel(ctx, SignalCancel)
	manualCh := workflow.GetSignalChannel(ctx, SignalManualResolution)
	seenManualEvents := make(map[uuid.UUID]struct{})

	// Check for cancellation while still in REQUESTED (before any funds move).
	if cancelled, reason := checkPreReserveCancel(ctx, cancelCh, policy.PreReserveDelay); cancelled {
		if err := transition(domain.OutboundCancelled, "", "workflow.cancelled", map[string]string{"reason": reason}); err != nil {
			return snap, err
		}
		return snap, nil
	}

	var acts *Activities
	actorSubject := ""
	if in.InitiatedBy != "" {
		actorSubject = "gateway-svc:" + in.InitiatedBy
	}

	// Phase 1: Reserve (USER -> CLEARING) — bounded fast-fail since funds remain in USER on failure.
	reserveOpts := workflow.ActivityOptions{
		StartToCloseTimeout: 30 * time.Second,
		RetryPolicy: &sdktemporal.RetryPolicy{
			InitialInterval:        time.Second,
			BackoffCoefficient:     2.0,
			MaximumInterval:        30 * time.Second,
			MaximumAttempts:        5,
			NonRetryableErrorTypes: []string{ErrTypeLedgerNonRetryable},
		},
	}
	// Phase 3: Commit / Compensate — funds are already in CLEARING and bank outcome is known.
	// Retry transient ledger/DB failovers until SettlementScheduleToCloseTimeout before escalating.
	settlementOpts := workflow.ActivityOptions{
		StartToCloseTimeout:    30 * time.Second,
		ScheduleToCloseTimeout: policy.SettlementScheduleToCloseTimeout,
		RetryPolicy: &sdktemporal.RetryPolicy{
			InitialInterval:        time.Second,
			BackoffCoefficient:     2.0,
			MaximumInterval:        60 * time.Second,
			MaximumAttempts:        0,
			NonRetryableErrorTypes: []string{ErrTypeLedgerNonRetryable},
		},
	}
	reserveCtx := workflow.WithActivityOptions(ctx, reserveOpts)
	var reserveRes domain.LedgerTransferResult
	if err := workflow.ExecuteActivity(reserveCtx, acts.ReserveFunds, LedgerLegInput{
		TransferID:    in.TransferID,
		TenantID:      in.TenantID,
		ActorSubject:  actorSubject,
		FromAccountID: in.UserAccountID,
		ToAccountID:   in.ClearingAccountID,
		Amount:        in.Amount,
		Currency:      in.Currency,
	}).Get(ctx, &reserveRes); err != nil {
		snap.LastError = err.Error()
		if tErr := transition(domain.OutboundFailed, "", "ledger.reserve_failed", map[string]string{"error": err.Error()}); tErr != nil {
			return snap, tErr
		}
		return snap, nil
	}

	snap.Details.ReserveTxID = reserveRes.TransactionID
	if err := transition(domain.OutboundReserved, "dispatch", "ledger.reserved", map[string]any{
		"tx_id":    reserveRes.TransactionID,
		"replayed": reserveRes.Replayed,
	}); err != nil {
		return snap, err
	}

	// Phase 2: Dispatch to interbank switch (MaximumAttempts=1 — never blindly retry on timeout).
	if err := transition(domain.OutboundInFlight, "dispatch", "bank.dispatch_started", nil); err != nil {
		return snap, err
	}

	dispatchOpts := workflow.ActivityOptions{
		StartToCloseTimeout: policy.DispatchTimeout,
		RetryPolicy: &sdktemporal.RetryPolicy{
			MaximumAttempts: 1,
		},
	}
	dispatchCtx := workflow.WithActivityOptions(ctx, dispatchOpts)
	var dispatchRes domain.BankDispatchResult
	dispatchErr := workflow.ExecuteActivity(dispatchCtx, acts.DispatchToBank, DispatchInput{
		TransferID:  in.TransferID,
		TenantID:    in.TenantID,
		Amount:      in.Amount,
		Currency:    in.Currency,
		Country:     in.Country,
		Destination: in.Destination,
	}).Get(ctx, &dispatchRes)

	type sagaAction int
	const (
		actionCommit sagaAction = iota
		actionCompensate
		actionManualReview
	)

	var next sagaAction
	switch {
	case dispatchErr == nil && !dispatchRes.Rejected:
		snap.Details.BankRef = dispatchRes.BankRef
		record("bank.dispatched", map[string]string{"bank_ref": dispatchRes.BankRef})
		next = actionCommit

	case dispatchErr == nil && dispatchRes.Rejected:
		snap.LastError = fmt.Sprintf("%s: %s", dispatchRes.RejectCode, dispatchRes.RejectMessage)
		record("bank.rejected", map[string]string{
			"code":    dispatchRes.RejectCode,
			"message": dispatchRes.RejectMessage,
		})
		next = actionCompensate

	default:
		// Ambiguous timeout / network failure: poll QueryBankStatus before touching CLEARING funds.
		snap.LastError = dispatchErr.Error()
		snap.NextAction = "query_status"
		record("bank.ambiguous_timeout", map[string]string{"error": dispatchErr.Error()})

		statusOutcome := pollBankStatus(ctx, acts, in.TransferID, policy, record)
		switch statusOutcome.Status {
		case domain.SwitchStatusDebited:
			snap.Details.BankRef = statusOutcome.BankRef
			snap.LastError = ""
			record("bank.status_confirmed_debited", map[string]string{"bank_ref": statusOutcome.BankRef})
			next = actionCommit
		case domain.SwitchStatusNotDebited:
			if statusOutcome.RejectCode != "" {
				snap.LastError = fmt.Sprintf("%s: %s", statusOutcome.RejectCode, statusOutcome.RejectMessage)
			}
			record("bank.status_confirmed_not_debited", map[string]string{"code": statusOutcome.RejectCode})
			next = actionCompensate
		default:
			snap.LastError = "ambiguous bank timeout unresolved after status inquiry attempts"
			next = actionManualReview
		}
	}

	// Phase 3: Finalize (Commit / Compensate) or escalate to MANUAL_REVIEW.
	// CommitFunds and CompensateFunds execute on a disconnected context so workflow
	// cancellation can never strand reserved funds in CLEARING.
	for {
		switch next {
		case actionCommit:
			if err := transition(domain.OutboundCommitting, "commit", "ledger.commit_started", nil); err != nil {
				return snap, err
			}
			discCtx, _ := workflow.NewDisconnectedContext(ctx)
			commitCtx := workflow.WithActivityOptions(discCtx, settlementOpts)
			var commitRes domain.LedgerTransferResult
			if err := workflow.ExecuteActivity(commitCtx, acts.CommitFunds, LedgerLegInput{
				TransferID:    in.TransferID,
				TenantID:      in.TenantID,
				ActorSubject:  actorSubject,
				FromAccountID: in.ClearingAccountID,
				ToAccountID:   in.SettlementAccountID,
				Amount:        in.Amount,
				Currency:      in.Currency,
			}).Get(discCtx, &commitRes); err != nil {
				snap.LastError = fmt.Sprintf("commit failed: %v", err)
				next = actionManualReview
				continue
			}
			snap.Details.CommitTxID = commitRes.TransactionID
			snap.LastError = ""
			if err := transition(domain.OutboundSettled, "", "ledger.committed", map[string]any{
				"tx_id":    commitRes.TransactionID,
				"replayed": commitRes.Replayed,
			}); err != nil {
				return snap, err
			}
			return snap, nil

		case actionCompensate:
			if err := transition(domain.OutboundCompensating, "compensate", "ledger.compensate_started", nil); err != nil {
				return snap, err
			}
			discCtx, _ := workflow.NewDisconnectedContext(ctx)
			compCtx := workflow.WithActivityOptions(discCtx, settlementOpts)
			var compRes domain.LedgerTransferResult
			if err := workflow.ExecuteActivity(compCtx, acts.CompensateFunds, LedgerLegInput{
				TransferID:    in.TransferID,
				TenantID:      in.TenantID,
				ActorSubject:  actorSubject,
				FromAccountID: in.ClearingAccountID,
				ToAccountID:   in.UserAccountID,
				Amount:        in.Amount,
				Currency:      in.Currency,
			}).Get(discCtx, &compRes); err != nil {
				snap.LastError = fmt.Sprintf("compensate failed: %v", err)
				next = actionManualReview
				continue
			}
			snap.Details.CompensateTxID = compRes.TransactionID
			if err := transition(domain.OutboundFailed, "", "ledger.compensated", map[string]any{
				"tx_id":    compRes.TransactionID,
				"replayed": compRes.Replayed,
			}); err != nil {
				return snap, err
			}
			return snap, nil

		case actionManualReview:
			if err := transition(domain.OutboundManualReview, "await_manual_review", "workflow.manual_review", map[string]string{
				"reason": snap.LastError,
			}); err != nil {
				return snap, err
			}

			// Block until an operator delivers a deduplicated manual resolution signal.
			for {
				var ev domain.Event
				manualCh.Receive(ctx, &ev)
				if ev.ID != uuid.Nil {
					if _, dup := seenManualEvents[ev.ID]; dup {
						continue
					}
					seenManualEvents[ev.ID] = struct{}{}
				}
				switch ev.Kind {
				case domain.EventKindManualCommit:
					if ev.Source != "" {
						actorSubject = "gateway-svc:ops/" + ev.Source
					}
					record("manual.commit_received", map[string]string{"event_id": ev.ID.String(), "source": ev.Source})
					next = actionCommit
				case domain.EventKindManualCompensate:
					if ev.Source != "" {
						actorSubject = "gateway-svc:ops/" + ev.Source
					}
					record("manual.compensate_received", map[string]string{"event_id": ev.ID.String(), "source": ev.Source})
					next = actionCompensate
				default:
					record("manual.ignored_event", map[string]string{"kind": ev.Kind})
					continue
				}
				// Drain any buffered duplicate signals queued in the same workflow task.
				for {
					var dup domain.Event
					if !manualCh.ReceiveAsync(&dup) {
						break
					}
					if dup.ID != uuid.Nil {
						seenManualEvents[dup.ID] = struct{}{}
					}
				}
				break
			}
		}
	}
}

func checkPreReserveCancel(ctx workflow.Context, cancelCh workflow.ReceiveChannel, delay time.Duration) (bool, string) {
	var sig CancelSignal
	if cancelCh.ReceiveAsync(&sig) {
		return true, sig.Reason
	}
	if delay <= 0 {
		return false, ""
	}
	var cancelled bool
	sel := workflow.NewSelector(ctx)
	sel.AddReceive(cancelCh, func(c workflow.ReceiveChannel, _ bool) {
		c.Receive(ctx, &sig)
		cancelled = true
	})
	sel.AddFuture(workflow.NewTimer(ctx, delay), func(workflow.Future) {})
	sel.Select(ctx)
	return cancelled, sig.Reason
}

func pollBankStatus(
	ctx workflow.Context,
	acts *Activities,
	transferID uuid.UUID,
	policy SagaPolicy,
	record func(eventType string, payload any),
) domain.BankStatusResult {
	queryOpts := workflow.ActivityOptions{
		StartToCloseTimeout: policy.DispatchTimeout,
		RetryPolicy: &sdktemporal.RetryPolicy{
			MaximumAttempts: 1,
		},
	}
	queryCtx := workflow.WithActivityOptions(ctx, queryOpts)

	delay := policy.QueryStatusPollDelay
	for attempt := 1; attempt <= policy.QueryStatusMaxAttempts; attempt++ {
		if attempt > 1 {
			if err := workflow.Sleep(ctx, delay); err != nil {
				return domain.BankStatusResult{Status: domain.SwitchStatusUnknown}
			}
			delay = min(delay*2, policy.QueryStatusMaxPollDelay)
		}
		var res domain.BankStatusResult
		err := workflow.ExecuteActivity(queryCtx, acts.QueryBankStatus, QueryStatusInput{
			TransferID: transferID,
		}).Get(ctx, &res)
		if err != nil {
			record("bank.status_query_error", map[string]any{"attempt": attempt, "error": err.Error()})
			continue
		}
		record("bank.status_queried", map[string]any{"attempt": attempt, "status": res.Status})
		if res.Status == domain.SwitchStatusDebited || res.Status == domain.SwitchStatusNotDebited {
			return res
		}
	}
	return domain.BankStatusResult{Status: domain.SwitchStatusUnknown}
}

func cloneSnapshot(s domain.Snapshot[domain.OutboundBankTransferState]) domain.Snapshot[domain.OutboundBankTransferState] {
	cp := s
	if s.Details != nil {
		d := *s.Details
		cp.Details = &d
	}
	if len(s.History) > 0 {
		cp.History = make([]domain.HistoryRecord, len(s.History))
		for i, h := range s.History {
			cp.History[i] = h
			if len(h.Details) > 0 {
				cp.History[i].Details = append(json.RawMessage(nil), h.Details...)
			} else {
				cp.History[i].Details = nil
			}
		}
	}
	return cp
}
