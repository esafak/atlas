// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package clickhouse

import (
	"fmt"
	"strings"

	"ariga.io/atlas/sql/clickhouse/internal/chparse"
)

// stripSchemaQualifier removes references qualified with the given schema
// name from a SQL expression outside quoted strings. ClickHouse expands view
// definitions to fully qualified table names (e.g. SELECT * FROM db.t),
// while Atlas schema documents refer to same-schema tables unqualified.
func stripSchemaQualifier(expr, schema string) string {
	if schema == "" || expr == "" {
		return expr
	}
	var b strings.Builder
	changed := false
	for i := 0; i < len(expr); {
		c := expr[i]
		switch {
		case c == '\'' || c == '"' || c == '`':
			if c == '`' || c == '"' {
				if j := matchQuotedIdent(expr, i, schema); j > 0 {
					i = j
					changed = true
					continue
				}
			}
			i = copyQuoted(&b, expr, i)
		case c == '$':
			if j := copyHeredoc(&b, expr, i); j > i {
				i = j
				continue
			}
			b.WriteByte(c)
			i++
		case (c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) &&
			(i == 0 || (!isIdentByte(expr[i-1]) && expr[i-1] != '.')) &&
			strings.HasPrefix(expr[i:], schema) &&
			i+len(schema) < len(expr) && expr[i+len(schema)] == '.':
			i += len(schema) + 1
			changed = true
		default:
			b.WriteByte(c)
			i++
		}
	}
	if !changed {
		return expr
	}
	return b.String()
}

// matchQuotedIdent matches `schema`. or "schema". at position i and returns
// the index after the dot, or -1.
func matchQuotedIdent(expr string, i int, schema string) int {
	q := expr[i]
	if i+1+len(schema) >= len(expr) {
		return -1
	}
	if expr[i+1:i+1+len(schema)] != schema || expr[i+1+len(schema)] != q {
		return -1
	}
	j := i + 2 + len(schema)
	if j < len(expr) && expr[j] == '.' {
		return j + 1
	}
	return -1
}

func copyQuoted(b *strings.Builder, s string, i int) int {
	q := s[i]
	b.WriteByte(q)
	i++
	for i < len(s) {
		c := s[i]
		b.WriteByte(c)
		if c == '\\' && i+1 < len(s) {
			i++
			b.WriteByte(s[i])
			i++
			continue
		}
		if c == q {
			if i+1 < len(s) && s[i+1] == q {
				i++
				b.WriteByte(s[i])
				i++
				continue
			}
			return i + 1
		}
		i++
	}
	return i
}

func copyHeredoc(b *strings.Builder, s string, i int) int {
	// Minimal heredoc support: $tag$...$tag$.
	j := i + 1
	for j < len(s) && (s[j] == '_' || (s[j] >= 'a' && s[j] <= 'z') || (s[j] >= 'A' && s[j] <= 'Z') || (s[j] >= '0' && s[j] <= '9')) {
		j++
	}
	if j >= len(s) || s[j] != '$' || j == i+1 {
		return i
	}
	tag := s[i : j+1]
	end := strings.Index(s[j+1:], tag)
	if end < 0 {
		return i
	}
	n := j + 1 + end + len(tag)
	b.WriteString(s[i:n])
	return n
}

