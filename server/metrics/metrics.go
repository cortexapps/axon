package metrics

import (
	"net/http"
	"time"

	prom "github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/uber-go/tally/v4"
	tallyprom "github.com/uber-go/tally/v4/prometheus"
)

// Labels used for tagging all metrics.
const (
	LabelServerID    = "server_id"
	LabelTenantID    = "tenant_id"
	LabelIntegration = "integration"
	LabelAlias       = "alias"
	LabelMethod      = "method"
	LabelStatusCode  = "status_code"
	LabelCause       = "cause"
)

// reportInterval is how often tally copies the instruments' values into the
// Prometheus collectors that /metrics serves.
//
// It must not be 0. Tally only reports on this ticker, and 0 starts no
// ticker: the series were registered, so /metrics listed every name, but
// each one read 0 forever and so did Datadog. A second is far finer than
// any scrape interval.
const reportInterval = time.Second

// Metrics holds all server-side metric instruments.
type Metrics struct {
	Scope    tally.Scope
	Closer   func()
	Registry *prom.Registry

	ConnectionsActive tally.Gauge
	ConnectionsTotal  tally.Counter
	HeartbeatSent     tally.Counter
	HeartbeatReceived tally.Counter
	HeartbeatMissed   tally.Counter
	DispatchInflight  tally.Gauge
	DispatchErrors    tally.Counter
	DispatchBytesSent tally.Counter
	DispatchBytesRecv tally.Counter
	AuthFailures      tally.Counter
	// StreamsEnded counts idle streams ended for reaching STREAM_MAX_AGE.
	StreamsEnded tally.Counter
}

// New creates a new Metrics instance backed by a Prometheus reporter.
func New(serverID string) *Metrics {
	registry := prom.NewRegistry()

	reporter := tallyprom.NewReporter(tallyprom.Options{
		Registerer: registry,
		Gatherer:   registry,
	})

	scope, closer := tally.NewRootScope(tally.ScopeOptions{
		Tags:           map[string]string{LabelServerID: serverID},
		CachedReporter: reporter,
		Prefix:         "tunnel",
		Separator:      tallyprom.DefaultSeparator,
	}, reportInterval)

	m := &Metrics{
		Scope:    scope,
		Closer:   func() { closer.Close() },
		Registry: registry,

		ConnectionsActive: scope.Gauge("connections.active"),
		ConnectionsTotal:  scope.Counter("connections.total"),
		HeartbeatSent:     scope.Counter("heartbeat.sent"),
		HeartbeatReceived: scope.Counter("heartbeat.received"),
		HeartbeatMissed:   scope.Counter("heartbeat.missed"),
		DispatchInflight:  scope.Gauge("dispatch.inflight"),
		DispatchErrors:    scope.Counter("dispatch.errors"),
		DispatchBytesSent: scope.Counter("dispatch.bytes_sent"),
		DispatchBytesRecv: scope.Counter("dispatch.bytes_received"),
		AuthFailures:      scope.Counter("auth.failures"),
		StreamsEnded:      scope.Counter("streams.ended"),
	}

	return m
}

// DispatchCount returns a tagged counter for dispatch operations.
func (m *Metrics) DispatchCount(tenantID, integration, alias, method string, statusCode int) {
	m.Scope.Tagged(map[string]string{
		LabelTenantID:    tenantID,
		LabelIntegration: integration,
		LabelAlias:       alias,
		LabelMethod:      method,
		LabelStatusCode:  http.StatusText(statusCode),
	}).Counter("dispatch.count").Inc(1)
}

// DispatchDuration records dispatch latency.
func (m *Metrics) DispatchDuration(tenantID, integration, alias string, d float64) {
	m.Scope.Tagged(map[string]string{
		LabelTenantID:    tenantID,
		LabelIntegration: integration,
		LabelAlias:       alias,
	}).Histogram("dispatch.duration_ms", tally.DefaultBuckets).RecordValue(d)
}

// DispatchFailure counts a failed dispatch by cause: what went wrong in
// terms of what to fix (streams_exhausted, upstream_slow,
// agent_unresponsive, ...), tagged with the agent's identity.
//
// Its own name, not dispatch.errors: the untagged DispatchErrors counter
// owns that one, and Prometheus refuses a second registration of a name with
// different labels -- by panicking, which is why the tagged variant that
// used to sit here could never be called.
func (m *Metrics) DispatchFailure(tenantID, integration, alias, cause string) {
	m.Scope.Tagged(map[string]string{
		LabelTenantID:    tenantID,
		LabelIntegration: integration,
		LabelAlias:       alias,
		LabelCause:       cause,
	}).Counter("dispatch.failures").Inc(1)
}

// DispatchAcquireWait records how long a call waited for an idle stream on
// the agent.
//
// This is the backpressure signal. Every stream busy means the agent is at
// the concurrency it can actually serve, and the wait recorded here is the
// delay that then propagates to the caller as latency. Near-zero means
// headroom; a rising value is the agent falling behind, and it is the one
// number that distinguishes "the tunnel is saturated" from "the upstream got
// slow" — dispatch.duration_ms alone cannot.
func (m *Metrics) DispatchAcquireWait(tenantID, integration, alias string, d float64) {
	m.Scope.Tagged(map[string]string{
		LabelTenantID:    tenantID,
		LabelIntegration: integration,
		LabelAlias:       alias,
	}).Histogram("dispatch.acquire_wait_ms", tally.DefaultBuckets).RecordValue(d)
}

// DispatchAllBusy counts dispatches that found every stream on the token
// busy and had to wait for one.
func (m *Metrics) DispatchAllBusy(tenantID, integration, alias string) {
	m.Scope.Tagged(map[string]string{
		LabelTenantID:    tenantID,
		LabelIntegration: integration,
		LabelAlias:       alias,
	}).Counter("dispatch.all_busy").Inc(1)
}

// StreamDuration records how long a tunnel stream was alive.
func (m *Metrics) StreamDuration(tenantID, integration, alias string) tally.Stopwatch {
	return m.Scope.Tagged(map[string]string{
		LabelTenantID:    tenantID,
		LabelIntegration: integration,
		LabelAlias:       alias,
	}).Timer("stream.duration_seconds").Start()
}

// Handler returns an HTTP handler for the /metrics endpoint.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.Registry, promhttp.HandlerOpts{})
}
