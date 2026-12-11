package temporal

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/testsuite"

	"github.com/phuongdpham/fintech/apps/gateway-svc/internal/domain"
	"github.com/phuongdpham/fintech/apps/gateway-svc/internal/infrastructure/mockswitch"
)

type recordedTransfer struct {
	req domain.LedgerTransferRequest
}

type fakeLedger struct {
	mu               sync.Mutex
	calls            []recordedTransfer
	failOnceKey      string
	failOnceDone     bool
	failNKey         string
	failNRemaining   int
	failKeyPermanent string
	failErr          error
}

func (f *fakeLedger) Transfer(_ context.Context, req domain.LedgerTransferRequest) (domain.LedgerTransferResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, recordedTransfer{req: req})

	if f.failErr != nil {
		return domain.LedgerTransferResult{}, f.failErr
	}
	if f.failKeyPermanent != "" && req.IdempotencyKey == f.failKeyPermanent {
		return domain.LedgerTransferResult{}, domain.ErrLedgerNonRetryable
	}
	if f.failNKey != "" && req.IdempotencyKey == f.failNKey && f.failNRemaining > 0 {
		f.failNRemaining--
		return domain.LedgerTransferResult{}, errors.New("transient ledger failover")
	}
	if f.failOnceKey != "" && req.IdempotencyKey == f.failOnceKey && !f.failOnceDone {
		f.failOnceDone = true
		return domain.LedgerTransferResult{}, errors.New("transient ledger unavailable")
	}
	return domain.LedgerTransferResult{
		TransactionID: "tx-" + req.IdempotencyKey,
		Replayed:      false,
	}, nil
}

func (f *fakeLedger) snapshotCalls() []recordedTransfer {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]recordedTransfer, len(f.calls))
	copy(out, f.calls)
	return out
}

type countingSwitch struct {
	inner         domain.BankSwitch
	mu            sync.Mutex
	dispatchCount int
	queryCount    int
}

func (c *countingSwitch) Dispatch(ctx context.Context, req domain.BankDispatchRequest) (domain.BankDispatchResult, error) {
	c.mu.Lock()
	c.dispatchCount++
	c.mu.Unlock()
	return c.inner.Dispatch(ctx, req)
}

func (c *countingSwitch) QueryStatus(ctx context.Context, id uuid.UUID) (domain.BankStatusResult, error) {
	c.mu.Lock()
	c.queryCount++
	c.mu.Unlock()
	return c.inner.QueryStatus(ctx, id)
}

func baseInput() OutboundTransferInput {
	tenant := "tenant-sg"
	idemKey := "idem-001"
	transferID := domain.OutboundTransferID(tenant, idemKey)
	user := uuid.MustParse("11111111-1111-1111-1111-111111111111")
	clearing := uuid.MustParse("22222222-2222-2222-2222-222222222222")
	settlement := uuid.MustParse("33333333-3333-3333-3333-333333333333")
	req := domain.OutboundBankTransferRequest{
		TenantID:            tenant,
		IdempotencyKey:      idemKey,
		UserAccountID:       user,
		ClearingAccountID:   clearing,
		SettlementAccountID: settlement,
		Amount:              domain.Amount("150.0000"),
		Currency:            domain.Currency("SGD"),
		Country:             "SG",
		Destination:         domain.OutboundDestination{Kind: "paynow_proxy", Token: "+6591234567"},
	}
	return OutboundTransferInput{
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
		RequestFingerprint:  req.RequestFingerprint(),
		Policy: SagaPolicy{
			DispatchTimeout:                  2 * time.Second,
			QueryStatusMaxAttempts:           3,
			QueryStatusPollDelay:             500 * time.Millisecond,
			QueryStatusMaxPollDelay:          2 * time.Second,
			SettlementScheduleToCloseTimeout: 15 * time.Minute,
		},
	}
}

