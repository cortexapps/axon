package adapters

import (
	"context"
	"net/http"
	"strconv"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"go.uber.org/zap"
)

// APM routes. They are the span's resource and http.route, so they name the
// route template and never the token: the token stays out of the resource,
// and only its hash is tagged.
const (
	routeDispatch         = "/broker/{token}/*"
	routeConnectionStatus = "/connection-status/{token}"
)

// spanComponent is the span's component tag, so these spans can be told
// from any that a library adds later.
const spanComponent = "axon-tunnel"

// startServerSpan starts the APM span for one request on route, continuing
// the caller's trace when its headers carry one. relay-dispatcher is
// instrumented, so a dispatch shows up as the next hop of the dispatcher's
// request instead of as a separate trace.
//
// The span is a no-op unless the tracer was started, so it costs nothing
// when tracing is off.
func startServerSpan(r *http.Request, route string) (*tracer.Span, context.Context) {
	opts := []tracer.StartSpanOption{
		tracer.ResourceName(r.Method + " " + route),
		tracer.SpanType(ext.SpanTypeWeb),
		tracer.Tag(ext.SpanKind, ext.SpanKindServer),
		tracer.Tag(ext.Component, spanComponent),
		tracer.Tag(ext.HTTPMethod, r.Method),
		tracer.Tag(ext.HTTPRoute, route),
	}
	if parent, err := tracer.Extract(tracer.HTTPHeadersCarrier(r.Header)); err == nil && parent != nil {
		opts = append(opts, tracer.ChildOf(parent))
	}
	return tracer.StartSpanFromContext(r.Context(), "http.request", opts...)
}

// serveTraced runs serve inside a server span for route. The span is
// finished in a defer, so a handler that panics still reports its span, as
// an error, before net/http recovers the panic and drops the connection.
func serveTraced(w http.ResponseWriter, r *http.Request, route string, serve http.HandlerFunc) {
	span, ctx := startServerSpan(r, route)
	rec := &statusRecorder{ResponseWriter: w}
	returned := false
	defer func() { finishServerSpan(span, rec, !returned) }()
	serve(rec, r.WithContext(ctx))
	returned = true
}

// finishServerSpan records the response on span and finishes it. A 5xx
// marks the span as an error, as does a handler that panicked. So does a
// failure the server caused or could not hide, which X-Axon-Dispatch-Failure
// names. The routine unknown-token 404 that sends the dispatcher to another
// server is not an error.
func finishServerSpan(span *tracer.Span, rec *statusRecorder, panicked bool) {
	if panicked {
		// The client never sees a status: net/http drops the connection.
		span.SetTag(ext.Error, true)
		span.SetTag(ext.ErrorMsg, "handler panicked")
		span.Finish()
		return
	}
	status := rec.status()
	span.SetTag(ext.HTTPCode, strconv.Itoa(status))
	if cause := rec.Header().Get("X-Axon-Dispatch-Failure"); cause != "" {
		span.SetTag("dispatch.cause", cause)
	}
	if phase := rec.Header().Get("X-Axon-Dispatch-Phase"); phase != "" {
		span.SetTag("dispatch.phase", phase)
	}
	if status >= 500 {
		span.SetTag(ext.Error, true)
		span.SetTag(ext.ErrorMsg, http.StatusText(status))
	}
	span.Finish()
}

// traceLogFields correlates a log line with its APM trace. Datadog's Go log
// pipeline reads dd.trace_id and dd.span_id as decimal 64-bit ids. With
// tracing off the span has no ids, so no fields are added.
func traceLogFields(span *tracer.Span) []zap.Field {
	if span == nil {
		return nil
	}
	sc := span.Context()
	if sc == nil || sc.SpanID() == 0 {
		return nil
	}
	return []zap.Field{
		zap.String("dd.trace_id", strconv.FormatUint(sc.TraceIDLower(), 10)),
		zap.String("dd.span_id", strconv.FormatUint(sc.SpanID(), 10)),
	}
}

// statusRecorder remembers the status written through it, for the span. It
// passes Flush through, because dispatch streams bodies with explicit
// flushes.
type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.code == 0 {
		r.code = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(p []byte) (int, error) {
	if r.code == 0 {
		r.code = http.StatusOK
	}
	return r.ResponseWriter.Write(p)
}

func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func (r *statusRecorder) status() int {
	if r.code == 0 {
		return http.StatusOK
	}
	return r.code
}
