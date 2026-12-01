// Package adapters contains the server-side protocol adapters that sit in
// front of the transport-agnostic dispatcher. Each adapter translates its
// caller's protocol (HTTP/1.1 today, gRPC in the future) into a
// dispatch.Request and streams the dispatch.Response back to the caller.
// See docs/design/grpc-tunnel-v2.md §6.
package adapters

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	pb "github.com/cortexapps/axon-server/.generated/proto/tunnelpb"
	"github.com/cortexapps/axon-server/broker"
	"github.com/cortexapps/axon-server/config"
	"github.com/cortexapps/axon-server/dispatch"
	"github.com/cortexapps/axon-server/metrics"
	"github.com/cortexapps/axon-server/tunnel"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// failedDispatchDetailMax caps the raw upstream error text included in the
// JSON error response body.
const failedDispatchDetailMax = 2048

// HttpAdapter translates HTTP/1.1 callers into dispatched calls.
// It mounts at /broker/* to preserve the snyk-broker dispatcher URL shape:
//   - GET /broker/connection-status/{token} → connection-status JSON
//   - /broker/{token}/{path...}             → tunnel dispatch
type HttpAdapter struct {
	registry        *tunnel.ClientRegistry
	dispatcher      *dispatch.Dispatcher
	metrics         *metrics.Metrics
	logger          *zap.Logger
	dispatchTimeout time.Duration
	handler         http.Handler
}

// NewHttpAdapter creates a new HTTP adapter over the dispatcher.
func NewHttpAdapter(
	cfg config.Config,
	registry *tunnel.ClientRegistry,
	dispatcher *dispatch.Dispatcher,
	m *metrics.Metrics,
	logger *zap.Logger,
) *HttpAdapter {
	h := &HttpAdapter{
		registry:        registry,
		dispatcher:      dispatcher,
		metrics:         m,
		logger:          logger.Named("http-adapter"),
		dispatchTimeout: cfg.DispatchTimeout,
	}
	// When the adapter is the whole server (as in tests), no other routes
	// exist, so the requests that Wrap does not serve get a 404.
	h.handler = h.Wrap(http.NotFoundHandler())
	return h
}

// ServeHTTP serves the adapter's routes (see Wrap) and answers 404 to all
// other requests.
func (h *HttpAdapter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.handler.ServeHTTP(w, r)
}

