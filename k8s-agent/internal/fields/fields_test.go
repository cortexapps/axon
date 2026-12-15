package fields

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/cortexapps/axon/k8s-agent/internal/trim"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func tree(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	require.NoError(t, json.Unmarshal([]byte(s), &m))
	return m
}

func jsonOf(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return string(b)
}

func compile(t *testing.T, s Spec, protected ...string) *Rules {
	t.Helper()
	r, err := Compile(s, protected)
	require.NoError(t, err)
	return r
}

const deployment = `{
  "metadata": {"name": "web", "labels": {"app": "web"},
    "annotations": {"kubectl.kubernetes.io/last-applied-configuration": "{}", "team": "payments"}},
  "spec": {"replicas": 2, "template": {"spec": {
    "initContainers": [{"name": "init", "image": "i", "env": [{"name": "A", "value": "aaaaaa"}]}],
    "containers": [
      {"name": "web", "image": "w", "env": [{"name": "B", "value": "bbbbbb"}], "args": ["--x"]},
      {"name": "side", "image": "s"}
    ],
    "volumes": [{"name": "tmp"}]}}},
  "status": {"replicas": 2, "conditions": [{"type": "Available"}]}
}`

func TestNoRulesIsNil(t *testing.T) {
	r, err := Compile(Spec{}, []string{"metadata.name"})
	require.NoError(t, err)
	assert.Nil(t, r)
	m := tree(t, `{"a":1}`)
	assert.Equal(t, m, r.Apply(m), "a nil *Rules leaves the manifest alone")
}

func TestExcludeFieldsAtFixedAndAnyDepth(t *testing.T) {
	m := tree(t, deployment)
	r := compile(t, Spec{Exclude: []string{
		"spec.template.spec.volumes",
		"**.containers[*].env",
		"status.conditions",
	}})
	got := r.Apply(m)
	s := jsonOf(t, got)
	assert.NotContains(t, s, "volumes")
	assert.NotContains(t, s, `"conditions"`)
	assert.NotContains(t, s, "bbbbbb", "env removed from containers")
	assert.Contains(t, s, "aaaaaa", "initContainers is a different field")
	assert.Contains(t, s, `"args":["--x"]`)
}

func TestExcludeAQuotedAnnotationKey(t *testing.T) {
	m := tree(t, deployment)
	compile(t, Spec{Exclude: []string{`metadata.annotations["kubectl.kubernetes.io/last-applied-configuration"]`}}).Apply(m)
	assert.Equal(t, map[string]any{"team": "payments"}, m["metadata"].(map[string]any)["annotations"])
}

func TestBraceAlternatives(t *testing.T) {
	m := tree(t, deployment)
	compile(t, Spec{Exclude: []string{"**.{containers,initContainers}[*].env"}}).Apply(m)
	s := jsonOf(t, m)
	assert.NotContains(t, s, "aaaaaa")
	assert.NotContains(t, s, "bbbbbb")
}

func TestIncludeKeepsOnlyNamedPathsPlusProtected(t *testing.T) {
	m := tree(t, deployment)
	r := compile(t, Spec{Include: []string{"spec.template.spec.containers[*].name"}},
		"metadata.name", "spec.template.spec.containers[*].image")
	got := r.Apply(m)
	assert.JSONEq(t, `{
	  "metadata": {"name": "web"},
	  "spec": {"template": {"spec": {"containers": [
	    {"name": "web", "image": "w"},
	    {"name": "side", "image": "s"}
	  ]}}}
	}`, jsonOf(t, got))
}

func TestIncludeAWholeSubtree(t *testing.T) {
	got := compile(t, Spec{Include: []string{"status"}}).Apply(tree(t, deployment))
	assert.JSONEq(t, `{"status": {"replicas": 2, "conditions": [{"type": "Available"}]}}`, jsonOf(t, got))
}

func TestIncludeWithAnyDepth(t *testing.T) {
	got := compile(t, Spec{Include: []string{"**.image"}}).Apply(tree(t, deployment))
	assert.JSONEq(t, `{"spec": {"template": {"spec": {
	  "initContainers": [{"image": "i"}],
	  "containers": [{"image": "w"}, {"image": "s"}]}}}}`, jsonOf(t, got))
}

func TestIncludeMatchingNothingLeavesOnlyProtected(t *testing.T) {
	got := compile(t, Spec{Include: []string{"nope"}}, "metadata.name").Apply(tree(t, deployment))
	assert.JSONEq(t, `{"metadata": {"name": "web"}}`, jsonOf(t, got))
}

func TestTruncateMarksLikeTheEnvTrim(t *testing.T) {
	m := tree(t, deployment)
	compile(t, Spec{Truncate: map[string]int{"**.env[*].value": 3}}).Apply(m)
	s := jsonOf(t, m)
	assert.Contains(t, s, `"aaa`+trim.TruncationMarker+`"`)
	assert.Contains(t, s, `"bbb`+trim.TruncationMarker+`"`)
}