func TestWorkflow_FaultInjectionModes(t *testing.T) {
	cases := []struct {
		name               string
		mode               mockswitch.FaultMode
		wantState          domain.OutboundBankTransferState
		wantLedgerKeys     func(id uuid.UUID) []string
		wantSecondToAcct   func(in OutboundTransferInput) uuid.UUID
		wantQueryAtLeast   int
		wantBankRefPresent bool
	}{
		{
			name:      "SUCCESS -> Reserve -> Dispatch -> Commit -> SETTLED",
			mode:      mockswitch.ModeSuccess,
			wantState: domain.OutboundSettled,
			wantLedgerKeys: func(id uuid.UUID) []string {
				return []string{domain.ReserveIdempotencyKey(id), domain.CommitIdempotencyKey(id)}
			},
			wantSecondToAcct:   func(in OutboundTransferInput) uuid.UUID { return in.SettlementAccountID },
			wantQueryAtLeast:   0,
			wantBankRefPresent: true,
		},
		{
			name:      "EXPLICIT_REJECT -> Reserve -> Dispatch -> Compensate -> FAILED",
			mode:      mockswitch.ModeExplicitReject,
			wantState: domain.OutboundFailed,
			wantLedgerKeys: func(id uuid.UUID) []string {
				return []string{domain.ReserveIdempotencyKey(id), domain.CompensateIdempotencyKey(id)}
			},
			wantSecondToAcct:   func(in OutboundTransferInput) uuid.UUID { return in.UserAccountID },
			wantQueryAtLeast:   0,
			wantBankRefPresent: false,
		},
		{
			name:      "AMBIGUOUS_TIMEOUT_DEBITED -> Reserve -> Timeout -> QueryStatus -> Commit -> SETTLED",
			mode:      mockswitch.ModeAmbiguousTimeoutDebited,
			wantState: domain.OutboundSettled,
			wantLedgerKeys: func(id uuid.UUID) []string {
				return []string{domain.ReserveIdempotencyKey(id), domain.CommitIdempotencyKey(id)}
			},
			wantSecondToAcct:   func(in OutboundTransferInput) uuid.UUID { return in.SettlementAccountID },
			wantQueryAtLeast:   1,
			wantBankRefPresent: true,
		},
		{
			name:      "AMBIGUOUS_TIMEOUT_NOT_DEBITED -> Reserve -> Timeout -> QueryStatus -> Compensate -> FAILED",
			mode:      mockswitch.ModeAmbiguousTimeoutNotDebited,
			wantState: domain.OutboundFailed,
			wantLedgerKeys: func(id uuid.UUID) []string {
				return []string{domain.ReserveIdempotencyKey(id), domain.CompensateIdempotencyKey(id)}
			},
			wantSecondToAcct:   func(in OutboundTransferInput) uuid.UUID { return in.UserAccountID },
			wantQueryAtLeast:   1,
			wantBankRefPresent: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var ts testsuite.WorkflowTestSuite
			env := ts.NewTestWorkflowEnvironment()

			ledger := &fakeLedger{}
			sw := &countingSwitch{inner: mockswitch.New(tc.mode, 0)}
			acts := &Activities{Ledger: ledger, Switch: sw}
			env.RegisterWorkflow(OutboundBankTransferWorkflow)
			env.RegisterActivity(acts)

			in := baseInput()
			env.ExecuteWorkflow(OutboundBankTransferWorkflow, in)
			require.True(t, env.IsWorkflowCompleted())
			require.NoError(t, env.GetWorkflowError())

			var snap domain.Snapshot[domain.OutboundBankTransferState]
			require.NoError(t, env.GetWorkflowResult(&snap))
			require.Equal(t, tc.wantState, snap.State)

			// Dispatch must never be blindly retried on timeout.
			require.Equal(t, 1, sw.dispatchCount)
			require.GreaterOrEqual(t, sw.queryCount, tc.wantQueryAtLeast)

			calls := ledger.snapshotCalls()
			require.Len(t, calls, 2)
			wantKeys := tc.wantLedgerKeys(in.TransferID)
			require.Equal(t, wantKeys[0], calls[0].req.IdempotencyKey)
			require.Equal(t, in.UserAccountID, calls[0].req.FromAccountID)
			require.Equal(t, in.ClearingAccountID, calls[0].req.ToAccountID)

			require.Equal(t, wantKeys[1], calls[1].req.IdempotencyKey)
			require.Equal(t, in.ClearingAccountID, calls[1].req.FromAccountID)
			require.Equal(t, tc.wantSecondToAcct(in), calls[1].req.ToAccountID)

			if tc.wantBankRefPresent {
				require.NotEmpty(t, snap.Details.BankRef)
				require.NotEmpty(t, snap.Details.CommitTxID)
				require.Empty(t, snap.Details.CompensateTxID)
			} else {
				require.NotEmpty(t, snap.Details.CompensateTxID)
				require.Empty(t, snap.Details.CommitTxID)
			}
		})
	}
}

