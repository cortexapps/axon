package config

import (
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

const (
	DefaultGrpcPort          = 50052
	DefaultHttpPort          = 8080
	DefaultHeartbeatInterval = 30 * time.Second
	DefaultMaxFrameBytes     = 1 << 20 // 1 MiB
	// DefaultMaxStreamsPerToken is high because the dispatcher sends a
	// token's calls to one tunnel server at a time, so this server's share is
	// all of the agent's concurrency. It guards against a runaway agent, not
	// ordinary load.
	DefaultMaxStreamsPerToken = 1024
	// DefaultAgentReportGrace is how long a call the server cancelled stays
	// open for the agent's answer. The agent replies within a round trip of
	// seeing the cancel; a second covers a slow path without holding a stream
	// hostage to an agent that will never answer.
	DefaultAgentReportGrace = time.Second
	// DefaultBuildVersion is what an unstamped binary reports. The release
	// image sets AXON_BUILD_VERSION at build time; anything without it — a
	// local `go run`, a hand-built image — is honestly labeled "dev" rather
	// than claiming a version it does not have.
	DefaultBuildVersion = "dev"
)

type Config struct {
	// GrpcPort is the port the gRPC tunnel server listens on.
	GrpcPort int
	// GrpcTLSCertFile and GrpcTLSKeyFile enable TLS on the gRPC listener.
	// Both must be set, or the listener serves plaintext h2c.
	//
	// The server does not produce a certificate, only consume one — where it
	// comes from is a deployment decision. Behind a Google load balancer that
	// can be a throwaway self-signed cert, because the balancer requires TLS
	// to speak HTTP/2 to a backend but accepts any certificate an in-GCP
	// backend presents. Anywhere agents connect directly, it should be a real
	// one. Neither case needs different code here.
	GrpcTLSCertFile string
	GrpcTLSKeyFile  string
	// HttpPort is the port the HTTP dispatch server listens on.
	HttpPort int
	// BrokerServerURL is the base URL of the BROKER_SERVER HTTP API
	// for client-connected/deleted and server-connected/deleted notifications.
	BrokerServerURL string
	// HeartbeatInterval is how often the server sends heartbeat messages.
	// Clients must respond within 2x this interval.
	HeartbeatInterval time.Duration
	// DispatchTimeout is the maximum time to wait for a client response
	// to a dispatched HTTP request.
	DispatchTimeout time.Duration
	// AgentReportGrace is how long the server keeps a call it cancelled (its
	// caller timed out or left) registered, with its stream still busy, waiting
	// for the agent's own CallCancel. That reply says where the call was --
	// queued in the agent, waiting on the upstream, streaming -- and is what
	// tells "the upstream was slow" from "the agent never answered". Holding
	// the stream also stops the server dispatching onto it while the agent is
	// still running the old call. 0 releases the stream at once and logs
	// without the agent's side.
	AgentReportGrace time.Duration
	// ServerID identifies this server instance. Used in metrics and
	// returned to clients in ServerHello for dedup.
	ServerID string
	// ReRegistrationInterval is how often the server re-sends
	// client-connected notifications to BROKER_SERVER as a TTL refresh.
	ReRegistrationInterval time.Duration
	// MaxFrameBytes is the maximum CallData payload size, announced to
	// clients in ServerHello.
	MaxFrameBytes int
	// MaxStreamsPerToken caps concurrent tunnel streams per broker token
	// (defensive: a runaway agent can't stampede). Announced to clients in
	// ServerHello.max_streams; the (N+1)th stream is rejected with
	// ResourceExhausted. 0 means unlimited.
	MaxStreamsPerToken int
	// BuildVersion identifies the build this server is running, from
	// AXON_BUILD_VERSION (stamped into the image at build time), or "dev".
	// It is logged at startup and served from /healthcheck so a deployed
	// server can be matched to a release without shelling into the pod --
	// the same AXON_BUILD_VERSION contract the agent reports from
	// /api/v1/info.
	BuildVersion string
	// PprofAddr is where to serve net/http/pprof, from PPROF_ADDR; empty (the
	// default) serves nothing. It is its own listener rather than a route on
	// HttpPort because relay-dispatcher reaches HttpPort and the HTTP adapter
	// forwards paths on it. Bind it to loopback (127.0.0.1:6060) and reach it
	// with kubectl port-forward, so profiles are never exposed off the pod.
	PprofAddr string
	// ProfilingEnabled starts the Datadog continuous profiler, from
	// DD_PROFILING_ENABLED (the variable Datadog's own libraries read). Off
	// unless it parses as true. The profiler sends to the agent named by
	// DD_TRACE_AGENT_URL (or DD_AGENT_HOST) and takes its service, env and
	// version from DD_SERVICE, DD_ENV and DD_VERSION.
	ProfilingEnabled bool
	// TracingEnabled starts the Datadog APM tracer, from DD_TRACE_ENABLED, and
	// with it Go runtime metrics over DogStatsD. Off unless it parses as true,
	// like ProfilingEnabled. Traces go to DD_TRACE_AGENT_URL. Runtime metrics
	// go to DD_DOGSTATSD_URL (host:port), which must be set wherever
	// DD_AGENT_HOST holds a URL: dd-trace-go would otherwise derive the
	// DogStatsD address from that URL and get an address that cannot work.
	TracingEnabled bool
	// StreamMaxAge ends idle tunnel streams once they are this old (±10% per
	// stream), from STREAM_MAX_AGE. 0, the default, never does.
	//
	// Why: the load balancer places each new stream, and nothing moves one
	// once placed. After a restart every agent reconnects to the servers still
	// up, and with calls following streams, those servers carry the load
	// until the streams turn over. Ending them periodically lets the balancer
	// place them again. The server tells the agent first (StreamEnd), so a
	// current agent reopens at once and quietly; an older one sees an
	// ordinary close and reconnects after about a second.
	//
	// Only idle streams are ended, never a token's last one on this server,
	// and at a pace that turns the server's streams over about once per
	// StreamMaxAge.
	StreamMaxAge time.Duration
}

// Fields renders the configuration for logging. It goes through the logger
// rather than fmt so the startup config obeys the configured encoder — printing
// it directly would put plain text in the log stream of a server whose every
// other line is JSON.
func (c Config) Fields() []zap.Field {
	return []zap.Field{
		zap.Int("grpc_port", c.GrpcPort),
		zap.Int("http_port", c.HttpPort),
		zap.String("broker_server_url", c.BrokerServerURL),
		zap.String("server_id", c.ServerID),
		zap.Duration("heartbeat_interval", c.HeartbeatInterval),
		zap.Duration("dispatch_timeout", c.DispatchTimeout),
		zap.Duration("agent_report_grace", c.AgentReportGrace),
		zap.Duration("re_registration_interval", c.ReRegistrationInterval),
		zap.Int("max_frame_bytes", c.MaxFrameBytes),
		zap.Int("max_streams_per_token", c.MaxStreamsPerToken),
		zap.String("build_version", c.BuildVersion),
		zap.String("pprof_addr", c.PprofAddr),
		zap.Bool("profiling_enabled", c.ProfilingEnabled),
		zap.Bool("tracing_enabled", c.TracingEnabled),
		zap.Duration("stream_max_age", c.StreamMaxAge),
		// Whether the gRPC listener serves TLS decides whether GCLB can reach
		// it at all, so it belongs in the line you check first.
		zap.Bool("grpc_tls_enabled", c.GrpcTLSCertFile != ""),
		zap.String("grpc_tls_cert_file", c.GrpcTLSCertFile),
		zap.String("grpc_tls_key_file", c.GrpcTLSKeyFile),
	}
}

func NewConfigFromEnv() Config {
	cfg := Config{
		GrpcPort:               DefaultGrpcPort,
		HttpPort:               DefaultHttpPort,
		HeartbeatInterval:      DefaultHeartbeatInterval,
		DispatchTimeout:        60 * time.Second,
		AgentReportGrace:       DefaultAgentReportGrace,
		ServerID:               getServerID(),
		ReRegistrationInterval: 5 * time.Minute,
		MaxFrameBytes:          DefaultMaxFrameBytes,
		MaxStreamsPerToken:     DefaultMaxStreamsPerToken,
		BuildVersion:           getBuildVersion(),
	}

	if v := os.Getenv("MAX_FRAME_BYTES"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			panic(fmt.Errorf("invalid MAX_FRAME_BYTES: %w", err))
		}
		cfg.MaxFrameBytes = n
	}

	if v := os.Getenv("MAX_STREAMS_PER_TOKEN"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			panic(fmt.Errorf("invalid MAX_STREAMS_PER_TOKEN: %w", err))
		}
		cfg.MaxStreamsPerToken = n
	}

	if v := os.Getenv("GRPC_PORT"); v != "" {
		p, err := strconv.Atoi(v)
		if err != nil {
			panic(fmt.Errorf("invalid GRPC_PORT: %w", err))
		}
		cfg.GrpcPort = p
	}

	if v := os.Getenv("HTTP_PORT"); v != "" {
		p, err := strconv.Atoi(v)
		if err != nil {
			panic(fmt.Errorf("invalid HTTP_PORT: %w", err))
		}
		cfg.HttpPort = p
	}

	cfg.GrpcTLSCertFile = os.Getenv("GRPC_TLS_CERT_FILE")
	cfg.GrpcTLSKeyFile = os.Getenv("GRPC_TLS_KEY_FILE")
	if (cfg.GrpcTLSCertFile == "") != (cfg.GrpcTLSKeyFile == "") {
		// Half-configured TLS means someone intended encryption and will not
		// get it. Failing here beats silently serving plaintext.
		panic("GRPC_TLS_CERT_FILE and GRPC_TLS_KEY_FILE must be set together")
	}

	cfg.BrokerServerURL = os.Getenv("BROKER_SERVER_URL")
	cfg.PprofAddr = os.Getenv("PPROF_ADDR")
	// Anything that does not parse, "auto" included, leaves it off: the
	// profiler uploads from every pod it runs in, so it starts only when
	// someone asked for it.
	cfg.ProfilingEnabled, _ = strconv.ParseBool(os.Getenv("DD_PROFILING_ENABLED"))
	cfg.TracingEnabled, _ = strconv.ParseBool(os.Getenv("DD_TRACE_ENABLED"))

	if v := os.Getenv("HEARTBEAT_INTERVAL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			panic(fmt.Errorf("invalid HEARTBEAT_INTERVAL: %w", err))
		}
		cfg.HeartbeatInterval = d
	}

	if v := os.Getenv("DISPATCH_TIMEOUT"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			panic(fmt.Errorf("invalid DISPATCH_TIMEOUT: %w", err))
		}
		cfg.DispatchTimeout = d
	}

	if v := os.Getenv("AGENT_REPORT_GRACE"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			panic(fmt.Errorf("invalid AGENT_REPORT_GRACE: %w", err))
		}
		cfg.AgentReportGrace = d
	}

	if v := os.Getenv("STREAM_MAX_AGE"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 {
			panic(fmt.Errorf("invalid STREAM_MAX_AGE %q: want a duration such as 30m, or 0 to disable", v))
		}
		cfg.StreamMaxAge = d
	}

	if v := os.Getenv("RE_REGISTRATION_INTERVAL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			panic(fmt.Errorf("invalid RE_REGISTRATION_INTERVAL: %w", err))
		}
		cfg.ReRegistrationInterval = d
	}

	return cfg
}

// getBuildVersion mirrors the agent's read of the same variable
// (agent/server/http/axon_handler.go): an empty or unset value is "dev", so
// the field is never blank in a log line or a health response.
func getBuildVersion() string {
	if v := os.Getenv("AXON_BUILD_VERSION"); v != "" {
		return v
	}
	return DefaultBuildVersion
}

func getServerID() string {
	if h := os.Getenv("HOSTNAME"); h != "" && h != "localhost" {
		return h
	}
	return uuid.New().String()
}
