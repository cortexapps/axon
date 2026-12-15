package config

import (
	_ "embed"
	"fmt"
	"os"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/cortexapps/axon/k8s-agent/internal/collect"
	"github.com/cortexapps/axon/k8s-agent/internal/fields"
	"github.com/cortexapps/axon/k8s-agent/internal/trim"
)

// EnvCollectConfig names a YAML file that overrides the built-in collection
// config.
const EnvCollectConfig = "CORTEX_COLLECT_CONFIG"

//go:embed default-collect.yaml
var defaultCollectYAML []byte

// Collect is the resolved collection config.
type Collect struct {
	// Kinds are the enabled kinds, in the order Cortex expects.
	Kinds []collect.KindSpec
	// Trim applies to every kind.
	Trim trim.Options
	// Fields are each kind's field rules; a kind without rules has none.
	Fields map[collect.Kind]*fields.Rules
}

// The file format. Pointers tell "not set" from a zero value, so a file can
// override one setting and keep the rest.
type collectFile struct {
	Namespace *string    `json:"namespace,omitempty"`
	Trim      *trimFile  `json:"trim,omitempty"`
	Kinds     []kindFile `json:"kinds,omitempty"`
}

type trimFile struct {
	ManagedFields            *bool `json:"managedFields,omitempty"`
	LastAppliedConfiguration *bool `json:"lastAppliedConfiguration,omitempty"`
	EnvValueMaxLength        *int  `json:"envValueMaxLength,omitempty"`
}

type kindFile struct {
	Type          string      `json:"type"`
	Resource      string      `json:"resource,omitempty"`
	Enabled       *bool       `json:"enabled,omitempty"`
	Namespaces    []string    `json:"namespaces,omitempty"`
	LabelSelector string      `json:"labelSelector,omitempty"`
	Fields        fields.Spec `json:"fields,omitempty"`
}

func parseCollectFile(b []byte) (collectFile, error) {
	var f collectFile
	if err := yaml.UnmarshalStrict(b, &f); err != nil {
		return collectFile{}, err
	}
	return f, nil
}

// loadCollect builds the collection config from the built-in default, the file
// named by CORTEX_COLLECT_CONFIG, and the Kotlin agent's environment variables.
// Setting the same thing in a variable and in the file is an error rather than
// one silently winning.
func loadCollect(getenv func(string) string) (Collect, error) {
	merged, err := parseCollectFile(defaultCollectYAML)
	if err != nil {
		return Collect{}, fmt.Errorf("built-in collection config: %w", err)
	}

	var file collectFile
	if path := strings.TrimSpace(getenv(EnvCollectConfig)); path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			return Collect{}, fmt.Errorf("%s: %w", EnvCollectConfig, err)
		}
		if file, err = parseCollectFile(b); err != nil {
			return Collect{}, fmt.Errorf("%s (%s): %w", EnvCollectConfig, path, err)
		}
		if err := overlay(&merged, file); err != nil {
			return Collect{}, fmt.Errorf("%s (%s): %w", EnvCollectConfig, path, err)
		}
	}

	if err := applyLegacyEnv(&merged, file, getenv); err != nil {
		return Collect{}, err
	}
	return resolve(merged)
}

// overlay applies file on top of base. Kinds are matched by type.
func overlay(base *collectFile, file collectFile) error {
	if file.Namespace != nil {
		base.Namespace = file.Namespace
	}
	if file.Trim != nil {
		if file.Trim.ManagedFields != nil {
			base.Trim.ManagedFields = file.Trim.ManagedFields
		}
		if file.Trim.LastAppliedConfiguration != nil {
			base.Trim.LastAppliedConfiguration = file.Trim.LastAppliedConfiguration
		}
		if file.Trim.EnvValueMaxLength != nil {
			base.Trim.EnvValueMaxLength = file.Trim.EnvValueMaxLength
		}
	}

	seen := map[string]bool{}
	for i, k := range file.Kinds {
		if !collect.Known(collect.Kind(k.Type)) {
			return fmt.Errorf("kinds[%d]: type %q is not one Cortex accepts (%s)", i, k.Type, knownTypes())
		}
		if seen[k.Type] {
			return fmt.Errorf("kinds[%d]: type %s is listed twice", i, k.Type)
		}
		seen[k.Type] = true

		target := findKind(base, k.Type)
		if k.Resource != "" {
			target.Resource = k.Resource
		}
		if k.Enabled != nil {
			target.Enabled = k.Enabled
		}
		if k.Namespaces != nil {
			target.Namespaces = k.Namespaces
		}
		if k.LabelSelector != "" {
			target.LabelSelector = k.LabelSelector
		}
		if !k.Fields.IsZero() {
			target.Fields = k.Fields
		}
	}
	return nil
}

