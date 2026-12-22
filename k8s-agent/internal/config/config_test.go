package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cortexapps/axon/k8s-agent/internal/collect"
	"github.com/cortexapps/axon/k8s-agent/internal/trim"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func env(vars map[string]string) func(string) string {
	return func(k string) string { return vars[k] }
}

// withFile writes a collection config file and returns env vars pointing at it.
func withFile(t *testing.T, yaml string, extra map[string]string) func(string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "collect.yaml")
	require.NoError(t, os.WriteFile(path, []byte(yaml), 0o600))
	vars := map[string]string{EnvCollectConfig: path}
	for k, v := range extra {
		vars[k] = v
	}
	return env(vars)
}

func allKinds(namespaces ...string) []collect.KindSpec {
	var specs []collect.KindSpec
	for _, k := range collect.Order {
		specs = append(specs, collect.KindSpec{Kind: k, Namespaces: namespaces})
	}
	return specs
}

func TestDefaultsMatchTheKotlinAgent(t *testing.T) {
	c, err := Load(env(nil))
	require.NoError(t, err)
	assert.Equal(t, "", c.Cluster)
	assert.Equal(t, 80, c.AgentHTTPPort)
	assert.Equal(t, allKinds(), c.Collect.Kinds)
	assert.Equal(t, trim.Options{ManagedFields: true, LastAppliedConfiguration: true, EnvValueMaxLength: 256}, c.Collect.Trim)
	assert.Empty(t, c.Collect.Fields)
}

func TestKotlinVariablesStillWork(t *testing.T) {
	c, err := Load(env(map[string]string{
		EnvCluster:               "prod-1",
		EnvNamespace:             "payments",
		EnvTrimManagedFields:     "false",
		EnvTrimLastApplied:       "FALSE",
		EnvTrimEnvValueMaxLength: "-1",
		EnvAgentHTTPPort:         "8080",
	}))
	require.NoError(t, err)
	assert.Equal(t, "prod-1", c.Cluster)
	assert.Equal(t, 8080, c.AgentHTTPPort)
	assert.Equal(t, allKinds("payments"), c.Collect.Kinds)
	assert.Equal(t, trim.Options{ManagedFields: false, LastAppliedConfiguration: false, EnvValueMaxLength: -1}, c.Collect.Trim)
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
		assert.Equal(t, want, c.Collect.Trim.ManagedFields, v)
	}
}

func TestInvalidVariablesFailToLoad(t *testing.T) {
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

func TestFileOverridesPartsOfTheDefault(t *testing.T) {
	c, err := Load(withFile(t, `
namespace: shared
trim:
  envValueMaxLength: 64
kinds:
  - type: ARGO_ROLLOUT
    enabled: false
  - type: DEPLOYMENT
    namespaces: [web, api]
    labelSelector: team=payments
    fields:
      exclude: ["**.containers[*].env"]
`, nil))
	require.NoError(t, err)
	assert.Equal(t, []collect.KindSpec{
		{Kind: collect.Deployment, Namespaces: []string{"web", "api"}, LabelSelector: "team=payments"},
		{Kind: collect.StatefulSet, Namespaces: []string{"shared"}},
		{Kind: collect.CronJob, Namespaces: []string{"shared"}},
	}, c.Collect.Kinds)
	assert.Equal(t, trim.Options{ManagedFields: true, LastAppliedConfiguration: true, EnvValueMaxLength: 64}, c.Collect.Trim)
	assert.NotNil(t, c.Collect.Fields[collect.Deployment])
	assert.Nil(t, c.Collect.Fields[collect.StatefulSet])
}

func TestFieldRulesApplyFromTheFile(t *testing.T) {
	c, err := Load(withFile(t, `
kinds:
  - type: DEPLOYMENT
    fields:
      exclude: ["spec.template.spec.volumes"]
`, nil))
	require.NoError(t, err)
	m := map[string]any{"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
		"volumes": []any{}, "containers": []any{},
	}}}}
	c.Collect.Fields[collect.Deployment].Apply(m)
	assert.Equal(t, map[string]any{"containers": []any{}}, m["spec"].(map[string]any)["template"].(map[string]any)["spec"])
}

