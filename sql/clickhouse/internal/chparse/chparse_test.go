// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package chparse

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseDictionaryLifetime(t *testing.T) {
	for _, tt := range []struct {
		expr           string
		min, max       int
		setMin, setMax bool
	}{
		{expr: "300", min: 0, max: 300, setMin: true, setMax: true},
		{expr: "MIN 0 MAX 300", min: 0, max: 300, setMin: true, setMax: true},
		{expr: "MIN 5 MAX 300", min: 5, max: 300, setMin: true, setMax: true},
		{expr: "0", min: 0, max: 0, setMin: true, setMax: true},
	} {
		ddl := "CREATE DICTIONARY db.d (`id` UInt64) PRIMARY KEY id SOURCE(CLICKHOUSE(TABLE 't')) LAYOUT(HASH()) LIFETIME(" + tt.expr + ")"
		d, err := ParseCreateDictionary(ddl)
		require.NoError(t, err, "expr: %s", tt.expr)
		require.True(t, d.HasLifetime, "expr: %s", tt.expr)
		require.Equal(t, tt.min, d.LifetimeMin, "expr: %s", tt.expr)
		require.Equal(t, tt.max, d.LifetimeMax, "expr: %s", tt.expr)
		require.Equal(t, tt.setMin, d.SetMin, "expr: %s", tt.expr)
		require.Equal(t, tt.setMax, d.SetMax, "expr: %s", tt.expr)
	}
}

func TestParseCreateTable(t *testing.T) {
	ddl := "CREATE TABLE db.events\n(\n" +
		"    `id` UInt64,\n" +
		"    `name` String DEFAULT 'x' COMMENT 'the name' CODEC(ZSTD(3)) TTL ts + INTERVAL 1 DAY,\n" +
		"    `payload` Array(Tuple(String, UInt8)) MATERIALIZED tuple('a', 1),\n" +
		"    `ts` DateTime64(3, 'UTC'),\n" +
		"    INDEX idx_name name TYPE bloom_filter(0.01) GRANULARITY 4 COMMENT 'idx comment',\n" +
		"    PROJECTION p1 (SELECT id ORDER BY id),\n" +
		"    CONSTRAINT c1 CHECK id > 0\n" +
		")\n" +
		"ENGINE = ReplicatedMergeTree('/clickhouse/tables/{shard}/events', '{replica}')\n" +
		"PARTITION BY toYYYYMM(ts)\n" +
		"PRIMARY KEY (id, name)\n" +
		"ORDER BY (id, name, ts)\n" +
		"SAMPLE BY intHash32(id)\n" +
		"TTL ts + INTERVAL 90 DAY DELETE\n" +
		"SETTINGS index_granularity = 8192, storage_policy = 'default'\n" +
		"COMMENT 'events table'"
	got, err := ParseCreateTable(ddl)
	require.NoError(t, err)
	require.Equal(t, "db.events", got.Name)
	require.Equal(t, "ReplicatedMergeTree", got.Engine)
	require.Equal(t, "ReplicatedMergeTree('/clickhouse/tables/{shard}/events', '{replica}')", got.EngineExpr)
	require.Len(t, got.Columns, 4)
	require.Equal(t, "id", got.Columns[0].Name)
	require.Equal(t, "UInt64", got.Columns[0].Type)
	require.Equal(t, "name", got.Columns[1].Name)
	require.Equal(t, "String", got.Columns[1].Type)
	require.Equal(t, "DEFAULT", got.Columns[1].DefaultKind)
	require.Equal(t, "'x'", got.Columns[1].DefaultExpr)
	require.Equal(t, "the name", got.Columns[1].Comment)
	require.Equal(t, "ZSTD(3)", got.Columns[1].Codec)
	require.Equal(t, "ts + INTERVAL 1 DAY", got.Columns[1].TTL)
	require.Equal(t, "Array(Tuple(String, UInt8))", got.Columns[2].Type)
	require.Equal(t, "MATERIALIZED", got.Columns[2].DefaultKind)
	require.Equal(t, "tuple('a', 1)", got.Columns[2].DefaultExpr)
	require.Equal(t, "DateTime64(3, 'UTC')", got.Columns[3].Type)

	require.Len(t, got.Indexes, 1)
	require.Equal(t, "idx_name", got.Indexes[0].Name)
	require.Equal(t, "name", got.Indexes[0].Expr)
	require.Equal(t, "bloom_filter(0.01)", got.Indexes[0].Type)
	require.Equal(t, 4, got.Indexes[0].Granularity)
	require.Equal(t, "idx comment", got.Indexes[0].Comment)
	require.Len(t, got.Projections, 1)
	require.Equal(t, "p1", got.Projections[0].Name)
	require.Equal(t, "SELECT id ORDER BY id", got.Projections[0].Query)
	require.Len(t, got.Checks, 1)
	require.Equal(t, "c1", got.Checks[0].Name)
	require.Equal(t, "id > 0", got.Checks[0].Expr)

	require.Equal(t, "toYYYYMM(ts)", got.PartitionBy)
	require.Equal(t, []string{"id", "name"}, got.PrimaryKey)
	require.Equal(t, "(id, name)", got.PrimaryKeyRaw)
	require.Equal(t, []string{"id", "name", "ts"}, got.OrderBy)
	require.Equal(t, "intHash32(id)", got.SampleBy)
	require.Equal(t, "ts + INTERVAL 90 DAY DELETE", got.TTL)
	require.Equal(t, []Setting{{"index_granularity", "8192"}, {"storage_policy", "'default'"}}, got.Settings)
	require.Equal(t, "events table", got.Comment)
}