// Wrap returns a handler that serves the adapter's routes and sends all other
// requests to next:
//
//	GET /connection-status/{token}         → connection status
//	GET /broker/connection-status/{token}  → connection status
//	/broker/{token}/{path...}              → tunnel dispatch
//
// Wrap matches the path as it was sent. Do not route these paths through a
// ServeMux: it cleans the path, and answers a path with "//" or "/./" with a
// 301 to a relative Location, which the dispatcher cannot follow.
// snyk-broker forwards the path as it is.
func (h *HttpAdapter) Wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			if token, ok := connectionStatusToken(r.URL.Path); ok {
				span, _ := startServerSpan(r, routeConnectionStatus)
				rec := &statusRecorder{ResponseWriter: w}
				h.getConnectionStatus(rec, token)
				finishServerSpan(span, rec)
				return
			}
		}
		if strings.HasPrefix(r.URL.Path, "/broker/") {
			span, ctx := startServerSpan(r, routeDispatch)
			rec := &statusRecorder{ResponseWriter: w}
			h.handleBrokerDispatch(rec, r.WithContext(ctx))
			finishServerSpan(span, rec)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// connectionStatusPath matches /connection-status/{token} and
// /broker/connection-status/{token}, where {token} is one path segment. Both
// forms are served, as snyk-broker does: the dispatcher's
// ClientConnectivityService.checkBroker asks at the root and reads any
// non-200 as "this client is not connected here".
var connectionStatusPath = regexp.MustCompile(`^(?:/broker)?/connection-status/([^/]+)$`)

// connectionStatusToken returns the token of a connection-status path.
func connectionStatusToken(path string) (string, bool) {
	m := connectionStatusPath.FindStringSubmatch(path)
	if m == nil {
		return "", false
	}
	return m[1], true
}

// brokerOKFalse and brokerOKTrue are snyk-broker's response bodies, byte for
// byte. Their exact bytes matter: the dispatcher identifies "this server does
// not have that token" by comparing the body, so a reformat here (a space
// after the colon, a trailing newline) silently disables its failover.
const (
	brokerOKFalse = `{"ok":false}`
	brokerOKTrue  = `{"ok":true}`
)

// expressWeakETag reproduces the ETag that Express — and therefore
// snyk-broker — puts on a JSON response body, via the `etag` package's
// default weak algorithm:
//
//	W/"<byte length in hex>-<first 27 chars of base64(sha1(body))>"
//
// This is not cosmetic. RequestForwardingService.isBrokerUnknownTokenResponse
// treats a 404 as "wrong server, sweep to the next one" only when the ETag
// matches as well as the body, so without this header the tunnel's
// unknown-token response is indistinguishable from a genuine upstream 404 and
// the dispatcher hands it straight back to the caller instead of retrying
// elsewhere. Deriving it rather than hardcoding the one known string keeps the
// two bodies above and their ETags from drifting apart.
func expressWeakETag(body string) string {
	sum := sha1.Sum([]byte(body))
	hash := base64.StdEncoding.EncodeToString(sum[:])
	if len(hash) > 27 {
		hash = hash[:27]
	}
	return fmt.Sprintf(`W/"%x-%s"`, len(body), hash)
}

// writeBrokerJSON writes one of snyk-broker's canonical JSON responses with
// the headers Express would have attached, so the dispatcher cannot tell the
// two transports apart.
func writeBrokerJSON(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	// Assigned into the map rather than via Set, which would canonicalise the
	// key to "Etag". Header names are case-insensitive and the dispatcher's
	// okhttp lookup honours that, so this is belt and braces — but Express
	// sends "ETag", and anything downstream doing a case-sensitive comparison
	// should see what it would have seen from snyk-broker.
	w.Header()["ETag"] = []string{expressWeakETag(body)}
	w.WriteHeader(status)
	w.Write([]byte(body))
}

// getConnectionStatus reports whether a broker token has a registered tunnel client.
//
// Reference: https://github.com/snyk/broker/blob/master/lib/hybrid-sdk/server/routesHandlers/connectionStatusHandler.ts
//
//	200  {"ok": true}                                       // token has at least one connected client
//	404  {"ok": false}     + x-broker-failure: no-connection
func (h *HttpAdapter) getConnectionStatus(w http.ResponseWriter, tokenOrHash string) {
	// Try raw token first, then as already-hashed (mirrors handleBrokerDispatch).
	token := broker.NewToken(tokenOrHash)
	if h.registry.GetIdentity(token) == nil {
		token = broker.TokenFromHash(tokenOrHash)
	}
	connected := h.registry.GetIdentity(token) != nil

	if connected {
		writeBrokerJSON(w, http.StatusOK, brokerOKTrue)
		return
	}
	w.Header().Set("x-broker-failure", "no-connection")
	writeBrokerJSON(w, http.StatusNotFound, brokerOKFalse)
}

// handleBrokerDispatch handles HTTP requests at /broker/<token>/<path>,
// forwarding them through a tunnel stream to a connected agent and
// streaming the response back.
func (h *HttpAdapter) handleBrokerDispatch(w http.ResponseWriter, r *http.Request) {
	// Extract token and path from URL: /broker/<token>/<path>
	// Use the escaped path so percent-encoded characters such as %2F in
	// mid-path segments (e.g. GitLab project IDs) survive this hop.
	trimmed := strings.TrimPrefix(r.URL.EscapedPath(), "/broker/")
	slashIdx := strings.Index(trimmed, "/")
	if slashIdx == -1 {
		http.Error(w, "invalid path: missing token", http.StatusBadRequest)
		return
	}

	tokenOrHash := trimmed[:slashIdx]
	dispatchPath := trimmed[slashIdx:]
	if r.URL.RawQuery != "" {
		dispatchPath += "?" + r.URL.RawQuery
	}

	// Try as raw token first, then as already-hashed.
	token := broker.NewToken(tokenOrHash)
	identity := h.registry.GetIdentity(token)
	if identity == nil {
		token = broker.TokenFromHash(tokenOrHash)
		identity = h.registry.GetIdentity(token)
	}

	// The fields every failure line for this request carries. The path is
	// logged without its query string, which can carry credentials.
	//
	// When neither form resolves, token is the path segment read as a hash,
	// so its Hashed() is the segment itself, which is usually the raw token.
	// Log the raw reading's hash instead: it matches the dispatcher's key in
	// the normal case and never prints the credential.
	loggedHash := token.Hashed()
	if identity == nil {
		loggedHash = broker.NewToken(tokenOrHash).Hashed()
	}
	reqFields := []zap.Field{
		zap.String("tokenHash", loggedHash),
		zap.String("method", r.Method),
		zap.String("path", trimmed[slashIdx:]),
	}

	// Tag the APM span with what names the call. Like the log lines, it gets
	// the token's hash and never the token.
	span, _ := tracer.SpanFromContext(r.Context())
	reqFields = append(reqFields, traceLogFields(span)...)
	span.SetTag("tunnel.token_hash", loggedHash)
	if identity != nil {
		setIdentityTags(span, *identity)
	}

	// Determine dispatch timeout from request context deadline, falling back
	// to the configured default. Bail early if the deadline has already passed.
	timeout := h.dispatchTimeout
	if deadline, ok := r.Context().Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			h.metrics.DispatchErrors.Inc(1)
			h.logger.Warn("Dispatch failed",
				append(reqFields,
					zap.String("kind", "deadline_passed"),
					zap.Int("status", http.StatusGatewayTimeout),
				)...,
			)
			http.Error(w, "request deadline already passed", http.StatusGatewayTimeout)
			return
		}
		timeout = remaining
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	// Extract request headers.
	headers := make(map[string]string, len(r.Header))
	for k, v := range r.Header {
		headers[strings.ToLower(k)] = strings.Join(v, ", ")
	}

	req := &dispatch.Request{
		PseudoHeaders: map[string]string{
			":method": r.Method,
			":path":   dispatchPath,
		},
		Headers:   headers,
		Body:      r.Body,
		Kind:      pb.CallStart_UNARY,
		TimeoutMs: int32(timeout.Milliseconds()),
	}

	h.logger.Debug("Dispatching request",
		zap.String("method", r.Method),
		zap.String("path", dispatchPath),
		zap.Duration("timeout", timeout),
	)

	start := time.Now()
	resp, err := h.dispatcher.Dispatch(ctx, token, req)
	if err != nil {
		h.writeDispatchError(w, err, token,
			append(reqFields, zap.Duration("elapsed", time.Since(start)))...)
		return
	}
	defer resp.Body.Close()

	// From here the call has an agent; failures name it and the call.
	respFields := append(append(reqFields,
		zap.String("callId", resp.CallID),
		zap.String("streamId", resp.StreamID),
	), agentFields(resp.Agent)...)
	span.SetTag("tunnel.call_id", resp.CallID)
	span.SetTag("tunnel.stream_id", resp.StreamID)
	setIdentityTags(span, resp.Agent)

	// Record tagged metrics if we have identity info.
	tenantID, integration, alias := "", "", ""
	if identity != nil {
		tenantID = identity.TenantID
		integration = identity.Integration
		alias = identity.Alias
	}

	statusCode, err := strconv.Atoi(resp.PseudoHeaders[":status"])
	if err != nil || statusCode < 100 || statusCode > 599 {
		h.logger.Error("Invalid :status from agent",
			append(respFields, zap.String("status", resp.PseudoHeaders[":status"]))...)
		h.metrics.DispatchErrors.Inc(1)
		http.Error(w, "invalid response status from agent", http.StatusBadGateway)
		return
	}

	h.metrics.DispatchCount(tenantID, integration, alias, r.Method, statusCode)

	for k, v := range resp.Headers {
		w.Header().Set(k, v)
	}
	w.WriteHeader(statusCode)

	// Stream the body, flushing as chunks arrive so streaming responses
	// (SSE, chunked downloads) reach the caller without buffering.
	flusher, _ := w.(http.Flusher)
	_, copyErr := io.Copy(&flushWriter{w: w, f: flusher}, resp.Body)

	h.metrics.DispatchDuration(tenantID, integration, alias, float64(time.Since(start).Milliseconds()))

	if copyErr != nil {
		// Response already committed; nothing to send but log it. A failed
		// write is the caller going away; anything else is the tunnel side.
		side := "tunnel"
		if errors.Is(copyErr, errCallerWrite) {
			side = "caller"
		}
		h.logger.Warn("Response body aborted mid-stream",
			append(respFields,
				zap.Int("status", statusCode),
				zap.String("side", side),
				zap.Duration("elapsed", time.Since(start)),
				zap.Error(copyErr),
			)...,
		)
		h.metrics.DispatchErrors.Inc(1)
		// The status went out as success, so the span says what happened.
		span.SetTag("dispatch.aborted", side)
		span.SetTag(ext.Error, copyErr)
		return
	}

	// Drain trailers/late errors. Trailer propagation to HTTP/1.1 callers
	// requires TE:trailers negotiation, which Cortex-cloud callers don't
	// use against SaaS APIs; log-and-drop matches httputil.ReverseProxy.
	select {
	case <-resp.TrailersC:
	case err := <-resp.ErrC:
		if err != nil {
			h.logger.Warn("Late failure after response completed",
				append(respFields, zap.Int("status", statusCode), zap.Error(err))...)
		}
	default:
	}
}

