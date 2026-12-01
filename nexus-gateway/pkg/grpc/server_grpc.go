package grpcsrv

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"strings"
	"time"

	nexuspb "github.com/Prescott-Data/nexus-framework/nexus-gateway/gen/go/api/proto/nexus/v1"
	"github.com/Prescott-Data/nexus-framework/nexus-gateway/pkg/config"
	gwmiddleware "github.com/Prescott-Data/nexus-framework/nexus-gateway/pkg/middleware"
	"github.com/Prescott-Data/nexus-framework/nexus-gateway/pkg/usecase"

	"github.com/go-chi/cors"
	"github.com/go-redis/redis/v8"
	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

type Service struct {
	usecaseHandler *usecase.Handler
	nexuspb.UnimplementedNexusServiceServer
}

func NewService(handler *usecase.Handler) *Service {
	return &Service{usecaseHandler: handler}
}

func usecaseErrorInterceptor(ctx context.Context, req interface{}, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
	resp, err := handler(ctx, req)
	if err != nil {
		switch {
		case errors.Is(err, usecase.ErrProviderNotFound):
			return nil, status.Errorf(codes.NotFound, "%v", err)
		case errors.Is(err, usecase.ErrInvalidState):
			return nil, status.Errorf(codes.InvalidArgument, "%v", err)
		case errors.Is(err, usecase.ErrProviderAmbiguous):
			return nil, status.Errorf(codes.FailedPrecondition, "%v", err)
		case errors.Is(err, usecase.ErrBrokerUnavailable):
			return nil, status.Errorf(codes.Unavailable, "%v", err)
		default:
			if _, ok := status.FromError(err); ok {
				return nil, err
			}
			return nil, status.Errorf(codes.Internal, "%v", err)
		}
	}
	return resp, nil
}

// RequestConnection implements NexusServiceServer.RequestConnection.
func (s *Service) RequestConnection(ctx context.Context, req *nexuspb.RequestConnectionRequest) (*nexuspb.RequestConnectionResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request is nil")
	}
	out, err := s.usecaseHandler.RequestConnectionCore(ctx, usecase.RequestConnectionInput{
		UserID:       req.GetUserId(),
		ProviderID:   req.GetProviderId(),
		ProviderName: req.GetProviderName(),
		Scopes:       req.GetScopes(),
		ReturnURL:    req.GetReturnUrl(),
		Action:       req.GetAction(),
		Prompt:       req.GetPrompt(),
		AccountID:    req.GetAccountId(),
	})
	if err != nil {
		return nil, consentError(err)
	}
	return &nexuspb.RequestConnectionResponse{
		AuthUrl:      out.AuthURL,
		State:        out.State,
		Scopes:       out.Scopes,
		ProviderId:   out.ProviderID,
		ConnectionId: out.ConnectionID,
	}, nil
}

// CheckConnection implements NexusServiceServer.CheckConnection.

func (s *Service) CheckConnection(ctx context.Context, req *nexuspb.CheckConnectionRequest) (*nexuspb.CheckConnectionResponse, error) {
	if req == nil || req.GetConnectionId() == "" {
		return nil, status.Error(codes.InvalidArgument, "missing connection_id")
	}
	statusStr, err := s.usecaseHandler.CheckConnectionCore(ctx, req.GetConnectionId())
	if err != nil {
		return nil, err
	}
	return &nexuspb.CheckConnectionResponse{Status: statusStr}, nil
}

// GetToken implements NexusServiceServer.GetToken.
func (s *Service) GetToken(ctx context.Context, req *nexuspb.GetTokenRequest) (*nexuspb.GetTokenResponse, error) {
	if req == nil || req.GetConnectionId() == "" {
		return nil, status.Error(codes.InvalidArgument, "missing connection_id")
	}
	data, code, err := s.usecaseHandler.GetTokenCore(ctx, req.GetConnectionId())
	if err != nil {
		_ = code // keep the HTTP status for potential mapping if needed later
		return nil, err
	}
	st, err := structpb.NewStruct(data)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "encode token failed: %v", err)
	}
	return &nexuspb.GetTokenResponse{Token: st}, nil
}

// RefreshConnection implements NexusServiceServer.RefreshConnection.
func (s *Service) RefreshConnection(ctx context.Context, req *nexuspb.RefreshConnectionRequest) (*nexuspb.RefreshConnectionResponse, error) {
	if req == nil || req.GetConnectionId() == "" {
		return nil, status.Error(codes.InvalidArgument, "missing connection_id")
	}
	data, code, err := s.usecaseHandler.RefreshConnectionCore(ctx, req.GetConnectionId())
	if err != nil {
		_ = code // unused
		return nil, err
	}
	st, err := structpb.NewStruct(data)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "encode token failed: %v", err)
	}
	return &nexuspb.RefreshConnectionResponse{Token: st}, nil
}

type Server struct {
	grpcAddress string
	httpAddress string
	grpcServer  *grpc.Server
	httpServer  *http.Server
	listener    net.Listener
	service     *Service
	redisClient *redis.Client

	requireAPIKey bool
	apiKeys       gwmiddleware.APIKeySource
}

type Options struct {
	GRPCAddress string
	HTTPAddress string
	Handler     *usecase.Handler
	RedisClient *redis.Client

	// RequireAPIKey enforces X-API-Key (HTTP) / x-api-key (gRPC metadata) on
	// every call except the public paths; see server.PublicPaths.
	RequireAPIKey bool
	APIKeys       gwmiddleware.APIKeySource
}

