package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/profiler"
	pb "github.com/cortexapps/axon-server/.generated/proto/tunnelpb"
	"github.com/cortexapps/axon-server/adapters"
	"github.com/cortexapps/axon-server/broker"
	"github.com/cortexapps/axon-server/config"
	"github.com/cortexapps/axon-server/dispatch"
	"github.com/cortexapps/axon-server/metrics"
	"github.com/cortexapps/axon-server/tunnel"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
)

// envProduction is the ENV value that selects structured JSON logging. The
// Dockerfile defaults ENV to this, so any containerized run is structured
// unless it deliberately overrides it.
const envProduction = "production"

// newLoggerConfig mirrors the agent's zap setup (agent/cmd/stack.go): JSON in
// production, human-readable console otherwise. env is the ENV variable, and
// anything other than "production" — including unset — means dev, so a local
// run gets readable output without configuring anything.
func newLoggerConfig(env string, logLevel string) (zap.Config, error) {
	cfg := zap.NewDevelopmentConfig()
	if env == envProduction {
		cfg = zap.NewProductionConfig()
		cfg.EncoderConfig.TimeKey = "time"
		cfg.EncoderConfig.EncodeTime = func(t time.Time, enc zapcore.PrimitiveArrayEncoder) {
			enc.AppendString(t.UTC().Format("2006-01-02T15:04:05.000Z"))
		}
		cfg.EncoderConfig.NameKey = "name"
	}

	// Each config carries its own default level (info for production, debug
	// for development); LOG_LEVEL overrides it, which is the only way to get
	// debug out of a deployed server without a rebuild.
	if logLevel != "" {
		level, err := zapcore.ParseLevel(logLevel)
		if err != nil {
			return cfg, fmt.Errorf("invalid LOG_LEVEL %q: %w", logLevel, err)
		}
		cfg.Level = zap.NewAtomicLevelAt(level)
	}

	return cfg, nil
}

func newLogger() (*zap.Logger, error) {
	cfg, err := newLoggerConfig(os.Getenv("ENV"), os.Getenv("LOG_LEVEL"))
	if err != nil {
		return nil, err
	}
	return cfg.Build()
}

// newHealthHandler serves the server's liveness and at-a-glance state. It is
// a named function rather than a closure in main so its response shape is
// testable: it is the only thing an operator can curl, and callers parse it.
func newHealthHandler(
	cfg config.Config,
	registry *tunnel.ClientRegistry,
	dispatcher *dispatch.Dispatcher,
	brokerClient *broker.Client,
) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		acquireWaits, acquireWaitMs := dispatcher.AcquireStats()
		// build_version answers "which release is actually running here",
		// which otherwise took reading the deployment's image tag and
		// trusting it had not been re-pushed.
		fmt.Fprintf(w, `{"status":"ok","server_id":%q,"build_version":%q,"clients":%d,"streams":%d,"inflight":%d,"acquire_waits":%d,"acquire_wait_ms":%d,"broker_server_configured":%t}`,
			cfg.ServerID, cfg.BuildVersion, registry.Count(), registry.StreamCount(), dispatcher.InflightCount(),
			acquireWaits, acquireWaitMs, brokerClient.IsConfigured())
	}
}

