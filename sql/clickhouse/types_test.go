// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package clickhouse

import (
	"testing"

	"ariga.io/atlas/sql/internal/sqlx"
	"ariga.io/atlas/sql/schema"

	"github.com/stretchr/testify/require"
)

func TestCanonicalizeTypeNestedAliases(t *testing.T) {
	for _, tt := range []struct{ in, want string }{
		{"Map(String, VARCHAR)", "Map(String,String)"},
		{"Tuple(a VARCHAR, b INT)", "Tuple(a String,b Int32)"},
		{"Array(Tuple(a VARCHAR, b Map(String, INT)))", "Array(Tuple(a String,b Map(String,Int32)))"},
		{"Nested(x VARCHAR, y Array(INT))", "Nested(x String,y Array(Int32))"},
		{"Variant(INT, VARCHAR)", "Variant(Int32,String)"},
		{"AggregateFunction(quantiles(0.5, 0.9), INT)", "AggregateFunction(quantiles(0.5,0.9),Int32)"},
		{"SimpleAggregateFunction(sum, BIGINT)", "SimpleAggregateFunction(sum,Int64)"},
		{"Tuple(a Nullable(VARCHAR))", "Tuple(a Nullable(String))"},
		{"Decimal(10, 2)", "Decimal(10,2)"},
		{"Enum8('a' = 1, 'b' = 2)", "Enum8('a'=1,'b'=2)"},
	} {
		require.Equal(t, tt.want, canonicalizeType(tt.in), tt.in)
	}
}

func TestDiffNestedAliasedTypesNoChanges(t *testing.T) {
	from := evalTable(t, `
schema "s" {}
table "t" {
  schema = schema.s
  engine = MergeTree
  column "id" {
    type = UInt64
  }
  column "tup" {
    type = sql("Tuple(a VARCHAR, b INT)")
  }
  column "mp" {
    type = sql("Map(String, VARCHAR)")
  }
  column "nst" {
    type = sql("Nested(x VARCHAR, y Array(INT))")
  }
  column "arr" {
    type = sql("Array(Tuple(a VARCHAR, b Map(String, INT)))")
  }
  sort {
    columns = [column.id]
  }
}`)
	to := evalTable(t, `
schema "s" {}
table "t" {
  schema = schema.s
  engine = MergeTree
  column "id" {
    type = UInt64
  }
  column "tup" {
    type = sql("Tuple(a String, b Int32)")
  }
  column "mp" {
    type = sql("Map(String, String)")
  }
  column "nst" {
    type = sql("Nested(x String, y Array(Int32))")
  }
  column "arr" {
    type = sql("Array(Tuple(a String, b Map(String, Int32)))")
  }
  sort {
    columns = [column.id]
  }
}`)
	d := &sqlx.Diff{DiffDriver: &diff{conn: &conn{}}}
	changes, err := d.TableDiff(from, to)
	require.NoError(t, err)
	require.Empty(t, changes, "unexpected changes: %#v", changes)
	_ = schema.NoChange
}
