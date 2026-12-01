package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These pin the environment variables the tunnel actually reads. They exist
// because a refactor once silently dropped the GRPC_INSECURE parsing: the
// struct field survived, so everything still compiled and every unit test
// still passed, and the only symptom was every agent failing its TLS
// handshake against a plaintext server under load test.

func TestEnvConfig_TunnelDefaults(t *testing.T) {
	cfg := NewAgentEnvConfig()

	assert.Equal(t, 4, cfg.TunnelConns,
		"connections are the only tunnel dial; default is a blast-radius choice")
	assert.Equal(t, 128, cfg.UpstreamMaxConnsPerHost)
	assert.Equal(t, 2048, cfg.MaxInflightRequests)
	assert.False(t, cfg.GrpcInsecure, "TLS stays on unless explicitly disabled")
}

func TestEnvConfig_TunnelConns(t *testing.T) {
	t.Setenv("AXON_GRPC_TUNNEL_CONNS", "9")

	assert.Equal(t, 9, NewAgentEnvConfig().TunnelConns)
}

func TestEnvConfig_TunnelConnsRejectsNonsense(t *testing.T) {
	t.Setenv("AXON_GRPC_TUNNEL_CONNS", "0")
	assert.Panics(t, func() { NewAgentEnvConfig() }, "zero connections cannot serve anything")

	t.Setenv("AXON_GRPC_TUNNEL_CONNS", "banana")
	assert.Panics(t, func() { NewAgentEnvConfig() })
}

func TestEnvConfig_UpstreamMaxConnsPerHost(t *testing.T) {
	t.Setenv("AXON_UPSTREAM_MAX_CONNS_PER_HOST", "32")
	assert.Equal(t, 32, NewAgentEnvConfig().UpstreamMaxConnsPerHost)

	t.Setenv("AXON_UPSTREAM_MAX_CONNS_PER_HOST", "0")
	assert.Panics(t, func() { NewAgentEnvConfig() })
}

// The regression that motivated this file.
func TestEnvConfig_GrpcInsecure(t *testing.T) {
	t.Setenv("GRPC_INSECURE", "true")
	assert.True(t, NewAgentEnvConfig().GrpcInsecure, "GRPC_INSECURE must disable TLS")
}

func TestEnvConfig_GrpcInsecureCanonicalName(t *testing.T) {
	t.Setenv("AXON_GRPC_TUNNEL_INSECURE", "true")
	assert.True(t, NewAgentEnvConfig().GrpcInsecure)
}

func TestEnvConfig_GrpcInsecureOnlyOnExactTrue(t *testing.T) {
	// Anything other than "true" leaves TLS on. Failing closed matters more
	// than convenience for a flag that disables transport security.
	for _, v := range []string{"", "false", "1", "yes", "TRUE"} {
		t.Run(v, func(t *testing.T) {
			t.Setenv("GRPC_INSECURE", v)
			assert.False(t, NewAgentEnvConfig().GrpcInsecure)
		})
	}
}

func TestEnvConfig_GrpcTunnelServer(t *testing.T) {
	t.Setenv("GRPC_TUNNEL_SERVER", "tunnel.example.com:443")
	assert.Equal(t, "tunnel.example.com:443", NewAgentEnvConfig().GrpcTunnelServer)
}

func TestEnvConfig_RelayModeSelectsTheTunnel(t *testing.T) {
	t.Setenv("AXON_RELAY_TRANSPORT", "grpc-tunnel")
	require.True(t, NewAgentEnvConfig().IsGRPCTunnel())

	t.Setenv("AXON_RELAY_TRANSPORT", "snyk-broker")
	require.False(t, NewAgentEnvConfig().IsGRPCTunnel())
}

// An unset mode stays empty, so that the agent can tell it from a customer
// choice and let Cortex select the mode.
func TestEnvConfig_RelayModeUnsetIsNotPinned(t *testing.T) {
	t.Setenv("AXON_RELAY_TRANSPORT", "")
	t.Setenv("RELAY_MODE", "")
	cfg := NewAgentEnvConfig()
	assert.Equal(t, "", cfg.RelayMode)
	assert.False(t, cfg.RelayModePinned())

	t.Setenv("AXON_RELAY_TRANSPORT", "snyk-broker")
	assert.True(t, NewAgentEnvConfig().RelayModePinned())
}

func TestEnvConfig_RelayModeLegacyAlias(t *testing.T) {
	t.Setenv("RELAY_MODE", "grpc-tunnel")
	assert.True(t, NewAgentEnvConfig().IsGRPCTunnel())
}

// The go-only image stamps ForcedRelayMode at build time; see its doc comment.
func forceRelayMode(t *testing.T, mode string) {
	prev := ForcedRelayMode
	ForcedRelayMode = mode
	t.Cleanup(func() { ForcedRelayMode = prev })
}

func TestEnvConfig_ForcedRelayModeIsTheDefault(t *testing.T) {
	forceRelayMode(t, "grpc-tunnel")
	assert.True(t, NewAgentEnvConfig().IsGRPCTunnel(), "no env set must still run the forced mode")

	t.Setenv("AXON_RELAY_TRANSPORT", "grpc-tunnel")
	assert.True(t, NewAgentEnvConfig().IsGRPCTunnel())
}

func TestEnvConfig_ForcedRelayModeRejectsOtherModes(t *testing.T) {
	forceRelayMode(t, "grpc-tunnel")

	t.Setenv("AXON_RELAY_TRANSPORT", "snyk-broker")
	assert.PanicsWithValue(t,
		`this build only supports AXON_RELAY_TRANSPORT=grpc-tunnel, got "snyk-broker"`,
		func() { NewAgentEnvConfig() })

	t.Setenv("AXON_RELAY_TRANSPORT", "")
	t.Setenv("RELAY_MODE", "snyk-broker")
	assert.Panics(t, func() { NewAgentEnvConfig() }, "the legacy alias must not bypass the pin")
}

func TestEnvConfig_MaxRequestTimeout(t *testing.T) {
	t.Setenv("AXON_GRPC_TUNNEL_MAX_REQUEST_TIMEOUT", "90s")
	assert.Equal(t, "1m30s", NewAgentEnvConfig().MaxRequestTimeout.String())
}

func TestEnvConfig_ReadTimeouts(t *testing.T) {
	cfg := NewAgentEnvConfig()
	assert.Equal(t, DefaultReadTimeout, cfg.RelayReflectorReadTimeout)
	assert.Equal(t, DefaultReadTimeout, cfg.WebhookReadTimeout)
	assert.Equal(t, DefaultReadTimeout, cfg.CortexApiProxyReadTimeout)

	t.Setenv("RELAY_REFLECTOR_READ_TIMEOUT", "45s")
	t.Setenv("WEBHOOK_READ_TIMEOUT", "2m")
	t.Setenv("CORTEX_API_PROXY_READ_TIMEOUT", "90s")
	cfg = NewAgentEnvConfig()
	assert.Equal(t, "45s", cfg.RelayReflectorReadTimeout.String())
	assert.Equal(t, "2m0s", cfg.WebhookReadTimeout.String())
	assert.Equal(t, "1m30s", cfg.CortexApiProxyReadTimeout.String())
}

func TestEnvConfig_ReadTimeoutRejectsBadValues(t *testing.T) {
	for _, v := range []string{"0s", "-5s", "thirty"} {
		t.Run(v, func(t *testing.T) {
			t.Setenv("WEBHOOK_READ_TIMEOUT", v)
			assert.Panics(t, func() { NewAgentEnvConfig() })
		})
	}
}