func TestBadFilesAreRejected(t *testing.T) {
	for name, tc := range map[string]struct{ yaml, want string }{
		"unknown kind":     {"kinds: [{type: DAEMON_SET}]", "not one Cortex accepts"},
		"kind twice":       {"kinds: [{type: DEPLOYMENT}, {type: DEPLOYMENT}]", "listed twice"},
		"unknown key":      {"namespce: x", "unknown field"},
		"unknown kind key": {"kinds: [{type: DEPLOYMENT, enable: false}]", "unknown field"},
		"wrong resource":   {"kinds: [{type: DEPLOYMENT, resource: apps/v1beta1/deployments}]", "resource must be apps/v1/deployments"},
		"protected field":  {`kinds: [{type: DEPLOYMENT, fields: {exclude: ["spec.replicas"]}}]`, "which Cortex reads"},
		"bad path":         {`kinds: [{type: CRON_JOB, fields: {exclude: ["spec..x"]}}]`, "kind CRON_JOB: fields"},
		"empty namespace":  {`kinds: [{type: DEPLOYMENT, namespaces: [""]}]`, "empty entry"},
		"nothing enabled":  {"kinds: [{type: DEPLOYMENT, enabled: false}, {type: STATEFUL_SET, enabled: false}, {type: ARGO_ROLLOUT, enabled: false}, {type: CRON_JOB, enabled: false}]", "every kind is disabled"},
		"not yaml":         {"kinds: [", "CORTEX_COLLECT_CONFIG"},
	} {
		_, err := Load(withFile(t, tc.yaml, nil))
		assert.ErrorContains(t, err, tc.want, name)
	}
}

func TestMissingFileFails(t *testing.T) {
	_, err := Load(env(map[string]string{EnvCollectConfig: "/nonexistent/collect.yaml"}))
	assert.ErrorContains(t, err, EnvCollectConfig)
}

// A setting in both a variable and the file is refused, not silently resolved.
func TestVariableAndFileConflict(t *testing.T) {
	_, err := Load(withFile(t, "namespace: a", map[string]string{EnvNamespace: "b"}))
	assert.ErrorContains(t, err, "set only one")
	_, err = Load(withFile(t, "trim: {managedFields: false}", map[string]string{EnvTrimManagedFields: "true"}))
	assert.ErrorContains(t, err, "set only one")

	// Different settings combine.
	c, err := Load(withFile(t, "trim: {managedFields: false}", map[string]string{EnvTrimEnvValueMaxLength: "10"}))
	require.NoError(t, err)
	assert.Equal(t, trim.Options{ManagedFields: false, LastAppliedConfiguration: true, EnvValueMaxLength: 10}, c.Collect.Trim)
}

func TestBuiltInDefaultParses(t *testing.T) {
	f, err := parseCollectFile(defaultCollectYAML)
	require.NoError(t, err)
	require.Len(t, f.Kinds, len(collect.Order))
	for i, k := range collect.Order {
		assert.Equal(t, string(k), f.Kinds[i].Type)
		assert.Equal(t, collect.Resource(k), f.Kinds[i].Resource, "the default documents each kind's resource")
	}
}

// The example in the README must stay a valid config.
func TestReadmeExampleLoads(t *testing.T) {
	readme, err := os.ReadFile("../../README.md")
	require.NoError(t, err)
	_, rest, found := strings.Cut(string(readme), "```yaml\n")
	require.True(t, found, "README has a yaml example")
	example, _, found := strings.Cut(rest, "```")
	require.True(t, found)

	c, err := Load(withFile(t, example, nil))
	require.NoError(t, err)
	assert.Equal(t, collect.Deployment, c.Collect.Kinds[0].Kind)
	assert.Equal(t, "team=payments", c.Collect.Kinds[0].LabelSelector)
	for _, k := range c.Collect.Kinds {
		assert.NotEqual(t, collect.ArgoRollout, k.Kind, "the example disables Argo")
	}
}
