package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPprofMuxServesProfiles(t *testing.T) {
	srv := httptest.NewServer(newPprofMux())
	defer srv.Close()

	// The index, a named profile served through it, and the mutex profile
	// that newPprofServer turns on.
	for _, path := range []string{
		"/debug/pprof/",
		"/debug/pprof/goroutine?debug=1",
		"/debug/pprof/heap",
		"/debug/pprof/mutex",
		"/debug/pprof/cmdline",
	} {
		resp, err := http.Get(srv.URL + path)
		require.NoError(t, err, path)
		resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode, path)
	}
}

func TestPprofMuxServesNothingElse(t *testing.T) {
	// Its own mux, so health, metrics and dispatch are not reachable on the
	// profiling port, and nothing registered on http.DefaultServeMux leaks in.
	srv := httptest.NewServer(newPprofMux())
	defer srv.Close()

	for _, path := range []string{"/", "/healthcheck", "/metrics"} {
		resp, err := http.Get(srv.URL + path)
		require.NoError(t, err, path)
		resp.Body.Close()
		require.Equal(t, http.StatusNotFound, resp.StatusCode, path)
	}
}
