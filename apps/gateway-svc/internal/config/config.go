// Package config is the single env parsing boundary for gateway-svc binaries.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/caarlos0/env/v11"
	"github.com/google/uuid"
	"github.com/joho/godotenv"

	"github.com/phuongdpham/fintech/apps/gateway-svc/internal/domain"
)

// Config holds gateway-svc runtime configuration.
type Config struct {
	AppEnv   string `env:"APP_ENV"   envDefault:"development"`
	LogLevel string `env:"LOG_LEVEL" envDefault:"info"`

	GRPC     GRPCConfig
	Ledger   LedgerConfig
	Temporal TemporalConfig
	Saga     SagaConfig
	Switch   SwitchConfig
}

type GRPCConfig struct {
	Addr            string        `env:"GRPC_ADDR"             envDefault:":9091"`
	ShutdownTimeout time.Duration `env:"GRPC_SHUTDOWN_TIMEOUT" envDefault:"30s"`
}

type LedgerConfig struct {
	Addr                string        `env:"LEDGER_GRPC_ADDR"      envDefault:"localhost:9090"`
	ActorSubject        string        `env:"LEDGER_ACTOR_SUBJECT"  envDefault:"gateway-svc"`
	CallTimeout         time.Duration `env:"LEDGER_CALL_TIMEOUT"   envDefault:"5s"`
	ClearingAccountID   string        `env:"CLEARING_ACCOUNT_ID"   envDefault:""`
	SettlementAccountID string        `env:"SETTLEMENT_ACCOUNT_ID" envDefault:""`
	// AccountsJSON maps "<tenant>:<currency>" -> {"clearing":"<uuid>","settlement":"<uuid>"}.
	AccountsJSON string `env:"LEDGER_ACCOUNTS_JSON" envDefault:""`
}

type TemporalConfig struct {
	Addr      string `env:"TEMPORAL_ADDR"       envDefault:"localhost:7233"`
	Namespace string `env:"TEMPORAL_NAMESPACE"  envDefault:"default"`
	TaskQueue string `env:"TEMPORAL_TASK_QUEUE" envDefault:"gateway-outbound-transfer"`
}

type SagaConfig struct {
	DispatchTimeout                  time.Duration `env:"DISPATCH_TIMEOUT"                    envDefault:"5s"`
	QueryStatusMaxAttempts           int           `env:"QUERY_STATUS_MAX_ATTEMPTS"           envDefault:"5"`
	QueryStatusPollDelay             time.Duration `env:"QUERY_STATUS_POLL_INTERVAL"          envDefault:"2s"`
	QueryStatusMaxPollDelay          time.Duration `env:"QUERY_STATUS_MAX_POLL_INTERVAL"      envDefault:"30s"`
	SettlementScheduleToCloseTimeout time.Duration `env:"SETTLEMENT_SCHEDULE_TO_CLOSE_TIMEOUT" envDefault:"15m"`
}

type SwitchConfig struct {
	// Mode selects "inproc" (embedded mock switch) or "http" (standalone mockswitch).
	Mode         string        `env:"BANK_SWITCH_MODE"          envDefault:"inproc"`
	URL          string        `env:"BANK_SWITCH_URL"           envDefault:"http://localhost:8085"`
	MockAddr     string        `env:"MOCK_SWITCH_ADDR"          envDefault:":8085"`
	MockMode     string        `env:"MOCK_SWITCH_MODE"          envDefault:"SUCCESS"`
	TimeoutDelay time.Duration `env:"MOCK_SWITCH_TIMEOUT_DELAY" envDefault:"10s"`
}

// AccountPair holds the ledger CLEARING and SETTLEMENT account IDs for a (tenant, currency).
type AccountPair struct {
	Clearing   uuid.UUID
	Settlement uuid.UUID
}

// AccountResolver resolves CLEARING and SETTLEMENT accounts for a (tenant, currency).
type AccountResolver struct {
	byKey    map[string]AccountPair
	fallback *AccountPair
}

// BuildAccountResolver parses default and per-(tenant,currency) ledger accounts from config.
func (l LedgerConfig) BuildAccountResolver() (*AccountResolver, error) {
	r := &AccountResolver{byKey: make(map[string]AccountPair)}

	if l.ClearingAccountID != "" || l.SettlementAccountID != "" {
		cID, err := uuid.Parse(l.ClearingAccountID)
		if err != nil {
			return nil, fmt.Errorf("CLEARING_ACCOUNT_ID: %w", err)
		}
		sID, err := uuid.Parse(l.SettlementAccountID)
		if err != nil {
			return nil, fmt.Errorf("SETTLEMENT_ACCOUNT_ID: %w", err)
		}
		if cID == sID {
			return nil, errors.New("CLEARING_ACCOUNT_ID and SETTLEMENT_ACCOUNT_ID must differ")
		}
		r.fallback = &AccountPair{Clearing: cID, Settlement: sID}
	}

	if strings.TrimSpace(l.AccountsJSON) != "" {
		var raw map[string]struct {
			Clearing   string `json:"clearing"`
			Settlement string `json:"settlement"`
		}
		if err := json.Unmarshal([]byte(l.AccountsJSON), &raw); err != nil {
			return nil, fmt.Errorf("LEDGER_ACCOUNTS_JSON: %w", err)
		}
		for k, v := range raw {
			cID, err := uuid.Parse(v.Clearing)
			if err != nil {
				return nil, fmt.Errorf("LEDGER_ACCOUNTS_JSON[%s].clearing: %w", k, err)
			}
			sID, err := uuid.Parse(v.Settlement)
			if err != nil {
				return nil, fmt.Errorf("LEDGER_ACCOUNTS_JSON[%s].settlement: %w", k, err)
			}
			if cID == sID {
				return nil, fmt.Errorf("LEDGER_ACCOUNTS_JSON[%s]: clearing and settlement must differ", k)
			}
			r.byKey[k] = AccountPair{Clearing: cID, Settlement: sID}
		}
	}
	return r, nil
}

