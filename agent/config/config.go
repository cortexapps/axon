package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/pflag"
)

const DefaultGrpcPort = 50051
const DefaultHttpPort = 80
const WebhookServerPort = 8081

type RelayReflectorMode int

// RelayReflectorMode controls how the reflector proxy routes traffic.
// The reflector intercepts HTTP requests to handle CA certs and add custom headers.
const (
	RelayReflectorDisabled         RelayReflectorMode = iota // No reflector - all traffic goes direct
	RelayReflectorRegistrationOnly                           // Only broker server URL goes through reflector
	RelayReflectorAllTraffic                                 // Both broker URL and accept file origins go through reflector
	RelayReflectorTrafficOnly                                // Only accept file origins go through reflector (DEFAULT)
)

func (m RelayReflectorMode) String() string {
	switch m {
	case RelayReflectorDisabled:
		return "Disabled"
	case RelayReflectorRegistrationOnly:
		return "RegistrationOnly"
	case RelayReflectorAllTraffic:
		return "AllTraffic"
	case RelayReflectorTrafficOnly:
		return "TrafficOnly"
	default:
		return "Unknown"
	}
}

// ReflectsRegistration returns true if this mode routes the broker server URL through the reflector.
// Modes: registration, all
func (m RelayReflectorMode) ReflectsRegistration() bool {
	return m == RelayReflectorRegistrationOnly || m == RelayReflectorAllTraffic
}

// ReflectsTraffic returns true if this mode routes accept file origins through the reflector.
// Modes: traffic, all
func (m RelayReflectorMode) ReflectsTraffic() bool {
	return m == RelayReflectorTrafficOnly || m == RelayReflectorAllTraffic
}

// IsEnabled returns true if this mode enables the reflector at all.
// Modes: registration, traffic, all
func (m RelayReflectorMode) IsEnabled() bool {
	return m != RelayReflectorDisabled
}

type RelayMode string

const (
	RelayModeSnykBroker RelayMode = "snyk-broker"
	RelayModeGrpcTunnel RelayMode = "grpc-tunnel"
)

type AgentConfig struct {
	GrpcPort              int
	CortexApiBaseUrl      string
	CortexApiToken        string
	DryRun                bool
	DequeueWaitTime       time.Duration
	InstanceId            string
	Integration           string
	IntegrationAlias      string
	HttpServerPort        int
	WebhookServerPort     int
	SnykBrokerPort        int
	EnableApiProxy        bool
	EnablePprof           bool
	FailWaitTime          time.Duration
	AutoRegisterFrequency time.Duration
	VerboseOutput         bool
	PluginDirs            []string

	HandlerHistoryPath         string
	HandlerHistoryMaxAge       time.Duration
	HandlerHistoryMaxSizeBytes int64

	HttpDisableTLS            bool
	HttpCaCertFilePath        string
	HttpRelayReflectorMode    RelayReflectorMode
	ReflectorWebSocketUpgrade bool
	RelayIdleTimeout          time.Duration

	// Read timeouts bound how long a server takes to read a request. The
	// reflector and webhook bounds count from when the connection is accepted.
	// The Cortex API proxy bound covers only the request body after the
	// headers, and counts from when its handler starts. The headers keep the
	// main server's 1s bound. Zero means DefaultReadTimeout.
	RelayReflectorReadTimeout time.Duration
	WebhookReadTimeout        time.Duration
	CortexApiProxyReadTimeout time.Duration

	// RelayMode selects the tunnel implementation: "snyk-broker" or
	// "grpc-tunnel". NewAgentEnvConfig sets it only from AXON_RELAY_TRANSPORT
	// (or RELAY_MODE) or ForcedRelayMode, and leaves it empty otherwise, so
	// that a customer choice is distinguishable from the default. The relay
	// commands then fill it in from the Cortex registration or the default
	// before they build the stack; see cmd/relay_mode.go.
	RelayMode string
	// TunnelConns is how many gRPC connections the agent opens outbound, and
	// the only tunnel dial there is. Each is load-balanced round-robin
	// across every server instance, so this is a blast-radius decision:
	// losing one costs 1/TunnelConns of capacity for as long as it takes to
	// redial, and never all of it.
	//
	// Everything else about the tunnel sizes itself. Streams are opened on
	// demand as calls arrive and given back as they finish, so concurrency
	// is whatever the agent can actually serve rather than a number anyone
	// has to pick.
	TunnelConns int
	// UpstreamMaxConnsPerHost bounds concurrent connections the gRPC tunnel
	// opens to any single upstream host, and sets its idle-connection pool to
	// match so concurrent calls reuse connections instead of handshaking.
	//
	// Tunnel only. The shared transport used for Cortex API calls,
	// registration and the reflector is deliberately uncapped, because a cap
	// queues rather than fails and would hide a connection leak; see
	// cmd/http_client.go. The tunnel clones that transport and applies this
	// cap to its own copy (grpctunnel.NewTunnelClient), since its upstream is
	// the customer's own service, whose capacity we can neither discover nor
	// safely exceed.
	UpstreamMaxConnsPerHost int
	// MaxInflightRequests caps concurrent in-flight requests dispatched into the
	// agent across all streams. Requests over the cap queue until capacity
	// frees or their deadline expires (then fail with a 503-coded cancel).
	MaxInflightRequests int
	// MaxRequestTimeout is the absolute ceiling on any single request, even when
	// the server provides TimeoutMs=0. Prevents goroutine accumulation during
	// slow-loris downstream incidents.
	MaxRequestTimeout time.Duration
	// RegistrationRefreshInterval controls how often the agent re-registers with
	// the Cortex API to pick up rotated tokens. 0 disables periodic refresh.
	RegistrationRefreshInterval time.Duration
	// GrpcInsecure disables TLS on the gRPC tunnel connection (separate from HttpDisableTLS).
	GrpcInsecure bool
	// GrpcTunnelServer is the address of the gRPC tunnel server (host:port).
	GrpcTunnelServer string
}

