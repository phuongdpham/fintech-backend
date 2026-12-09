package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"

	"github.com/phuongdpham/fintech/apps/gateway-svc/internal/config"
	"github.com/phuongdpham/fintech/apps/gateway-svc/internal/domain"
	"github.com/phuongdpham/fintech/apps/gateway-svc/internal/infrastructure"
	"github.com/phuongdpham/fintech/apps/gateway-svc/internal/infrastructure/mockswitch"
	gwtemporal "github.com/phuongdpham/fintech/apps/gateway-svc/internal/temporal"
	gwgrpc "github.com/phuongdpham/fintech/apps/gateway-svc/internal/transport/grpc"
	"github.com/phuongdpham/fintech/apps/gateway-svc/internal/usecase"
	ledgerpb "github.com/phuongdpham/fintech/libs/go/proto-gen/fintech/ledger/v1"
)

func main() {
	cfg, err := config.Load(config.LoadOptions{ServiceEnvFile: "apps/gateway-svc/.env"})
	if err != nil {
		slog.Error("failed to load config", slog.Any("err", err))
		os.Exit(1)
	}

	log := newLogger(cfg.LogLevel)

	accountResolver, err := cfg.Ledger.BuildAccountResolver()
	if err != nil {
		log.Error("failed to build ledger account resolver", slog.Any("err", err))
		os.Exit(1)
	}

	// Connect to ledger-svc via gRPC only.
	ledgerConn, err := grpc.NewClient(
		cfg.Ledger.Addr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		log.Error("failed to create ledger gRPC client", slog.Any("err", err))
		os.Exit(1)
	}
	defer func() { _ = ledgerConn.Close() }()
	ledgerClient := infrastructure.NewGRPCLedgerClient(
		ledgerpb.NewLedgerServiceClient(ledgerConn),
		cfg.Ledger.ActorSubject,
		cfg.Ledger.CallTimeout,
	)

	// Build bank switch adapter (in-process or standalone HTTP mockswitch).
	var bankSwitch domain.BankSwitch
	switch cfg.Switch.Mode {
	case "http":
		bankSwitch = mockswitch.NewHTTPClient(cfg.Switch.URL, cfg.Saga.DispatchTimeout)
	default:
		mode, err := mockswitch.ParseFaultMode(cfg.Switch.MockMode)
		if err != nil {
			log.Error("invalid MOCK_SWITCH_MODE", slog.Any("err", err))
			os.Exit(1)
		}
		bankSwitch = mockswitch.New(mode, cfg.Switch.TimeoutDelay)
	}

	// Connect to Temporal and run in-process worker for outbound bank transfer sagas.
	temporalClient, err := client.Dial(client.Options{
		HostPort:  cfg.Temporal.Addr,
		Namespace: cfg.Temporal.Namespace,
	})
	if err != nil {
		log.Error("failed to dial Temporal", slog.String("addr", cfg.Temporal.Addr), slog.Any("err", err))
		os.Exit(1)
	}
	defer temporalClient.Close()

	activities := &gwtemporal.Activities{
		Ledger: ledgerClient,
		Switch: bankSwitch,
	}
	w := worker.New(temporalClient, cfg.Temporal.TaskQueue, worker.Options{})
	w.RegisterWorkflowWithOptions(gwtemporal.OutboundBankTransferWorkflow, workflow.RegisterOptions{
		Name: gwtemporal.OutboundBankTransferWorkflowName,
	})
	w.RegisterActivity(activities)

	if err := w.Start(); err != nil {
		log.Error("failed to start Temporal worker", slog.Any("err", err))
		os.Exit(1)
	}
	defer w.Stop()

	policy := gwtemporal.SagaPolicy{
		DispatchTimeout:                  cfg.Saga.DispatchTimeout,
		QueryStatusMaxAttempts:           cfg.Saga.QueryStatusMaxAttempts,
		QueryStatusPollDelay:             cfg.Saga.QueryStatusPollDelay,
		QueryStatusMaxPollDelay:          cfg.Saga.QueryStatusMaxPollDelay,
		SettlementScheduleToCloseTimeout: cfg.Saga.SettlementScheduleToCloseTimeout,
	}
	wfAdapter := gwtemporal.NewWorkflowAdapter(temporalClient, cfg.Temporal.TaskQueue, policy)
	uc := usecase.NewOutboundBankTransferUsecase(wfAdapter, accountResolver)
	handler := gwgrpc.NewGatewayHandler(uc, log)
	grpcSrv, healthSrv := gwgrpc.NewServer(handler, log)

	lis, err := net.Listen("tcp", cfg.GRPC.Addr)
	if err != nil {
		log.Error("failed to listen gRPC", slog.String("addr", cfg.GRPC.Addr), slog.Any("err", err))
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	serveErr := make(chan error, 1)
	go func() {
		log.Info("gateway-svc listening",
			slog.String("grpc_addr", cfg.GRPC.Addr),
			slog.String("ledger_addr", cfg.Ledger.Addr),
			slog.String("temporal_addr", cfg.Temporal.Addr),
			slog.String("switch_mode", cfg.Switch.Mode),
		)
		serveErr <- grpcSrv.Serve(lis)
	}()

	select {
	case <-ctx.Done():
		log.Info("shutting down gateway-svc")
		healthSrv.SetServingStatus("", healthpb.HealthCheckResponse_NOT_SERVING)
		done := make(chan struct{})
		go func() {
			grpcSrv.GracefulStop()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(cfg.GRPC.ShutdownTimeout):
			grpcSrv.Stop()
		}
	case err := <-serveErr:
		if err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			log.Error("gRPC server failed", slog.Any("err", err))
			os.Exit(1)
		}
	}
}

func newLogger(level string) *slog.Logger {
	lvl := slog.LevelInfo
	switch strings.ToLower(level) {
	case "debug":
		lvl = slog.LevelDebug
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	}
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: lvl}))
}