// Resolve returns the clearing and settlement account IDs for (tenant, currency).
func (r *AccountResolver) Resolve(tenantID string, currency domain.Currency) (AccountPair, error) {
	if r == nil {
		return AccountPair{}, domain.ErrClearingAccountsMissing
	}
	if pair, ok := r.byKey[tenantID+":"+string(currency)]; ok {
		return pair, nil
	}
	if r.fallback != nil {
		return *r.fallback, nil
	}
	return AccountPair{}, domain.ErrClearingAccountsMissing
}

type LoadOptions struct {
	SkipDotenv     bool
	ServiceEnvFile string
}

// Load parses env vars (loading .env files when APP_ENV != "production") and validates Config.
func Load(opts LoadOptions) (*Config, error) {
	if !opts.SkipDotenv && os.Getenv("APP_ENV") != "production" {
		loadDotenv(opts.ServiceEnvFile)
	}

	var c Config
	if err := env.Parse(&c); err != nil {
		return nil, fmt.Errorf("config: parse env: %w", err)
	}
	if err := c.Validate(); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	return &c, nil
}

func (c *Config) Validate() error {
	var errs []error
	if c.Ledger.Addr == "" {
		errs = append(errs, errors.New("LEDGER_GRPC_ADDR is required"))
	}
	if c.Ledger.ActorSubject == "" {
		errs = append(errs, errors.New("LEDGER_ACTOR_SUBJECT is required"))
	}
	if c.Ledger.CallTimeout <= 0 {
		errs = append(errs, fmt.Errorf("LEDGER_CALL_TIMEOUT must be > 0 (got %s)", c.Ledger.CallTimeout))
	}
	if c.Temporal.Addr == "" {
		errs = append(errs, errors.New("TEMPORAL_ADDR is required"))
	}
	if c.Temporal.TaskQueue == "" {
		errs = append(errs, errors.New("TEMPORAL_TASK_QUEUE is required"))
	}
	if c.Saga.DispatchTimeout <= 0 {
		errs = append(errs, fmt.Errorf("DISPATCH_TIMEOUT must be > 0 (got %s)", c.Saga.DispatchTimeout))
	}
	if c.Saga.QueryStatusMaxAttempts < 1 {
		errs = append(errs, fmt.Errorf("QUERY_STATUS_MAX_ATTEMPTS must be >= 1 (got %d)", c.Saga.QueryStatusMaxAttempts))
	}
	if c.Saga.QueryStatusPollDelay <= 0 {
		errs = append(errs, fmt.Errorf("QUERY_STATUS_POLL_INTERVAL must be > 0 (got %s)", c.Saga.QueryStatusPollDelay))
	}
	if c.Saga.QueryStatusMaxPollDelay < c.Saga.QueryStatusPollDelay {
		errs = append(errs, fmt.Errorf("QUERY_STATUS_MAX_POLL_INTERVAL (%s) must be >= QUERY_STATUS_POLL_INTERVAL (%s)", c.Saga.QueryStatusMaxPollDelay, c.Saga.QueryStatusPollDelay))
	}
	if c.Saga.SettlementScheduleToCloseTimeout <= 0 {
		errs = append(errs, fmt.Errorf("SETTLEMENT_SCHEDULE_TO_CLOSE_TIMEOUT must be > 0 (got %s)", c.Saga.SettlementScheduleToCloseTimeout))
	}
	switch c.Switch.Mode {
	case "inproc", "http":
	default:
		errs = append(errs, fmt.Errorf("BANK_SWITCH_MODE must be inproc or http (got %q)", c.Switch.Mode))
	}
	if c.Switch.Mode == "http" && c.Switch.URL == "" {
		errs = append(errs, errors.New("BANK_SWITCH_URL is required when BANK_SWITCH_MODE=http"))
	}
	if _, err := c.Ledger.BuildAccountResolver(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func loadDotenv(serviceFile string) {
	paths := []string{".env"}
	if serviceFile != "" {
		paths = append(paths, filepath.Clean(serviceFile))
	}
	for _, p := range paths {
		if _, err := os.Stat(p); err != nil {
			continue
		}
		_ = godotenv.Load(p)
	}
}
