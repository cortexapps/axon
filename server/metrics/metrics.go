package metrics

import (
	"net/http"
	"sync"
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

// msBuckets are the bucket bounds for the millisecond histograms: 1ms to
// about 65s, doubling.
//
// Value buckets, because these histograms are fed with RecordValue in
// milliseconds. tally.DefaultBuckets is nil, which falls back to the scope's
// default DurationBuckets and so makes a duration histogram, and those never
// report samples recorded with RecordValue: with it, dispatch.duration_ms and
// dispatch.acquire_wait_ms were exported with every bucket, sum and count at
// 0 however many calls they saw.
var msBuckets = tally.MustMakeExponentialValueBuckets(1, 2, 17)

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

	// scopes caches tagged sub-scopes by their tag values. tally.Scope.Tagged
	// builds a sorted key from the tag map and looks it up under the parent
	// scope's lock on every call, so calling it per dispatch put one
	// pod-wide lock and a map build on the hot path. A cache hit here is a
	// lock-free read. tally never evicts sub-scopes either, so this holds no
	// more than tally already does.
	scopes sync.Map // scopeKey -> tally.Scope
}

// scopeKind says which tag set a cached scope carries, so two instruments
// with the same values but different tag names never share a scope.
type scopeKind uint8

const (
	agentScope   scopeKind = iota // tenant, integration, alias
	countScope                    // + method, status_code
	failureScope                  // + cause
)

type scopeKey struct {
	kind                       scopeKind
	tenant, integration, alias string
	method, statusText, cause  string
}

// tagged returns the scope for k, creating it on first use.
func (m *Metrics) tagged(k scopeKey) tally.Scope {
	if v, ok := m.scopes.Load(k); ok {
		return v.(tally.Scope)
	}
	tags := map[string]string{
		LabelTenantID:    k.tenant,
		LabelIntegration: k.integration,
		LabelAlias:       k.alias,
	}
	switch k.kind {
	case countScope:
		tags[LabelMethod] = k.method
		tags[LabelStatusCode] = k.statusText
	case failureScope:
		tags[LabelCause] = k.cause
	}
	// Tagged returns the same scope for the same tags, so losing a race to
	// store is harmless.
	v, _ := m.scopes.LoadOrStore(k, m.Scope.Tagged(tags))
	return v.(tally.Scope)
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
	}

	return m
}

// DispatchCount returns a tagged counter for dispatch operations.
func (m *Metrics) DispatchCount(tenantID, integration, alias, method string, statusCode int) {
	m.tagged(scopeKey{
		kind: countScope, tenant: tenantID, integration: integration, alias: alias,
		method: method, statusText: http.StatusText(statusCode),
	}).Counter("dispatch.count").Inc(1)
}

// DispatchDuration records dispatch latency.
func (m *Metrics) DispatchDuration(tenantID, integration, alias string, d float64) {
	m.tagged(scopeKey{kind: agentScope, tenant: tenantID, integration: integration, alias: alias}).Histogram("dispatch.duration_ms", msBuckets).RecordValue(d)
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
	m.tagged(scopeKey{
		kind: failureScope, tenant: tenantID, integration: integration, alias: alias, cause: cause,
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
	m.tagged(scopeKey{kind: agentScope, tenant: tenantID, integration: integration, alias: alias}).Histogram("dispatch.acquire_wait_ms", msBuckets).RecordValue(d)
}

// DispatchAllBusy counts dispatches that found every stream on the token
// busy and had to wait for one.
func (m *Metrics) DispatchAllBusy(tenantID, integration, alias string) {
	m.tagged(scopeKey{kind: agentScope, tenant: tenantID, integration: integration, alias: alias}).Counter("dispatch.all_busy").Inc(1)
}

// StreamDuration records how long a tunnel stream was alive.
func (m *Metrics) StreamDuration(tenantID, integration, alias string) tally.Stopwatch {
	return m.tagged(scopeKey{kind: agentScope, tenant: tenantID, integration: integration, alias: alias}).Timer("stream.duration_seconds").Start()
}

// Handler returns an HTTP handler for the /metrics endpoint.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.Registry, promhttp.HandlerOpts{})
}

// Publish sets g to read(), a counter kept outside any lock, so that the
// gauge settles on the counter's final value. Two goroutines that each
// change the counter and then write the gauge can land their writes in
// either order, leaving the gauge on a stale value until the next change --
// on an idle pod, indefinitely. Re-reading after each write closes that: the
// last writer has seen the counter match what it wrote, and any later change
// publishes again.
func Publish(g tally.Gauge, read func() int64) {
	n := read()
	g.Update(float64(n))
	for m := read(); m != n; m = read() {
		n = m
		g.Update(float64(n))
	}
}