func TestWorkflow_ManualReview_CommitAndCompensate(t *testing.T) {
	cases := []struct {
		name           string
		eventKind      string
		wantFinalState domain.OutboundBankTransferState
		wantFinalKey   func(id uuid.UUID) string
	}{
		{"manual commit -> SETTLED", domain.EventKindManualCommit, domain.OutboundSettled, domain.CommitIdempotencyKey},
		{"manual compensate -> FAILED", domain.EventKindManualCompensate, domain.OutboundFailed, domain.CompensateIdempotencyKey},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var ts testsuite.WorkflowTestSuite
			env := ts.NewTestWorkflowEnvironment()

			ledger := &fakeLedger{}
			sw := &countingSwitch{inner: mockswitch.New(mockswitch.ModeAmbiguousTimeoutUnknown, 0)}
			acts := &Activities{Ledger: ledger, Switch: sw}
			env.RegisterWorkflow(OutboundBankTransferWorkflow)
			env.RegisterActivity(acts)

			in := baseInput()
			evID := uuid.Must(uuid.NewV7())

			// After status polling exhausts, verify state is MANUAL_REVIEW and deliver signal.
			env.RegisterDelayedCallback(func() {
				val, err := env.QueryWorkflow(QueryNameState)
				require.NoError(t, err)
				var qSnap domain.Snapshot[domain.OutboundBankTransferState]
				require.NoError(t, val.Get(&qSnap))
				require.Equal(t, domain.OutboundManualReview, qSnap.State)

				ev := domain.Event{
					ID:         evID,
					Kind:       tc.eventKind,
					OccurredAt: time.Now().UTC(),
					Source:     "ops-admin",
				}
				// Send duplicate Event.ID to verify idempotency inside the workflow.
				env.SignalWorkflow(SignalManualResolution, ev)
				env.SignalWorkflow(SignalManualResolution, ev)
			}, 5*time.Second)

			env.ExecuteWorkflow(OutboundBankTransferWorkflow, in)
			require.True(t, env.IsWorkflowCompleted())
			require.NoError(t, env.GetWorkflowError())

			var snap domain.Snapshot[domain.OutboundBankTransferState]
			require.NoError(t, env.GetWorkflowResult(&snap))
			require.Equal(t, tc.wantFinalState, snap.State)
			require.Equal(t, in.Policy.QueryStatusMaxAttempts, sw.queryCount)

			calls := ledger.snapshotCalls()
			require.Len(t, calls, 2)
			require.Equal(t, tc.wantFinalKey(in.TransferID), calls[1].req.IdempotencyKey)
		})
	}
}

func TestWorkflow_PreReserveCancel(t *testing.T) {
	var ts testsuite.WorkflowTestSuite
	env := ts.NewTestWorkflowEnvironment()

	ledger := &fakeLedger{}
	sw := &countingSwitch{inner: mockswitch.New(mockswitch.ModeSuccess, 0)}
	acts := &Activities{Ledger: ledger, Switch: sw}
	env.RegisterWorkflow(OutboundBankTransferWorkflow)
	env.RegisterActivity(acts)

	in := baseInput()
	in.Policy.PreReserveDelay = 2 * time.Second

	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(SignalCancel, CancelSignal{Reason: "customer requested cancel"})
	}, 500*time.Millisecond)

	env.ExecuteWorkflow(OutboundBankTransferWorkflow, in)
	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())

	var snap domain.Snapshot[domain.OutboundBankTransferState]
	require.NoError(t, env.GetWorkflowResult(&snap))
	require.Equal(t, domain.OutboundCancelled, snap.State)
	require.Empty(t, ledger.snapshotCalls())
	require.Equal(t, 0, sw.dispatchCount)
}

