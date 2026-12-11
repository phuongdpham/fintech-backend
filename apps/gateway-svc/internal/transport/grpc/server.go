package grpc

import (
	"log/slog"
	"time"

	gogrpc "google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/reflection"

	gatewaypb "github.com/phuongdpham/fintech/libs/go/proto-gen/fintech/gateway/v1"
)

const (
	defaultMaxRecvMsgSize = 4 * 1024 * 1024
	defaultKeepaliveTime  = 30 * time.Second
)

// NewServer constructs the configured gateway-svc gRPC server.
func NewServer(handler *GatewayHandler, log *slog.Logger) (*gogrpc.Server, *health.Server) {
	if log == nil {
		log = slog.Default()
	}
	srv := gogrpc.NewServer(
		gogrpc.MaxRecvMsgSize(defaultMaxRecvMsgSize),
		gogrpc.KeepaliveParams(keepalive.ServerParameters{
			Time: defaultKeepaliveTime,
		}),
		gogrpc.ChainUnaryInterceptor(
			recoveryInterceptor(log),
			loggingInterceptor(log),
			edgeIdentityInterceptor(),
		),
	)
	gatewaypb.RegisterGatewayServiceServer(srv, handler)

	hs := health.NewServer()
	hs.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
	hs.SetServingStatus(gatewaypb.GatewayService_ServiceDesc.ServiceName, healthpb.HealthCheckResponse_SERVING)
	healthpb.RegisterHealthServer(srv, hs)

	reflection.Register(srv)
	return srv, hs
}
