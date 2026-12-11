package domain

import (
	"errors"
	"regexp"
	"testing"

	"github.com/google/uuid"
)

func TestOutboundBankTransferState_CanTransitionTo(t *testing.T) {
	cases := []struct {
		from, to OutboundBankTransferState
		ok       bool
	}{
		// Happy path
		{OutboundRequested, OutboundReserved, true},
		{OutboundReserved, OutboundInFlight, true},
		{OutboundInFlight, OutboundCommitting, true},
		{OutboundCommitting, OutboundSettled, true},

		// Rejection / compensation path
		{OutboundInFlight, OutboundCompensating, true},
		{OutboundCompensating, OutboundFailed, true},

		// Pre-reserve failure and cancellation
		{OutboundRequested, OutboundFailed, true},
		{OutboundRequested, OutboundCancelled, true},

		// Manual review escalation and resolution
		{OutboundInFlight, OutboundManualReview, true},
		{OutboundCommitting, OutboundManualReview, true},
		{OutboundCompensating, OutboundManualReview, true},
		{OutboundManualReview, OutboundCommitting, true},
		{OutboundManualReview, OutboundCompensating, true},

		// Forbidden skips
		{OutboundRequested, OutboundInFlight, false},
		{OutboundRequested, OutboundSettled, false},
		{OutboundReserved, OutboundCancelled, false},
		{OutboundInFlight, OutboundSettled, false},
		{OutboundInFlight, OutboundFailed, false},
		{OutboundInFlight, OutboundCancelled, false},
		{OutboundManualReview, OutboundSettled, false},
		{OutboundManualReview, OutboundFailed, false},

		// Terminal states have no outgoing transitions
		{OutboundSettled, OutboundFailed, false},
		{OutboundFailed, OutboundRequested, false},
		{OutboundCancelled, OutboundRequested, false},

		// Going backwards is forbidden
		{OutboundReserved, OutboundRequested, false},
		{OutboundInFlight, OutboundReserved, false},
	}
	for _, tc := range cases {
		t.Run(string(tc.from)+"->"+string(tc.to), func(t *testing.T) {
			if got := tc.from.CanTransitionTo(tc.to); got != tc.ok {
				t.Fatalf("CanTransitionTo: got %v, want %v", got, tc.ok)
			}
		})
	}
}

func TestOutboundBankTransferState_Terminal(t *testing.T) {
	cases := []struct {
		s        OutboundBankTransferState
		terminal bool
	}{
		{OutboundRequested, false},
		{OutboundReserved, false},
		{OutboundInFlight, false},
		{OutboundCommitting, false},
		{OutboundCompensating, false},
		{OutboundManualReview, false},
		{OutboundSettled, true},
		{OutboundFailed, true},
		{OutboundCancelled, true},
	}
	for _, tc := range cases {
		t.Run(string(tc.s), func(t *testing.T) {
			if got := tc.s.Terminal(); got != tc.terminal {
				t.Fatalf("Terminal: got %v, want %v", got, tc.terminal)
			}
		})
	}
}

func TestOutboundBankTransferState_Cancellable(t *testing.T) {
	cases := []struct {
		s   OutboundBankTransferState
		yes bool
	}{
		{OutboundRequested, true},
		{OutboundReserved, false},
		{OutboundInFlight, false},
		{OutboundCommitting, false},
		{OutboundCompensating, false},
		{OutboundManualReview, false},
		{OutboundSettled, false},
		{OutboundFailed, false},
		{OutboundCancelled, false},
	}
	for _, tc := range cases {
		t.Run(string(tc.s), func(t *testing.T) {
			if got := tc.s.Cancellable(); got != tc.yes {
				t.Fatalf("Cancellable: got %v, want %v", got, tc.yes)
			}
		})
	}
}