func TestWorkflow_ReserveNonRetryableFailsCleanly(t *testing.T) {
	var ts testsuite.WorkflowTestSuite
	env := ts.NewTestWorkflowEnvironment()

	ledger := &fakeLedger{failErr: domain.ErrLedgerNonRetryable}
	sw := &countingSwitch{inner: mockswitch.New(mockswitch.ModeSuccess, 0)}
	acts := &Activities{Ledger: ledger, Switch: sw}
	env.RegisterWorkflow(OutboundBankTransferWorkflow)
	env.RegisterActivity(acts)

	in := baseInput()
	env.ExecuteWorkflow(OutboundBankTransferWorkflow, in)
	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())

	var snap domain.Snapshot[domain.OutboundBankTransferState]
	require.NoError(t, env.GetWorkflowResult(&snap))
	require.Equal(t, domain.OutboundFailed, snap.State)
	require.Len(t, ledger.snapshotCalls(), 1)
	require.Equal(t, 0, sw.dispatchCount)
}

func TestWorkflow_ReserveTransientRetrySucceedsIdempotently(t *testing.T) {
	var ts testsuite.WorkflowTestSuite
	env := ts.NewTestWorkflowEnvironment()

	in := baseInput()
	ledger := &fakeLedger{failOnceKey: domain.ReserveIdempotencyKey(in.TransferID)}
	sw := &countingSwitch{inner: mockswitch.New(mockswitch.ModeSuccess, 0)}
	acts := &Activities{Ledger: ledger, Switch: sw}
	env.RegisterWorkflow(OutboundBankTransferWorkflow)
	env.RegisterActivity(acts)

	env.ExecuteWorkflow(OutboundBankTransferWorkflow, in)
	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())

	var snap domain.Snapshot[domain.OutboundBankTransferState]
	require.NoError(t, env.GetWorkflowResult(&snap))
	require.Equal(t, domain.OutboundSettled, snap.State)

	calls := ledger.snapshotCalls()
	require.Len(t, calls, 3) // 2 reserve attempts (same key) + 1 commit
	require.Equal(t, domain.ReserveIdempotencyKey(in.TransferID), calls[0].req.IdempotencyKey)
	require.Equal(t, domain.ReserveIdempotencyKey(in.TransferID), calls[1].req.IdempotencyKey)
	require.Equal(t, domain.CommitIdempotencyKey(in.TransferID), calls[2].req.IdempotencyKey)
}

func TestWorkflow_HistoryAndEventJSONReadable(t *testing.T) {
	var ts testsuite.WorkflowTestSuite
	env := ts.NewTestWorkflowEnvironment()

	ledger := &fakeLedger{}
	sw := &countingSwitch{inner: mockswitch.New(mockswitch.ModeSuccess, 0)}
	acts := &Activities{Ledger: ledger, Switch: sw}
	env.RegisterWorkflow(OutboundBankTransferWorkflow)
	env.RegisterActivity(acts)

	in := baseInput()
	env.ExecuteWorkflow(OutboundBankTransferWorkflow, in)
	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())

	var snap domain.Snapshot[domain.OutboundBankTransferState]
	require.NoError(t, env.GetWorkflowResult(&snap))

	raw, err := json.Marshal(snap)
	require.NoError(t, err)
	text := string(raw)
	// Details must serialize as plain JSON objects, never Base64 strings.
	require.Contains(t, text, `"details":{"idempotency_key":"idem-001","tenant_id":"tenant-sg"}`)
	require.Contains(t, text, `"tx_id":"tx-`)
	require.False(t, strings.Contains(text, `"details":""`), "empty details must be omitted")

	// Empty and nil Event.Payload must both marshal cleanly without json.RawMessage errors.
	for _, ev := range []domain.Event{
		{ID: uuid.Must(uuid.NewV7()), Kind: domain.EventKindManualCommit, Payload: nil},
		{ID: uuid.Must(uuid.NewV7()), Kind: domain.EventKindManualCommit, Payload: domain.RawJSON([]byte{})},
		{ID: uuid.Must(uuid.NewV7()), Kind: domain.EventKindManualCommit, Payload: domain.RawJSON([]byte(`{"reason":"ok"}`))},
	} {
		b, err := json.Marshal(ev)
		require.NoError(t, err)
		if len(ev.Payload) > 0 {
			require.Contains(t, string(b), `"payload":{"reason":"ok"}`)
		}
	}
}

