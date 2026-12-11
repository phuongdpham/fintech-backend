package mockswitch

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/phuongdpham/fintech/apps/gateway-svc/internal/domain"
)

func TestSwitch_FaultModes(t *testing.T) {
	cases := []struct {
		name           string
		mode           FaultMode
		wantErr        error
		wantRejected   bool
		wantQueryState domain.SwitchStatus
	}{
		{"success", ModeSuccess, nil, false, domain.SwitchStatusDebited},
		{"explicit reject", ModeExplicitReject, nil, true, domain.SwitchStatusNotDebited},
		{"ambiguous timeout debited", ModeAmbiguousTimeoutDebited, domain.ErrSwitchAmbiguousTimeout, false, domain.SwitchStatusDebited},
		{"ambiguous timeout not debited", ModeAmbiguousTimeoutNotDebited, domain.ErrSwitchAmbiguousTimeout, false, domain.SwitchStatusNotDebited},
		{"ambiguous timeout unknown", ModeAmbiguousTimeoutUnknown, domain.ErrSwitchAmbiguousTimeout, false, domain.SwitchStatusUnknown},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sw := New(tc.mode, 0)
			id := uuid.Must(uuid.NewV7())

			res, err := sw.Dispatch(context.Background(), domain.BankDispatchRequest{
				TransferID:  id,
				TenantID:    "tenant-1",
				Amount:      domain.Amount("100.0000"),
				Currency:    domain.Currency("SGD"),
				Country:     "SG",
				Destination: domain.OutboundDestination{Kind: "paynow_proxy", Token: "+6591234567"},
			})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Dispatch err = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr == nil && res.Rejected != tc.wantRejected {
				t.Fatalf("Dispatch rejected = %v, want %v", res.Rejected, tc.wantRejected)
			}

			st, err := sw.QueryStatus(context.Background(), id)
			if err != nil {
				t.Fatalf("QueryStatus: %v", err)
			}
			if st.Status != tc.wantQueryState {
				t.Fatalf("QueryStatus = %s, want %s", st.Status, tc.wantQueryState)
			}
		})
	}
}

func TestSwitch_TokenOverrideAndHTTP(t *testing.T) {
	sw := New(ModeSuccess, 10*time.Millisecond)
	srv := httptest.NewServer(sw.Handler())
	defer srv.Close()

	client := NewHTTPClient(srv.URL, time.Second)
	id := uuid.Must(uuid.NewV7())

	_, err := client.Dispatch(context.Background(), domain.BankDispatchRequest{
		TransferID:  id,
		TenantID:    "tenant-1",
		Amount:      domain.Amount("75.0000"),
		Currency:    domain.Currency("SGD"),
		Country:     "SG",
		Destination: domain.OutboundDestination{Kind: "paynow_proxy", Token: "fault:timeout_debited:+6591234567"},
	})
	if !errors.Is(err, domain.ErrSwitchAmbiguousTimeout) {
		t.Fatalf("expected ambiguous timeout over HTTP, got %v", err)
	}

	st, err := client.QueryStatus(context.Background(), id)
	if err != nil {
		t.Fatalf("HTTP QueryStatus: %v", err)
	}
	if st.Status != domain.SwitchStatusDebited || st.BankRef == "" {
		t.Fatalf("got %+v, want DEBITED with bank_ref", st)
	}
}
