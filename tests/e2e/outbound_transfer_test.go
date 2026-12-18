//go:build e2e

package e2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	gatewaypb "github.com/phuongdpham/fintech/libs/go/proto-gen/fintech/gateway/v1"
)

type e2eEnv struct {
	root          string
	dbURL         string
	redisURL      string
	kafkaBrokers  string
	temporalAddr  string
	pool          *pgxpool.Pool
	gatewayClient gatewaypb.GatewayServiceClient
	mockSwitchURL string
	reconcilerBin string

	tenantID       string
	userAccount    uuid.UUID
	clearingAcct   uuid.UUID
	settlementAcct uuid.UUID
}

func TestOutboundTransferE2E(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	env := setupE2E(t, ctx)

	t.Run("a_happy_path_SUCCESS", func(t *testing.T) {
		idemKey := "e2e-success-" + uuid.NewString()[:8]
		resp, err := env.gatewayClient.InitiateOutboundTransfer(env.authCtx(ctx), &gatewaypb.InitiateOutboundTransferRequest{
			IdempotencyKey:   idemKey,
			UserAccountId:    env.userAccount.String(),
			Amount:           "100.0000",
			Currency:         "SGD",
			Country:          "SG",
			DestinationKind:  "paynow_proxy",
			DestinationToken: "fault:success:+6591111111",
		})
		require.NoError(t, err)
		require.NotEmpty(t, resp.GetTransferId())

		final := env.waitForState(t, ctx, resp.GetTransferId(), gatewaypb.OutboundTransferState_OUTBOUND_TRANSFER_STATE_SETTLED)
		require.NotEmpty(t, final.GetReserveTxId())
		require.NotEmpty(t, final.GetCommitTxId())
		require.Empty(t, final.GetCompensateTxId())
		require.NotEmpty(t, final.GetBankRef())
		require.NotEmpty(t, final.GetHistory())
		// Confirm history details carry plain JSON rather than Base64-encoded JSON.
		var startedDetails map[string]string
		require.NoError(t, json.Unmarshal(final.GetHistory()[0].GetDetails(), &startedDetails))
		require.Equal(t, env.tenantID, startedDetails["tenant_id"])

		require.Equal(t, "900.0000", env.balanceOf(t, ctx, env.userAccount))
		require.Equal(t, "0.0000", env.balanceOf(t, ctx, env.clearingAcct))
		require.Equal(t, "100.0000", env.balanceOf(t, ctx, env.settlementAcct))
	})

	t.Run("b_explicit_reject_compensation", func(t *testing.T) {
		idemKey := "e2e-reject-" + uuid.NewString()[:8]
		resp, err := env.gatewayClient.InitiateOutboundTransfer(env.authCtx(ctx), &gatewaypb.InitiateOutboundTransferRequest{
			IdempotencyKey:   idemKey,
			UserAccountId:    env.userAccount.String(),
			Amount:           "75.0000",
			Currency:         "SGD",
			Country:          "SG",
			DestinationKind:  "paynow_proxy",
			DestinationToken: "fault:explicit_reject:+6592222222",
		})
		require.NoError(t, err)

		final := env.waitForState(t, ctx, resp.GetTransferId(), gatewaypb.OutboundTransferState_OUTBOUND_TRANSFER_STATE_FAILED)
		require.NotEmpty(t, final.GetReserveTxId())
		require.NotEmpty(t, final.GetCompensateTxId())
		require.Empty(t, final.GetCommitTxId())

		// User balance fully restored; clearing returns to zero.
		require.Equal(t, "900.0000", env.balanceOf(t, ctx, env.userAccount))
		require.Equal(t, "0.0000", env.balanceOf(t, ctx, env.clearingAcct))
		require.Equal(t, "100.0000", env.balanceOf(t, ctx, env.settlementAcct))
	})

	t.Run("c_ambiguous_timeout_debited_no_blind_retry", func(t *testing.T) {
		idemKey := "e2e-timeout-debited-" + uuid.NewString()[:8]
		resp, err := env.gatewayClient.InitiateOutboundTransfer(env.authCtx(ctx), &gatewaypb.InitiateOutboundTransferRequest{
			IdempotencyKey:   idemKey,
			UserAccountId:    env.userAccount.String(),
			Amount:           "50.0000",
			Currency:         "SGD",
			Country:          "SG",
			DestinationKind:  "paynow_proxy",
			DestinationToken: "fault:timeout_debited:+6593333333",
		})
		require.NoError(t, err)

		final := env.waitForState(t, ctx, resp.GetTransferId(), gatewaypb.OutboundTransferState_OUTBOUND_TRANSFER_STATE_SETTLED)
		require.NotEmpty(t, final.GetReserveTxId())
		require.NotEmpty(t, final.GetCommitTxId())
		require.Empty(t, final.GetCompensateTxId())

		dispatchCount, queryCount := env.switchStats(t, ctx, resp.GetTransferId())
		require.Equal(t, 1, dispatchCount, "DispatchToBank must never be blindly retried on timeout")
		require.GreaterOrEqual(t, queryCount, 1, "QueryBankStatus must resolve ambiguous timeout")

		require.Equal(t, "850.0000", env.balanceOf(t, ctx, env.userAccount))
		require.Equal(t, "0.0000", env.balanceOf(t, ctx, env.clearingAcct))
		require.Equal(t, "150.0000", env.balanceOf(t, ctx, env.settlementAcct))
		require.Equal(t, 1, env.countTxByIdemKey(t, ctx, resp.GetTransferId()+"_commit"))
	})

	t.Run("d_concurrent_duplicate_and_payload_conflict", func(t *testing.T) {
		const workers = 20
		idemKey := "e2e-concurrent-" + uuid.NewString()[:8]
		req := &gatewaypb.InitiateOutboundTransferRequest{
			IdempotencyKey:   idemKey,
			UserAccountId:    env.userAccount.String(),
			Amount:           "25.0000",
			Currency:         "SGD",
			Country:          "SG",
			DestinationKind:  "paynow_proxy",
			DestinationToken: "fault:success:+6594444444",
		}

		ids := make([]string, workers)
		errs := make([]error, workers)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range workers {
			wg.Go(func() {
				<-start
				r, err := env.gatewayClient.InitiateOutboundTransfer(env.authCtx(ctx), req)
				if err != nil {
					errs[i] = err
					return
				}
				ids[i] = r.GetTransferId()
			})
		}
		close(start)
		wg.Wait()

		for i := range workers {
			require.NoError(t, errs[i], "goroutine %d failed", i)
			require.Equal(t, ids[0], ids[i], "all concurrent retries must resolve to one transfer_id")
		}

		transferID := ids[0]
		env.waitForState(t, ctx, transferID, gatewaypb.OutboundTransferState_OUTBOUND_TRANSFER_STATE_SETTLED)

		// Exactly 1 reserve debit and 1 commit credit for this transfer.
		require.Equal(t, 1, env.countTxByIdemKey(t, ctx, transferID+"_reserve"))
		require.Equal(t, 1, env.countTxByIdemKey(t, ctx, transferID+"_commit"))
		require.Equal(t, "825.0000", env.balanceOf(t, ctx, env.userAccount))
		require.Equal(t, "0.0000", env.balanceOf(t, ctx, env.clearingAcct))
		require.Equal(t, "175.0000", env.balanceOf(t, ctx, env.settlementAcct))

		// Reusing the same idempotency key with a different payload must return AlreadyExists.
		_, err := env.gatewayClient.InitiateOutboundTransfer(env.authCtx(ctx), &gatewaypb.InitiateOutboundTransferRequest{
			IdempotencyKey:   idemKey,
			UserAccountId:    env.userAccount.String(),
			Amount:           "999.0000",
			Currency:         "SGD",
			Country:          "SG",
			DestinationKind:  "paynow_proxy",
			DestinationToken: "fault:success:+6594444444",
		})
		require.Error(t, err)
		require.Equal(t, codes.AlreadyExists, status.Code(err))
	})

	t.Run("e_manual_review_escalation_and_resolution", func(t *testing.T) {
		idemKey := "e2e-manual-" + uuid.NewString()[:8]
		resp, err := env.gatewayClient.InitiateOutboundTransfer(env.authCtx(ctx), &gatewaypb.InitiateOutboundTransferRequest{
			IdempotencyKey:   idemKey,
			UserAccountId:    env.userAccount.String(),
			Amount:           "40.0000",
			Currency:         "SGD",
			Country:          "SG",
			DestinationKind:  "paynow_proxy",
			DestinationToken: "fault:timeout_unknown:+6595555555",
		})
		require.NoError(t, err)

		env.waitForState(t, ctx, resp.GetTransferId(), gatewaypb.OutboundTransferState_OUTBOUND_TRANSFER_STATE_MANUAL_REVIEW)
		require.Equal(t, "40.0000", env.balanceOf(t, ctx, env.clearingAcct), "funds must remain safely held in CLEARING during manual review")

		resResp, err := env.gatewayClient.ResolveManualReview(env.opsAuthCtx(ctx), &gatewaypb.ResolveManualReviewRequest{
			TransferId: resp.GetTransferId(),
			EventId:    uuid.Must(uuid.NewV7()).String(),
			Resolution: gatewaypb.ManualResolution_MANUAL_RESOLUTION_COMMIT,
			Reason:     "bank ops confirmed settlement out-of-band",
		})
		require.NoError(t, err)
		require.True(t, resResp.GetAccepted())

		final := env.waitForState(t, ctx, resp.GetTransferId(), gatewaypb.OutboundTransferState_OUTBOUND_TRANSFER_STATE_SETTLED)
		require.NotEmpty(t, final.GetCommitTxId())
		require.Equal(t, "785.0000", env.balanceOf(t, ctx, env.userAccount))
		require.Equal(t, "0.0000", env.balanceOf(t, ctx, env.clearingAcct))
		require.Equal(t, "215.0000", env.balanceOf(t, ctx, env.settlementAcct))
	})

	t.Run("f_reconciler_zero_ledger_drift", func(t *testing.T) {
		cmd := exec.CommandContext(ctx, env.reconcilerBin, "--once")
		cmd.Dir = env.root
		cmd.Env = append(os.Environ(),
			"APP_ENV=production",
			"LOG_LEVEL=info",
			"DATABASE_URL="+env.dbURL,
			"REDIS_URL="+env.redisURL,
			"KAFKA_BROKERS="+env.kafkaBrokers,
		)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "reconciler failed: %s", string(out))

		var foundCycle bool
		scanner := bufio.NewScanner(bytes.NewReader(out))
		for scanner.Scan() {
			var line map[string]any
			if json.Unmarshal(scanner.Bytes(), &line) != nil {
				continue
			}
			if line["msg"] != "reconciler cycle complete" {
				continue
			}
			foundCycle = true
			require.Equal(t, true, line["invariant_ok"], "ledger invariant violation: %s", string(out))
			require.Equal(t, float64(0), line["unbalanced_count"], "unbalanced transactions found: %s", string(out))
		}
		require.True(t, foundCycle, "reconciler did not log cycle completion: %s", string(out))
	})
}