// setIdentityTags tags span with the agent's identity, leaving out what the
// agent did not send. Called again with the agent that served the call, it
// overwrites the registry's view with that agent's.
func setIdentityTags(span *tracer.Span, id tunnel.ClientIdentity) {
	for _, opt := range []struct{ key, value string }{
		{"tenant_id", id.TenantID},
		{"integration", id.Integration},
		{"alias", id.Alias},
		{"agent.instance_id", id.InstanceID},
		{"agent.version", id.ClientVersion},
	} {
		if opt.value != "" {
			span.SetTag(opt.key, opt.value)
		}
	}
}

// agentFields names the agent serving a call, omitting what it did not send.
func agentFields(id tunnel.ClientIdentity) []zap.Field {
	var fields []zap.Field
	for _, opt := range []struct{ key, value string }{
		{"instanceId", id.InstanceID},
		{"alias", id.Alias},
		{"integration", id.Integration},
		{"clientVersion", id.ClientVersion},
	} {
		if opt.value != "" {
			fields = append(fields, zap.String(opt.key, opt.value))
		}
	}
	return fields
}

// writeDispatchError maps Dispatch errors to HTTP responses and logs the
// failure once, with its kind, its cause and everything that names the call:
// fields carries the request's own (token hash, method, path, elapsed).
//
// The response goes out first, carrying the cause as far as it is known then
// (x-axon-dispatch-failure). When the call had reached the agent and the
// server gave up on it, the log line waits for the agent's own account --
// bounded by the dispatcher's grace period, off the request path -- so it can
// say whether the upstream was slow or the agent never answered.
func (h *HttpAdapter) writeDispatchError(w http.ResponseWriter, err error, token broker.Token, fields ...zap.Field) {
	h.metrics.DispatchErrors.Inc(1)

	if len(fields) == 0 {
		fields = []zap.Field{zap.String("tokenHash", token.Hashed())}
	}
	var dispErr *dispatch.DispatchError
	if errors.As(err, &dispErr) {
		fields = append(fields, zap.String("kind", string(dispErr.Kind)))
		if dispErr.Phase != "" {
			fields = append(fields, zap.String("phase", string(dispErr.Phase)))
		}
		if dispErr.CallID != "" {
			fields = append(fields,
				zap.String("callId", dispErr.CallID),
				zap.String("streamId", dispErr.StreamID),
				zap.Duration("callElapsed", dispErr.Elapsed),
			)
		}
		fields = append(fields, agentFields(dispErr.Agent)...)
		if dispErr.AcquireWait > 0 {
			fields = append(fields, zap.Duration("acquireWait", dispErr.AcquireWait))
		}
		if !errors.Is(err, dispatch.ErrNoTunnel) {
			fields = append(fields, streamStateFields(dispErr.Streams)...)
		}
	}

	var cancelErr *dispatch.CancelError
	errors.As(err, &cancelErr)
	cause := failureCause(err, dispErr, cancelErr, dispatch.AgentNotAsked)

	var status int
	switch {
	case cancelErr != nil:
		status = int(cancelErr.Code)
		if status < 100 || status > 599 {
			status = http.StatusBadGateway
		}
		fields = append(fields, zap.Int32("agentCode", cancelErr.Code))
		setFailureHeaders(w, cause, dispErr)
		writeFailedDispatch(w, status, cancelErr.Reason)

	case errors.Is(err, dispatch.ErrNoTunnel):
		// This server holds no stream for the token, which is exactly the
		// case snyk-broker answers with its unknown-token 404 — and the only
		// response the dispatcher will retry against another instance. A 502
		// here reads as "the upstream failed", so the dispatcher returned it
		// to the caller and the request died on whichever instance it landed
		// on, even with a healthy instance one entry further down the list.
		//
		// Routine rather than exceptional: it is how a caller gets moved off
		// an instance that has lost its streams, so it is logged at Info
		// rather than Warn. No failure headers: the dispatcher matches this
		// response byte for byte.
		status = http.StatusNotFound
		writeBrokerJSON(w, http.StatusNotFound, brokerOKFalse)

	case errors.Is(err, context.DeadlineExceeded):
		status = http.StatusGatewayTimeout
		setFailureHeaders(w, cause, dispErr)
		http.Error(w, "gateway timeout", http.StatusGatewayTimeout)

	case errors.Is(err, context.Canceled):
		// Caller went away; nothing useful to write.
		status = 499
		setFailureHeaders(w, cause, dispErr)
		http.Error(w, "client closed request", 499)

	default:
		status = http.StatusBadGateway
		setFailureHeaders(w, cause, dispErr)
		http.Error(w, "tunnel dispatch failed", http.StatusBadGateway)
	}

	logFailure := func(report *dispatch.CancelError, outcome dispatch.AgentOutcome) {
		cause := failureCause(err, dispErr, report, outcome)
		logFields := append(fields, zap.String("cause", string(cause)), zap.Int("status", status))
		if dispErr != nil && dispErr.CallID != "" {
			logFields = append(logFields, agentReportFields(report, outcome)...)
		}
		logFields = append(logFields, zap.Error(err))
		h.logger.Log(failureLevel(err, cause), "Dispatch failed", logFields...)
		h.recordFailure(token, dispErr, cause)
	}

	if dispErr != nil && dispErr.CallID != "" && cancelErr == nil {
		// The server gave up on a call the agent had; ask the agent why,
		// without holding the caller's connection for the answer.
		go func() { logFailure(dispErr.AwaitAgentReport()) }()
		return
	}
	// Nothing to wait for: either no call reached the agent, or the agent's
	// account is the error itself.
	if cancelErr != nil {
		logFailure(cancelErr, dispatch.AgentReported)
		return
	}
	logFailure(nil, dispatch.AgentNotAsked)
}

