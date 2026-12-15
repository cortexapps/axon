package push

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func gunzip(t *testing.T, b []byte) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(b))
	require.NoError(t, err)
	out, err := io.ReadAll(zr)
	require.NoError(t, err)
	return out
}

func TestEncodeMatchesTheKotlinPayloadShape(t *testing.T) {
	gz, rawLen, err := Encode(Request{
		Responses:    []Entry{{Type: "DEPLOYMENT", Data: map[string]any{"metadata": map[string]any{"name": "web"}}}},
		AgentVersion: "2.0.0",
		Cluster:      "prod-1",
	})
	require.NoError(t, err)
	raw := gunzip(t, gz)
	assert.Equal(t, len(raw), rawLen)
	assert.JSONEq(t,
		`{"responses":[{"type":"DEPLOYMENT","data":{"metadata":{"name":"web"}}}],"agentVersion":"2.0.0","cluster":"prod-1"}`,
		string(raw))
}

// An empty cluster sends "responses":[] and "cluster":"", never null.
func TestEncodeEmptySnapshot(t *testing.T) {
	gz, _, err := Encode(Request{AgentVersion: "2.0.0"})
	require.NoError(t, err)
	assert.Equal(t, `{"responses":[],"agentVersion":"2.0.0","cluster":""}`, string(gunzip(t, gz)))
}

func TestEncodeIsDeterministic(t *testing.T) {
	r := Request{Responses: []Entry{{Type: "DEPLOYMENT", Data: map[string]any{"b": 1, "a": map[string]any{"z": 1, "y": 2}}}}}
	first, _, err := Encode(r)
	require.NoError(t, err)
	for i := 0; i < 20; i++ {
		again, _, err := Encode(r)
		require.NoError(t, err)
		assert.Equal(t, gunzip(t, first), gunzip(t, again))
	}
}

func TestPostSendsGzippedJSONToTheAgent(t *testing.T) {
	var gotPath, gotType, gotEncoding string
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotType, gotEncoding = r.URL.Path, r.Header.Get("Content-Type"), r.Header.Get("Content-Encoding")
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	gz, _, err := Encode(Request{AgentVersion: "2.0.0"})
	require.NoError(t, err)
	require.NoError(t, NewClientForURL(srv.URL+"/cortex-api"+Path).Post(context.Background(), gz))

	assert.Equal(t, "/cortex-api/api/v1/k8s/cache", gotPath)
	assert.Equal(t, "application/json", gotType)
	assert.Equal(t, "gzip", gotEncoding)
	assert.Equal(t, gz, gotBody, "the body is sent still gzipped")
}

func TestPostReturnsCortexErrors(t *testing.T) {
	for _, code := range []int{http.StatusBadRequest, http.StatusForbidden, http.StatusRequestEntityTooLarge, http.StatusServiceUnavailable} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(code)
			_, _ = w.Write([]byte("nope"))
		}))
		err := NewClientForURL(srv.URL).Post(context.Background(), []byte("x"))
		srv.Close()

		var perr *Error
		require.True(t, errors.As(err, &perr), "HTTP %d", code)
		assert.Equal(t, code, perr.StatusCode)
		assert.Equal(t, "nope", perr.Body)
	}
}

func TestNewClientTargetsTheLocalAgent(t *testing.T) {
	assert.Equal(t, "http://localhost:80/cortex-api/api/v1/k8s/cache", NewClient(80).url)
}