func TestParseEngineFull(t *testing.T) {
	got, err := ParseEngineFull("MergeTree ORDER BY (a, b)")
	require.NoError(t, err)
	require.Equal(t, "MergeTree", got.Engine)
	require.Equal(t, "MergeTree", got.EngineExpr)
	require.Equal(t, []string{"a", "b"}, got.OrderBy)
	require.False(t, got.HasPrimaryKey)

	got, err = ParseEngineFull("MergeTree() ORDER BY tuple()")
	require.NoError(t, err)
	require.Equal(t, "MergeTree", got.Engine)
	require.Equal(t, "MergeTree()", got.EngineExpr)
	require.Equal(t, []string{"tuple()"}, got.OrderBy)
}

func TestSplitTopLevel(t *testing.T) {
	parts := SplitTopLevel("a, tuple(b, c), 'x,y', `a,b`, Map(String, UInt64)", ',')
	require.Equal(t, []string{"a", " tuple(b, c)", " 'x,y'", " `a,b`", " Map(String, UInt64)"}, parts)
}

func TestParseColumnEscapes(t *testing.T) {
	ddl := "CREATE TABLE t (`a``b` String COMMENT 'it''s' DEFAULT 'x\\'y', c Int32 EPHEMERAL 1) ENGINE = Memory"
	got, err := ParseCreateTable(ddl)
	require.NoError(t, err)
	require.Len(t, got.Columns, 2)
	require.Equal(t, "a`b", got.Columns[0].Name)
	require.Equal(t, "it's", got.Columns[0].Comment)
	require.Equal(t, "'x\\'y'", got.Columns[0].DefaultExpr)
	require.Equal(t, "EPHEMERAL", got.Columns[1].DefaultKind)
	require.Equal(t, "1", got.Columns[1].DefaultExpr)
}

func TestParseCreateTableNoParens(t *testing.T) {
	got, err := ParseCreateTable("CREATE TABLE IF NOT EXISTS t ENGINE = Memory AS SELECT 1")
	require.NoError(t, err)
	require.Equal(t, "t", got.Name)
	require.Equal(t, "Memory", got.Engine)
	require.Equal(t, "SELECT 1", got.AsSelect)
}

func TestUnquoteAndQuoteIdent(t *testing.T) {
	require.Equal(t, "a`b", UnquoteIdent("`a``b`"))
	require.Equal(t, "x", UnquoteIdent(`"x"`))
	require.Equal(t, "`a``b`", QuoteIdent("a`b"))
	require.True(t, IsSimpleIdent("_x1"))
	require.False(t, IsSimpleIdent("1x"))
}