// failureCause classifies err; see dispatch.FailureCause.
func failureCause(err error, d *dispatch.DispatchError, report *dispatch.CancelError, outcome dispatch.AgentOutcome) dispatch.FailureCause {
	if d == nil {
		if errors.Is(err, dispatch.ErrNoTunnel) {
			return dispatch.CauseNoTunnel
		}
		return dispatch.CauseUnknown
	}
	return d.Cause(report, outcome)
}

// failureLevel is Warn unless the failure is routine. A caller walking away
// is routine only when nothing on our side made it wait.
func failureLevel(err error, cause dispatch.FailureCause) zapcore.Level {
	switch {
	case errors.Is(err, dispatch.ErrNoTunnel):
		return zapcore.InfoLevel
	case errors.Is(err, context.Canceled) && !cause.MadeCallerWait():
		return zapcore.InfoLevel
	}
	return zapcore.WarnLevel
}

// setFailureHeaders tells the caller why its dispatch failed, as far as the
// server knows when it responds.
func setFailureHeaders(w http.ResponseWriter, cause dispatch.FailureCause, d *dispatch.DispatchError) {
	w.Header().Set("X-Axon-Dispatch-Failure", string(cause))
	if d != nil && d.Phase != "" {
		w.Header().Set("X-Axon-Dispatch-Phase", string(d.Phase))
	}
}