func main() {
	cfg := config.NewConfigFromEnv()

	logger, err := newLogger()
	if err != nil {
		panic(err)
	}
	logger = logger.Named("axon-tunnel-server")
	defer logger.Sync()

	logger.Info("Starting axon tunnel server", zap.String("build_version", cfg.BuildVersion))
	logger.Info("Server configuration", cfg.Fields()...)

	// Initialize metrics.
	m := metrics.New(cfg.ServerID)
	defer m.Closer()

	// Initialize BROKER_SERVER client.
	brokerClient := broker.NewClient(cfg.BrokerServerURL, cfg.ServerID, logger)

	// Initialize client registry and tunnel service.
	registry := tunnel.NewClientRegistry(logger)
	tunnelService := tunnel.NewService(cfg, logger, registry, brokerClient, m)

	// Create gRPC server with keepalive.
	// TLS when a certificate is configured, plaintext h2c otherwise. The
	// server consumes a certificate rather than producing one, so the same
	// binary works behind a load balancer that demands TLS and in a test
	// stack that does not.
	var grpcOpts []grpc.ServerOption
	if cfg.GrpcTLSCertFile != "" {
		creds, err := credentials.NewServerTLSFromFile(cfg.GrpcTLSCertFile, cfg.GrpcTLSKeyFile)
		if err != nil {
			logger.Fatal("Failed to load gRPC TLS certificate",
				zap.String("cert", cfg.GrpcTLSCertFile),
				zap.String("key", cfg.GrpcTLSKeyFile),
				zap.Error(err))
		}
		grpcOpts = append(grpcOpts, grpc.Creds(creds))
		logger.Info("gRPC listener serving TLS", zap.String("cert", cfg.GrpcTLSCertFile))
	} else {
		logger.Info("gRPC listener serving plaintext h2c (no TLS certificate configured)")
	}

	grpcServer := grpc.NewServer(append(grpcOpts,
		grpc.KeepaliveParams(keepalive.ServerParameters{
			Time:    30 * time.Second,
			Timeout: 10 * time.Second,
		}),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
			MinTime:             15 * time.Second,
			PermitWithoutStream: true,
		}),
	)...)
	pb.RegisterTunnelServiceServer(grpcServer, tunnelService)

	// Start gRPC listener.
	grpcLis, err := net.Listen("tcp", fmt.Sprintf(":%d", cfg.GrpcPort))
	if err != nil {
		logger.Fatal("Failed to listen for gRPC", zap.Error(err))
	}

	// Initialize dispatcher and HTTP adapter, and wire frame delivery.
	dispatcher := dispatch.NewDispatcher(cfg, registry, m, logger)
	tunnelService.SetFrameHandler(dispatcher.HandleFrame)
	tunnelService.SetStreamCloseHandler(dispatcher.HandleStreamClose)
	httpAdapter := adapters.NewHttpAdapter(cfg, registry, dispatcher, m, logger)

	// Start HTTP server for metrics, health, and dispatch.
	httpMux := http.NewServeMux()
	httpMux.Handle("/metrics", m.Handler())
	health := newHealthHandler(cfg, registry, dispatcher, brokerClient)
	httpMux.HandleFunc("/healthz", health)
	// The same body under the path we actually advertise. Both
	// client-connected and server-starting tell the dispatcher to health
	// check us at /healthcheck, and nothing served it — every check would
	// have 404'd. snyk-broker serves /healthcheck, so matching it also keeps
	// one shape for the dispatcher across both transports.
	httpMux.HandleFunc("/healthcheck", health)

	// The adapter serves its own routes in front of httpMux. See
	// HttpAdapter.Wrap.
	httpServer := &http.Server{
		Addr:    fmt.Sprintf(":%d", cfg.HttpPort),
		Handler: httpAdapter.Wrap(httpMux),
	}

	// Notify BROKER_SERVER that this server instance has started. The
	// client retries transient failures internally; the outer loop adds
	// unbounded persistence for longer outages.
	if brokerClient.IsConfigured() {
		go func() {
			backoff := 5 * time.Second
			for {
				if err := brokerClient.ServerStarting(context.Background(), cfg.ServerID); err != nil {
					logger.Warn("BROKER_SERVER server-starting exhausted retries, will try again",
						zap.Error(err), zap.Duration("backoff", backoff))
					time.Sleep(backoff)
					backoff = min(backoff*2, time.Minute)
					continue
				}
				logger.Info("BROKER_SERVER server-starting succeeded")
				break
			}
		}()
	}

	// Start periodic re-registration of all active clients.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Off unless STREAM_MAX_AGE is set.
	go tunnelService.RunStreamMaxAge(ctx)

	if brokerClient.IsConfigured() {
		go func() {
			ticker := time.NewTicker(cfg.ReRegistrationInterval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					registry.ForEach(func(token broker.Token, identity tunnel.ClientIdentity) {
						// ForEach works from a copy, so this client can have
						// disconnected since. Re-announcing it would leave
						// BROKER_SERVER routing to a server it has left.
						if registry.GetIdentity(token) == nil {
							return
						}
						if err := brokerClient.ClientConnected(ctx, token, identity.InstanceID, nil); err != nil {
							logger.Warn("Periodic re-registration failed",
								zap.String("tenantId", identity.TenantID),
								zap.Error(err))
						}
					})
				}
			}
		}()
	}

	// Start servers.
	go func() {
		logger.Info("Starting HTTP server", zap.Int("port", cfg.HttpPort))
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Fatal("HTTP server failed", zap.Error(err))
		}
	}()

	// Off unless DD_TRACE_ENABLED is true. Started before anything serves, so
	// the first request is traced. With it off, the adapter's spans are
	// no-ops.
	if cfg.TracingEnabled {
		if err := startTracer(cfg); err != nil {
			logger.Error("Datadog tracer failed to start", zap.Error(err))
		} else {
			logger.Info("Datadog tracer started")
			defer tracer.Stop()
		}
	}

	// Off unless DD_PROFILING_ENABLED is true. Like pprof below, a profiler
	// that fails to start is logged and the relay carries on.
	if cfg.ProfilingEnabled {
		if err := startProfiler(cfg); err != nil {
			logger.Error("Datadog profiler failed to start", zap.Error(err))
		} else {
			logger.Info("Datadog profiler started")
			defer profiler.Stop()
		}
	}

	// Off unless PPROF_ADDR is set. A failure here is logged, not fatal: a
	// profiler that cannot bind must not take the relay down with it.
	var pprofServer *http.Server
	if cfg.PprofAddr != "" {
		pprofServer = newPprofServer(cfg.PprofAddr)
		go func() {
			logger.Info("Starting pprof server", zap.String("addr", cfg.PprofAddr))
			if err := pprofServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				logger.Error("pprof server failed", zap.Error(err))
			}
		}()
	}

	go func() {
		logger.Info("Starting gRPC server", zap.Int("port", cfg.GrpcPort))
		if err := grpcServer.Serve(grpcLis); err != nil {
			logger.Fatal("gRPC server failed", zap.Error(err))
		}
	}()

	// Wait for shutdown signal.
	<-ctx.Done()
	logger.Info("Shutting down...")

	// Graceful shutdown.
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer shutdownCancel()

	// Notify BROKER_SERVER of shutdown before draining (best-effort).
	if brokerClient.IsConfigured() {
		if err := brokerClient.ServerStopping(shutdownCtx); err != nil {
			logger.Warn("BROKER_SERVER server-stopping failed", zap.Error(err))
		} else {
			logger.Info("BROKER_SERVER server-stopping succeeded")
		}
	}

	// Stop accepting new connections and drain.
	grpcServer.GracefulStop()
	httpServer.Shutdown(shutdownCtx)
	if pprofServer != nil {
		pprofServer.Shutdown(shutdownCtx)
	}

	logger.Info("Server stopped")
}
