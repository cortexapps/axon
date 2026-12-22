// Package trim removes the parts of a Kubernetes manifest that Cortex does not
// read, before the agent sends it.
//
// It is a port of the Kotlin agent's ManifestTrimmer and keeps its behaviour:
// a cluster's snapshot is posted whole and refused whole if it is too large, so
// what dominates the payload decides whether a cluster can be ingested at all.
// Measured against one large production cluster (4,561 workloads, 155.6 MiB),
// container environment variables were 45% of the bytes, managedFields 30%,
// and the last-applied-configuration annotation 4%.
//
// Every trim can be turned off through configuration, because a cluster that
// genuinely needs a field can send it and accept the larger payload.
package trim

import (
	"strings"
	"unicode/utf16"
)

const (
	managedFields            = "managedFields"
	annotations              = "annotations"
	lastAppliedConfiguration = "kubectl.kubernetes.io/last-applied-configuration"
	envField                 = "env"
	valueField               = "value"

	// TruncationMarker is appended to a truncated environment variable value.
	// It goes inside the string because the receiver deserializes manifests
	// against the Kubernetes schema, which has no field to carry it.
	TruncationMarker = "…[truncated by cortex-k8s-agent]"
)

// containerFields are walked for by name rather than by path, so init and
// ephemeral containers are covered, and a cronjob's containers under
// spec.jobTemplate are reached without spelling out a path per workload kind.
var containerFields = map[string]bool{
	"containers":          true,
	"initContainers":      true,
	"ephemeralContainers": true,
}

// Options says which trims run. The zero value turns every trim off except
// env truncation at length 0, so build Options with Defaults.
type Options struct {
	// ManagedFields drops metadata.managedFields.
	ManagedFields bool
	// LastAppliedConfiguration drops the kubectl last-applied-configuration
	// annotation; other annotations are kept.
	LastAppliedConfiguration bool
	// EnvValueMaxLength is the longest container env value sent verbatim.
	// Longer values are truncated and marked. Negative disables truncation.
	EnvValueMaxLength int
}

// Defaults returns the Kotlin agent's defaults.
func Defaults() Options {
	return Options{ManagedFields: true, LastAppliedConfiguration: true, EnvValueMaxLength: 256}
}

// Apply trims manifest in place. A manifest missing metadata or containers is
// left alone, because manifests come from a cluster, not a fixture.
func Apply(manifest map[string]any, o Options) {
	if metadata, ok := manifest["metadata"].(map[string]any); ok {
		if o.ManagedFields {
			delete(metadata, managedFields)
		}
		if o.LastAppliedConfiguration {
			if ann, ok := metadata[annotations].(map[string]any); ok {
				delete(ann, lastAppliedConfiguration)
			}
		}
	}
	if o.EnvValueMaxLength >= 0 {
		walk(manifest, o.EnvValueMaxLength)
	}
}

func walk(node any, maxLen int) {
	switch n := node.(type) {
	case map[string]any:
		for name, value := range n {
			if arr, ok := value.([]any); ok && containerFields[name] {
				for _, container := range arr {
					truncateEnvValues(container, maxLen)
				}
				continue
			}
			walk(value, maxLen)
		}
	case []any:
		for _, v := range n {
			walk(v, maxLen)
		}
	}
}

// truncateEnvValues truncates rather than drops: a mapping that reads a service
// tag out of an environment variable still resolves, because a tag is far
// shorter than the limit. valueFrom entries are references, not payload, and
// are left alone.
func truncateEnvValues(container any, maxLen int) {
	c, ok := container.(map[string]any)
	if !ok {
		return
	}
	env, ok := c[envField].([]any)
	if !ok {
		return
	}
	for _, entry := range env {
		e, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		value, ok := e[valueField].(string)
		if !ok {
			continue
		}
		if truncated, cut := Truncate(value, maxLen); cut {
			e[valueField] = truncated
		}
	}
}

// Truncate cuts s to its first maxLen UTF-16 code units and appends
// TruncationMarker. It reports whether s was cut; a string within the limit is
// returned unchanged.
func Truncate(s string, maxLen int) (string, bool) {
	if cut, ok := truncateUTF16(s, maxLen); ok {
		return cut + TruncationMarker, true
	}
	return s, false
}

// IsTruncated reports whether s is already the result of Truncate at maxLen,
// so a value reached twice is not cut twice.
func IsTruncated(s string, maxLen int) bool {
	prefix, ok := strings.CutSuffix(s, TruncationMarker)
	return ok && len(utf16.Encode([]rune(prefix))) <= maxLen
}

// truncateUTF16 keeps the first maxLen UTF-16 code units of s. The Kotlin agent
// measured and cut strings in UTF-16 units (String.length / take), so counting
// the same way keeps the same values truncated at the same point.
func truncateUTF16(s string, maxLen int) (string, bool) {
	// Fast path: a string can't exceed maxLen UTF-16 units if it has no more
	// than maxLen bytes.
	if len(s) <= maxLen {
		return s, false
	}
	units := utf16.Encode([]rune(s))
	if len(units) <= maxLen {
		return s, false
	}
	return string(utf16.Decode(units[:maxLen])), true
}