// recordFailure counts the failure by cause, tagged with the agent's
// identity where one is known.
func (h *HttpAdapter) recordFailure(token broker.Token, d *dispatch.DispatchError, cause dispatch.FailureCause) {
	id := tunnel.ClientIdentity{}
	if d != nil && d.Agent != (tunnel.ClientIdentity{}) {
		id = d.Agent
	} else if h.registry != nil {
		if found := h.registry.GetIdentity(token); found != nil {
			id = *found
		}
	}
	h.metrics.DispatchFailure(id.TenantID, id.Integration, id.Alias, string(cause))
}

// streamStateFields renders the token's streams at the failure: how many,
// how many busy, how many dispatches waiting, per agent instance, and the
// oldest calls holding them.
func streamStateFields(s dispatch.StreamState) []zap.Field {
	fields := []zap.Field{
		zap.Int("tokenStreams", s.Streams),
		zap.Int("tokenBusy", s.Busy),
		zap.Int("tokenWaiters", s.Waiters),
	}
	if len(s.Instances) > 0 {
		instances := make([]string, 0, len(s.Instances))
		for _, inst := range s.Instances {
			instances = append(instances, fmt.Sprintf("%s busy=%d/%d", inst.InstanceID, inst.Busy, inst.Streams))
		}
		fields = append(fields, zap.Strings("tokenInstances", instances))
	}
	if len(s.Holders) > 0 {
		holders := make([]string, 0, len(s.Holders))
		for _, c := range s.Holders {
			line := fmt.Sprintf("%s %s %s on %s callId=%s", c.Method, c.Path,
				c.Age.Round(time.Millisecond), c.InstanceID, c.CallID)
			if c.Cancelled {
				line += " (cancelled, awaiting agent)"
			}
			holders = append(holders, line)
		}
		fields = append(fields,
			zap.Duration("oldestHolderAge", s.Holders[0].Age),
			zap.Strings("holders", holders),
		)
	}
	return fields
}

