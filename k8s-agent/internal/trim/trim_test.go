package trim

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These cases are ported one-to-one from the Kotlin agent's ManifestTrimmerTest.

func manifest(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	require.NoError(t, json.Unmarshal([]byte(s), &m))
	return m
}

// at follows a slash-separated path of map keys and array indexes.
func at(t *testing.T, node any, path string) any {
	t.Helper()
	for _, part := range strings.Split(strings.Trim(path, "/"), "/") {
		switch n := node.(type) {
		case map[string]any:
			node = n[part]
		case []any:
			i, err := strconv.Atoi(part)
			require.NoError(t, err)
			node = n[i]
		default:
			t.Fatalf("path %s: %q is not reachable", path, part)
		}
	}
	return node
}

func TestManagedFieldsIsDropped(t *testing.T) {
	m := manifest(t, `{"metadata":{"name":"api","managedFields":[{"manager":"kubectl"}]}}`)
	Apply(m, Defaults())
	meta := m["metadata"].(map[string]any)
	assert.NotContains(t, meta, "managedFields")
	assert.Equal(t, "api", meta["name"])
}

func TestLastAppliedAnnotationIsDroppedOthersKept(t *testing.T) {
	m := manifest(t, `{"metadata":{"annotations":{
		"kubectl.kubernetes.io/last-applied-configuration":"{\"a\":1}",
		"cortex.io/service-tag":"payments"}}}`)
	Apply(m, Defaults())
	ann := at(t, m, "metadata/annotations").(map[string]any)
	assert.NotContains(t, ann, "kubectl.kubernetes.io/last-applied-configuration")
	assert.Equal(t, "payments", ann["cortex.io/service-tag"])
}

func TestShortEnvValueIsUntouched(t *testing.T) {
	m := manifest(t, `{"spec":{"template":{"spec":{"containers":[
		{"name":"api","env":[{"name":"CORTEX_TAG","value":"payments"}]}]}}}}`)
	Apply(m, Defaults())
	assert.Equal(t, "payments", at(t, m, "spec/template/spec/containers/0/env/0/value"))
}

func TestLongEnvValueIsTruncatedAndMarked(t *testing.T) {
	long := strings.Repeat("x", 1000)
	m := manifest(t, `{"spec":{"template":{"spec":{"containers":[
		{"name":"api","env":[{"name":"BLOB","value":"`+long+`"}]}]}}}}`)
	Apply(m, Defaults())
	value := at(t, m, "spec/template/spec/containers/0/env/0/value").(string)
	assert.Equal(t, strings.Repeat("x", 256)+TruncationMarker, value)
}

func TestValueFromEntriesAreLeftAlone(t *testing.T) {
	m := manifest(t, `{"spec":{"template":{"spec":{"containers":[
		{"name":"api","env":[{"name":"PW","valueFrom":{"secretKeyRef":{"name":"s","key":"k"}}}]}]}}}}`)
	Apply(m, Defaults())
	env := at(t, m, "spec/template/spec/containers/0/env/0").(map[string]any)
	assert.Equal(t, "s", at(t, env, "valueFrom/secretKeyRef/name"))
	assert.NotContains(t, env, "value")
}

func TestCronJobAndInitContainersAreReached(t *testing.T) {
	long := strings.Repeat("y", 1000)
	m := manifest(t, `{"spec":{"jobTemplate":{"spec":{"template":{"spec":{
		"containers":[{"name":"job","env":[{"name":"A","value":"`+long+`"}]}],
		"initContainers":[{"name":"init","env":[{"name":"B","value":"`+long+`"}]}]}}}}}}`)
	Apply(m, Defaults())
	base := "spec/jobTemplate/spec/template/spec"
	assert.Less(t, len(at(t, m, base+"/containers/0/env/0/value").(string)), len(long))
	assert.Less(t, len(at(t, m, base+"/initContainers/0/env/0/value").(string)), len(long))
}

