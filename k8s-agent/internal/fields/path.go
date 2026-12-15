// Package fields applies configured field rules (include, exclude, truncate) to
// a manifest's JSON tree.
//
// A path names fields in a manifest:
//
//	metadata.labels                          a field
//	spec.template.spec.containers[*].image   every element of an array
//	metadata.annotations["a.b/c"]            a key containing dots or slashes
//	**.containers[*].env                     at any depth
//	status.{replicas,readyReplicas}          alternatives
package fields

import (
	"encoding/json"
	"fmt"
	"strings"
)

type segKind int

const (
	segKey      segKind = iota // a named field
	segAnyIndex                // [*]: every element of an array
	segAnyDepth                // **: zero or more levels
)

type seg struct {
	kind segKind
	key  string
}

// compilePath expands {a,b} alternatives in path and parses each result.
func compilePath(path string) ([][]seg, error) {
	expanded, err := expandBraces(path)
	if err != nil {
		return nil, fmt.Errorf("path %q: %w", path, err)
	}
	out := make([][]seg, 0, len(expanded))
	for _, p := range expanded {
		segs, err := parse(p)
		if err != nil {
			return nil, fmt.Errorf("path %q: %w", path, err)
		}
		out = append(out, segs)
	}
	return out, nil
}

// expandBraces turns "a.{b,c}.d" into ["a.b.d", "a.c.d"]. Braces inside a
// quoted key are left alone, and braces don't nest.
func expandBraces(p string) ([]string, error) {
	inQuote := false
	for i := 0; i < len(p); i++ {
		c := p[i]
		if c == '\\' && inQuote {
			i++
			continue
		}
		if c == '"' {
			inQuote = !inQuote
			continue
		}
		if inQuote {
			continue
		}
		if c == '}' {
			return nil, fmt.Errorf("unmatched }")
		}
		if c != '{' {
			continue
		}
		end := strings.IndexByte(p[i:], '}')
		if end < 0 {
			return nil, fmt.Errorf("unmatched {")
		}
		inner := p[i+1 : i+end]
		if strings.ContainsAny(inner, "{\"") {
			return nil, fmt.Errorf("braces can't nest or hold quoted keys")
		}
		var out []string
		for _, alt := range strings.Split(inner, ",") {
			alt = strings.TrimSpace(alt)
			if alt == "" {
				return nil, fmt.Errorf("empty alternative in {%s}", inner)
			}
			rest, err := expandBraces(p[:i] + alt + p[i+end+1:])
			if err != nil {
				return nil, err
			}
			out = append(out, rest...)
		}
		return out, nil
	}
	if inQuote {
		return nil, fmt.Errorf("unterminated quoted key")
	}
	return []string{p}, nil
}

func parse(path string) ([]seg, error) {
	var segs []seg
	expectSegment := true
	for i := 0; i < len(path); {
		switch {
		case path[i] == '.':
			if expectSegment {
				return nil, fmt.Errorf("empty field name at position %d", i)
			}
			expectSegment = true
			i++
		case strings.HasPrefix(path[i:], "[*]"):
			if len(segs) == 0 {
				return nil, fmt.Errorf("[*] must follow a field")
			}
			segs = append(segs, seg{kind: segAnyIndex})
			expectSegment = false
			i += 3
		case path[i] == '[':
			key, n, err := quotedKey(path[i:])
			if err != nil {
				return nil, err
			}
			segs = append(segs, seg{kind: segKey, key: key})
			expectSegment = false
			i += n
		default:
			if !expectSegment {
				return nil, fmt.Errorf("expected . or [ at position %d", i)
			}
			j := i
			for j < len(path) && path[j] != '.' && path[j] != '[' {
				j++
			}
			name := path[i:j]
			switch {
			case name == "**":
				segs = append(segs, seg{kind: segAnyDepth})
			case strings.ContainsAny(name, "*{}\" "):
				return nil, fmt.Errorf("field name %q: use [*] for arrays, ** for any depth, and [\"...\"] for keys with special characters", name)
			default:
				segs = append(segs, seg{kind: segKey, key: name})
			}
			expectSegment = false
			i = j
		}
	}
	if expectSegment {
		return nil, fmt.Errorf("path is empty or ends with a dot")
	}
	return segs, nil
}

// quotedKey reads ["..."] at the start of s and returns the key and the number
// of bytes consumed.
func quotedKey(s string) (string, int, error) {
	if len(s) < 2 || s[1] != '"' {
		return "", 0, fmt.Errorf(`a key in brackets must be quoted, like ["a.b/c"], or be [*]`)
	}
	for j := 2; j < len(s); j++ {
		switch s[j] {
		case '\\':
			j++
		case '"':
			if j+1 >= len(s) || s[j+1] != ']' {
				return "", 0, fmt.Errorf("expected ] after quoted key")
			}
			var key string
			if err := json.Unmarshal([]byte(s[1:j+1]), &key); err != nil {
				return "", 0, fmt.Errorf("bad quoted key: %w", err)
			}
			return key, j + 2, nil
		}
	}
	return "", 0, fmt.Errorf("unterminated quoted key")
}

// match reports whether pattern p matches the concrete path c. In c, [*]
// stands for "an element of this array" and matches only a [*] in p.
func match(p, c []seg) bool {
	if len(p) == 0 {
		return len(c) == 0
	}
	if p[0].kind == segAnyDepth {
		for i := 0; i <= len(c); i++ {
			if match(p[1:], c[i:]) {
				return true
			}
		}
		return false
	}
	if len(c) == 0 || p[0].kind != c[0].kind {
		return false
	}
	if p[0].kind == segKey && p[0].key != c[0].key {
		return false
	}
	return match(p[1:], c[1:])
}

// coversPath reports whether pattern p matches c or one of its ancestors, that
// is, whether removing what p matches would remove c.
func coversPath(p, c []seg) bool {
	for i := 1; i <= len(c); i++ {
		if match(p, c[:i]) {
			return true
		}
	}
	return false
}