func TestWorkflow_CommitRecoversPastFiveTransientFailures(t *testing.T) {
	var ts testsuite.WorkflowTestSuite
	env := ts.NewTestWorkflowEnvironment()

	in := baseInput()
	// 6 transient commit failures exceed Reserve's MaximumAttempts=5 cap, proving
	// CommitFunds retries beyond 5 attempts within SettlementScheduleToCloseTimeout.
	ledger := &fakeLedger{
		failNKey:       domain.CommitIdempotencyKey(in.TransferID),
		failNRemaining: 6,
	}
	sw := &countingSwitch{inner: mockswitch.New(mockswitch.ModeSuccess, 0)}
	acts := &Activities{Ledger: ledger, Switch: sw}
	env.RegisterWorkflow(OutboundBankTransferWorkflow)
	env.RegisterActivity(acts)

	env.ExecuteWorkflow(OutboundBankTransferWorkflow, in)
	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())

	var snap domain.Snapshot[domain.OutboundBankTransferState]
	require.NoError(t, env.GetWorkflowResult(&snap))
	require.Equal(t, domain.OutboundSettled, snap.State)
	require.Len(t, ledger.snapshotCalls(), 8) // 1 reserve + 7 commit attempts
}

func TestWorkflow_CommitNonRetryableEscalatesToManualReview(t *testing.T) {
	var ts testsuite.WorkflowTestSuite
	env := ts.NewTestWorkflowEnvironment()

	in := baseInput()
	ledger := &fakeLedger{failKeyPermanent: domain.CommitIdempotencyKey(in.TransferID)}
	sw := &countingSwitch{inner: mockswitch.New(mockswitch.ModeSuccess, 0)}
	acts := &Activities{Ledger: ledger, Switch: sw}
	env.RegisterWorkflow(OutboundBankTransferWorkflow)
	env.RegisterActivity(acts)

	env.RegisterDelayedCallback(func() {
		val, err := env.QueryWorkflow(QueryNameState)
		require.NoError(t, err)
		var qSnap domain.Snapshot[domain.OutboundBankTransferState]
		require.NoError(t, val.Get(&qSnap))
		require.Equal(t, domain.OutboundManualReview, qSnap.State)

		// Operator resolves with manual compensate so funds return to USER.
		env.SignalWorkflow(SignalManualResolution, domain.Event{
			ID:         uuid.Must(uuid.NewV7()),
			Kind:       domain.EventKindManualCompensate,
			OccurredAt: time.Now().UTC(),
			Source:     "ops-admin",
		})
	}, 2*time.Second)

	env.ExecuteWorkflow(OutboundBankTransferWorkflow, in)
	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())

	var snap domain.Snapshot[domain.OutboundBankTransferState]
	require.NoError(t, env.GetWorkflowResult(&snap))
	require.Equal(t, domain.OutboundFailed, snap.State)
	require.NotEmpty(t, snap.Details.CompensateTxID)
}

func TestWorkflow_CommitTransientTimeoutEscalatesToManualReview(t *testing.T) {
	var ts testsuite.WorkflowTestSuite
	env := ts.NewTestWorkflowEnvironment()

	in := baseInput()
	in.Policy.SettlementScheduleToCloseTimeout = 3 * time.Second
	ledger := &fakeLedger{
		failNKey:       domain.CommitIdempotencyKey(in.TransferID),
		failNRemaining: 100,
	}
	sw := &countingSwitch{inner: mockswitch.New(mockswitch.ModeSuccess, 0)}
	acts := &Activities{Ledger: ledger, Switch: sw}
	env.RegisterWorkflow(OutboundBankTransferWorkflow)
	env.RegisterActivity(acts)

	env.RegisterDelayedCallback(func() {
		val, err := env.QueryWorkflow(QueryNameState)
		require.NoError(t, err)
		var qSnap domain.Snapshot[domain.OutboundBankTransferState]
		require.NoError(t, val.Get(&qSnap))
		require.Equal(t, domain.OutboundManualReview, qSnap.State)

		env.SignalWorkflow(SignalManualResolution, domain.Event{
			ID:         uuid.Must(uuid.NewV7()),
			Kind:       domain.EventKindManualCompensate,
			OccurredAt: time.Now().UTC(),
			Source:     "ops-admin",
		})
	}, 5*time.Second)

	env.ExecuteWorkflow(OutboundBankTransferWorkflow, in)
	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())

	var snap domain.Snapshot[domain.OutboundBankTransferState]
	require.NoError(t, env.GetWorkflowResult(&snap))
	require.Equal(t, domain.OutboundFailed, snap.State)
}

