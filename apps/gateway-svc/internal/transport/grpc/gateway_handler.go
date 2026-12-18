package grpc

import (
	"context"
	"errors"
	"log/slog"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/phuongdpham/fintech/apps/gateway-svc/internal/domain"
	"github.com/phuongdpham/fintech/apps/gateway-svc/internal/usecase"
	gatewaypb "github.com/phuongdpham/fintech/libs/go/proto-gen/fintech/gateway/v1"
)

// GatewayHandler implements gatewaypb.GatewayServiceServer.
type GatewayHandler struct {
	gatewaypb.UnimplementedGatewayServiceServer
	uc  *usecase.OutboundBankTransferUsecase
	log *slog.Logger
}

func NewGatewayHandler(uc *usecase.OutboundBankTransferUsecase, log *slog.Logger) *GatewayHandler {
	if log == nil {
		log = slog.Default()
	}
	return &GatewayHandler{uc: uc, log: log}
}

func (h *GatewayHandler) InitiateOutboundTransfer(ctx context.Context, req *gatewaypb.InitiateOutboundTransferRequest) (*gatewaypb.InitiateOutboundTransferResponse, error) {
	claims := ClaimsFromContext(ctx)
	if claims == nil || claims.Tenant == "" {
		return nil, status.Error(codes.Unauthenticated, "missing tenant claim")
	}
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request is required")
	}
	userAcct, err := uuid.Parse(req.GetUserAccountId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "user_account_id must be a valid UUID")
	}

	out, err := h.uc.Initiate(ctx, domain.OutboundBankTransferRequest{
		TenantID:       claims.Tenant,
		InitiatedBy:    claims.Subject,
		IdempotencyKey: req.GetIdempotencyKey(),
		UserAccountID:  userAcct,
		Amount:         domain.Amount(req.GetAmount()),
		Currency:       domain.Currency(req.GetCurrency()),
		Country:        req.GetCountry(),
		Destination: domain.OutboundDestination{
			Kind:  req.GetDestinationKind(),
			Token: req.GetDestinationToken(),
		},
	})
	if err != nil {
		return nil, asGRPCError(h.log, err)
	}

	return &gatewaypb.InitiateOutboundTransferResponse{
		TransferId: out.TransferID.String(),
		State:      stateToPB(out.State),
		Replayed:   out.Replayed,
	}, nil
}

func (h *GatewayHandler) GetOutboundTransfer(ctx context.Context, req *gatewaypb.GetOutboundTransferRequest) (*gatewaypb.GetOutboundTransferResponse, error) {
	claims := ClaimsFromContext(ctx)
	if claims == nil || claims.Tenant == "" {
		return nil, status.Error(codes.Unauthenticated, "missing tenant claim")
	}
	id, err := uuid.Parse(req.GetTransferId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "transfer_id must be a valid UUID")
	}

	snap, err := h.uc.Get(ctx, id)
	if err != nil {
		return nil, asGRPCError(h.log, err)
	}
	if snap.Details != nil && snap.Details.TenantID != "" && snap.Details.TenantID != claims.Tenant {
		return nil, status.Error(codes.NotFound, domain.ErrWorkflowNotFound.Error())
	}

	return &gatewaypb.GetOutboundTransferResponse{
		Transfer: snapshotToPB(snap),
	}, nil
}

func (h *GatewayHandler) ResolveManualReview(ctx context.Context, req *gatewaypb.ResolveManualReviewRequest) (*gatewaypb.ResolveManualReviewResponse, error) {
	claims := ClaimsFromContext(ctx)
	if claims == nil || claims.Tenant == "" {
		return nil, status.Error(codes.Unauthenticated, "missing tenant claim")
	}
	if !claims.HasRole(RoleOps) {
		return nil, status.Error(codes.PermissionDenied, "ops role required to resolve manual review")
	}
	transferID, err := uuid.Parse(req.GetTransferId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "transfer_id must be a valid UUID")
	}
	eventID, err := uuid.Parse(req.GetEventId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "event_id must be a valid UUID")
	}

	var kind string
	switch req.GetResolution() {
	case gatewaypb.ManualResolution_MANUAL_RESOLUTION_COMMIT:
		kind = domain.EventKindManualCommit
	case gatewaypb.ManualResolution_MANUAL_RESOLUTION_COMPENSATE:
		kind = domain.EventKindManualCompensate
	default:
		return nil, status.Error(codes.InvalidArgument, domain.ErrInvalidResolution.Error())
	}

	// Enforce tenant ownership before signaling.
	snap, err := h.uc.Get(ctx, transferID)
	if err != nil {
		return nil, asGRPCError(h.log, err)
	}
	if snap.Details != nil && snap.Details.TenantID != "" && snap.Details.TenantID != claims.Tenant {
		return nil, status.Error(codes.NotFound, domain.ErrWorkflowNotFound.Error())
	}

	if err := h.uc.ResolveManualReview(ctx, transferID, eventID, kind, claims.Subject, req.GetReason()); err != nil {
		return nil, asGRPCError(h.log, err)
	}
	return &gatewaypb.ResolveManualReviewResponse{Accepted: true}, nil
}

