// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package clickhouse

import "strings"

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