func TestWorkflow_QueryBankStatusExponentialBackoff(t *testing.T) {
	var ts testsuite.WorkflowTestSuite
	env := ts.NewTestWorkflowEnvironment()

	ledger := &fakeLedger{}
	sw := &countingSwitch{inner: mockswitch.New(mockswitch.ModeAmbiguousTimeoutUnknown, 0)}
	acts := &Activities{Ledger: ledger, Switch: sw}
	env.RegisterWorkflow(OutboundBankTransferWorkflow)
	env.RegisterActivity(acts)

	in := baseInput()
	in.Policy.QueryStatusMaxAttempts = 5
	in.Policy.QueryStatusPollDelay = 1 * time.Second
	in.Policy.QueryStatusMaxPollDelay = 5 * time.Second

	// Expected poll sleeps between 5 attempts: 1s + 2s + 4s + 5s (capped) = 12s.
	env.RegisterDelayedCallback(func() {
		val, err := env.QueryWorkflow(QueryNameState)
		require.NoError(t, err)
		var qSnap domain.Snapshot[domain.OutboundBankTransferState]
		require.NoError(t, val.Get(&qSnap))
		require.Equal(t, domain.OutboundManualReview, qSnap.State)

		var queryTimes []time.Time
		for _, h := range qSnap.History {
			if h.EventType == "bank.status_queried" {
				queryTimes = append(queryTimes, h.OccurredAt)
			}
		}
		require.Len(t, queryTimes, 5)
		require.Equal(t, 1*time.Second, queryTimes[1].Sub(queryTimes[0]))
		require.Equal(t, 2*time.Second, queryTimes[2].Sub(queryTimes[1]))
		require.Equal(t, 4*time.Second, queryTimes[3].Sub(queryTimes[2]))
		require.Equal(t, 5*time.Second, queryTimes[4].Sub(queryTimes[3]))

		env.SignalWorkflow(SignalManualResolution, domain.Event{
			ID:         uuid.Must(uuid.NewV7()),
			Kind:       domain.EventKindManualCompensate,
			OccurredAt: time.Now().UTC(),
			Source:     "ops-admin",
		})
	}, 15*time.Second)

	env.ExecuteWorkflow(OutboundBankTransferWorkflow, in)
	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
}

// --- WorkflowAdapter tests (idempotency policies, replay, conflict, cancel) ---

type stubEncodedValue struct {
	val domain.Snapshot[domain.OutboundBankTransferState]
}

func (s stubEncodedValue) HasValue() bool { return true }
func (s stubEncodedValue) Get(ptr any) error {
	out, ok := ptr.(*domain.Snapshot[domain.OutboundBankTransferState])
	if !ok {
		return errors.New("unexpected target type")
	}
	*out = s.val
	return nil
}

type stubTemporalClient struct {
	lastOpts  client.StartWorkflowOptions
	execErr   error
	querySnap domain.Snapshot[domain.OutboundBankTransferState]
	queryErr  error
	signalErr error
	signaled  string
}

func (s *stubTemporalClient) ExecuteWorkflow(_ context.Context, opts client.StartWorkflowOptions, _ any, _ ...any) (client.WorkflowRun, error) {
	s.lastOpts = opts
	return nil, s.execErr
}

func (s *stubTemporalClient) QueryWorkflow(context.Context, string, string, string, ...any) (converter.EncodedValue, error) {
	if s.queryErr != nil {
		return nil, s.queryErr
	}
	return stubEncodedValue{val: s.querySnap}, nil
}