func (ac AgentConfig) HttpBaseUrl() string {
	return fmt.Sprintf("http://localhost:%d", ac.HttpServerPort)
}

// ForcedRelayMode, when non-empty, is the only relay mode this binary will
// run. It is stamped at build time by the go-only (-grpc) image:
//
//	go build -ldflags "-X github.com/cortexapps/axon/config.ForcedRelayMode=grpc-tunnel"
//
// That image ships no Node or snyk-broker, so snyk-broker mode would fail at
// the first spawn. Pinning it in the binary rather than only as an image ENV
// means an AXON_RELAY_TRANSPORT override in a customer's deployment cannot
// select it.
var ForcedRelayMode string

// applyForcedRelayMode returns the mode the configuration pins, or "" when
// nothing pins one. An explicit request for a different mode than the forced
// one panics rather than being silently ignored, so a deployment still
// configured for snyk-broker fails loudly at startup.
func applyForcedRelayMode(requested string) string {
	if ForcedRelayMode == "" {
		return requested
	}
	if requested != "" && requested != ForcedRelayMode {
		panic(fmt.Sprintf("this build only supports AXON_RELAY_TRANSPORT=%s, got %q", ForcedRelayMode, requested))
	}
	return ForcedRelayMode
}

// IsGRPCTunnel returns true if the relay mode is grpc-tunnel.
func (ac AgentConfig) IsGRPCTunnel() bool {
	return ac.RelayMode == "grpc-tunnel"
}

// RelayModePinned returns true if the customer or the build selected a relay
// mode. Cortex cannot change a pinned mode.
func (ac AgentConfig) RelayModePinned() bool {
	return ac.RelayMode != ""
}

func (ac AgentConfig) Print() {
	fmt.Println("Agent Configuration:")
	if ac.GrpcPort != DefaultGrpcPort {
		fmt.Println("\tGrpcPort: ", ac.GrpcPort)
	}
	fmt.Println("\tCortex API Base URL: ", ac.CortexApiBaseUrl)
	if ac.CortexApiToken != "" {
		fmt.Printf("\tCortex API Token: %s...%s\n", ac.CortexApiToken[0:5], ac.CortexApiToken[len(ac.CortexApiToken)-5:])
	}
	if ac.DryRun {
		fmt.Println("\tDry Run: Enabled")
	}
	if ac.EnableApiProxy {
		fmt.Println("\tAPI Port: ", ac.HttpServerPort)
	} else {
		fmt.Println("\tAPI Proxy: Disabled")
	}
	if ac.EnablePprof {
		fmt.Println("\tpprof: Enabled at /pprof")
	}

	fmt.Printf("\tFast fail time: %v\n", ac.FailWaitTime)
}

