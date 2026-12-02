package adapters

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
	pb "github.com/cortexapps/axon-server/.generated/proto/tunnelpb"
	"github.com/cortexapps/axon-server/broker"
	"github.com/cortexapps/axon-server/config"
	"github.com/cortexapps/axon-server/dispatch"
	"github.com/cortexapps/axon-server/metrics"
	"github.com/cortexapps/axon-server/tunnel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// emptyAdapter is an adapter over a real dispatcher and a registry that holds
// no streams, so every dispatch is the unknown-token 404.
func emptyAdapter() *HttpAdapter {
	registry := tunnel.NewClientRegistry(zap.NewNop())
	m := metrics.New("test")
	cfg := config.Config{DispatchTimeout: time.Second}
	return NewHttpAdapter(cfg, registry, dispatch.NewDispatcher(cfg, registry, m, zap.NewNop()), m, zap.NewNop())
}

// onlySpan returns the one finished span, failing if there is not exactly one.
func onlySpan(t *testing.T, mt mocktracer.Tracer) *mocktracer.Span {
	t.Helper()
	spans := mt.FinishedSpans()
	require.Len(t, spans, 1)
	return spans[0]
}

// requireNoRawToken checks that no tag value carries the raw token. The
// token is a credential: only its hash may be recorded, as in the logs.
func requireNoRawToken(t *testing.T, span *mocktracer.Span, raw string) {
	t.Helper()
	for k, v := range span.Tags() {
		require.NotContains(t, fmt.Sprint(v), raw, "tag %s leaks the raw token", k)
	}
}

// A dispatch the agent answers is one server span, named by its route rather
// than its path, and tagged with the call and the agent that served it.
func TestTracing_DispatchSpan(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	fh := newFailureHarness(t, 0)
	go func() {
		c := fh.next(t, isStart)
		fh.d.HandleFrame("s1", &pb.CallFrame{CallId: c.CallId, Body: &pb.CallFrame_Start{Start: &pb.CallStart{
			PseudoHeaders: map[string]string{":status": "200"},
		}}})
		fh.d.HandleFrame("s1", &pb.CallFrame{CallId: c.CallId, Body: &pb.CallFrame_End{End: &pb.CallEnd{}}})
	}()

	w := fh.serve(context.Background(), "/repos/o/r")
	require.Equal(t, http.StatusOK, w.Code)

	span := onlySpan(t, mt)
	assert.Equal(t, "http.request", span.OperationName())
	assert.Equal(t, "GET /broker/{token}/*", span.Tag("resource.name"))
	assert.Equal(t, "/broker/{token}/*", span.Tag("http.route"))
	assert.Equal(t, "200", span.Tag("http.status_code"))
	assert.Equal(t, "server", span.Tag("span.kind"))
	assert.Equal(t, broker.NewToken(failureToken).Hashed(), span.Tag("tunnel.token_hash"))
	assert.Equal(t, "bitbucket", span.Tag("integration"))
	assert.Equal(t, "bitbucket-relay-1", span.Tag("agent.instance_id"))
	assert.Equal(t, "s1", span.Tag("tunnel.stream_id"))
	assert.NotEmpty(t, span.Tag("tunnel.call_id"))
	assert.Nil(t, span.Tag("error.message"), "not an APM error")
}

// A failure the agent reports marks the span as an error and names the cause,
// so APM's error view says why without a trip to the logs.
func TestTracing_DispatchFailureIsAnError(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	fh := newFailureHarness(t, 0)
	go func() {
		c := fh.next(t, isStart)
		fh.d.HandleFrame("s1", &pb.CallFrame{CallId: c.CallId, Body: &pb.CallFrame_Cancel{Cancel: &pb.CallCancel{
			Code: 503, Reason: "timed out waiting for in-flight capacity",
			Stage: pb.CallCancel_QUEUED_FOR_CAPACITY, Cause: pb.CallCancel_CAPACITY,
		}}})
	}()

	w := fh.serve(context.Background(), "/busy")
	require.Equal(t, http.StatusServiceUnavailable, w.Code)

	span := onlySpan(t, mt)
	assert.Equal(t, "503", span.Tag("http.status_code"))
	assert.Equal(t, "agent_at_capacity", span.Tag("dispatch.cause"))
	assert.NotNil(t, span.Tag("error.message"), "an APM error")
}

// The unknown-token 404 is how the dispatcher is told to try another server.
// It is routine, so it must not count as an APM error.
func TestTracing_NoTunnelIsNotAnError(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	const raw = "66fa3dbe-46fa-4949-9713-89a2ead1e7c2"
	h := emptyAdapter()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/broker/"+raw+"/x", nil))
	require.Equal(t, http.StatusNotFound, w.Code)

	span := onlySpan(t, mt)
	assert.Equal(t, "404", span.Tag("http.status_code"))
	assert.Nil(t, span.Tag("error.message"), "not an APM error")
	requireNoRawToken(t, span, raw)
}

// A dispatch continues the dispatcher's trace when the request carries one.
func TestTracing_ContinuesCallerTrace(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	h := emptyAdapter()
	req := httptest.NewRequest(http.MethodGet, "/broker/tok/x", nil)
	req.Header.Set("x-datadog-trace-id", "1234")
	req.Header.Set("x-datadog-parent-id", "5678")
	h.ServeHTTP(httptest.NewRecorder(), req)

	span := onlySpan(t, mt)
	assert.Equal(t, uint64(1234), span.Context().TraceIDLower())
	assert.Equal(t, uint64(5678), span.ParentID())
}

// The dispatcher's connectivity probe gets a span too: its latency and
// answer are what decide where calls go.
func TestTracing_ConnectionStatusSpan(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	const raw = "66fa3dbe-46fa-4949-9713-89a2ead1e7c2"
	h := emptyAdapter()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/connection-status/"+raw, nil))
	require.Equal(t, http.StatusNotFound, w.Code)

	span := onlySpan(t, mt)
	assert.Equal(t, "GET /connection-status/{token}", span.Tag("resource.name"))
	assert.Equal(t, "404", span.Tag("http.status_code"))
	assert.Nil(t, span.Tag("error.message"), "not an APM error")
	requireNoRawToken(t, span, raw)
}

// Requests the adapter does not serve (health, metrics) are not traced: they
// are probes and scrapes, and would drown the dispatches.
func TestTracing_OtherRoutesAreNotTraced(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	h := emptyAdapter()
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/healthcheck", nil))
	require.Empty(t, mt.FinishedSpans())
}

// A handler that panics still finishes its span, as an error, and the panic
// still reaches net/http, which recovers it and drops the connection.
func TestTracing_PanicFinishesSpan(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	req := httptest.NewRequest(http.MethodPost, "/broker/tok/x", nil)
	require.PanicsWithValue(t, http.ErrAbortHandler, func() {
		serveTraced(httptest.NewRecorder(), req, routeDispatch, func(http.ResponseWriter, *http.Request) {
			panic(http.ErrAbortHandler)
		})
	})

	span := onlySpan(t, mt)
	assert.Equal(t, "handler panicked", span.Tag("error.message"))
	assert.Nil(t, span.Tag("http.status_code"), "the client never saw a status")
}
