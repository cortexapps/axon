package fields

import (
	"fmt"
	"sort"

	"github.com/cortexapps/axon/k8s-agent/internal/trim"
)

// Spec is one kind's field rules as configured.
type Spec struct {
	// Include, when set, keeps only these paths (plus the fields Cortex reads,
	// which are always kept).
	Include []string `json:"include,omitempty"`
	// Exclude removes these paths.
	Exclude []string `json:"exclude,omitempty"`
	// Truncate cuts string values at these paths to a maximum length, in
	// UTF-16 units like the built-in env value trim, and marks them.
	Truncate map[string]int `json:"truncate,omitempty"`
}

// IsZero reports whether the spec has no rules.
func (s Spec) IsZero() bool {
	return len(s.Include) == 0 && len(s.Exclude) == 0 && len(s.Truncate) == 0
}

// Rules are compiled field rules for one kind. A nil *Rules does nothing.
type Rules struct {
	include  [][]seg
	exclude  [][]seg
	truncate []truncateRule
}

type truncateRule struct {
	path   []seg
	maxLen int
}

// Compile checks s and compiles it. protected are paths Cortex reads for this
// kind: Include always keeps them, and an Exclude or Truncate that would remove
// or alter one is an error, so a configuration can't break what Cortex shows.
func Compile(s Spec, protected []string) (*Rules, error) {
	if s.IsZero() {
		return nil, nil
	}
	var guard [][]seg
	for _, p := range protected {
		segs, err := compilePath(p)
		if err != nil {
			return nil, fmt.Errorf("protected %w", err)
		}
		guard = append(guard, segs...)
	}

	r := &Rules{}
	if len(s.Include) > 0 {
		for _, p := range append(append([]string{}, s.Include...), protected...) {
			segs, err := compilePath(p)
			if err != nil {
				return nil, fmt.Errorf("include: %w", err)
			}
			r.include = append(r.include, segs...)
		}
	}
	for _, p := range s.Exclude {
		segs, err := compileRemoval("exclude", p, guard, protected)
		if err != nil {
			return nil, err
		}
		r.exclude = append(r.exclude, segs...)
	}
	// Sorted so the rules apply in the same order on every run.
	paths := make([]string, 0, len(s.Truncate))
	for p := range s.Truncate {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		maxLen := s.Truncate[p]
		if maxLen < 0 {
			return nil, fmt.Errorf("truncate %q: length must be 0 or more, but is %d", p, maxLen)
		}
		segs, err := compileRemoval("truncate", p, guard, protected)
		if err != nil {
			return nil, err
		}
		for _, sg := range segs {
			r.truncate = append(r.truncate, truncateRule{path: sg, maxLen: maxLen})
		}
	}
	return r, nil
}

// compileRemoval compiles an exclude or truncate path. Both must end in a field
// name and must not touch a protected path.
func compileRemoval(what, p string, guard [][]seg, protected []string) ([][]seg, error) {
	segs, err := compilePath(p)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	for _, s := range segs {
		if last := s[len(s)-1]; last.kind != segKey {
			return nil, fmt.Errorf("%s %q: must end in a field name", what, p)
		}
		for i, g := range guard {
			if coversPath(s, g) {
				return nil, fmt.Errorf("%s %q would change %s, which Cortex reads", what, p, protectedName(protected, i))
			}
		}
	}
	return segs, nil
}

// protectedName finds which configured protected path produced guard[i].
func protectedName(protected []string, i int) string {
	n := 0
	for _, p := range protected {
		segs, _ := compilePath(p)
		if i < n+len(segs) {
			return fmt.Sprintf("%q", p)
		}
		n += len(segs)
	}
	return "a field"
}

// Apply returns m with the rules applied. It edits m in place, except that
// Include builds a new map.
func (r *Rules) Apply(m map[string]any) map[string]any {
	if r == nil {
		return m
	}
	if len(r.include) > 0 {
		if kept, ok := keep(m, r.include); ok {
			m, _ = kept.(map[string]any)
		} else {
			m = map[string]any{}
		}
	}
	for _, p := range r.exclude {
		visit(m, p, func(parent map[string]any, key string) { delete(parent, key) })
	}
	for _, t := range r.truncate {
		visit(m, t.path, func(parent map[string]any, key string) {
			if s, ok := parent[key].(string); ok && !trim.IsTruncated(s, t.maxLen) {
				if cut, changed := trim.Truncate(s, t.maxLen); changed {
					parent[key] = cut
				}
			}
		})
	}
	return m
}

// visit calls fn for every map entry the path names. The path's last segment
// is a field name.
func visit(node any, p []seg, fn func(parent map[string]any, key string)) {
	if len(p) == 0 {
		return
	}
	switch p[0].kind {
	case segAnyDepth:
		visit(node, p[1:], fn)
		switch n := node.(type) {
		case map[string]any:
			for _, child := range n {
				visit(child, p, fn)
			}
		case []any:
			for _, child := range n {
				visit(child, p, fn)
			}
		}
	case segAnyIndex:
		if arr, ok := node.([]any); ok {
			for _, e := range arr {
				visit(e, p[1:], fn)
			}
		}
	case segKey:
		m, ok := node.(map[string]any)
		if !ok {
			return
		}
		v, ok := m[p[0].key]
		if !ok {
			return
		}
		if len(p) == 1 {
			fn(m, p[0].key)
			return
		}
		visit(v, p[1:], fn)
	}
}

// keep returns the parts of node the patterns name, with their ancestors, and
// whether anything matched. A pattern that ends at a node keeps all of it.
func keep(node any, patterns [][]seg) (any, bool) {
	var here, deep [][]seg
	queue := append([][]seg{}, patterns...)
	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]
		if len(p) == 0 {
			return node, true
		}
		if p[0].kind == segAnyDepth {
			deep = append(deep, p)
			queue = append(queue, p[1:])
			continue
		}
		here = append(here, p)
	}

	switch n := node.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, v := range n {
			next := append([][]seg{}, deep...)
			for _, p := range here {
				if p[0].kind == segKey && p[0].key == k {
					next = append(next, p[1:])
				}
			}
			if len(next) == 0 {
				continue
			}
			if kept, ok := keep(v, next); ok {
				out[k] = kept
			}
		}
		return out, len(out) > 0
	case []any:
		next := append([][]seg{}, deep...)
		for _, p := range here {
			if p[0].kind == segAnyIndex {
				next = append(next, p[1:])
			}
		}
		if len(next) == 0 {
			return nil, false
		}
		out := []any{}
		for _, e := range n {
			if kept, ok := keep(e, next); ok {
				out = append(out, kept)
			}
		}
		return out, len(out) > 0
	}
	return nil, false
}