func TestOutboundBankTransferRequest_Validate(t *testing.T) {
	valid := OutboundBankTransferRequest{
		TenantID:       "tenant-001",
		IdempotencyKey: "idem-out-001",
		UserAccountID:  uuid.Must(uuid.NewV7()),
		Amount:         Amount("250.0000"),
		Currency:       Currency("SGD"),
		Country:        "SG",
		Destination: OutboundDestination{
			Kind:  "paynow_proxy",
			Token: "+6591234567",
		},
	}

	cases := []struct {
		name   string
		mutate func(*OutboundBankTransferRequest)
		want   error
	}{
		{"happy path", func(*OutboundBankTransferRequest) {}, nil},
		{"missing tenant", func(r *OutboundBankTransferRequest) { r.TenantID = "" }, ErrTenantRequired},
		{"missing idem key", func(r *OutboundBankTransferRequest) { r.IdempotencyKey = "" }, ErrIdempotencyKeyEmpty},
		{"nil user account", func(r *OutboundBankTransferRequest) { r.UserAccountID = uuid.Nil }, ErrAccountRequired},
		{"bad currency", func(r *OutboundBankTransferRequest) { r.Currency = "sg" }, ErrInvalidCurrency},
		{"zero amount", func(r *OutboundBankTransferRequest) { r.Amount = "0" }, ErrInvalidAmount},
		{"negative amount", func(r *OutboundBankTransferRequest) { r.Amount = "-10.00" }, ErrInvalidAmount},
		{"missing country", func(r *OutboundBankTransferRequest) { r.Country = "" }, ErrCountryRequired},
		{"bad country length", func(r *OutboundBankTransferRequest) { r.Country = "SGP" }, ErrCountryRequired},
		{"missing destination kind", func(r *OutboundBankTransferRequest) { r.Destination.Kind = "" }, ErrDestinationEmpty},
		{"missing destination token", func(r *OutboundBankTransferRequest) { r.Destination.Token = "" }, ErrDestinationEmpty},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := valid
			tc.mutate(&req)
			err := req.Validate()
			if !errors.Is(err, tc.want) {
				t.Fatalf("Validate: got %v, want %v", err, tc.want)
			}
		})
	}
}

func TestOutboundTransferID_DeterministicAndLedgerKeyContract(t *testing.T) {
	id1 := OutboundTransferID("tenant-a", "idem-1")
	id2 := OutboundTransferID("tenant-a", "idem-1")
	idOtherTenant := OutboundTransferID("tenant-b", "idem-1")
	idOtherKey := OutboundTransferID("tenant-a", "idem-2")

	if id1 != id2 {
		t.Fatalf("expected deterministic UUIDv5: %s != %s", id1, id2)
	}
	if id1 == idOtherTenant || id1 == idOtherKey {
		t.Fatalf("expected distinct IDs for different inputs")
	}

	// Verify all step keys conform to ledger-svc's [A-Za-z0-9_-]+ and <=64 byte rule.
	ledgerAllowed := regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	for _, k := range []string{
		ReserveIdempotencyKey(id1),
		CommitIdempotencyKey(id1),
		CompensateIdempotencyKey(id1),
	} {
		if len(k) > 64 {
			t.Fatalf("key %q exceeds 64 bytes (%d)", k, len(k))
		}
		if !ledgerAllowed.MatchString(k) {
			t.Fatalf("key %q violates ledger-svc charset", k)
		}
	}
}

func TestOutboundBankTransferRequest_Fingerprint(t *testing.T) {
	base := OutboundBankTransferRequest{
		TenantID:       "tenant-1",
		IdempotencyKey: "idem-1",
		UserAccountID:  uuid.MustParse("11111111-1111-1111-1111-111111111111"),
		Amount:         Amount("100.0000"),
		Currency:       Currency("SGD"),
		Country:        "SG",
		Destination:    OutboundDestination{Kind: "paynow_proxy", Token: "+6591234567"},
	}
	same := base
	sameScale := base
	sameScale.Amount = Amount("100.00")
	diffAmount := base
	diffAmount.Amount = Amount("200.0000")

	if base.RequestFingerprint() != same.RequestFingerprint() {
		t.Fatal("identical requests must produce identical fingerprints")
	}
	if base.RequestFingerprint() != sameScale.RequestFingerprint() {
		t.Fatal("equivalent decimal scales must produce identical fingerprints")
	}
	if base.RequestFingerprint() == diffAmount.RequestFingerprint() {
		t.Fatal("different payload must produce different fingerprint")
	}
}