var instancePath = filepath.Join(os.TempDir(), "instance-id")

func getInstanceId() string {

	if id := os.Getenv("CORTEX_INSTANCE_ID"); id != "" {
		return id
	}

	if id := os.Getenv("HOSTNAME"); id != "" && id != "localhost" {
		return id
	}

	if _, err := os.Stat(instancePath); os.IsNotExist(err) {
		id := uuid.New().String()
		err := os.WriteFile(instancePath, []byte(id), 0644)
		if err != nil {
			panic(fmt.Errorf("error writing instance id: %v", err))
		}
	}

	id, err := os.ReadFile(instancePath)

	if err != nil {
		panic(fmt.Errorf("error reading instance id: %v", err))
	}
	return string(id)
}

// envFirst returns the first non-empty value among the given environment
// variable names.
func envFirst(names ...string) string {
	for _, n := range names {
		if v := os.Getenv(n); v != "" {
			return v
		}
	}
	return ""
}

// DefaultReadTimeout is the read timeout of the relay reflector, the webhook
// server, and the Cortex API proxy when no setting overrides it.
const DefaultReadTimeout = 30 * time.Second

// positiveDurationEnv reads a duration from the named variable. Zero is
// rejected because it would silently mean the 30s default.
func positiveDurationEnv(name string, def time.Duration) time.Duration {
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		panic(fmt.Sprintf("%s: %v", name, err))
	}
	if d <= 0 {
		panic(fmt.Sprintf("%s must be greater than zero, got %q", name, v))
	}
	return d
}

