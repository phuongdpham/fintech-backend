// Package mockswitch provides a deterministic interbank payment switch with
// configurable fault-injection modes, usable in-process or over HTTP.
package mockswitch

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/phuongdpham/fintech/apps/gateway-svc/internal/domain"
)

// FaultMode controls how the mock interbank switch handles Dispatch and QueryStatus.
type FaultMode string

const (
	ModeSuccess                    FaultMode = "SUCCESS"
	ModeExplicitReject             FaultMode = "EXPLICIT_REJECT"
	ModeAmbiguousTimeoutDebited    FaultMode = "AMBIGUOUS_TIMEOUT_DEBITED"
	ModeAmbiguousTimeoutNotDebited FaultMode = "AMBIGUOUS_TIMEOUT_NOT_DEBITED"
	ModeAmbiguousTimeoutUnknown    FaultMode = "AMBIGUOUS_TIMEOUT_UNKNOWN"
)

// ParseFaultMode parses and validates a fault mode string.
func ParseFaultMode(raw string) (FaultMode, error) {
	m := FaultMode(strings.ToUpper(strings.TrimSpace(raw)))
	switch m {
	case ModeSuccess,
		ModeExplicitReject,
		ModeAmbiguousTimeoutDebited,
		ModeAmbiguousTimeoutNotDebited,
		ModeAmbiguousTimeoutUnknown:
		return m, nil
	default:
		return "", fmt.Errorf("mockswitch: unknown fault mode %q", raw)
	}
}

type transferRecord struct {
	status        domain.SwitchStatus
	bankRef       string
	rejectCode    string
	rejectMessage string
	dispatchCount int
	queryCount    int
}

// Switch is an in-memory, thread-safe mock interbank switch implementing domain.BankSwitch.
type Switch struct {
	mu           sync.RWMutex
	defaultMode  FaultMode
	timeoutDelay time.Duration
	overrides    map[uuid.UUID]FaultMode
	records      map[uuid.UUID]transferRecord
}

// New creates a mock switch with the given default mode and simulated timeout delay.
func New(defaultMode FaultMode, timeoutDelay time.Duration) *Switch {
	if defaultMode == "" {
		defaultMode = ModeSuccess
	}
	return &Switch{
		defaultMode:  defaultMode,
		timeoutDelay: timeoutDelay,
		overrides:    make(map[uuid.UUID]FaultMode),
		records:      make(map[uuid.UUID]transferRecord),
	}
}

func (s *Switch) SetDefaultMode(mode FaultMode) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.defaultMode = mode
}

func (s *Switch) SetTransferMode(transferID uuid.UUID, mode FaultMode) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.overrides[transferID] = mode
}

func (s *Switch) resolveMode(req domain.BankDispatchRequest) FaultMode {
	s.mu.RLock()
	if m, ok := s.overrides[req.TransferID]; ok {
		s.mu.RUnlock()
		return m
	}
	def := s.defaultMode
	s.mu.RUnlock()

	if m, ok := modeFromToken(req.Destination.Token); ok {
		return m
	}
	return def
}

func modeFromToken(token string) (FaultMode, bool) {
	rest, ok := strings.CutPrefix(token, "fault:")
	if !ok {
		return "", false
	}
	prefix, _, _ := strings.Cut(rest, ":")
	switch strings.ToLower(prefix) {
	case "success":
		return ModeSuccess, true
	case "explicit_reject":
		return ModeExplicitReject, true
	case "timeout_debited":
		return ModeAmbiguousTimeoutDebited, true
	case "timeout_not_debited":
		return ModeAmbiguousTimeoutNotDebited, true
	case "timeout_unknown":
		return ModeAmbiguousTimeoutUnknown, true
	default:
		return "", false
	}
}

