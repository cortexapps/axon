package config

import (
	"testing"

	"github.com/cortexapps/axon/k8s-agent/internal/trim"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func env(vars map[string]string) func(string) string {
	return func(k string) string { return vars[k] }
}

func TestDefaultsMatchTheKotlinAgent(t *testing.T) {
	c, err := Load(env(nil))
	require.NoError(t, err)
	assert.Equal(t, Config{
		Cluster:       "",
		Namespace:     "",
		Trim:          trim.Options{ManagedFields: true, LastAppliedConfiguration: true, EnvValueMaxLength: 256},
		AgentHTTPPort: 80,
	}, c)
}

func TestEveryVariableIsRead(t *testing.T) {
	c, err := Load(env(map[string]string{
		EnvCluster:               "prod-1",
		EnvNamespace:             "payments",
		EnvTrimManagedFields:     "false",
		EnvTrimLastApplied:       "FALSE",
		EnvTrimEnvValueMaxLength: "-1",
		EnvAgentHTTPPort:         "8080",
	}))
	require.NoError(t, err)
	assert.Equal(t, Config{
		Cluster:       "prod-1",
		Namespace:     "payments",
		Trim:          trim.Options{ManagedFields: false, LastAppliedConfiguration: false, EnvValueMaxLength: -1},
		AgentHTTPPort: 8080,
	}, c)
}

// The cluster value is the bucket key in Cortex, so it is sent exactly as set.
func TestClusterIsNotTrimmed(t *testing.T) {
	c, err := Load(env(map[string]string{EnvCluster: " prod-1 "}))
	require.NoError(t, err)
	assert.Equal(t, " prod-1 ", c.Cluster)
}

func TestSpringBooleanSpellings(t *testing.T) {
	for v, want := range map[string]bool{
		"true": true, "on": true, "yes": true, "1": true, " Yes ": true,
		"false": false, "off": false, "no": false, "0": false, "OFF": false,
	} {
		c, err := Load(env(map[string]string{EnvTrimManagedFields: v}))
		require.NoError(t, err, v)
		assert.Equal(t, want, c.Trim.ManagedFields, v)
	}
}

func TestInvalidValuesFailToLoad(t *testing.T) {
	for name, v := range map[string]string{
		EnvTrimManagedFields:     "maybe",
		EnvTrimLastApplied:       "2",
		EnvTrimEnvValueMaxLength: "lots",
		EnvAgentHTTPPort:         "http",
	} {
		_, err := Load(env(map[string]string{name: v}))
		assert.ErrorContains(t, err, name)
	}
	_, err := Load(env(map[string]string{EnvAgentHTTPPort: "0"}))
	assert.ErrorContains(t, err, EnvAgentHTTPPort)
}
