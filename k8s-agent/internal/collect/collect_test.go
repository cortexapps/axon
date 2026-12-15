package collect

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func meta(ns, name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Namespace: ns, Name: name}
}

func rollout(ns, name string, extra map[string]any) *unstructured.Unstructured {
	obj := map[string]any{
		"apiVersion": "argoproj.io/v1alpha1",
		"kind":       "Rollout",
		"metadata":   map[string]any{"namespace": ns, "name": name},
		"spec":       map[string]any{"replicas": int64(2)},
	}
	for k, v := range extra {
		obj[k] = v
	}
	return &unstructured.Unstructured{Object: obj}
}

func dynamicClient(objs ...runtime.Object) *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{RolloutGVR: "RolloutList"}, objs...)
}

func names(items []Item) map[Kind][]string {
	out := map[Kind][]string{}
	for _, it := range items {
		var name string
		switch o := it.Object.(type) {
		case *appsv1.Deployment:
			name = o.Namespace + "/" + o.Name
		case *appsv1.StatefulSet:
			name = o.Namespace + "/" + o.Name
		case *batchv1.CronJob:
			name = o.Namespace + "/" + o.Name
		case *Rollout:
			name = o.Metadata.Namespace + "/" + o.Metadata.Name
		}
		out[it.Kind] = append(out[it.Kind], name)
	}
	return out
}

// allKinds enables every kind, in the given namespaces (none = all).
func allKinds(namespaces ...string) []KindSpec {
	var specs []KindSpec
	for _, k := range Order {
		specs = append(specs, KindSpec{Kind: k, Namespaces: namespaces})
	}
	return specs
}

func seededClient() *fake.Clientset {
	return fake.NewSimpleClientset(
		&appsv1.Deployment{ObjectMeta: meta("a", "web")},
		&appsv1.Deployment{ObjectMeta: meta("b", "api")},
		&appsv1.StatefulSet{ObjectMeta: meta("a", "db")},
		&batchv1.CronJob{ObjectMeta: meta("b", "nightly")},
	)
}

func TestCollectsAllKindsInKotlinOrder(t *testing.T) {
	c := New(seededClient(), dynamicClient(rollout("a", "canary", nil)), allKinds(), zap.NewNop())

	items, err := c.Collect(context.Background())
	require.NoError(t, err)

	var kinds []Kind
	for _, it := range items {
		if len(kinds) == 0 || kinds[len(kinds)-1] != it.Kind {
			kinds = append(kinds, it.Kind)
		}
	}
	assert.Equal(t, []Kind{Deployment, StatefulSet, ArgoRollout, CronJob}, kinds)
	assert.ElementsMatch(t, []string{"a/web", "b/api"}, names(items)[Deployment])
	assert.Equal(t, []string{"a/db"}, names(items)[StatefulSet])
	assert.Equal(t, []string{"a/canary"}, names(items)[ArgoRollout])
	assert.Equal(t, []string{"b/nightly"}, names(items)[CronJob])
}

func TestNamespaceRestrictsEveryKind(t *testing.T) {
	c := New(seededClient(), dynamicClient(rollout("a", "canary", nil), rollout("b", "other", nil)), allKinds("b"), zap.NewNop())

	items, err := c.Collect(context.Background())
	require.NoError(t, err)
	got := names(items)
	assert.Equal(t, []string{"b/api"}, got[Deployment])
	assert.Empty(t, got[StatefulSet])
	assert.Equal(t, []string{"b/other"}, got[ArgoRollout])
	assert.Equal(t, []string{"b/nightly"}, got[CronJob])
}

// As in the Kotlin agent, one kind failing to list drops only that kind.
func TestAKindThatFailsToListIsSkipped(t *testing.T) {
	client := seededClient()
	client.PrependReactor("list", "statefulsets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("boom")
	})
	c := New(client, dynamicClient(), allKinds(), zap.NewNop())

	items, err := c.Collect(context.Background())
	require.NoError(t, err)
	got := names(items)
	assert.Empty(t, got[StatefulSet])
	assert.Len(t, got[Deployment], 2)
	assert.Len(t, got[CronJob], 1)
}

func TestMissingArgoCRDYieldsNoRollouts(t *testing.T) {
	dyn := dynamicClient()
	dyn.PrependReactor("list", "rollouts", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New(`the server could not find the requested resource`)
	})
	c := New(seededClient(), dyn, allKinds(), zap.NewNop())

	items, err := c.Collect(context.Background())
	require.NoError(t, err)
	assert.Empty(t, names(items)[ArgoRollout])
	assert.Len(t, names(items)[Deployment], 2)
}