// Dispatch processes an outbound transfer according to the resolved FaultMode.
func (s *Switch) Dispatch(ctx context.Context, req domain.BankDispatchRequest) (domain.BankDispatchResult, error) {
	mode := s.resolveMode(req)
	bankRef := "BANK-" + req.TransferID.String()[:8]

	switch mode {
	case ModeSuccess:
		s.mu.Lock()
		rec := s.records[req.TransferID]
		rec.status = domain.SwitchStatusDebited
		rec.bankRef = bankRef
		rec.dispatchCount++
		s.records[req.TransferID] = rec
		s.mu.Unlock()
		return domain.BankDispatchResult{BankRef: bankRef}, nil

	case ModeExplicitReject:
		s.mu.Lock()
		rec := s.records[req.TransferID]
		rec.status = domain.SwitchStatusNotDebited
		rec.rejectCode = "BENEFICIARY_REJECTED"
		rec.rejectMessage = "recipient bank explicitly rejected transfer"
		rec.dispatchCount++
		s.records[req.TransferID] = rec
		s.mu.Unlock()
		return domain.BankDispatchResult{
			Rejected:      true,
			RejectCode:    "BENEFICIARY_REJECTED",
			RejectMessage: "recipient bank explicitly rejected transfer",
		}, nil

	case ModeAmbiguousTimeoutDebited:
		// Switch debited externally, then dropped/timed out the response.
		s.mu.Lock()
		rec := s.records[req.TransferID]
		rec.status = domain.SwitchStatusDebited
		rec.bankRef = bankRef
		rec.dispatchCount++
		s.records[req.TransferID] = rec
		s.mu.Unlock()
		s.waitTimeout(ctx)
		return domain.BankDispatchResult{}, fmt.Errorf("%w: dispatch timed out (remote state unknown to caller)", domain.ErrSwitchAmbiguousTimeout)

	case ModeAmbiguousTimeoutNotDebited:
		// Switch never debited, then dropped/timed out the response.
		s.mu.Lock()
		rec := s.records[req.TransferID]
		rec.status = domain.SwitchStatusNotDebited
		rec.rejectCode = "UPSTREAM_TIMEOUT"
		rec.rejectMessage = "switch did not process transfer"
		rec.dispatchCount++
		s.records[req.TransferID] = rec
		s.mu.Unlock()
		s.waitTimeout(ctx)
		return domain.BankDispatchResult{}, fmt.Errorf("%w: dispatch timed out (remote state unknown to caller)", domain.ErrSwitchAmbiguousTimeout)

	case ModeAmbiguousTimeoutUnknown:
		// Switch timed out and subsequent status inquiries remain UNKNOWN.
		s.mu.Lock()
		rec := s.records[req.TransferID]
		rec.status = domain.SwitchStatusUnknown
		rec.dispatchCount++
		s.records[req.TransferID] = rec
		s.mu.Unlock()
		s.waitTimeout(ctx)
		return domain.BankDispatchResult{}, fmt.Errorf("%w: dispatch timed out (remote state unknown to caller)", domain.ErrSwitchAmbiguousTimeout)

	default:
		return domain.BankDispatchResult{}, fmt.Errorf("mockswitch: unsupported mode %q", mode)
	}
}

// QueryStatus returns the switch's recorded settlement status for transferID.
func (s *Switch) QueryStatus(_ context.Context, transferID uuid.UUID) (domain.BankStatusResult, error) {
	s.mu.Lock()
	rec, ok := s.records[transferID]
	if ok {
		rec.queryCount++
		s.records[transferID] = rec
	}
	s.mu.Unlock()

	if !ok {
		return domain.BankStatusResult{Status: domain.SwitchStatusNotDebited}, nil
	}
	return domain.BankStatusResult{
		Status:        rec.status,
		BankRef:       rec.bankRef,
		RejectCode:    rec.rejectCode,
		RejectMessage: rec.rejectMessage,
	}, nil
}

// Stats returns observed dispatch and status-query counts for transferID.
func (s *Switch) Stats(transferID uuid.UUID) (dispatchCount, queryCount int) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec := s.records[transferID]
	return rec.dispatchCount, rec.queryCount
}

func (s *Switch) waitTimeout(ctx context.Context) {
	if s.timeoutDelay <= 0 {
		return
	}
	timer := time.NewTimer(s.timeoutDelay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}
