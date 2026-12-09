package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/cortexapps/axon-server/broker"
	"github.com/cortexapps/axon-server/config"
	"github.com/cortexapps/axon-server/dispatch"
	"github.com/cortexapps/axon-server/metrics"
	"github.com/cortexapps/axon-server/tunnel"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

func TestNewLoggerConfig(t *testing.T) {
	t.Run("production logs structured JSON at info", func(t *testing.T) {
		cfg, err := newLoggerConfig("production", "")
		require.NoError(t, err)
		require.Equal(t, "json", cfg.Encoding)
		require.Equal(t, zapcore.InfoLevel, cfg.Level.Level())
		require.Equal(t, "time", cfg.EncoderConfig.TimeKey)
		require.Equal(t, "name", cfg.EncoderConfig.NameKey)
	})

	// The prod incident this guards: ENV unset in the deployment meant console
	// output at debug level from a production pod.
	t.Run("unset ENV is dev, not production", func(t *testing.T) {
		cfg, err := newLoggerConfig("", "")
		require.NoError(t, err)
		require.Equal(t, "console", cfg.Encoding)
		require.Equal(t, zapcore.DebugLevel, cfg.Level.Level())
	})

	t.Run("any other ENV value is dev", func(t *testing.T) {
		cfg, err := newLoggerConfig("development", "")
		require.NoError(t, err)
		require.Equal(t, "console", cfg.Encoding)
	})

	t.Run("LOG_LEVEL overrides the default level but not the encoding", func(t *testing.T) {
		cfg, err := newLoggerConfig("production", "debug")
		require.NoError(t, err)
		require.Equal(t, "json", cfg.Encoding)
		require.Equal(t, zapcore.DebugLevel, cfg.Level.Level())

		cfg, err = newLoggerConfig("", "warn")
		require.NoError(t, err)
		require.Equal(t, "console", cfg.Encoding)
		require.Equal(t, zapcore.WarnLevel, cfg.Level.Level())
	})

	t.Run("invalid LOG_LEVEL is an error, not a silent default", func(t *testing.T) {
		_, err := newLoggerConfig("production", "chatty")
		require.ErrorContains(t, err, "invalid LOG_LEVEL")
	})
}

func TestNewLoggerBuilds(t *testing.T) {
	t.Setenv("ENV", "production")
	logger, err := newLogger()
	require.NoError(t, err)
	require.NotNil(t, logger)
}

func TestHealthHandlerReportsBuildVersion(t *testing.T) {
	// /healthcheck is what the dispatcher probes and what an operator curls,
	// so it is where the running build has to be visible. Asserting on the
	// parsed body rather than the format string keeps this honest about the
	// JSON actually being valid -- the handler hand-rolls it with Fprintf.
	t.Setenv("AXON_BUILD_VERSION", "v0.2.12-abc1234")
	cfg := config.NewConfigFromEnv()
	logger := zap.NewNop()

	registry := tunnel.NewClientRegistry(logger)
	m := metrics.New(cfg.ServerID)
	defer m.Closer()
	dispatcher := dispatch.NewDispatcher(cfg, registry, m, logger)
	brokerClient := broker.NewClient("", cfg.ServerID, logger)

	rec := httptest.NewRecorder()
	newHealthHandler(cfg, registry, dispatcher, brokerClient)(
		rec, httptest.NewRequest(http.MethodGet, "/healthcheck", nil))

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))

	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body), "health body is not valid JSON: %s", rec.Body.String())
	require.Equal(t, "ok", body["status"])
	require.Equal(t, "v0.2.12-abc1234", body["build_version"])
	require.Equal(t, cfg.ServerID, body["server_id"])
}

func TestHealthHandlerReportsDevWhenUnstamped(t *testing.T) {
	// A locally built server must say so rather than emitting an empty field.
	t.Setenv("AXON_BUILD_VERSION", "")
	cfg := config.NewConfigFromEnv()
	logger := zap.NewNop()

	registry := tunnel.NewClientRegistry(logger)
	m := metrics.New(cfg.ServerID)
	defer m.Closer()
	dispatcher := dispatch.NewDispatcher(cfg, registry, m, logger)

	rec := httptest.NewRecorder()
	newHealthHandler(cfg, registry, dispatcher, broker.NewClient("", cfg.ServerID, logger))(
		rec, httptest.NewRequest(http.MethodGet, "/healthcheck", nil))

	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Equal(t, "dev", body["build_version"])
}

// A slow BROKER_SERVER call during periodic re-registration once kept the
// registry lock held, and the next agent to open a stream queued behind it as
// a writer. The health check then waited behind that writer, and the kubelet
// restarted the server for a failed liveness probe.
func TestHealthHandlerAnswersDuringSlowReRegistration(t *testing.T) {
	cfg := config.NewConfigFromEnv()
	logger := zap.NewNop()

	registry := tunnel.NewClientRegistry(logger)
	m := metrics.New(cfg.ServerID)
	defer m.Closer()
	dispatcher := dispatch.NewDispatcher(cfg, registry, m, logger)
	brokerClient := broker.NewClient("", cfg.ServerID, logger)
	health := newHealthHandler(cfg, registry, dispatcher, brokerClient)

	stream := func(id string) *tunnel.StreamHandle {
		return &tunnel.StreamHandle{StreamID: id}
	}
	_, err := registry.Register(broker.NewToken("token-1"), tunnel.ClientIdentity{InstanceID: "agent-1"}, stream("s1"))
	require.NoError(t, err)

	// The re-registration pass is stuck inside its BROKER_SERVER call.
	inCallback := make(chan struct{})
	release := make(chan struct{})
	passDone := make(chan struct{})
	go func() {
		defer close(passDone)
		registry.ForEach(func(broker.Token, tunnel.ClientIdentity) {
			close(inCallback)
			<-release
		})
	}()
	<-inCallback

	// A second agent opens a stream while the pass is stuck.
	registerDone := make(chan struct{})
	go func() {
		defer close(registerDone)
		_, _ = registry.Register(broker.NewToken("token-2"), tunnel.ClientIdentity{InstanceID: "agent-2"}, stream("s2"))
	}()
	// Give that Register time to reach the registry lock.
	time.Sleep(100 * time.Millisecond)

	rec := httptest.NewRecorder()
	answered := make(chan struct{})
	go func() {
		defer close(answered)
		health(rec, httptest.NewRequest(http.MethodGet, "/healthcheck", nil))
	}()

	select {
	case <-answered:
	case <-time.After(time.Second):
		close(release)
		<-passDone
		<-registerDone
		<-answered
		t.Fatal("/healthcheck did not answer within the kubelet's 1s probe timeout")
	}
	close(release)
	<-passDone
	<-registerDone

	require.Equal(t, http.StatusOK, rec.Code)
	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Equal(t, "ok", body["status"])
}
