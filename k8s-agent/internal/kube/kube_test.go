package kube

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"
)

// The transport client-go builds must not pick up HTTPS_PROXY for in-cluster
// API calls, even though the variable is set in the container.
func TestInClusterAPICallsBypassTheProxy(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://proxy.corp:3128")
	t.Setenv("HTTP_PROXY", "http://proxy.corp:3128")

	cfg := withoutProxy(&rest.Config{Host: "https://10.0.0.1:443"})
	rt, err := rest.TransportFor(cfg)
	require.NoError(t, err)

	transport := unwrap(t, rt)
	require.NotNil(t, transport.Proxy)
	req, err := http.NewRequest(http.MethodGet, "https://10.0.0.1:443/apis/apps/v1/deployments", nil)
	require.NoError(t, err)
	proxyURL, err := transport.Proxy(req)
	require.NoError(t, err)
	assert.Nil(t, proxyURL)
}

// Without withoutProxy, client-go would use the proxy. This guards the test
// above against passing for the wrong reason.
func TestClientGoUsesTheProxyByDefault(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://proxy.corp:3128")

	rt, err := rest.TransportFor(&rest.Config{Host: "https://10.0.0.1:443"})
	require.NoError(t, err)

	req, err := http.NewRequest(http.MethodGet, "https://10.0.0.1:443/apis", nil)
	require.NoError(t, err)
	proxyURL, err := unwrap(t, rt).Proxy(req)
	require.NoError(t, err)
	require.NotNil(t, proxyURL)
	assert.Equal(t, "proxy.corp:3128", proxyURL.Host)
}

// unwrap finds the *http.Transport under client-go's round-tripper wrappers.
func unwrap(t *testing.T, rt http.RoundTripper) *http.Transport {
	t.Helper()
	for i := 0; i < 10; i++ {
		switch r := rt.(type) {
		case *http.Transport:
			return r
		case interface{ WrappedRoundTripper() http.RoundTripper }:
			rt = r.WrappedRoundTripper()
		default:
			t.Fatalf("unexpected round tripper %T", rt)
		}
	}
	t.Fatal("no *http.Transport found")
	return nil
}