func (s *stubTemporalClient) SignalWorkflow(_ context.Context, _, _, signalName string, _ any) error {
	s.signaled = signalName
	return s.signalErr
}

func TestWorkflowAdapter_IdempotencyReplayAndConflict(t *testing.T) {
	in := baseInput()
	req := domain.OutboundBankTransferRequest{
		TenantID:            in.TenantID,
		IdempotencyKey:      in.IdempotencyKey,
		UserAccountID:       in.UserAccountID,
		ClearingAccountID:   in.ClearingAccountID,
		SettlementAccountID: in.SettlementAccountID,
		Amount:              in.Amount,
		Currency:            in.Currency,
		Country:             in.Country,
		Destination:         in.Destination,
	}
	existingSnap := domain.Snapshot[domain.OutboundBankTransferState]{
		ID:    domain.WorkflowID{Kind: domain.WorkflowKindOutboundBankTransfer, ID: in.TransferID},
		State: domain.OutboundSettled,
		Details: &domain.OutboundTransferDetails{
			RequestFingerprint: req.RequestFingerprint(),
		},
	}

	t.Run("sets USE_EXISTING + REJECT_DUPLICATE and deterministic WorkflowID", func(t *testing.T) {
		cli := &stubTemporalClient{querySnap: existingSnap}
		ad := NewWorkflowAdapter(cli, "gateway-q", SagaPolicy{})

		res, err := ad.StartWithResult(context.Background(), req)
		require.NoError(t, err)
		require.Equal(t, in.TransferID, res.WorkflowID.ID)
		require.Equal(t, in.TransferID.String(), cli.lastOpts.ID)
		require.Equal(t, enumspb.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING, cli.lastOpts.WorkflowIDConflictPolicy)
		require.Equal(t, enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE, cli.lastOpts.WorkflowIDReusePolicy)
	})

	t.Run("terminated duplicate with same payload replays idempotently", func(t *testing.T) {
		cli := &stubTemporalClient{
			execErr:   serviceerror.NewWorkflowExecutionAlreadyStarted("already started", "req-1", "run-1"),
			querySnap: existingSnap,
		}
		ad := NewWorkflowAdapter(cli, "gateway-q", SagaPolicy{})

		res, err := ad.StartWithResult(context.Background(), req)
		require.NoError(t, err)
		require.True(t, res.Replayed)
		require.Equal(t, in.TransferID, res.WorkflowID.ID)
		require.Equal(t, domain.OutboundSettled, res.Snapshot.State)
	})

	t.Run("terminated duplicate with different payload returns ErrIdempotencyConflict", func(t *testing.T) {
		cli := &stubTemporalClient{
			execErr:   serviceerror.NewWorkflowExecutionAlreadyStarted("already started", "req-1", "run-1"),
			querySnap: existingSnap,
		}
		ad := NewWorkflowAdapter(cli, "gateway-q", SagaPolicy{})

		diffReq := req
		diffReq.Amount = domain.Amount("999.0000")
		_, err := ad.StartWithResult(context.Background(), diffReq)
		require.ErrorIs(t, err, domain.ErrIdempotencyConflict)
	})

	t.Run("running duplicate (USE_EXISTING) with different payload returns ErrIdempotencyConflict", func(t *testing.T) {
		cli := &stubTemporalClient{
			execErr:   nil,
			querySnap: existingSnap,
		}
		ad := NewWorkflowAdapter(cli, "gateway-q", SagaPolicy{})

		diffReq := req
		diffReq.Amount = domain.Amount("999.0000")
		_, err := ad.StartWithResult(context.Background(), diffReq)
		require.ErrorIs(t, err, domain.ErrIdempotencyConflict)
	})

	t.Run("cancel rejected once past REQUESTED", func(t *testing.T) {
		cli := &stubTemporalClient{
			querySnap: domain.Snapshot[domain.OutboundBankTransferState]{
				ID:    existingSnap.ID,
				State: domain.OutboundInFlight,
			},
		}
		ad := NewWorkflowAdapter(cli, "gateway-q", SagaPolicy{})
		err := ad.Cancel(context.Background(), existingSnap.ID, "too late")
		require.ErrorIs(t, err, domain.ErrCannotCancel)
		require.Empty(t, cli.signaled)
	})
}
