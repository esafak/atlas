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

const testHCL = `
schema "demo" {
  engine = Atomic
}

table "users" {
  schema = schema.demo
  engine = MergeTree
  column "id" {
    null = false
    type = UInt64
  }
  column "name" {
    null = true
    type = String
    default = sql("'x'")
    codec = sql("ZSTD(3)")
    ttl = sql("ts + INTERVAL 1 DAY")
    comment = "name column"
  }
  primary_key {
    columns = [column.id]
  }
  sort {
    columns = [column.id, column.name]
  }
  index "idx_name" {
    type = minmax
    granularity = 4
    on {
      expr = "name"
    }
    comment = "idx comment"
  }
  settings = {
    index_granularity = 4096
  }
  ttl = sql("ts + INTERVAL 1 DAY")
  comment = "users table"
}

view "v_users" {
  schema = schema.demo
  as = "SELECT id FROM users"
}

materialized "mv_users" {
  schema = schema.demo
  as = "SELECT id FROM users"
  engine = MergeTree
  populate = true
}

dictionary "user_names" {
  schema = schema.demo
  source = sql("CLICKHOUSE(TABLE 'users')")
  layout = sql("HASH()")
  key "id" {
    type = UInt64
  }
  attribute "name" {
    type = String
  }
  lifetime {
    min = 0
    max = 100
  }
}
`

func TestCodecEvalAndMarshal(t *testing.T) {
	r := &schema.Realm{}
	require.NoError(t, EvalHCLBytes([]byte(testHCL), r, nil))
	require.Len(t, r.Schemas, 1)
	s := r.Schemas[0]
	require.Equal(t, "demo", s.Name)
	if e, ok := attrOr[*Engine](s.Attrs); ok {
		// Atomic is the default database engine and is not stored as an attribute.
		t.Fatalf("unexpected schema engine %v", e)
	}
	require.Len(t, s.Tables, 1)
	tbl := s.Tables[0]
	require.Equal(t, "users", tbl.Name)
	require.Len(t, tbl.Columns, 2)
	id, _ := tbl.Column("id")
	require.False(t, id.Type.Null)
	require.Equal(t, "UInt64", columnTypeFull(id))
	name, _ := tbl.Column("name")
	require.True(t, name.Type.Null)
	require.Equal(t, "Nullable(String)", columnTypeFull(name))
	require.Equal(t, "'x'", exprString(name.Default))
	require.Equal(t, "name column", commentOf(name.Attrs))
	codec, ok := attrOr[*ColumnCodec](name.Attrs)
	require.True(t, ok)
	require.Equal(t, "ZSTD(3)", codec.X)
	ck, ok := attrOr[*ColumnTTL](name.Attrs)
	require.True(t, ok)
	require.Equal(t, "ts + INTERVAL 1 DAY", ck.X)
	require.Equal(t, "users table", commentOf(tbl.Attrs))
	require.NotNil(t, tbl.PrimaryKey)
	require.Len(t, tbl.PrimaryKey.Parts, 1)
	require.Equal(t, "id", tbl.PrimaryKey.Parts[0].C.Name)
	ob, ok := attrOr[*OrderBy](tbl.Attrs)
	require.True(t, ok)
	require.Len(t, ob.Parts, 2)
	require.Equal(t, "name", ob.Parts[1].C.Name)
	require.Len(t, tbl.Indexes, 1)
	idx := tbl.Indexes[0]
	require.Equal(t, "idx_name", idx.Name)
	it, _ := attrOr[*IndexType](idx.Attrs)
	require.Equal(t, "minmax", it.T)
	g, _ := attrOr[*Granularity](idx.Attrs)
	require.Equal(t, 4, g.N)
	require.Equal(t, "name", exprString(idx.Parts[0].X))
	require.Equal(t, "idx comment", commentOf(idx.Attrs))
	st, ok := attrOr[*Settings](tbl.Attrs)
	require.True(t, ok)
	require.Equal(t, []Setting{{Key: "index_granularity", Value: "4096"}}, st.Values)
	ttl, ok := attrOr[*TTL](tbl.Attrs)
	require.True(t, ok)
	require.Equal(t, "ts + INTERVAL 1 DAY", ttl.X)

	// Objects.
	require.Len(t, s.Objects, 3)
	v, ok := s.Objects[0].(*View)
	require.True(t, ok)
	require.Equal(t, "v_users", v.Name)
	require.Equal(t, "SELECT id FROM users", v.Def)
	mv, ok := s.Objects[1].(*MaterializedView)
	require.True(t, ok)
	require.Equal(t, "mv_users", mv.Name)
	require.Equal(t, "MergeTree", mv.Engine)
	require.True(t, mv.Populate)
	d, ok := s.Objects[2].(*Dictionary)
	require.True(t, ok)
	require.Equal(t, "CLICKHOUSE(TABLE 'users')", d.Source)
	require.Equal(t, "HASH()", d.Layout)
	require.Len(t, d.Keys, 1)
	require.Len(t, d.Attributes, 1)
	require.Equal(t, 100, d.Lifetime.Max)

	// Marshal and evaluate again.
	out, err := MarshalHCL(r)
	require.NoError(t, err)
	t.Logf("HCL:\n%s", out)
	r2 := &schema.Realm{}
	require.NoError(t, EvalHCLBytes(out, r2, nil))
	require.Len(t, r2.Schemas, 1)
	require.Len(t, r2.Schemas[0].Tables, 1)
	require.Len(t, r2.Schemas[0].Objects, 3)
}