func NewAgentEnvConfig() AgentConfig {

	baseUrl := os.Getenv("CORTEX_API_BASE_URL")
	if baseUrl == "" {
		baseUrl = "https://api.getcortexapp.com"
	}

	port := DefaultGrpcPort
	if portStr := os.Getenv("PORT"); portStr != "" {
		p, err := strconv.Atoi(portStr)
		if err != nil {
			panic(err)
		}
		port = p
	}

	httpPort := DefaultHttpPort
	if httpPortStr := os.Getenv("HTTP_PORT"); httpPortStr != "" {
		p, err := strconv.Atoi(httpPortStr)
		if err != nil {
			panic(err)
		}
		httpPort = p
	}

	snykBrokerPort := 0
	if snykBrokerPortStr := os.Getenv("SNYK_BROKER_PORT"); snykBrokerPortStr != "" {
		p, err := strconv.Atoi(snykBrokerPortStr)
		if err != nil {
			panic(err)
		}
		snykBrokerPort = p
	}

	dryRun := false
	if dryRunEnv := os.Getenv("DRYRUN"); dryRunEnv != "" {
		dryRun = dryRunEnv == "true" || dryRunEnv == "1"
	}

	enablePprof := false
	if pprofEnv := os.Getenv("ENABLE_PPROF"); pprofEnv != "" {
		enablePprof = pprofEnv == "true" || pprofEnv == "1"
	}

	dequeueWaitTime := 1 * time.Second
	if dequeueWaitTimeEnv := os.Getenv("DEQUEUE_WAIT_TIME"); dequeueWaitTimeEnv != "" {
		dwt, err := time.ParseDuration(dequeueWaitTimeEnv)
		if err != nil {
			panic(err)
		}
		dequeueWaitTime = dwt
	}

	historyPath := "/tmp/axon-agent/history"
	if historyPathEnv := os.Getenv("HANDLER_HISTORY_PATH"); historyPathEnv != "" {
		historyPath = historyPathEnv
	}

	handlerHistoryMaxAge := time.Hour * 24 * 7
	if handlerHistoryMaxAgeEnv := os.Getenv("HANDLER_HISTORY_MAX_AGE"); handlerHistoryMaxAgeEnv != "" {
		hma, err := time.ParseDuration(handlerHistoryMaxAgeEnv)
		if err != nil {
			panic(err)
		}
		handlerHistoryMaxAge = hma
	}
	handlerHistoryMaxSizeBytes := int64(1024 * 1024 * 1024) // 1GB
	if handlerHistoryMaxSizeBytesEnv := os.Getenv("HANDLER_HISTORY_MAX_SIZE_BYTES"); handlerHistoryMaxSizeBytesEnv != "" {
		hma, err := strconv.ParseInt(handlerHistoryMaxSizeBytesEnv, 10, 64)
		if err != nil {
			panic(err)
		}
		handlerHistoryMaxSizeBytes = hma
	}

	identifier := os.Getenv("INTEGRATION_ALIAS")
	if identifier == "" {
		identifier = "custom-agent"
	}

	token := os.Getenv("CORTEX_API_TOKEN")

	if dryRun {
		token = "dry-run"
	}

	reregisterFrequency := time.Minute * 5
	if reregisterFrequencyEnv := os.Getenv("AUTO_REGISTER_FREQUENCY"); reregisterFrequencyEnv != "" {
		var err error
		reregisterFrequency, err = time.ParseDuration(reregisterFrequencyEnv)
		if err != nil {
			panic(err)
		}
	}

	cfg := AgentConfig{
		GrpcPort:                   port,
		CortexApiBaseUrl:           baseUrl,
		CortexApiToken:             token,
		DryRun:                     dryRun,
		DequeueWaitTime:            dequeueWaitTime,
		InstanceId:                 getInstanceId(),
		IntegrationAlias:           identifier,
		HttpServerPort:             httpPort,
		WebhookServerPort:          WebhookServerPort,
		SnykBrokerPort:             snykBrokerPort,
		EnableApiProxy:             true,
		EnablePprof:                enablePprof,
		FailWaitTime:               time.Second * 2,
		PluginDirs:                 []string{"./plugins"},
		AutoRegisterFrequency:      reregisterFrequency,
		HandlerHistoryPath:         historyPath,
		HandlerHistoryMaxAge:       handlerHistoryMaxAge,
		HandlerHistoryMaxSizeBytes: handlerHistoryMaxSizeBytes,
	}

	if builtinPluginDir := os.Getenv("BUILTIN_PLUGIN_DIR"); builtinPluginDir != "" {
		cfg.PluginDirs = append(cfg.PluginDirs, filepath.Clean(builtinPluginDir))
	}

	if pluginDirsEnv := os.Getenv("PLUGIN_DIRS"); pluginDirsEnv != "" {

		pluginDirs := filepath.SplitList(pluginDirsEnv)

		for _, dir := range pluginDirs {
			cfg.PluginDirs = append(cfg.PluginDirs, filepath.Clean(dir))
		}
	}

	if DisableTLS := os.Getenv("DISABLE_TLS"); DisableTLS == "true" {
		cfg.HttpDisableTLS = true
	}

	if caCertFilePath := os.Getenv("CA_CERT_PATH"); caCertFilePath != "" {
		cfg.HttpCaCertFilePath = caCertFilePath
		cfg.HttpCaCertFilePath = filepath.Clean(cfg.HttpCaCertFilePath)
	}

	cfg.HttpRelayReflectorMode = RelayReflectorAllTraffic // Default to "all"
	if relayReflector := os.Getenv("ENABLE_RELAY_REFLECTOR"); relayReflector != "" {
		switch relayReflector {
		case "false", "disabled":
			cfg.HttpRelayReflectorMode = RelayReflectorDisabled
		case "registration":
			cfg.HttpRelayReflectorMode = RelayReflectorRegistrationOnly
		case "true", "all":
			cfg.HttpRelayReflectorMode = RelayReflectorAllTraffic
		case "traffic":
			cfg.HttpRelayReflectorMode = RelayReflectorTrafficOnly
		}
	}

	// Default to true - WebSocket upgrade support in reflector
	cfg.ReflectorWebSocketUpgrade = true
	if wsUpgrade := os.Getenv("REFLECTOR_WEBSOCKET_UPGRADE"); wsUpgrade == "false" {
		cfg.ReflectorWebSocketUpgrade = false
	}

	cfg.RelayIdleTimeout = 10 * time.Minute
	if relayIdleTimeout := os.Getenv("RELAY_IDLE_TIMEOUT"); relayIdleTimeout != "" {
		rit, err := time.ParseDuration(relayIdleTimeout)
		if err != nil {
			panic(err)
		}
		cfg.RelayIdleTimeout = rit
	}

	cfg.RelayReflectorReadTimeout = positiveDurationEnv("RELAY_REFLECTOR_READ_TIMEOUT", DefaultReadTimeout)
	cfg.WebhookReadTimeout = positiveDurationEnv("WEBHOOK_READ_TIMEOUT", DefaultReadTimeout)
	cfg.CortexApiProxyReadTimeout = positiveDurationEnv("CORTEX_API_PROXY_READ_TIMEOUT", DefaultReadTimeout)

	// AXON_RELAY_TRANSPORT is the documented name (design doc §10);
	// RELAY_MODE is accepted as an alias. No default here: an unset mode
	// must stay distinguishable from a customer choice. See RelayMode.
	cfg.RelayMode = applyForcedRelayMode(envFirst("AXON_RELAY_TRANSPORT", "RELAY_MODE"))

	cfg.TunnelConns = 4
	if v := os.Getenv("AXON_GRPC_TUNNEL_CONNS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			panic(err)
		}
		if n < 1 {
			panic("AXON_GRPC_TUNNEL_CONNS must be >= 1")
		}
		cfg.TunnelConns = n
	}

	cfg.UpstreamMaxConnsPerHost = 128
	if v := os.Getenv("AXON_UPSTREAM_MAX_CONNS_PER_HOST"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			panic(err)
		}
		if n < 1 {
			panic("AXON_UPSTREAM_MAX_CONNS_PER_HOST must be >= 1")
		}
		cfg.UpstreamMaxConnsPerHost = n
	}

	if grpcInsecure := envFirst("AXON_GRPC_TUNNEL_INSECURE", "GRPC_INSECURE"); grpcInsecure == "true" {
		cfg.GrpcInsecure = true
	}

	cfg.GrpcTunnelServer = os.Getenv("GRPC_TUNNEL_SERVER")

	cfg.MaxInflightRequests = 2048
	if maxInflight := os.Getenv("MAX_INFLIGHT_REQUESTS"); maxInflight != "" {
		v, err := strconv.Atoi(maxInflight)
		if err != nil {
			panic(err)
		}
		cfg.MaxInflightRequests = v
	}

	cfg.MaxRequestTimeout = 5 * time.Minute
	if maxReqTimeout := envFirst("AXON_GRPC_TUNNEL_MAX_REQUEST_TIMEOUT", "MAX_REQUEST_TIMEOUT"); maxReqTimeout != "" {
		v, err := time.ParseDuration(maxReqTimeout)
		if err != nil {
			panic(err)
		}
		cfg.MaxRequestTimeout = v
	}

	cfg.RegistrationRefreshInterval = 12 * time.Hour
	if refresh := os.Getenv("REGISTRATION_REFRESH_INTERVAL"); refresh != "" {
		v, err := time.ParseDuration(refresh)
		if err != nil {
			panic(err)
		}
		cfg.RegistrationRefreshInterval = v
	}

	return cfg
}

func (ac AgentConfig) ApplyFlags(flags *pflag.FlagSet) AgentConfig {
	if enabled, _ := flags.GetBool("verbose"); enabled {
		ac.VerboseOutput = true
	}
	return ac
}

// BuildVersion is the release this agent binary runs, from
// AXON_BUILD_VERSION, which the image build stamps (for example
// "v0.3.14-60e6d62..."). An unstamped binary reports "dev".
func BuildVersion() string {
	if v := os.Getenv("AXON_BUILD_VERSION"); v != "" {
		return v
	}
	return "dev"
}