func (h *GatewayHandler) CancelOutboundTransfer(ctx context.Context, req *gatewaypb.CancelOutboundTransferRequest) (*gatewaypb.CancelOutboundTransferResponse, error) {
	claims := ClaimsFromContext(ctx)
	if claims == nil || claims.Tenant == "" {
		return nil, status.Error(codes.Unauthenticated, "missing tenant claim")
	}
	transferID, err := uuid.Parse(req.GetTransferId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "transfer_id must be a valid UUID")
	}

	snap, err := h.uc.Get(ctx, transferID)
	if err != nil {
		return nil, asGRPCError(h.log, err)
	}
	if snap.Details != nil && snap.Details.TenantID != "" && snap.Details.TenantID != claims.Tenant {
		return nil, status.Error(codes.NotFound, domain.ErrWorkflowNotFound.Error())
	}

	if err := h.uc.Cancel(ctx, transferID, req.GetReason()); err != nil {
		return nil, asGRPCError(h.log, err)
	}
	return &gatewaypb.CancelOutboundTransferResponse{Cancelled: true}, nil
}

func snapshotToPB(snap domain.Snapshot[domain.OutboundBankTransferState]) *gatewaypb.OutboundTransfer {
	out := &gatewaypb.OutboundTransfer{
		TransferId: snap.ID.ID.String(),
		State:      stateToPB(snap.State),
		NextAction: snap.NextAction,
		LastError:  snap.LastError,
		CreatedAt:  timestamppb.New(snap.CreatedAt),
		UpdatedAt:  timestamppb.New(snap.UpdatedAt),
		History:    make([]*gatewaypb.TransferHistoryRecord, len(snap.History)),
	}
	if snap.Details != nil {
		out.TenantId = snap.Details.TenantID
		out.IdempotencyKey = snap.Details.IdempotencyKey
		out.UserAccountId = snap.Details.UserAccountID.String()
		out.Amount = snap.Details.Amount.String()
		out.Currency = snap.Details.Currency.String()
		out.Country = snap.Details.Country
		out.DestinationKind = snap.Details.Destination.Kind
		out.DestinationToken = snap.Details.Destination.Token
		out.ReserveTxId = snap.Details.ReserveTxID
		out.CommitTxId = snap.Details.CommitTxID
		out.CompensateTxId = snap.Details.CompensateTxID
		out.BankRef = snap.Details.BankRef
	}
	for i, h := range snap.History {
		out.History[i] = &gatewaypb.TransferHistoryRecord{
			EventType:  h.EventType,
			OccurredAt: timestamppb.New(h.OccurredAt),
			Details:    h.Details,
		}
	}
	return out
}

func stateToPB(s domain.OutboundBankTransferState) gatewaypb.OutboundTransferState {
	switch s {
	case domain.OutboundRequested:
		return gatewaypb.OutboundTransferState_OUTBOUND_TRANSFER_STATE_REQUESTED
	case domain.OutboundReserved:
		return gatewaypb.OutboundTransferState_OUTBOUND_TRANSFER_STATE_RESERVED
	case domain.OutboundInFlight:
		return gatewaypb.OutboundTransferState_OUTBOUND_TRANSFER_STATE_IN_FLIGHT
	case domain.OutboundCommitting:
		return gatewaypb.OutboundTransferState_OUTBOUND_TRANSFER_STATE_COMMITTING
	case domain.OutboundCompensating:
		return gatewaypb.OutboundTransferState_OUTBOUND_TRANSFER_STATE_COMPENSATING
	case domain.OutboundManualReview:
		return gatewaypb.OutboundTransferState_OUTBOUND_TRANSFER_STATE_MANUAL_REVIEW
	case domain.OutboundSettled:
		return gatewaypb.OutboundTransferState_OUTBOUND_TRANSFER_STATE_SETTLED
	case domain.OutboundFailed:
		return gatewaypb.OutboundTransferState_OUTBOUND_TRANSFER_STATE_FAILED
	case domain.OutboundCancelled:
		return gatewaypb.OutboundTransferState_OUTBOUND_TRANSFER_STATE_CANCELLED
	default:
		return gatewaypb.OutboundTransferState_OUTBOUND_TRANSFER_STATE_UNSPECIFIED
	}
}

var errorMapping = []struct {
	target error
	code   codes.Code
}{
	{domain.ErrTenantRequired, codes.Unauthenticated},
	{domain.ErrIdempotencyKeyEmpty, codes.InvalidArgument},
	{domain.ErrInvalidCurrency, codes.InvalidArgument},
	{domain.ErrInvalidAmount, codes.InvalidArgument},
	{domain.ErrAccountRequired, codes.InvalidArgument},
	{domain.ErrDestinationEmpty, codes.InvalidArgument},
	{domain.ErrCountryRequired, codes.InvalidArgument},
	{domain.ErrInvalidEventID, codes.InvalidArgument},
	{domain.ErrInvalidResolution, codes.InvalidArgument},
	{domain.ErrIdempotencyConflict, codes.AlreadyExists},
	{domain.ErrWorkflowNotFound, codes.NotFound},
	{domain.ErrCannotCancel, codes.FailedPrecondition},
	{domain.ErrInvalidEvent, codes.FailedPrecondition},
	{domain.ErrClearingAccountsMissing, codes.FailedPrecondition},
	{context.Canceled, codes.Canceled},
	{context.DeadlineExceeded, codes.DeadlineExceeded},
}

func asGRPCError(log *slog.Logger, err error) error {
	for _, m := range errorMapping {
		if errors.Is(err, m.target) {
			return status.Error(m.code, err.Error())
		}
	}
	log.Error("unhandled error in gateway gRPC transport", slog.Any("err", err))
	return status.Error(codes.Internal, "internal error")
}
