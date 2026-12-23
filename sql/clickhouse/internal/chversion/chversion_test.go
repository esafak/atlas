// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package chversion

import (
	"context"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestParse(t *testing.T) {
	for _, tt := range []struct {
		in   string
		want string
		err  bool
	}{
		{in: "26.3", want: "26.3"},
		{in: "v26.8.73.10-lts", want: "26.8.73.10"},
		{in: "26.12.4.14-stable", want: "26.12.4.14"},
		{in: "26.12.4.14", want: "26.12.4.14"},
		{in: "26.3.1.1-STABLE", want: "26.3.1.1"},
		{in: "27.1", want: "27.1"},
		{in: "", err: true},
		{in: "26", err: true},
		{in: "26.13.0.0-unknown", err: true},
		{in: "26.0", err: true},
		{in: "26.x.1", err: true},
		{in: "26.3.1.2.3", err: true},
	} {
		t.Run(tt.in, func(t *testing.T) {
			got, err := Parse(tt.in)
			if tt.err {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, string(got))
			p, err := ParseVersion(tt.in)
			require.NoError(t, err)
			require.NotEmpty(t, p.Raw)
		})
	}
}

func TestCompare(t *testing.T) {
	tests := []struct {
		a, b string
		want int
	}{
		{"26.3", "26.3", 0},
		{"26.3.1", "26.3", 1},
		{"26.3", "26.3.1", -1},
		{"26.3.83.10", "26.3.83.10", 0},
		{"26.3.83", "26.3.83.10", 0}, // build is ignored
		{"26.4", "26.3", 1},
		{"26.3", "26.4", -1},
		{"26.8.73.10", "26.12.4.14", -1},
		{"26.12.4.14", "26.8.73.10", 1},
		{"27.1", "26.12", 1},
	}
	for _, tt := range tests {
		t.Run(tt.a+"_"+tt.b, func(t *testing.T) {
			require.Equal(t, tt.want, V(tt.a).Compare(tt.b))
		})
	}
	require.True(t, V("26.12.4.14").GTE("26.3"))
	require.False(t, V("26.2.9").GTE("26.3"))
	require.True(t, V("26.2.9").LT("26.3"))
	require.False(t, V("26.12").LT("26.12"))
}

func TestSupports(t *testing.T) {
	c := Capability{Name: "test", Min: "26.8", Doc: "https://example.com"}
	require.False(t, V("26.3.83.10").Supports(c))
	require.True(t, V("26.8.0.0").Supports(c))
	require.True(t, V("26.12.4.14").Supports(c))
	// No dead entries: registry only contains capabilities inside the supported range.
	for _, c := range Capabilities() {
		require.True(t, c.Min.GTE(MinSupported.String()), "capability %s below min supported", c.Name)
	}
	require.True(t, V("26.12.4.14").LineGTE("26.12"))
	require.True(t, V("26.12.4.14").LineEQ("26.12"))
	require.False(t, V("26.12.4.14").LineGTE("27.1"))
	require.True(t, V("26.3").LineGTE(MinSupported.String()))
	require.True(t, V("26.12.4.14").LineEQ(LatestVerified.String()))
}

func TestProber(t *testing.T) {
	db, m, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	p := NewProber(db, "26.8")
	m.ExpectQuery("SELECT count\\(\\) FROM system.settings WHERE name = \\?").
		WithArgs("allow_experimental_json_type").
		WillReturnRows(sqlmock.NewRows([]string{"count()"}).AddRow(1))
	ok, err := p.HasSetting(context.Background(), "allow_experimental_json_type")
	require.NoError(t, err)
	require.True(t, ok)
	// Cached: no second query expected.
	ok, err = p.HasSetting(context.Background(), "allow_experimental_json_type")
	require.NoError(t, err)
	require.True(t, ok)

	m.ExpectQuery("SELECT count\\(\\) FROM system.functions WHERE name = \\?").
		WithArgs("nonexistent").
		WillReturnRows(sqlmock.NewRows([]string{"count()"}).AddRow(0))
	ok, err = p.HasFunction(context.Background(), "nonexistent")
	require.NoError(t, err)
	require.False(t, ok)

	m.ExpectQuery("SELECT count\\(\\) FROM system.table_engines WHERE name = \\?").
		WithArgs("MergeTree").
		WillReturnRows(sqlmock.NewRows([]string{"count()"}).AddRow(1))
	ok, err = p.HasTableEngine(context.Background(), "MergeTree")
	require.NoError(t, err)
	require.True(t, ok)

	m.ExpectQuery("SELECT count\\(\\) FROM system.data_type_families WHERE name = \\?").
		WithArgs("UInt64").
		WillReturnRows(sqlmock.NewRows([]string{"count()"}).AddRow(1))
	ok, err = p.HasDataType(context.Background(), "UInt64")
	require.NoError(t, err)
	require.True(t, ok)

	_, err = p.Has(context.Background(), "unknown", "x")
	require.Error(t, err)
	require.NoError(t, m.ExpectationsWereMet())
}