// agentReportFields renders the agent's account of a failed call.
func agentReportFields(r *dispatch.CancelError, outcome dispatch.AgentOutcome) []zap.Field {
	fields := []zap.Field{zap.String("agentOutcome", string(outcome))}
	if r == nil {
		return fields
	}
	if r.Stage != pb.CallCancel_STAGE_UNSPECIFIED {
		fields = append(fields,
			zap.String("agentStage", r.Stage.String()),
			zap.Duration("agentStageElapsed", r.StageElapsed),
		)
	}
	if r.Cause != pb.CallCancel_CAUSE_UNSPECIFIED {
		fields = append(fields, zap.String("agentCause", r.Cause.String()))
	}
	if r.TotalElapsed > 0 {
		fields = append(fields, zap.Duration("agentElapsed", r.TotalElapsed))
	}
	if r.UpstreamHost != "" {
		fields = append(fields, zap.String("upstreamHost", r.UpstreamHost))
	}
	if r.Reason != "" {
		fields = append(fields, zap.String("agentReason", r.Reason))
	}
	return fields
}

// writeFailedDispatch writes a JSON error response for a dispatch the agent
// could not complete, carrying the raw agent error (truncated).
func writeFailedDispatch(w http.ResponseWriter, status int, detail string) {
	if len(detail) > failedDispatchDetailMax {
		detail = detail[:failedDispatchDetailMax]
	}
	payload, _ := json.Marshal(struct {
		Error  string `json:"error"`
		Detail string `json:"detail"`
	}{
		Error:  "dispatch failed",
		Detail: detail,
	})

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(payload)
}

// flushWriter flushes after every write so streamed responses are not
// buffered by net/http.
type flushWriter struct {
	w io.Writer
	f http.Flusher
}

func (fw *flushWriter) Write(p []byte) (int, error) {
	n, err := fw.w.Write(p)
	if err == nil && fw.f != nil {
		fw.f.Flush()
	}
	if err != nil {
		return n, fmt.Errorf("%w: %w", errCallerWrite, err)
	}
	return n, nil
}

// errCallerWrite marks a copy failure as the caller's side of the response.
var errCallerWrite = errors.New("write to caller failed")
