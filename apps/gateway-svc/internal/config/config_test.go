package config

import (
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/phuongdpham/fintech/apps/gateway-svc/internal/domain"
)

func TestLoad_DefaultsAndValidation(t *testing.T) {
	t.Setenv("APP_ENV", "test")
	t.Setenv("BANK_SWITCH_MODE", "inproc")

	cfg, err := Load(LoadOptions{SkipDotenv: true})
	if err != nil {
		t.Fatalf("Load defaults: %v", err)
	}
	if cfg.GRPC.Addr != ":9091" {
		t.Fatalf("GRPC.Addr = %q, want :9091", cfg.GRPC.Addr)
	}
	if cfg.Temporal.TaskQueue != "gateway-outbound-transfer" {
		t.Fatalf("Temporal.TaskQueue = %q", cfg.Temporal.TaskQueue)
	}
}

func TestLoad_InvalidSwitchMode(t *testing.T) {
	t.Setenv("BANK_SWITCH_MODE", "grpc")
	_, err := Load(LoadOptions{SkipDotenv: true})
	if err == nil {
		t.Fatal("expected error for invalid BANK_SWITCH_MODE")
	}
}

func TestAccountResolver(t *testing.T) {
	cDefault := uuid.MustParse("22222222-2222-2222-2222-222222222222")
	sDefault := uuid.MustParse("33333333-3333-3333-3333-333333333333")
	cTenant := uuid.MustParse("44444444-4444-4444-4444-444444444444")
	sTenant := uuid.MustParse("55555555-5555-5555-5555-555555555555")

	cfg := LedgerConfig{
		ClearingAccountID:   cDefault.String(),
		SettlementAccountID: sDefault.String(),
		AccountsJSON:        `{"tenant-a:SGD":{"clearing":"` + cTenant.String() + `","settlement":"` + sTenant.String() + `"}}`,
	}
	res, err := cfg.BuildAccountResolver()
	if err != nil {
		t.Fatalf("BuildAccountResolver: %v", err)
	}

	got, err := res.Resolve("tenant-a", domain.Currency("SGD"))
	if err != nil {
		t.Fatalf("Resolve tenant-a: %v", err)
	}
	if got.Clearing != cTenant || got.Settlement != sTenant {
		t.Fatalf("got %+v, want tenant-a pair", got)
	}

	gotFallback, err := res.Resolve("tenant-b", domain.Currency("USD"))
	if err != nil {
		t.Fatalf("Resolve fallback: %v", err)
	}
	if gotFallback.Clearing != cDefault || gotFallback.Settlement != sDefault {
		t.Fatalf("got %+v, want fallback pair", gotFallback)
	}

	emptyRes, err := (LedgerConfig{}).BuildAccountResolver()
	if err != nil {
		t.Fatalf("empty BuildAccountResolver: %v", err)
	}
	_, err = emptyRes.Resolve("tenant-b", domain.Currency("USD"))
	if !errors.Is(err, domain.ErrClearingAccountsMissing) {
		t.Fatalf("expected ErrClearingAccountsMissing, got %v", err)
	}
}