func TestCodecRejectsUnsupportedEngines(t *testing.T) {
	for _, spec := range []string{
		`schema "s" {}
table "t" {
  schema = schema.s
  engine = sql("Distributed('cluster', 's', 't', rand())")
  column "id" {
    type = UInt64
  }
}`,
		`schema "s" {}
table "t" {
  schema = schema.s
  engine = sql("SharedMergeTree()")
  column "id" {
    type = UInt64
  }
}`,
		`schema "s" {}
table "t" {
  schema = schema.s
  engine = Kafka
  column "id" {
    type = UInt64
  }
}`,
	} {
		r := &schema.Realm{}
		err := EvalHCLBytes([]byte(spec), r, nil)
		require.Error(t, err)
	}
	// Parameterized supported engines are allowed.
	r := &schema.Realm{}
	require.NoError(t, EvalHCLBytes([]byte(`schema "s" {}
table "t" {
  schema = schema.s
  engine = sql("ReplicatedMergeTree('/clickhouse/tables/{shard}/t', '{replica}')")
  column "id" {
    type = UInt64
  }
  sort {
    columns = [column.id]
  }
}`), r, nil))
	tbl := r.Schemas[0].Tables[0]
	e, ok := attrOr[*Engine](tbl.Attrs)
	require.True(t, ok)
	require.Equal(t, "ReplicatedMergeTree", e.Name)
	require.Equal(t, "ReplicatedMergeTree('/clickhouse/tables/{shard}/t', '{replica}')", e.Expr)
}

func TestCodecPreservesEngineParameters(t *testing.T) {
	t.Run("table engines", func(t *testing.T) {
		for _, engine := range []string{
			"ReplicatedMergeTree('/clickhouse/tables/{shard}/t', '{replica}', id)",
			"Buffer('s', 't', 16, 10, 100, 10000, 1000000, 10000000)",
			"Merge('s', '^t.*$')",
		} {
			from := evalTable(t, `
schema "s" {}
table "t" {
  schema = schema.s
  engine = sql("`+engine+`")
  column "id" {
    type = UInt64
  }
  sort {
    columns = [column.id]
  }
}`)
			out, err := MarshalHCL(from.Schema)
			require.NoError(t, err)
			require.Contains(t, string(out), `engine = sql("`+engine+`")`)
			r2 := &schema.Realm{}
			require.NoError(t, EvalHCLBytes(out, r2, nil))
			to := r2.Schemas[0].Tables[0]
			e1, _ := attrOr[*Engine](from.Attrs)
			e2, _ := attrOr[*Engine](to.Attrs)
			require.Equal(t, e1.Expr, e2.Expr)
			changes, err := (&sqlx.Diff{DiffDriver: &diff{conn: &conn{}}}).TableDiff(from, to)
			require.NoError(t, err)
			require.Empty(t, changes)
		}
	})
	t.Run("materialized view engine", func(t *testing.T) {
		engine := "ReplicatedMergeTree('/clickhouse/tables/{shard}/mv', '{replica}')"
		r := evalRealm(t, `
schema "s" {}
materialized "mv" {
  schema = schema.s
  engine = sql("`+engine+`")
  as = "SELECT 1"
}`)
		mv, ok := r.Schemas[0].Objects[0].(*MaterializedView)
		require.True(t, ok)
		out, err := MarshalHCL(r)
		require.NoError(t, err)
		require.Contains(t, string(out), `engine = sql("`+engine+`")`)
		r2 := &schema.Realm{}
		require.NoError(t, EvalHCLBytes(out, r2, nil))
		mv2, ok := r2.Schemas[0].Objects[0].(*MaterializedView)
		require.True(t, ok)
		require.Equal(t, engine, mv2.Engine)
		require.True(t, objectsEqual(mv, mv2))
	})
}