func NewServer(opts Options) (*Server, error) {
	if opts.Handler == nil {
		return nil, errors.New("handler is required")
	}
	if opts.GRPCAddress == "" {
		opts.GRPCAddress = ":9090"
	}
	if opts.HTTPAddress == "" {
		opts.HTTPAddress = ":8090"
	}
	service := NewService(opts.Handler)
	grpcSrv := grpc.NewServer(grpc.ChainUnaryInterceptor(
		gwmiddleware.APIKeyUnaryInterceptor(opts.RequireAPIKey, opts.APIKeys),
		gwmiddleware.SubjectUnaryInterceptor(),
		usecaseErrorInterceptor,
	))
	nexuspb.RegisterNexusServiceServer(grpcSrv, service)
	return &Server{
		grpcAddress: opts.GRPCAddress,
		httpAddress: opts.HTTPAddress,
		grpcServer:  grpcSrv,
		service:     service,
		redisClient: opts.RedisClient,

		requireAPIKey: opts.RequireAPIKey,
		apiKeys:       opts.APIKeys,
	}, nil
}

func (s *Server) Start(ctx context.Context) error {
	l, err := net.Listen("tcp", s.grpcAddress)
	if err != nil {
		return fmt.Errorf("listen gRPC: %w", err)
	}
	s.listener = l
	s.grpcAddress = l.Addr().String() // resolves ":0" for tests

	// Bind the HTTP side before serving anything, so a failure here leaves
	// no server running behind an error.
	hl, err := net.Listen("tcp", s.httpAddress)
	if err != nil {
		_ = l.Close()
		return fmt.Errorf("listen HTTP: %w", err)
	}
	s.httpAddress = hl.Addr().String()

	go func() {
		log.Printf("gRPC listening on %s", s.grpcAddress)
		if err := s.grpcServer.Serve(l); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			log.Printf("gRPC serve error: %v", err)
		}
	}()

	// The default matcher drops custom headers, so X-API-Key would never
	// reach the interceptor on the transcoded path and every call would be
	// Unauthenticated even after the HTTP middleware accepted it.
	gwMux := runtime.NewServeMux(runtime.WithIncomingHeaderMatcher(func(key string) (string, bool) {
		if strings.EqualFold(key, gwmiddleware.APIKeyHeader) {
			return "x-api-key", true
		}
		// Whom a credential is for must reach the broker on this path too.
		for _, name := range gwmiddleware.SubjectHeaders {
			if strings.EqualFold(key, name) {
				return strings.ToLower(name), true
			}
		}
		return runtime.DefaultHeaderMatcher(key)
	}))
	dialOpts := []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}
	if err := nexuspb.RegisterNexusServiceHandlerFromEndpoint(ctx, gwMux, s.grpcAddress, dialOpts); err != nil {
		s.grpcServer.Stop()
		_ = hl.Close()
		return fmt.Errorf("register gateway: %w", err)
	}

	// CORS Setup
	corsMiddleware := cors.Handler(cors.Options{
		AllowedOrigins:   config.GetAllowedOrigins(),
		AllowedMethods:   []string{"GET", "POST", "PUT", "DELETE", "OPTIONS"},
		AllowedHeaders:   []string{"Accept", "Authorization", "Content-Type", "X-CSRF-Token", "X-API-Key", "Grpc-Metadata-X-Request-ID"},
		ExposedHeaders:   []string{"Link", "Grpc-Metadata-X-Request-ID"},
		AllowCredentials: true,
		MaxAge:           300,
	})

	// Add Rate Limiter (wrapped over cors)
	rateLimiter := gwmiddleware.RateLimiter(s.redisClient)
	apiKey := gwmiddleware.APIKey(s.requireAPIKey, s.apiKeys, "/health", "/auth/callback", "/v1/capture-schema", "/v1/capture-credential")

	httpSrv := &http.Server{
		Addr:              s.httpAddress,
		Handler:           corsMiddleware(rateLimiter(apiKey(gwMux))),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
	}
	s.httpServer = httpSrv

	go func() {
		log.Printf("HTTP gateway listening on %s", s.httpAddress)
		if err := httpSrv.Serve(hl); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("gateway serve error: %v", err)
		}
	}()

	return nil
}

// HTTPAddress is the bound HTTP address, known once Start has returned.
func (s *Server) HTTPAddress() string { return s.httpAddress }

func (s *Server) Shutdown(ctx context.Context) error {
	s.grpcServer.GracefulStop()
	if s.httpServer != nil {
		return s.httpServer.Shutdown(ctx)
	}
	return nil
}

// consentError gives a refused consent a gRPC status a caller can act on: the
// broker's 400 and 404 (invalid_prompt, account_not_found, ...) and a malformed
// account_id are the caller's to fix.
func consentError(err error) error {
	if errors.Is(err, usecase.ErrInvalidAccountID) {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	var be *usecase.BrokerStatusError
	if errors.As(err, &be) {
		msg := strings.TrimSpace(string(be.Body))
		switch {
		case be.Status == http.StatusNotFound:
			return status.Error(codes.NotFound, msg)
		case be.Status >= 400 && be.Status < 500:
			return status.Error(codes.InvalidArgument, msg)
		}
	}
	return err
}