func setupE2E(t *testing.T, ctx context.Context) *e2eEnv {
	t.Helper()

	root, err := filepath.Abs("../..")
	require.NoError(t, err)

	dbURL := envOr("DATABASE_URL", "postgres://phuong_dev:ledger_secret@localhost:5432/ledger_db?sslmode=disable")
	redisURL := envOr("REDIS_URL", "redis://localhost:6379/0")
	kafkaBrokers := envOr("KAFKA_BROKERS", "localhost:9092")
	temporalAddr := envOr("TEMPORAL_ADDR", "localhost:7233")

	pool, err := pgxpool.New(ctx, dbURL)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	require.NoError(t, pool.Ping(ctx), "postgres unreachable; run `make up` first")

	ensureCurrentMonthPartitions(t, ctx, pool)

	tmpDir := t.TempDir()
	ledgerBin := buildBinary(t, filepath.Join(root, "apps/ledger-svc"), "./cmd/server", filepath.Join(tmpDir, "ledger-svc"), true)
	reconcilerBin := buildBinary(t, filepath.Join(root, "apps/ledger-svc"), "./cmd/reconciler", filepath.Join(tmpDir, "reconciler"), true)
	gatewayBin := buildBinary(t, filepath.Join(root, "apps/gateway-svc"), "./cmd/server", filepath.Join(tmpDir, "gateway-svc"), false)
	mockSwitchBin := buildBinary(t, filepath.Join(root, "apps/gateway-svc"), "./cmd/mockswitch", filepath.Join(tmpDir, "mockswitch"), false)

	tenantID := "e2e-tenant-" + uuid.NewString()[:8]
	treasuryAcct := uuid.Must(uuid.NewV7())
	userAcct := uuid.Must(uuid.NewV7())
	clearingAcct := uuid.Must(uuid.NewV7())
	settlementAcct := uuid.Must(uuid.NewV7())

	seedAccountsAndOpeningBalance(t, ctx, pool, tenantID, treasuryAcct, userAcct, clearingAcct, settlementAcct, "1000.0000")

	ledgerPort := freePort(t)
	gatewayPort := freePort(t)
	switchPort := freePort(t)

	ledgerAddr := fmt.Sprintf("127.0.0.1:%d", ledgerPort)
	gatewayAddr := fmt.Sprintf("127.0.0.1:%d", gatewayPort)
	switchAddr := fmt.Sprintf("127.0.0.1:%d", switchPort)
	switchURL := "http://" + switchAddr

	startProcess(t, root, ledgerBin, []string{
		"APP_ENV=production",
		"LOG_LEVEL=warn",
		"GRPC_ADDR=" + ledgerAddr,
		"METRICS_ADDR=",
		"DATABASE_URL=" + dbURL,
		"DATABASE_MAX_CONNS=16",
		"DATABASE_MIN_CONNS=2",
		"DATABASE_WORKER_MAX_CONNS=4",
		"REDIS_URL=" + redisURL,
		"KAFKA_BROKERS=" + kafkaBrokers,
	})
	waitGRPCHealth(t, ctx, ledgerAddr)

	startProcess(t, root, mockSwitchBin, []string{
		"APP_ENV=production",
		"MOCK_SWITCH_ADDR=" + switchAddr,
		"MOCK_SWITCH_MODE=SUCCESS",
		"MOCK_SWITCH_TIMEOUT_DELAY=1500ms",
	})
	waitHTTPHealth(t, ctx, switchURL+"/healthz")

	startProcess(t, root, gatewayBin, []string{
		"APP_ENV=production",
		"LOG_LEVEL=warn",
		"GRPC_ADDR=" + gatewayAddr,
		"LEDGER_GRPC_ADDR=" + ledgerAddr,
		"LEDGER_ACTOR_SUBJECT=gateway-svc",
		"CLEARING_ACCOUNT_ID=" + clearingAcct.String(),
		"SETTLEMENT_ACCOUNT_ID=" + settlementAcct.String(),
		"TEMPORAL_ADDR=" + temporalAddr,
		"TEMPORAL_NAMESPACE=default",
		"TEMPORAL_TASK_QUEUE=gateway-e2e-" + tenantID,
		"BANK_SWITCH_MODE=http",
		"BANK_SWITCH_URL=" + switchURL,
		"DISPATCH_TIMEOUT=1s",
		"QUERY_STATUS_MAX_ATTEMPTS=3",
		"QUERY_STATUS_POLL_INTERVAL=300ms",
		"QUERY_STATUS_MAX_POLL_INTERVAL=600ms",
		"SETTLEMENT_SCHEDULE_TO_CLOSE_TIMEOUT=2m",
	})
	waitGRPCHealth(t, ctx, gatewayAddr)

	conn, err := grpc.NewClient(gatewayAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	return &e2eEnv{
		root:           root,
		dbURL:          dbURL,
		redisURL:       redisURL,
		kafkaBrokers:   kafkaBrokers,
		temporalAddr:   temporalAddr,
		pool:           pool,
		gatewayClient:  gatewaypb.NewGatewayServiceClient(conn),
		mockSwitchURL:  switchURL,
		reconcilerBin:  reconcilerBin,
		tenantID:       tenantID,
		userAccount:    userAcct,
		clearingAcct:   clearingAcct,
		settlementAcct: settlementAcct,
	}
}

func (e *e2eEnv) authCtx(ctx context.Context) context.Context {
	return metadata.AppendToOutgoingContext(ctx,
		"x-tenant-id", e.tenantID,
		"x-actor-subject", "e2e-runner",
	)
}

func (e *e2eEnv) opsAuthCtx(ctx context.Context) context.Context {
	return metadata.AppendToOutgoingContext(ctx,
		"x-tenant-id", e.tenantID,
		"x-actor-subject", "e2e-ops",
		"x-actor-roles", "ops",
	)
}

func (e *e2eEnv) waitForState(t *testing.T, ctx context.Context, transferID string, want gatewaypb.OutboundTransferState) *gatewaypb.OutboundTransfer {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	var last *gatewaypb.OutboundTransfer
	for time.Now().Before(deadline) {
		resp, err := e.gatewayClient.GetOutboundTransfer(e.authCtx(ctx), &gatewaypb.GetOutboundTransferRequest{
			TransferId: transferID,
		})
		if err == nil && resp.GetTransfer() != nil {
			last = resp.GetTransfer()
			if last.GetState() == want {
				return last
			}
		}
		time.Sleep(150 * time.Millisecond)
	}
	t.Fatalf("transfer %s did not reach %s (last=%v)", transferID, want, last)
	return nil
}

func (e *e2eEnv) balanceOf(t *testing.T, ctx context.Context, accountID uuid.UUID) string {
	t.Helper()
	var bal string
	err := e.pool.QueryRow(ctx, `
		SELECT COALESCE(SUM(amount), 0)::NUMERIC(19,4)::TEXT
		FROM journal_entries
		WHERE tenant_id = $1 AND account_id = $2`,
		e.tenantID, accountID,
	).Scan(&bal)
	require.NoError(t, err)
	return bal
}

func (e *e2eEnv) countTxByIdemKey(t *testing.T, ctx context.Context, idemKey string) int {
	t.Helper()
	var n int
	err := e.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM transactions WHERE tenant_id = $1 AND idempotency_key = $2`,
		e.tenantID, idemKey,
	).Scan(&n)
	require.NoError(t, err)
	return n
}

func (e *e2eEnv) switchStats(t *testing.T, ctx context.Context, transferID string) (int, int) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.mockSwitchURL+"/admin/stats/"+transferID, nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var body struct {
		DispatchCount int `json:"dispatch_count"`
		QueryCount    int `json:"query_count"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
	return body.DispatchCount, body.QueryCount
}

func seedAccountsAndOpeningBalance(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	tenantID string,
	treasury, user, clearing, settlement uuid.UUID,
	opening string,
) {
	t.Helper()
	for _, id := range []uuid.UUID{treasury, user, clearing, settlement} {
		_, err := pool.Exec(ctx, `
			INSERT INTO accounts (id, tenant_id, currency, status)
			VALUES ($1, $2, 'SGD', 'ACTIVE')`, id, tenantID)
		require.NoError(t, err)
	}

	// Balanced opening entry (TREASURY -> USER) so global SUM(amount) remains 0.
	txID := uuid.Must(uuid.NewV7())
	now := time.Now().UTC()
	_, err := pool.Exec(ctx, `
		INSERT INTO transactions (id, tenant_id, idempotency_key, request_fingerprint, status, created_at)
		VALUES ($1, $2, $3, $4, 'COMMITTED', $5)`,
		txID, tenantID, "e2e_opening_"+txID.String()[:8], strings.Repeat("0", 64), now)
	require.NoError(t, err)

	_, err = pool.Exec(ctx, `
		INSERT INTO journal_entries (id, transaction_id, tenant_id, account_id, amount, currency, created_at)
		VALUES ($1, $2, $3, $4, -$5::NUMERIC(19,4), 'SGD', $6),
		       ($7, $2, $3, $8,  $5::NUMERIC(19,4), 'SGD', $6)`,
		uuid.Must(uuid.NewV7()), txID, tenantID, treasury, opening, now,
		uuid.Must(uuid.NewV7()), user)
	require.NoError(t, err)
}

func ensureCurrentMonthPartitions(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	now := time.Now().UTC()
	start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	next := start.AddDate(0, 1, 0)
	suffix := start.Format("2006m01")

	for _, table := range []string{"journal_entries", "audit_log"} {
		parent := fmt.Sprintf("%s_y%s", table, suffix)
		_, err := pool.Exec(ctx, fmt.Sprintf(
			`CREATE TABLE IF NOT EXISTS %s PARTITION OF %s FOR VALUES FROM ('%s') TO ('%s') PARTITION BY HASH (tenant_id)`,
			parent, table, start.Format("2006-01-02"), next.Format("2006-01-02"),
		))
		require.NoError(t, err)
		for i := range 16 {
			leaf := fmt.Sprintf("%s_h%02d", parent, i)
			_, err := pool.Exec(ctx, fmt.Sprintf(
				`CREATE TABLE IF NOT EXISTS %s PARTITION OF %s FOR VALUES WITH (MODULUS 16, REMAINDER %d)`,
				leaf, parent, i,
			))
			require.NoError(t, err)
		}
	}
}

func buildBinary(t *testing.T, dir, pkg, out string, cgo bool) string {
	t.Helper()
	cmd := exec.Command("go", "build", "-o", out, pkg)
	cmd.Dir = dir
	if cgo {
		cmd.Env = append(os.Environ(), "CGO_ENABLED=1")
	}
	b, err := cmd.CombinedOutput()
	require.NoError(t, err, "build %s/%s failed: %s", dir, pkg, string(b))
	return out
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func startProcess(t *testing.T, dir, bin string, env []string) {
	t.Helper()
	cmd := exec.Command(bin)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	var buf lockedBuffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
		if t.Failed() {
			t.Logf("output for %s:\n%s", filepath.Base(bin), buf.String())
		}
	})
}

func waitGRPCHealth(t *testing.T, ctx context.Context, addr string) {
	t.Helper()
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	hc := healthpb.NewHealthClient(conn)

	deadline := time.Now().Add(20 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		resp, err := hc.Check(ctx, &healthpb.HealthCheckRequest{})
		if err == nil && resp.GetStatus() == healthpb.HealthCheckResponse_SERVING {
			return
		}
		lastErr = err
		time.Sleep(150 * time.Millisecond)
	}
	t.Fatalf("gRPC health check timed out for %s (last err: %v)", addr, lastErr)
}

func waitHTTPHealth(t *testing.T, ctx context.Context, url string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err == nil {
			resp, err := http.DefaultClient.Do(req)
			if err == nil {
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					return
				}
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("HTTP health check timed out for %s", url)
}

func freePort(t *testing.T) int {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = lis.Close() }()
	return lis.Addr().(*net.TCPAddr).Port
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