func isIdentByte(c byte) bool {
	return c == '_' || c == '$' || (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// splitQualifiedIdent splits a ClickHouse qualified identifier into unquoted
// components. Components are separated at dots outside quoted parts, so `a.b`
// is a single identifier while `a`.`b` has two components.
func splitQualifiedIdent(s string) ([]string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, fmt.Errorf("empty identifier")
	}
	var parts []string
	for {
		s = strings.TrimSpace(s)
		if s == "" {
			return nil, fmt.Errorf("empty identifier component in qualified name")
		}
		v, rest, err := parseIdentComponent(s)
		if err != nil {
			return nil, err
		}
		if v == "" {
			return nil, fmt.Errorf("empty identifier component in qualified name")
		}
		parts = append(parts, v)
		rest = strings.TrimSpace(rest)
		if rest == "" {
			return parts, nil
		}
		if rest[0] != '.' {
			return nil, fmt.Errorf("invalid qualified identifier near %q", rest)
		}
		s = rest[1:]
	}
}

func parseIdentComponent(s string) (value, rest string, err error) {
	if s[0] == '`' || s[0] == '"' {
		q := s[0]
		var b strings.Builder
		for i := 1; i < len(s); i++ {
			c := s[i]
			switch {
			case c == '\\' && i+1 < len(s):
				i++
				b.WriteByte(s[i])
			case c == q:
				if i+1 < len(s) && s[i+1] == q {
					i++
					b.WriteByte(q)
					continue
				}
				return b.String(), s[i+1:], nil
			default:
				b.WriteByte(c)
			}
		}
		return "", "", fmt.Errorf("unclosed quoted identifier %q", s)
	}
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '.':
			v := strings.TrimSpace(s[:i])
			if v == "" {
				return "", "", fmt.Errorf("empty identifier component in qualified name")
			}
			if strings.ContainsAny(v, " \t\r\n") {
				return "", "", fmt.Errorf("invalid identifier component %q", s[:i])
			}
			return v, s[i:], nil
		case '`', '"':
			return "", "", fmt.Errorf("invalid identifier component %q", s)
		}
	}
	v := strings.TrimSpace(s)
	if v == "" || strings.ContainsAny(v, " \t\r\n") {
		return "", "", fmt.Errorf("invalid identifier component %q", s)
	}
	return v, "", nil
}

// joinQualifiedIdent formats identifier components in a canonical, unambiguous
// form: simple identifiers stay unquoted, and others are backtick-quoted.
func joinQualifiedIdent(parts []string) string {
	out := make([]string, len(parts))
	for i, p := range parts {
		if chparse.IsSimpleIdent(p) {
			out[i] = p
		} else {
			out[i] = chparse.QuoteIdent(p)
		}
	}
	return strings.Join(out, ".")
}

// canonicalMVTarget normalizes a materialized view TO target relative to its
// schema. Same-schema targets are stored unqualified; cross-database targets
// keep their database qualifier.
func canonicalMVTarget(s, schemaName string) (string, error) {
	parts, err := splitQualifiedIdent(s)
	if err != nil {
		return "", err
	}
	return canonicalMVTargetParts(parts, schemaName)
}

func canonicalMVTargetParts(parts []string, schemaName string) (string, error) {
	switch len(parts) {
	case 1:
	case 2:
		if schemaName != "" && parts[0] == schemaName {
			parts = parts[1:]
		}
	default:
		return "", fmt.Errorf("expected [database.]table, got %q", strings.Join(parts, "."))
	}
	for _, p := range parts {
		if p == "" {
			return "", fmt.Errorf("empty identifier component in target")
		}
	}
	return joinQualifiedIdent(parts), nil
}

// canonicalLifetime returns the effective dictionary lifetime bounds. A nil
// lifetime, an empty block and zero bounds all represent the same zero
// lifetime. ClickHouse only accepts LIFETIME(n) and LIFETIME(MIN m MAX n), so
// a min bound without max is rejected.
func canonicalLifetime(l *Lifetime) (min, max int, err error) {
	if l == nil {
		return 0, 0, nil
	}
	switch {
	case l.SetMin && !l.SetMax:
		return 0, 0, fmt.Errorf("lifetime min requires max")
	case !l.SetMin && l.SetMax:
		return 0, l.Max, nil
	case l.SetMin && l.SetMax:
		return l.Min, l.Max, nil
	case l.Min == 0 && l.Max == 0:
		return 0, 0, nil
	default:
		return l.Min, l.Max, nil
	}
}
