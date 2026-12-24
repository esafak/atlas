// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package clickhouse

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSplitQualifiedIdent(t *testing.T) {
	for _, tt := range []struct {
		in      string
		want    []string
		wantErr string
	}{
		{in: "users", want: []string{"users"}},
		{in: "demo.users", want: []string{"demo", "users"}},
		{in: "`demo`.`users`", want: []string{"demo", "users"}},
		{in: "`a.b`", want: []string{"a.b"}},
		{in: "`a`.`b`", want: []string{"a", "b"}},
		{in: "`a``b`.`c`", want: []string{"a`b", "c"}},
		{in: "`a\\`b`.`c`", want: []string{"a`b", "c"}},
		{in: "`a\\\\b`", want: []string{`a\b`}},
		{in: "`a\\tb`", want: []string{"a\tb"}},
		{in: "a . b", want: []string{"a", "b"}},
		{in: "\"a\\\"b\"", want: []string{`a"b`}},
		{in: "\"a.b\".\"c\"", want: []string{"a.b", "c"}},
		{in: "a.", wantErr: "empty identifier component"},
		{in: "a..b", wantErr: "empty identifier component"},
		{in: "`a", wantErr: "unclosed quoted identifier"},
		{in: "a.`b`c", wantErr: "invalid qualified identifier"},
	} {
		got, err := splitQualifiedIdent(tt.in)
		if tt.wantErr != "" {
			require.ErrorContains(t, err, tt.wantErr, "input: %q", tt.in)
			continue
		}
		require.NoError(t, err, "input: %q", tt.in)
		require.Equal(t, tt.want, got, "input: %q", tt.in)
	}
}

func TestCanonicalMVTarget(t *testing.T) {
	for _, tt := range []struct {
		in, schema, want string
		wantErr          string
	}{
		{in: "users", schema: "demo", want: "users"},
		{in: "demo.users", schema: "demo", want: "users"},
		{in: "`demo`.`users`", schema: "demo", want: "users"},
		{in: "other.users", schema: "demo", want: "other.users"},
		{in: "`other`.`users`", schema: "demo", want: "other.users"},
		{in: "other.db.users", schema: "demo", wantErr: "expected [database.]table"},
		{in: "`a.b`", schema: "demo", want: "`a.b`"},
		{in: "`a.b`.`c`", schema: "demo", want: "`a.b`.c"},
		{in: "`a`.`b`", schema: "demo", want: "a.b"},
		{in: "`a\\\\b`", schema: "demo", want: "`a\\\\b`"},
		{in: "`a\\`b`", schema: "demo", want: "`a``b`"},
		{in: "`a\\tb`", schema: "demo", want: "`a\\tb`"},
	} {
		got, err := canonicalMVTarget(tt.in, tt.schema)
		if tt.wantErr != "" {
			require.ErrorContains(t, err, tt.wantErr, "input: %q", tt.in)
			continue
		}
		require.NoError(t, err, "input: %q", tt.in)
		require.Equal(t, tt.want, got, "input: %q", tt.in)
	}
	got, err := canonicalMVTargetParts([]string{"a.b", "t"}, "other")
	require.NoError(t, err)
	require.Equal(t, "`a.b`.t", got)
}

func TestQualifiedIdentQuoteRoundTrip(t *testing.T) {
	for _, name := range []string{"a\\b", "a`b", `a"b`, "a.b", "a\\`b", "a\tb", "a\nb"} {
		q := quoteTargetIdent(name)
		got, next, err := parseQuotedIdentAt(q, 0)
		require.NoError(t, err, "name: %q, quoted: %q", name, q)
		require.Equal(t, name, got, "quoted: %q", q)
		require.Equal(t, len(q), next)
		parts, err := splitQualifiedIdent(joinQualifiedIdent([]string{name}))
		require.NoError(t, err, "quoted: %q", q)
		require.Equal(t, []string{name}, parts)
		parts, _, err = parseQualifiedIdentPrefix("  " + quoteTargetIdent(name) + " ENGINE")
		require.NoError(t, err)
		require.Equal(t, []string{name}, parts)
	}
}

func TestCanonicalLifetime(t *testing.T) {
	for _, tt := range []struct {
		name     string
		in       *Lifetime
		min, max int
		wantErr  string
	}{
		{name: "nil", in: nil, min: 0, max: 0},
		{name: "empty", in: &Lifetime{}, min: 0, max: 0},
		{name: "zero", in: &Lifetime{Min: 0, Max: 0, SetMin: true, SetMax: true}, min: 0, max: 0},
		{name: "max only", in: &Lifetime{Max: 300, SetMax: true}, min: 0, max: 300},
		{name: "both", in: &Lifetime{Min: 10, Max: 300, SetMin: true, SetMax: true}, min: 10, max: 300},
		{name: "programmatic scalar ignores min", in: &Lifetime{Min: 10, Max: 300}, min: 0, max: 300},
		{name: "programmatic zero max ignores min", in: &Lifetime{Min: 10, Max: 0}, min: 0, max: 0},
		{name: "min only", in: &Lifetime{Min: 300, SetMin: true}, wantErr: "min requires max"},
		{name: "zero min only", in: &Lifetime{Min: 0, SetMin: true}, wantErr: "min requires max"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			min, max, err := canonicalLifetime(tt.in)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.min, min)
			require.Equal(t, tt.max, max)
		})
	}
	require.True(t, lifetimesEqual(nil, &Lifetime{}))
	require.True(t, lifetimesEqual(nil, &Lifetime{SetMin: true, SetMax: true}))
	require.True(t, lifetimesEqual(&Lifetime{Max: 300, SetMax: true}, &Lifetime{Min: 0, Max: 300, SetMin: true, SetMax: true}))
	require.False(t, lifetimesEqual(&Lifetime{Max: 300, SetMax: true}, &Lifetime{Min: 0, Max: 301, SetMin: true, SetMax: true}))
}

func TestStripSchemaQualifier(t *testing.T) {
	for _, tt := range []struct {
		in, schema, want string
	}{
		{"SELECT id FROM demo.users", "demo", "SELECT id FROM users"},
		{"SELECT id FROM `demo`.`users` JOIN demo.orders ON 1", "demo", "SELECT id FROM `users` JOIN orders ON 1"},
		{"SELECT 'demo.users' FROM other.users", "demo", "SELECT 'demo.users' FROM other.users"},
		{"SELECT id FROM x.demo.users", "demo", "SELECT id FROM x.demo.users"},
		{"SELECT id FROM CASE WHEN 1 THEN demo.users END", "demo", "SELECT id FROM CASE WHEN 1 THEN users END"},
		{"SELECT $tag$demo.users$tag$ FROM demo.users", "demo", "SELECT $tag$demo.users$tag$ FROM users"},
	} {
		require.Equal(t, tt.want, stripSchemaQualifier(tt.in, tt.schema))
	}
}