func TestRolloutKeepsOnlyTheKotlinModelsFields(t *testing.T) {
	obj := map[string]any{
		"apiVersion": "argoproj.io/v1alpha1",
		"kind":       "Rollout",
		"metadata":   map[string]any{"namespace": "a", "name": "canary", "futureMetaField": "x"},
		"spec": map[string]any{
			"replicas":    int64(3),
			"selector":    map[string]any{"matchLabels": map[string]any{"app": "web"}},
			"workloadRef": map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "name": "web"},
			"template": map[string]any{"spec": map[string]any{"containers": []any{
				map[string]any{"name": "web", "image": "nginx", "futureContainerField": true},
			}}},
			"strategy": map[string]any{
				"canary": map[string]any{
					"stableService": "web", "maxSurge": int64(1), "maxUnavailable": "25%",
					"steps": []any{map[string]any{"setWeight": int64(20)}},
				},
			},
			"analysis":                map[string]any{"successfulRunHistoryLimit": int64(3)},
			"progressDeadlineSeconds": int64(600),
		},
		"status": map[string]any{"replicas": int64(3), "readyReplicas": int64(2), "phase": "Healthy"},
	}

	r, err := decodeRollout(obj)
	require.NoError(t, err)
	b, err := json.Marshal(r)
	require.NoError(t, err)

	var got map[string]any
	require.NoError(t, json.Unmarshal(b, &got))

	spec := got["spec"].(map[string]any)
	assert.Equal(t, float64(3), spec["replicas"])
	assert.Equal(t, false, spec["paused"], "paused is always written, false when absent")
	assert.Equal(t, map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "name": "web"}, spec["workloadRef"])
	assert.NotContains(t, spec, "analysis")
	assert.NotContains(t, spec, "progressDeadlineSeconds")

	canary := spec["strategy"].(map[string]any)["canary"].(map[string]any)
	assert.Equal(t, "1", canary["maxSurge"], "a numeric maxSurge is sent as a string")
	assert.Equal(t, "25%", canary["maxUnavailable"])
	assert.NotContains(t, canary, "steps")

	container := spec["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any)
	assert.Equal(t, "nginx", container["image"])
	assert.NotContains(t, container, "futureContainerField", "unknown pod template fields are dropped")

	assert.NotContains(t, got["metadata"].(map[string]any), "futureMetaField")
	assert.Equal(t, map[string]any{"replicas": float64(3), "readyReplicas": float64(2)}, got["status"])
}

func TestBlueGreenAutoPromotionIsAlwaysWritten(t *testing.T) {
	r, err := decodeRollout(map[string]any{
		"spec": map[string]any{"strategy": map[string]any{"blueGreen": map[string]any{"activeService": "web"}}},
	})
	require.NoError(t, err)
	b, err := json.Marshal(r.Spec.Strategy)
	require.NoError(t, err)
	assert.JSONEq(t, `{"blueGreen":{"activeService":"web","autoPromotionEnabled":false}}`, string(b))
}

// One rollout Go can't decode (here a quoted number in an int32 field, which
// Gson accepted) is skipped; every other workload is still reported.
func TestUnreadableRolloutIsSkipped(t *testing.T) {
	bad := rollout("a", "broken", nil)
	bad.Object["spec"] = map[string]any{"minReadySeconds": "10"}
	c := New(seededClient(), dynamicClient(bad, rollout("b", "fine", nil)), allKinds(), zap.NewNop())

	items, err := c.Collect(context.Background())
	require.NoError(t, err)
	got := names(items)
	assert.Equal(t, []string{"b/fine"}, got[ArgoRollout])
	assert.Len(t, got[Deployment], 2)
	assert.Len(t, got[CronJob], 1)
}

func TestListAllFollowsContinueTokens(t *testing.T) {
	pages := map[string][]int{"": {1, 2}, "p2": {3, 4}, "p3": {5}}
	next := map[string]string{"": "p2", "p2": "p3", "p3": ""}
	var seen []metav1.ListOptions

	got, err := listAll(context.Background(), metav1.ListOptions{Limit: 2}, func(_ context.Context, o metav1.ListOptions) ([]int, string, error) {
		seen = append(seen, o)
		return pages[o.Continue], next[o.Continue], nil
	})
	require.NoError(t, err)
	assert.Equal(t, []int{1, 2, 3, 4, 5}, got)
	require.Len(t, seen, 3)
	for _, o := range seen {
		assert.Equal(t, int64(2), o.Limit)
	}
}