// Two ** patterns can reach the same value; it must be truncated once.
func TestTruncateIsNotAppliedTwice(t *testing.T) {
	m := tree(t, `{"a": {"b": {"v": "123456"}}}`)
	compile(t, Spec{Truncate: map[string]int{"**.**.v": 2}}).Apply(m)
	assert.Equal(t, "12"+trim.TruncationMarker, m["a"].(map[string]any)["b"].(map[string]any)["v"])
}

func TestTruncateLeavesNonStringsAlone(t *testing.T) {
	m := tree(t, `{"spec": {"replicas": 123456}}`)
	compile(t, Spec{Truncate: map[string]int{"spec.replicas": 2}}).Apply(m)
	assert.Equal(t, float64(123456), m["spec"].(map[string]any)["replicas"])
}

func TestProtectedFieldsCantBeRemovedOrTruncated(t *testing.T) {
	protected := []string{"metadata.name", "metadata.annotations", "spec.template.spec.containers[*].image"}
	for _, s := range []Spec{
		{Exclude: []string{"metadata"}},
		{Exclude: []string{"metadata.name"}},
		{Exclude: []string{"metadata.annotations"}},
		{Exclude: []string{"spec.template"}},
		{Exclude: []string{"**.image"}},
		{Exclude: []string{"**.name"}},
		{Truncate: map[string]int{"spec.template.spec.containers[*].image": 5}},
	} {
		_, err := Compile(s, protected)
		assert.ErrorContains(t, err, "which Cortex reads", "%+v", s)
	}
	// Deeper than a protected path is fine: one annotation, a sibling field.
	_, err := Compile(Spec{Exclude: []string{
		`metadata.annotations["kubectl.kubernetes.io/last-applied-configuration"]`,
		"**.containers[*].env",
		"spec.template.spec.volumes",
	}}, protected)
	assert.NoError(t, err)
}

func TestBadPathsAreRejected(t *testing.T) {
	for _, p := range []string{
		"", ".a", "a.", "a..b", "a*", "[*]", "a[0]", `a["x"`, `a["x"]b`, "a.{b", "a.b}", "a.{}", "a.{b,}", `a.{b,"c"}`, "a b",
	} {
		_, err := Compile(Spec{Exclude: []string{p}}, nil)
		assert.Error(t, err, "%q", p)
	}
	_, err := Compile(Spec{Exclude: []string{"spec.containers[*]"}}, nil)
	assert.ErrorContains(t, err, "must end in a field name")
	_, err = Compile(Spec{Truncate: map[string]int{"a": -1}}, nil)
	assert.ErrorContains(t, err, "0 or more")
}

func TestPathSyntax(t *testing.T) {
	segs, err := compilePath(`a.b[*].c["x.y/z"].**.d`)
	require.NoError(t, err)
	require.Len(t, segs, 1)
	assert.Equal(t, []seg{
		{kind: segKey, key: "a"}, {kind: segKey, key: "b"}, {kind: segAnyIndex}, {kind: segKey, key: "c"},
		{kind: segKey, key: "x.y/z"}, {kind: segAnyDepth}, {kind: segKey, key: "d"},
	}, segs[0])

	expanded, err := expandBraces("s.{a, b}.{c,d}")
	require.NoError(t, err)
	assert.Equal(t, []string{"s.a.c", "s.a.d", "s.b.c", "s.b.d"}, expanded)

	expanded, err = expandBraces(`m["{not,braces}"].x`)
	require.NoError(t, err)
	assert.Equal(t, []string{`m["{not,braces}"].x`}, expanded)
}

func TestMatchAndCovers(t *testing.T) {
	p := func(s string) []seg { segs, err := parse(s); require.NoError(t, err); return segs }
	assert.True(t, match(p("**.image"), p("spec.template.spec.containers[*].image")))
	assert.True(t, match(p("spec.**.image"), p("spec.image")), "** can match zero levels")
	assert.False(t, match(p("spec.template"), p("spec.template.spec")))
	assert.True(t, coversPath(p("spec.template"), p("spec.template.spec")))
	assert.False(t, coversPath(p("spec.template.spec.volumes"), p("spec.template.spec.containers[*].image")))
	assert.False(t, coversPath(p(`metadata.annotations["x"]`), p("metadata.annotations")))
}

func TestApplyOnLargeTreeTouchesOnlyMatches(t *testing.T) {
	long := strings.Repeat("x", 50)
	m := tree(t, `{"a": [{"b": "`+long+`", "c": "`+long+`"}], "d": {"b": "`+long+`"}}`)
	compile(t, Spec{Truncate: map[string]int{"a[*].b": 10}}).Apply(m)
	assert.Equal(t, strings.Repeat("x", 10)+trim.TruncationMarker, m["a"].([]any)[0].(map[string]any)["b"])
	assert.Equal(t, long, m["a"].([]any)[0].(map[string]any)["c"])
	assert.Equal(t, long, m["d"].(map[string]any)["b"])
}
