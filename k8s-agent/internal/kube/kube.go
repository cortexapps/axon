// Package kube builds the Kubernetes client configuration.
package kube

import (
	"errors"
	"net/http"
	"net/url"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// Config returns the in-cluster configuration when running in a pod, and the
// usual kubeconfig ($KUBECONFIG or ~/.kube/config) otherwise, for running the
// agent locally.
func Config() (*rest.Config, error) {
	cfg, err := rest.InClusterConfig()
	if err == nil {
		return withoutProxy(cfg), nil
	}
	if !errors.Is(err, rest.ErrNotInCluster) {
		return nil, err
	}
	return clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		clientcmd.NewDefaultClientConfigLoadingRules(), &clientcmd.ConfigOverrides{},
	).ClientConfig()
}

// withoutProxy stops in-cluster API calls from using HTTPS_PROXY. The variable
// is set for the Axon agent's outbound traffic to Cortex and this process
// inherits it, but the API server is inside the cluster and trusts only the
// cluster CA, so going through a TLS-intercepting proxy fails every call. The
// Kotlin agent needed -Dhttp.nonProxyHosts for the same reason.
func withoutProxy(cfg *rest.Config) *rest.Config {
	cfg.Proxy = func(*http.Request) (*url.URL, error) { return nil, nil }
	return cfg
}