func TestListAllFailsWholeOnAPageError(t *testing.T) {
	calls := 0
	got, err := listAll(context.Background(), metav1.ListOptions{Limit: 2}, func(_ context.Context, o metav1.ListOptions) ([]int, string, error) {
		calls++
		if calls == 2 {
			return nil, "", errors.New("expired continue token")
		}
		return []int{1, 2}, "p2", nil
	})
	assert.Error(t, err)
	assert.Nil(t, got, "a kind is never reported half-listed")
}

func TestOnlyConfiguredKindsAreListed(t *testing.T) {
	c := New(seededClient(), dynamicClient(rollout("a", "canary", nil)), []KindSpec{
		{Kind: CronJob}, {Kind: Deployment},
	}, zap.NewNop())

	items, err := c.Collect(context.Background())
	require.NoError(t, err)
	got := names(items)
	assert.Len(t, got[Deployment], 2)
	assert.Len(t, got[CronJob], 1)
	assert.Empty(t, got[StatefulSet])
	assert.Empty(t, got[ArgoRollout])
	assert.Equal(t, Deployment, items[0].Kind, "kinds are listed in Kotlin order whatever the config order")
}

func TestLabelSelectorIsPassedToTheAPIServer(t *testing.T) {
	client := fake.NewSimpleClientset(
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "web", Labels: map[string]string{"team": "payments"}}},
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "api", Labels: map[string]string{"team": "core"}}},
	)
	dyn := dynamicClient(
		rollout("a", "pay", map[string]any{"metadata": map[string]any{"namespace": "a", "name": "pay", "labels": map[string]any{"team": "payments"}}}),
		rollout("a", "core", map[string]any{"metadata": map[string]any{"namespace": "a", "name": "core", "labels": map[string]any{"team": "core"}}}),
	)
	c := New(client, dyn, []KindSpec{
		{Kind: Deployment, LabelSelector: "team=payments"},
		{Kind: ArgoRollout, LabelSelector: "team=payments"},
	}, zap.NewNop())

	items, err := c.Collect(context.Background())
	require.NoError(t, err)
	assert.Equal(t, []string{"a/web"}, names(items)[Deployment])
	assert.Equal(t, []string{"a/pay"}, names(items)[ArgoRollout])
}

func TestSeveralNamespaces(t *testing.T) {
	client := seededClient()
	client.PrependReactor("list", "deployments", func(a k8stesting.Action) (bool, runtime.Object, error) {
		return false, nil, nil // fall through to the tracker, but record the namespace
	})
	c := New(client, dynamicClient(), []KindSpec{{Kind: Deployment, Namespaces: []string{"a", "b"}}}, zap.NewNop())

	items, err := c.Collect(context.Background())
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"a/web", "b/api"}, names(items)[Deployment])

	var listed []string
	for _, a := range client.Actions() {
		if a.GetVerb() == "list" && a.GetResource().Resource == "deployments" {
			listed = append(listed, a.GetNamespace())
		}
	}
	assert.Equal(t, []string{"a", "b"}, listed)
}

// A kind is never reported half-listed: one namespace failing drops the kind.
func TestOneNamespaceFailingDropsTheKind(t *testing.T) {
	client := seededClient()
	client.PrependReactor("list", "deployments", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.GetNamespace() == "b" {
			return true, nil, errors.New("forbidden")
		}
		return false, nil, nil
	})
	c := New(client, dynamicClient(), []KindSpec{
		{Kind: Deployment, Namespaces: []string{"a", "b"}},
		{Kind: CronJob},
	}, zap.NewNop())

	items, err := c.Collect(context.Background())
	require.NoError(t, err)
	assert.Empty(t, names(items)[Deployment])
	assert.Len(t, names(items)[CronJob], 1)
}

func TestRegistry(t *testing.T) {
	for _, k := range Order {
		assert.True(t, Known(k), k)
		assert.NotEmpty(t, Resource(k), k)
		assert.Contains(t, Protected(k), "metadata.name", k)
	}
	assert.False(t, Known("DAEMON_SET"))
	assert.Equal(t, "argoproj.io/v1alpha1/rollouts", Resource(ArgoRollout))
}
