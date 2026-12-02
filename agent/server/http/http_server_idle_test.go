package http

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// sendAndRead writes one keep-alive GET on conn and reads the whole response.
func sendAndRead(t *testing.T, conn net.Conn, r *bufio.Reader) (*http.Response, error) {
	t.Helper()
	_, err := fmt.Fprintf(conn, "GET /block HTTP/1.1\r\nHost: localhost\r\n\r\n")
	require.NoError(t, err)
	resp, err := http.ReadResponse(r, nil)
	if err != nil {
		return nil, err
	}
	_, err = io.Copy(io.Discard, resp.Body)
	require.NoError(t, err)
	resp.Body.Close()
	return resp, nil
}

// The server set ReadTimeout without IdleTimeout, and net/http falls back to
// ReadTimeout as the keep-alive idle limit. One second is shorter than the gap
// between consecutive requests from a client that keeps its connections open,
// so such a client regularly wrote the next request into a socket the server
// had just closed and got ECONNRESET.
// A connection that sat idle for longer than ReadTimeout must still accept
// the next request.
func TestServer_KeepsKeepAliveConnectionIdlePastReadTimeout(t *testing.T) {
	srv, port := newBlockingTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	defer srv.Close()

	conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	require.NoError(t, err)
	defer conn.Close()
	r := bufio.NewReader(conn)

	first, err := sendAndRead(t, conn, r)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, first.StatusCode)

	time.Sleep(1500 * time.Millisecond)

	second, err := sendAndRead(t, conn, r)
	require.NoError(t, err, "server dropped the idle keep-alive connection")
	require.Equal(t, http.StatusOK, second.StatusCode)
}

// newReadTimeoutTestServer starts a server with the given options whose
// handler reads the whole request body and answers 500 if it could not.
func newReadTimeoutTestServer(t *testing.T, opts ...ServerOption) (*httpServer, int) {
	t.Helper()
	srv := NewHttpServer(HttpServerParams{
		Logger: zap.NewNop(),
		Handlers: []RegisterableHandler{&blockingHandler{serve: func(w http.ResponseWriter, r *http.Request) {
			if _, err := io.ReadAll(r.Body); err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusOK)
		}}},
		Registry: prometheus.NewRegistry(),
	}, opts...).(*httpServer)
	port, err := srv.Start()
	require.NoError(t, err)
	return srv, port
}

// A client can open a connection and write its request only later, for
// example when its event loop stalls under load. The default one-second
// ReadTimeout, which starts when the connection is accepted, closes the
// connection before the request arrives.
// WithReadTimeout lets a server with such a client wait longer.
func TestServer_ServesLateRequestWithConfiguredReadTimeout(t *testing.T) {
	srv, port := newReadTimeoutTestServer(t, WithReadTimeout(30*time.Second))
	defer srv.Close()

	conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	require.NoError(t, err)
	defer conn.Close()

	time.Sleep(1500 * time.Millisecond)

	resp, err := sendAndRead(t, conn, bufio.NewReader(conn))
	require.NoError(t, err, "server closed the connection before the request arrived")
	require.Equal(t, http.StatusOK, resp.StatusCode)
}

// The same bound covers a request body that arrives late, such as a PUT the
// client starts writing before a stall and finishes after it.
func TestServer_ReadsLateBodyWithConfiguredReadTimeout(t *testing.T) {
	srv, port := newReadTimeoutTestServer(t, WithReadTimeout(30*time.Second))
	defer srv.Close()

	conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	require.NoError(t, err)
	defer conn.Close()

	_, err = fmt.Fprintf(conn, "PUT /block HTTP/1.1\r\nHost: localhost\r\nContent-Length: 5\r\n\r\n")
	require.NoError(t, err)
	time.Sleep(1500 * time.Millisecond)
	_, err = io.WriteString(conn, "hello")
	require.NoError(t, err)

	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
}

// A server without WithReadTimeout keeps the one-second bound.
func TestServer_DropsLateRequestByDefault(t *testing.T) {
	srv, port := newReadTimeoutTestServer(t)
	defer srv.Close()

	conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	require.NoError(t, err)
	defer conn.Close()

	time.Sleep(1500 * time.Millisecond)

	_, _ = fmt.Fprintf(conn, "GET /block HTTP/1.1\r\nHost: localhost\r\n\r\n")
	_, err = http.ReadResponse(bufio.NewReader(conn), nil)
	require.Error(t, err, "server served a request that arrived after its read timeout")
}
