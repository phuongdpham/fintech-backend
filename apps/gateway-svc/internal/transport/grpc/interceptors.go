package grpc

import (
	"context"
	"log/slog"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	gogrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const (
	HeaderTenantID     = "x-tenant-id"
	HeaderActorSubject = "x-actor-subject"
	HeaderActorRoles   = "x-actor-roles"
	HeaderRequestID    = "x-request-id"

	RoleOps = "ops"
)

// Claims is the edge-supplied caller identity propagated via gRPC metadata.
type Claims struct {
	Tenant  string
	Subject string
	Roles   []string
}

// HasRole reports whether the caller holds the given role.
func (c *Claims) HasRole(role string) bool {
	if c == nil || role == "" {
		return false
	}
	return slices.Contains(c.Roles, role)
}

type ctxKeyClaims struct{}

func ClaimsFromContext(ctx context.Context) *Claims {
	c, _ := ctx.Value(ctxKeyClaims{}).(*Claims)
	return c
}

func WithClaims(ctx context.Context, c *Claims) context.Context {
	return context.WithValue(ctx, ctxKeyClaims{}, c)
}

var publicMethods = map[string]struct{}{
	"/grpc.health.v1.Health/Check":                                   {},
	"/grpc.health.v1.Health/Watch":                                   {},
	"/grpc.reflection.v1.ServerReflection/ServerReflectionInfo":      {},
	"/grpc.reflection.v1alpha.ServerReflection/ServerReflectionInfo": {},
}

func recoveryInterceptor(log *slog.Logger) gogrpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *gogrpc.UnaryServerInfo, handler gogrpc.UnaryHandler) (resp any, err error) {
		defer func() {
			if r := recover(); r != nil {
				log.ErrorContext(ctx, "panic recovered in gRPC handler",
					slog.String("method", info.FullMethod),
					slog.Any("panic", r),
					slog.String("stack", string(debug.Stack())),
				)
				err = status.Error(codes.Internal, "internal error")
			}
		}()
		return handler(ctx, req)
	}
}

func loggingInterceptor(log *slog.Logger) gogrpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *gogrpc.UnaryServerInfo, handler gogrpc.UnaryHandler) (any, error) {
		start := time.Now()
		reqID := firstIncoming(ctx, HeaderRequestID)
		if reqID == "" {
			reqID = uuid.Must(uuid.NewV7()).String()
		}
		resp, err := handler(ctx, req)
		log.InfoContext(ctx, "grpc request",
			slog.String("method", info.FullMethod),
			slog.String("request_id", reqID),
			slog.String("code", status.Code(err).String()),
			slog.Duration("duration", time.Since(start)),
		)
		return resp, err
	}
}

func edgeIdentityInterceptor() gogrpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *gogrpc.UnaryServerInfo, handler gogrpc.UnaryHandler) (any, error) {
		if _, ok := publicMethods[info.FullMethod]; ok {
			return handler(ctx, req)
		}
		tenant := firstIncoming(ctx, HeaderTenantID)
		subject := firstIncoming(ctx, HeaderActorSubject)
		if tenant == "" || subject == "" {
			return nil, status.Error(codes.Unauthenticated, "missing edge identity headers")
		}
		roles := parseRoles(firstIncoming(ctx, HeaderActorRoles))
		ctx = WithClaims(ctx, &Claims{Tenant: tenant, Subject: subject, Roles: roles})
		return handler(ctx, req)
	}
}

func parseRoles(raw string) []string {
	if raw == "" {
		return nil
	}
	var roles []string
	for part := range strings.SplitSeq(raw, ",") {
		if r := strings.TrimSpace(part); r != "" {
			roles = append(roles, r)
		}
	}
	return roles
}

func firstIncoming(ctx context.Context, key string) string {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return ""
	}
	vals := md.Get(key)
	if len(vals) == 0 {
		return ""
	}
	return vals[0]
}
