package snapshot

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/cortexapps/axon/k8s-agent/internal/collect"
	"github.com/cortexapps/axon/k8s-agent/internal/fields"
	"github.com/cortexapps/axon/k8s-agent/internal/trim"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type capture struct {
	mu     sync.Mutex
	bodies [][]byte
}

func (c *capture) post(_ context.Context, b []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.bodies = append(c.bodies, b)
	return nil
}

func decode(t *testing.T, gz []byte) map[string]any {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	require.NoError(t, err)
	raw, err := io.ReadAll(zr)
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(raw, &m))
	return m
}

func deployment() *appsv1.Deployment {
	replicas := int32(2)
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name: "web", Namespace: "a",
			Annotations:   map[string]string{"kubectl.kubernetes.io/last-applied-configuration": "{}", "team": "payments"},
			ManagedFields: []metav1.ManagedFieldsEntry{{Manager: "kubectl"}},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name: "web", Image: "nginx",
				Env: []corev1.EnvVar{{Name: "BLOB", Value: strings.Repeat("x", 300)}},
			}}}},
		},
	}
}

func TestRunSendsATrimmedSnapshot(t *testing.T) {
	c := &capture{}
	r := New(func(context.Context) ([]collect.Item, error) {
		return []collect.Item{{Kind: collect.Deployment, Object: deployment()}}, nil
	}, c.post, trim.Defaults(), nil, "prod-1", "2.0.0")

	require.NoError(t, r.Run(context.Background(), zap.NewNop()))
	require.Len(t, c.bodies, 1)

	body := decode(t, c.bodies[0])
	assert.Equal(t, "2.0.0", body["agentVersion"])
	assert.Equal(t, "prod-1", body["cluster"])

	responses := body["responses"].([]any)
	require.Len(t, responses, 1)
	entry := responses[0].(map[string]any)
	assert.Equal(t, "DEPLOYMENT", entry["type"])

	data := entry["data"].(map[string]any)
	meta := data["metadata"].(map[string]any)
	assert.NotContains(t, meta, "managedFields")
	assert.Equal(t, map[string]any{"team": "payments"}, meta["annotations"])
	assert.NotContains(t, data, "kind", "list items carry no kind, as with the Kotlin agent")

	spec := data["spec"].(map[string]any)
	assert.Equal(t, float64(2), spec["replicas"])
	container := spec["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any)
	env := container["env"].([]any)[0].(map[string]any)
	assert.Equal(t, strings.Repeat("x", 256)+trim.TruncationMarker, env["value"])
}

func TestRunWithNothingInTheClusterStillSends(t *testing.T) {
	c := &capture{}
	r := New(func(context.Context) ([]collect.Item, error) { return nil, nil }, c.post, trim.Defaults(), nil, "", "2.0.0")

	require.NoError(t, r.Run(context.Background(), zap.NewNop()))
	require.Len(t, c.bodies, 1)
	body := decode(t, c.bodies[0])
	assert.Equal(t, []any{}, body["responses"])
	assert.Equal(t, "", body["cluster"])
}

func TestRunStopsWhenCollectionFails(t *testing.T) {
	c := &capture{}
	r := New(func(context.Context) ([]collect.Item, error) { return nil, errors.New("unreadable rollout") },
		c.post, trim.Defaults(), nil, "", "2.0.0")

	assert.ErrorContains(t, r.Run(context.Background(), zap.NewNop()), "unreadable rollout")
	assert.Empty(t, c.bodies)
}

func TestRunReturnsPostErrors(t *testing.T) {
	r := New(func(context.Context) ([]collect.Item, error) { return nil, nil },
		func(context.Context, []byte) error { return errors.New("HTTP 413") }, trim.Defaults(), nil, "", "2.0.0")

	assert.ErrorContains(t, r.Run(context.Background(), zap.NewNop()), "HTTP 413")
}

func TestOverlappingRunIsSkipped(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	calls := 0
	r := New(func(context.Context) ([]collect.Item, error) {
		calls++
		close(started)
		<-release
		return nil, nil
	}, func(context.Context, []byte) error { return nil }, trim.Defaults(), nil, "", "2.0.0")

	done := make(chan error)
	go func() { done <- r.Run(context.Background(), zap.NewNop()) }()
	<-started

	assert.NoError(t, r.Run(context.Background(), zap.NewNop()), "the overlapping run is skipped, not failed")
	close(release)
	require.NoError(t, <-done)
	assert.Equal(t, 1, calls)
}

func TestLargeIntegersSurviveTheTrimRoundTrip(t *testing.T) {
	m, err := toMap(map[string]any{"n": json.Number("9007199254740993")})
	require.NoError(t, err)
	b, err := json.Marshal(m)
	require.NoError(t, err)
	assert.Equal(t, `{"n":9007199254740993}`, string(b))
}

// Field rules apply per kind, after the shared trims.
func TestRunAppliesEachKindsFieldRules(t *testing.T) {
	rules, err := fields.Compile(fields.Spec{Exclude: []string{"**.containers[*].env"}}, collect.Protected(collect.Deployment))
	require.NoError(t, err)
	c := &capture{}
	r := New(func(context.Context) ([]collect.Item, error) {
		return []collect.Item{
			{Kind: collect.Deployment, Object: deployment()},
			{Kind: collect.StatefulSet, Object: &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "db"},
				Spec: appsv1.StatefulSetSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
					Name: "db", Env: []corev1.EnvVar{{Name: "A", Value: "kept"}}}}}}}}},
		}, nil
	}, c.post, trim.Defaults(), map[collect.Kind]*fields.Rules{collect.Deployment: rules}, "", "2.0.0")

	require.NoError(t, r.Run(context.Background(), zap.NewNop()))
	responses := decode(t, c.bodies[0])["responses"].([]any)

	dep := responses[0].(map[string]any)["data"].(map[string]any)
	container := dep["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any)
	assert.NotContains(t, container, "env", "the Deployment rule removed env")
	assert.Equal(t, "nginx", container["image"])

	sts := responses[1].(map[string]any)["data"].(map[string]any)
	stsContainer := sts["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any)
	assert.Contains(t, stsContainer, "env", "the StatefulSet has no rule, so env stays")
}