func findKind(f *collectFile, typ string) *kindFile {
	for i := range f.Kinds {
		if f.Kinds[i].Type == typ {
			return &f.Kinds[i]
		}
	}
	f.Kinds = append(f.Kinds, kindFile{Type: typ})
	return &f.Kinds[len(f.Kinds)-1]
}

// applyLegacyEnv honours the Kotlin agent's variables, so existing Helm values
// keep working.
func applyLegacyEnv(merged *collectFile, file collectFile, getenv func(string) string) error {
	conflict := func(env, key string) error {
		return fmt.Errorf("%s and %q in %s are both set; set only one", env, key, EnvCollectConfig)
	}

	if ns := getenv(EnvNamespace); ns != "" {
		if file.Namespace != nil {
			return conflict(EnvNamespace, "namespace")
		}
		merged.Namespace = &ns
	}

	fileTrim := file.Trim
	if fileTrim == nil {
		fileTrim = &trimFile{}
	}
	if strings.TrimSpace(getenv(EnvTrimManagedFields)) != "" {
		if fileTrim.ManagedFields != nil {
			return conflict(EnvTrimManagedFields, "trim.managedFields")
		}
		v, err := boolVar(getenv, EnvTrimManagedFields, true)
		if err != nil {
			return err
		}
		merged.Trim.ManagedFields = &v
	}
	if strings.TrimSpace(getenv(EnvTrimLastApplied)) != "" {
		if fileTrim.LastAppliedConfiguration != nil {
			return conflict(EnvTrimLastApplied, "trim.lastAppliedConfiguration")
		}
		v, err := boolVar(getenv, EnvTrimLastApplied, true)
		if err != nil {
			return err
		}
		merged.Trim.LastAppliedConfiguration = &v
	}
	if strings.TrimSpace(getenv(EnvTrimEnvValueMaxLength)) != "" {
		if fileTrim.EnvValueMaxLength != nil {
			return conflict(EnvTrimEnvValueMaxLength, "trim.envValueMaxLength")
		}
		v, err := intVar(getenv, EnvTrimEnvValueMaxLength, 0)
		if err != nil {
			return err
		}
		merged.Trim.EnvValueMaxLength = &v
	}
	return nil
}

// resolve validates the merged config and turns it into what the agent runs.
func resolve(f collectFile) (Collect, error) {
	if f.Trim == nil || f.Trim.ManagedFields == nil || f.Trim.LastAppliedConfiguration == nil || f.Trim.EnvValueMaxLength == nil {
		return Collect{}, fmt.Errorf("built-in collection config is missing a trim setting")
	}
	c := Collect{
		Trim: trim.Options{
			ManagedFields:            *f.Trim.ManagedFields,
			LastAppliedConfiguration: *f.Trim.LastAppliedConfiguration,
			EnvValueMaxLength:        *f.Trim.EnvValueMaxLength,
		},
		Fields: map[collect.Kind]*fields.Rules{},
	}
	namespace := ""
	if f.Namespace != nil {
		namespace = *f.Namespace
	}

	byType := map[string]kindFile{}
	for _, k := range f.Kinds {
		byType[k.Type] = k
	}
	for _, kind := range collect.Order {
		k, ok := byType[string(kind)]
		if !ok || k.Enabled == nil || !*k.Enabled {
			continue
		}
		if k.Resource != "" && k.Resource != collect.Resource(kind) {
			return Collect{}, fmt.Errorf("kind %s: resource must be %s, which is what Cortex parses, not %s", kind, collect.Resource(kind), k.Resource)
		}
		namespaces := k.Namespaces
		if len(namespaces) == 0 && namespace != "" {
			namespaces = []string{namespace}
		}
		for _, ns := range namespaces {
			if strings.TrimSpace(ns) == "" {
				return Collect{}, fmt.Errorf("kind %s: namespaces has an empty entry", kind)
			}
		}
		rules, err := fields.Compile(k.Fields, collect.Protected(kind))
		if err != nil {
			return Collect{}, fmt.Errorf("kind %s: fields: %w", kind, err)
		}
		if rules != nil {
			c.Fields[kind] = rules
		}
		c.Kinds = append(c.Kinds, collect.KindSpec{Kind: kind, Namespaces: namespaces, LabelSelector: k.LabelSelector})
	}
	if len(c.Kinds) == 0 {
		// A snapshot with no kinds would tell Cortex the cluster is empty and
		// clear everything it shows for it.
		return Collect{}, fmt.Errorf("every kind is disabled; enable at least one")
	}
	return c, nil
}

func knownTypes() string {
	names := make([]string, len(collect.Order))
	for i, k := range collect.Order {
		names[i] = string(k)
	}
	return strings.Join(names, ", ")
}