func TestEveryTrimCanBeTurnedOff(t *testing.T) {
	long := strings.Repeat("z", 1000)
	m := manifest(t, `{"metadata":{"managedFields":[{"manager":"kubectl"}],
		"annotations":{"kubectl.kubernetes.io/last-applied-configuration":"{}"}},
		"spec":{"template":{"spec":{"containers":[
		{"name":"api","env":[{"name":"BLOB","value":"`+long+`"}]}]}}}}`)
	Apply(m, Options{ManagedFields: false, LastAppliedConfiguration: false, EnvValueMaxLength: -1})
	assert.IsType(t, []any{}, at(t, m, "metadata/managedFields"))
	assert.Contains(t, at(t, m, "metadata/annotations"), "kubectl.kubernetes.io/last-applied-configuration")
	assert.Equal(t, long, at(t, m, "spec/template/spec/containers/0/env/0/value"))
}

func TestManifestMissingMetadataOrContainersIsHandled(t *testing.T) {
	for _, s := range []string{
		`{"kind":"Deployment"}`,
		`{"spec":{"template":{"spec":{}}}}`,
		`{"spec":{"template":{"spec":{"containers":[]}}}}`,
		`{"metadata":"not-an-object","spec":{"template":{"spec":{"containers":["not-an-object"]}}}}`,
	} {
		m := manifest(t, s)
		assert.NotPanics(t, func() { Apply(m, Defaults()) }, s)
	}
}

// Kotlin measured and cut in UTF-16 code units, so a value of supplementary
// characters (2 units each) is cut by units, not by runes or bytes.
func TestTruncationCountsUTF16Units(t *testing.T) {
	emoji := strings.Repeat("😀", 5) // 10 UTF-16 units, 20 bytes
	m := manifest(t, `{"spec":{"containers":[{"env":[{"name":"E","value":"`+emoji+`"}]}]}}`)
	Apply(m, Options{EnvValueMaxLength: 4})
	assert.Equal(t, "😀😀"+TruncationMarker, at(t, m, "spec/containers/0/env/0/value"))

	exact := manifest(t, `{"spec":{"containers":[{"env":[{"name":"E","value":"`+emoji+`"}]}]}}`)
	Apply(exact, Options{EnvValueMaxLength: 10})
	assert.Equal(t, emoji, at(t, exact, "spec/containers/0/env/0/value"), "exactly at the limit is untouched")
}

// A limit of 0 truncates every non-empty value, as in Kotlin (>= 0 enables it).
func TestZeroLengthTruncatesEverything(t *testing.T) {
	m := manifest(t, `{"spec":{"containers":[{"env":[{"name":"A","value":"a"},{"name":"B","value":""}]}]}}`)
	Apply(m, Options{EnvValueMaxLength: 0})
	assert.Equal(t, TruncationMarker, at(t, m, "spec/containers/0/env/0/value"))
	assert.Equal(t, "", at(t, m, "spec/containers/0/env/1/value"))
}

// Only the top-level metadata is trimmed, like the Kotlin agent: a pod
// template's own metadata keeps its annotations.
func TestOnlyTopLevelMetadataIsTrimmed(t *testing.T) {
	m := manifest(t, `{"spec":{"template":{"metadata":{
		"annotations":{"kubectl.kubernetes.io/last-applied-configuration":"{}"}}}}}`)
	Apply(m, Defaults())
	assert.Contains(t, at(t, m, "spec/template/metadata/annotations"), "kubectl.kubernetes.io/last-applied-configuration")
}

func TestTruncateAndIsTruncated(t *testing.T) {
	cut, changed := Truncate("abcdef", 3)
	assert.True(t, changed)
	assert.Equal(t, "abc"+TruncationMarker, cut)
	assert.True(t, IsTruncated(cut, 3))
	assert.False(t, IsTruncated("abc", 3))

	same, changed := Truncate("abc", 3)
	assert.False(t, changed)
	assert.Equal(t, "abc", same)
}
