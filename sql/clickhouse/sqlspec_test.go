// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package clickhouse

import (
	"fmt"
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

func TestMaterializedViewTargetsHCL(t *testing.T) {
	t.Run("local and cross-database targets round-trip", func(t *testing.T) {
		r := evalRealm(t, `
schema "demo" {}
table "users" {
  schema = schema.demo
  engine = MergeTree
  column "id" { type = UInt64 }
  sort { columns = [column.id] }
}
materialized "mv_local" {
  schema = schema.demo
  to = table.users
  as = "SELECT id FROM users"
}
materialized "mv_remote_ref" {
  schema = schema.demo
  to = "other.users"
  as = "SELECT id FROM other.users"
}
`)
		s := r.Schemas[0]
		require.Len(t, s.Objects, 2)
		local, ok := s.Objects[0].(*MaterializedView)
		require.True(t, ok)
		remote, ok := s.Objects[1].(*MaterializedView)
		require.True(t, ok)
		require.Equal(t, "users", local.To)
		require.Equal(t, "other.users", remote.To)

		out, err := MarshalHCL(r)
		require.NoError(t, err)
		require.Contains(t, string(out), `"other.users"`)
		r2 := &schema.Realm{}
		require.NoError(t, EvalHCLBytes(out, r2, nil))
		require.Empty(t, diffSchemas(t, r, r2))
	})
	t.Run("qualified table references preserve schema", func(t *testing.T) {
		r := evalRealm(t, `
schema "demo" {}
schema "other" {}
table "demo" "users" {
  schema = schema.demo
  engine = MergeTree
  column "id" { type = UInt64 }
  sort { columns = [column.id] }
}
table "other" "users" {
  schema = schema.other
  engine = MergeTree
  column "id" { type = UInt64 }
  sort { columns = [column.id] }
}
materialized "mv_local" {
  schema = schema.demo
  to = table.demo.users
  as = "SELECT id FROM demo.users"
}
materialized "mv_remote" {
  schema = schema.demo
  to = table.other.users
  as = "SELECT id FROM other.users"
}
`)
		s := r.Schemas[0]
		require.Len(t, s.Objects, 2)
		local, ok := s.Objects[0].(*MaterializedView)
		require.True(t, ok)
		remote, ok := s.Objects[1].(*MaterializedView)
		require.True(t, ok)
		require.Equal(t, "users", local.To)
		require.Equal(t, "other.users", remote.To)

		// Marshal must emit a qualified ref for the local target because
		// duplicate table names forced table declarations to be qualified.
		out, err := MarshalHCL(r)
		require.NoError(t, err)
		require.Contains(t, string(out), "table.demo.users")
		require.Contains(t, string(out), `"other.users"`)
		r2 := &schema.Realm{}
		require.NoError(t, EvalHCLBytes(out, r2, nil))
		changes, err := (&sqlx.Diff{DiffDriver: &diff{conn: &conn{}}}).RealmDiff(r, r2)
		require.NoError(t, err)
		require.Empty(t, changes)
	})
	t.Run("duplicate unqualified tables tolerated unless referenced", func(t *testing.T) {
		r := evalRealm(t, `
schema "tenant1" {}
schema "tenant2" {}
table "events" {
  schema = schema.tenant1
  engine = MergeTree
  column "id" { type = UInt64 }
  sort { columns = [column.id] }
}
table "events" {
  schema = schema.tenant2
  engine = MergeTree
  column "id" { type = UInt64 }
  sort { columns = [column.id] }
}
materialized "mv_copy" {
  schema = schema.tenant1
  to = "tenant2.events"
  as = "SELECT 1"
}
`)
		require.Len(t, r.Schemas, 2)
		for _, s := range r.Schemas {
			_, ok := s.Table("events")
			require.True(t, ok, "schema %q missing events table", s.Name)
		}
		r2 := &schema.Realm{}
		err := EvalHCLBytes([]byte(`
schema "tenant1" {}
schema "tenant2" {}
table "events" {
  schema = schema.tenant1
  engine = MergeTree
  column "id" { type = UInt64 }
  sort { columns = [column.id] }
}
table "events" {
  schema = schema.tenant2
  engine = MergeTree
  column "id" { type = UInt64 }
  sort { columns = [column.id] }
}
materialized "mv" {
  schema = schema.tenant1
  to = table.events
  as = "SELECT 1"
}
`), r2, nil)
		require.ErrorContains(t, err, "ambiguous table reference")
	})
	t.Run("escaped table refs round-trip with string target", func(t *testing.T) {
		r := evalRealm(t, `
schema "s" {}
table "a\\b" {
  schema = schema.s
  engine = MergeTree
  column "id" { type = UInt64 }
  sort { columns = [column.id] }
}
materialized "mv" {
  schema = schema.s
  to = table["a\\b"]
  as = "SELECT 1"
}
`)
		mv, ok := r.Schemas[0].Objects[0].(*MaterializedView)
		require.True(t, ok)
		want, err := canonicalMVTargetParts([]string{`a\b`}, "s")
		require.NoError(t, err)
		require.Equal(t, want, mv.To)

		out, err := MarshalHCL(r)
		require.NoError(t, err)
		require.NotContains(t, string(out), "table[")
		r2 := &schema.Realm{}
		require.NoError(t, EvalHCLBytes(out, r2, nil))
		mv2, ok := r2.Schemas[0].Objects[0].(*MaterializedView)
		require.True(t, ok)
		require.Equal(t, want, mv2.To)
		changes, err := (&sqlx.Diff{DiffDriver: &diff{conn: &conn{}}}).RealmDiff(r, r2)
		require.NoError(t, err)
		require.Empty(t, changes)
	})
	t.Run("unqualified ref resolves to declared table schema", func(t *testing.T) {
		r := evalRealm(t, `
schema "demo" {}
schema "other" {}
table "users" {
  schema = schema.other
  engine = MergeTree
  column "id" { type = UInt64 }
  sort { columns = [column.id] }
}
materialized "mv_remote" {
  schema = schema.demo
  to = table.users
  as = "SELECT id FROM other.users"
}
`)
		mv, ok := r.Schemas[0].Objects[0].(*MaterializedView)
		require.True(t, ok)
		require.Equal(t, "other.users", mv.To)
	})
}

func TestDictionaryLifetimeHCL(t *testing.T) {
	const base = `
schema "s" {}
dictionary "d" {
  schema = schema.s
  source = sql("CLICKHOUSE(TABLE 'users')")
  layout = sql("HASH()")
  key "id" { type = UInt64 }
  attribute "name" { type = String }
%s
}`
	dictOf := func(block string) *Dictionary {
		r := evalRealm(t, fmt.Sprintf(base, block))
		d, ok := r.Schemas[0].Objects[0].(*Dictionary)
		require.True(t, ok)
		return d
	}
	t.Run("max only normalized and round-trips optionality", func(t *testing.T) {
		d := dictOf("  lifetime {\n    max = 300\n  }")
		require.NotNil(t, d.Lifetime)
		require.Equal(t, 0, d.Lifetime.Min)
		require.Equal(t, 300, d.Lifetime.Max)
		require.False(t, d.Lifetime.SetMin)
		require.True(t, d.Lifetime.SetMax)
		s := schema.New("s")
		s.AddObjects(d)
		out, err := MarshalHCL(schema.NewRealm(s))
		require.NoError(t, err)
		require.Contains(t, string(out), "max = 300")
		require.NotContains(t, string(out), "min = ")
		r2 := &schema.Realm{}
		require.NoError(t, EvalHCLBytes(out, r2, nil))
		d2, ok := r2.Schemas[0].Objects[0].(*Dictionary)
		require.True(t, ok)
		require.True(t, objectsEqual(d, d2))
	})
	t.Run("empty block equals zero", func(t *testing.T) {
		d := dictOf("  lifetime {}")
		require.NotNil(t, d.Lifetime)
		omitted := dictOf("")
		require.Equal(t, 0, d.Lifetime.Min)
		require.Equal(t, 0, d.Lifetime.Max)
		require.False(t, d.Lifetime.SetMin)
		require.False(t, d.Lifetime.SetMax)
		require.True(t, objectsEqual(omitted, d))
		s := schema.New("s")
		s.AddObjects(d)
		out, err := MarshalHCL(schema.NewRealm(s))
		require.NoError(t, err)
		r2 := &schema.Realm{}
		require.NoError(t, EvalHCLBytes(out, r2, nil))
		d2, ok := r2.Schemas[0].Objects[0].(*Dictionary)
		require.True(t, ok)
		require.True(t, objectsEqual(d, d2))
	})
	t.Run("programmatic unflagged lifetime marshals effective scalar bounds", func(t *testing.T) {
		d := dictOf("")
		d.Lifetime = &Lifetime{Min: 10, Max: 300}
		s := schema.New("s")
		s.AddObjects(d)
		out, err := MarshalHCL(schema.NewRealm(s))
		require.NoError(t, err)
		require.Contains(t, string(out), "max = 300")
		require.NotContains(t, string(out), "min = ")
		r2 := &schema.Realm{}
		require.NoError(t, EvalHCLBytes(out, r2, nil))
		d2, ok := r2.Schemas[0].Objects[0].(*Dictionary)
		require.True(t, ok)
		require.True(t, objectsEqual(d, d2))
	})
	t.Run("min only rejected", func(t *testing.T) {
		r := &schema.Realm{}
		err := EvalHCLBytes([]byte(fmt.Sprintf(base, "  lifetime {\n    min = 300\n  }")), r, nil)
		require.ErrorContains(t, err, "min requires max")
	})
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
