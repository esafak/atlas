// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package clickhouse

import (
	"fmt"
	"strings"
	"testing"

	"ariga.io/atlas/sql/internal/sqlx"
	"ariga.io/atlas/sql/schema"

	"github.com/stretchr/testify/require"
)

func evalRealm(t *testing.T, hcl string) *schema.Realm {
	t.Helper()
	r := &schema.Realm{}
	require.NoError(t, EvalHCLBytes([]byte(hcl), r, nil))
	return r
}

func evalTable(t *testing.T, hcl string) *schema.Table {
	t.Helper()
	r := evalRealm(t, hcl)
	require.Len(t, r.Schemas, 1)
	require.Len(t, r.Schemas[0].Tables, 1)
	return r.Schemas[0].Tables[0]
}

func diffSchemas(t *testing.T, from, to *schema.Realm) []schema.Change {
	t.Helper()
	d := &sqlx.Diff{DiffDriver: &diff{conn: &conn{}}}
	changes, err := d.SchemaDiff(from.Schemas[0], to.Schemas[0])
	require.NoError(t, err)
	return changes
}

func TestDiffCanonicalizationNoChanges(t *testing.T) {
	tests := []struct {
		name     string
		from, to string
	}{
		{
			name: "sort only vs sort+pk",
			from: `
schema "s" {}
table "t" {
  schema = schema.s
  engine = MergeTree
  column "id" { type = UInt64 }
  sort { columns = [column.id] }
}`,
			to: `
schema "s" {}
table "t" {
  schema = schema.s
  engine = MergeTree
  column "id" { type = UInt64 }
  sort { columns = [column.id] }
  primary_key { columns = [column.id] }
}`,
		},
		{
			name: "pk only vs sort+pk",
			from: `
schema "s" {}
table "t" {
  schema = schema.s
  engine = MergeTree
  column "id" { type = UInt64 }
  sort { columns = [column.id] }
  primary_key { columns = [column.id] }
}`,
			to: `
schema "s" {}
table "t" {
  schema = schema.s
  engine = MergeTree
  column "id" { type = UInt64 }
  primary_key { columns = [column.id] }
}`,
		},
		{
			name: "both equal",
			from: `
schema "s" {}
table "t" {
  schema = schema.s
  engine = MergeTree
  column "id" { type = UInt64 }
  column "name" { type = String }
  sort { columns = [column.id, column.name] }
  primary_key { columns = [column.id] }
}`,
			to: `
schema "s" {}
table "t" {
  schema = schema.s
  engine = MergeTree
  column "id" { type = UInt64 }
  column "name" { type = String }
  sort { columns = [column.id, column.name] }
  primary_key { columns = [column.id] }
}`,
		},
		{
			name: "tuple empty sort",
			from: `
schema "s" {}
table "t" {
  schema = schema.s
  engine = MergeTree
  column "id" {
    type = UInt64
  }
  sort {
    on {
      expr = "tuple()"
    }
  }
}`,
			to: `
schema "s" {}
table "t" {
  schema = schema.s
  engine = MergeTree
  column "id" { type = UInt64 }
}`,
		},
		{
			name: "complex and aliased types",
			from: `
schema "s" {}
table "t" {
  schema = schema.s
  engine = MergeTree
  column "id" { type = UInt64 }
  column "m" { type = sql("Map(String, Array(Tuple(UInt8, String)))") }
  column "s" { type = sql("LowCardinality(Nullable(String))") }
  column "v" { type = sql("VARCHAR") }
  sort { columns = [column.id] }
}`,
			to: `
schema "s" {}
table "t" {
  schema = schema.s
  engine = MergeTree
  column "id" { type = UInt64 }
  column "m" {
    type = sql("Map(String,Array(Tuple(UInt8,String)))")
  }
  column "s" {
    null = true
    type = sql("LowCardinality(String)")
  }
  column "v" { type = String }
  sort { columns = [column.id] }
}`,
		},
		{
			name: "index on nullable column assumeNotNull",
			from: `
schema "s" {}
table "t" {
  schema = schema.s
  engine = MergeTree
  column "id" { type = UInt64 }
  column "name" {
    null = true
    type = String
  }
  sort { columns = [column.id] }
  index "idx" {
    type = minmax
    granularity = 1
    on {
      expr = "assumeNotNull(name)"
    }
  }
}`,
			to: `
schema "s" {}
table "t" {
  schema = schema.s
  engine = MergeTree
  column "id" { type = UInt64 }
  column "name" {
    null = true
    type = String
  }
  sort { columns = [column.id] }
  index "idx" {
    type = minmax
    granularity = 1
    on {
      column = column.name
    }
  }
}`,
		},
		{
			name: "default settings order",
			from: `
schema "s" {}
table "t" {
  schema = schema.s
  engine = MergeTree
  column "id" { type = UInt64 }
  sort { columns = [column.id] }
  settings = { b = "2", a = "1" }
}`,
			to: `
schema "s" {}
table "t" {
  schema = schema.s
  engine = MergeTree
  column "id" { type = UInt64 }
  sort { columns = [column.id] }
  settings = { a = "1", b = "2" }
}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			from := evalTable(t, tt.from)
			to := evalTable(t, tt.to)
			d := &sqlx.Diff{DiffDriver: &diff{conn: &conn{}}}
			changes, err := d.TableDiff(from, to)
			require.NoError(t, err)
			require.Empty(t, changes, "unexpected changes: %#v", changes)
		})
	}
}

func TestDiffChangesAndPlan(t *testing.T) {
	from := evalTable(t, `
schema "s" {}
table "t" {
  schema = schema.s
  engine = MergeTree
  column "id" { type = UInt64 }
  column "name" { type = String }
  sort { columns = [column.id] }
  index "idx_name" {
    type = minmax
    granularity = 1
    on { column = column.name }
  }
}`)
	to := evalTable(t, `
schema "s" {}
table "t" {
  schema = schema.s
  engine = MergeTree
  column "id" { type = UInt64 }
  column "name" { type = String }
  column "age" { type = UInt32 }
  sort { columns = [column.id] }
  settings = { index_granularity = 4096 }
  ttl = sql("id + INTERVAL 1 DAY")
  comment = "changed"
  index "idx_name" {
    type = minmax
    granularity = 1
    on { column = column.name }
  }
  index "idx_age" {
    type = set
    granularity = 2
    on { column = column.age }
  }
}`)
	d := &sqlx.Diff{DiffDriver: &diff{conn: &conn{}}}
	changes, err := d.TableDiff(from, to)
	require.NoError(t, err)
	mod := &schema.ModifyTable{T: to, Changes: changes}
	// AddColumn, AddIndex, settings, TTL, comment.
	drv := newDriver(&conn{})
	plan, err := drv.PlanChanges(nil, "apply", []schema.Change{mod})
	require.NoError(t, err)
	require.False(t, plan.Transactional)
	var cmds []string
	for _, c := range plan.Changes {
		cmds = append(cmds, c.Cmd)
	}
	joined := ""
	for _, c := range cmds {
		joined += c + "\n"
	}
	require.Contains(t, joined, "ALTER TABLE `s`.`t` ADD COLUMN `age` UInt32")
	require.Contains(t, joined, "ALTER TABLE `s`.`t` ADD INDEX `idx_age` `age` TYPE set GRANULARITY 2")
	require.Contains(t, joined, "ALTER TABLE `s`.`t` MATERIALIZE INDEX `idx_age`")
	require.Contains(t, joined, "ALTER TABLE `s`.`t` MODIFY SETTING index_granularity = 4096")
	require.Contains(t, joined, "ALTER TABLE `s`.`t` MODIFY TTL id + INTERVAL 1 DAY")
	require.Contains(t, joined, "ALTER TABLE `s`.`t` MODIFY COMMENT 'changed'")
}

func TestDiffDictionaryRewriting(t *testing.T) {
	from := evalTable(t, `
schema "s" {}
table "t" {
  schema = schema.s
  engine = MergeTree
  column "id" { type = UInt64 }
  sort { columns = [column.id] }
}`)
	to := from
	// Same table object with changed engine should produce engine attr change;
	// migration planning must reject it.
	to2 := evalRealm(t, `
schema "s" {}
table "t" {
  schema = schema.s
  engine = Memory
  column "id" { type = UInt64 }
}`).Schemas[0].Tables[0]
	d := &sqlx.Diff{DiffDriver: &diff{conn: &conn{}}}
	changes, err := d.TableDiff(from, to2)
	require.NoError(t, err)
	require.NotEmpty(t, changes)
	drv := newDriver(&conn{})
	_, err = drv.PlanChanges(nil, "apply", []schema.Change{&schema.ModifyTable{T: to2, Changes: changes}})
	require.ErrorContains(t, err, "recreate the table")
	_ = to
}

func TestSchemaObjectDiff(t *testing.T) {
	base := func() *schema.Realm {
		return evalRealm(t, `
schema "s" {}
table "users" {
  schema = schema.s
  engine = MergeTree
  column "id" {
    type = UInt64
  }
  sort {
    columns = [column.id]
  }
}
view "v_users" {
  schema = schema.s
  as = "SELECT id FROM users"
}
dictionary "user_names" {
  schema = schema.s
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
}`)
	}
	from, to := base(), base()
	require.Empty(t, diffSchemas(t, from, to))

	// Drop a view.
	to2 := base()
	to2.Schemas[0].Objects = to2.Schemas[0].Objects[:1] // remove dictionary? objects order: view, dict
	// Ensure only view remains.
	require.Equal(t, "view", to2.Schemas[0].Objects[0].(*View).SpecType())
	changes := diffSchemas(t, from, to2)
	var drops int
	for _, c := range changes {
		if _, ok := c.(*schema.DropObject); ok {
			drops++
		}
	}
	require.Equal(t, 1, drops)

	// Modify a view.
	to3 := base()
	to3.Schemas[0].Objects[0].(*View).Def = "SELECT id, 1 FROM users"
	changes = diffSchemas(t, from, to3)
	mods := 0
	for _, c := range changes {
		if mo, ok := c.(*schema.ModifyObject); ok {
			mods++
			require.IsType(t, &View{}, mo.To)
		}
	}
	require.Equal(t, 1, mods)

	// Unsupported object: identical round-trips, omission or modification errors.
	u := &UnsupportedObject{Name: "dist", SchemaName: "s", Kind: "table", Engine: "Distributed", Create: "CREATE TABLE s.dist (`id` UInt64) ENGINE = Distributed(c, s, users, rand())"}
	fromU := base()
	fromU.Schemas[0].AddObjects(u)
	toU := base()
	toU.Schemas[0].AddObjects(&UnsupportedObject{Name: "dist", SchemaName: "s", Kind: "table", Engine: "Distributed", Create: u.Create})
	require.Empty(t, diffSchemas(t, fromU, toU))
	_, err := (&sqlx.Diff{DiffDriver: &diff{conn: &conn{}}}).SchemaDiff(fromU.Schemas[0], base().Schemas[0])
	require.ErrorContains(t, err, "cannot be dropped")
	toU2 := base()
	toU2.Schemas[0].AddObjects(&UnsupportedObject{Name: "dist", SchemaName: "s", Kind: "table", Engine: "Distributed", Create: u.Create + " /* changed */"})
	_, err = (&sqlx.Diff{DiffDriver: &diff{conn: &conn{}}}).SchemaDiff(fromU.Schemas[0], toU2.Schemas[0])
	require.ErrorContains(t, err, "cannot be modified")
}

func TestSchemaObjectDiffDeterminism(t *testing.T) {
	from, to := schema.New("s"), schema.New("s")
	from.AddObjects(
		&View{Name: "v2", Schema: from, Def: "SELECT 2"},
		&View{Name: "v1", Schema: from, Def: "SELECT 1"},
		&View{Name: "v3", Schema: from, Def: "SELECT 3"},
	)
	to.AddObjects(
		&View{Name: "v1", Schema: to, Def: "SELECT 10"},
		&View{Name: "v2", Schema: to, Def: "SELECT 2"},
		&View{Name: "v5", Schema: to, Def: "SELECT 5"},
	)
	want := []string{"modify:v1", "drop:v3", "add:v5"}
	d := &diff{}
	for i := 0; i < 50; i++ {
		changes, err := d.SchemaObjectDiff(from, to, nil)
		require.NoError(t, err)
		got := make([]string, 0, len(changes))
		for _, c := range changes {
			switch c := c.(type) {
			case *schema.ModifyObject:
				got = append(got, "modify:"+c.From.(*View).Name)
			case *schema.DropObject:
				got = append(got, "drop:"+c.O.(*View).Name)
			case *schema.AddObject:
				got = append(got, "add:"+c.O.(*View).Name)
			}
		}
		require.Equal(t, want, got)
	}
	// Duplicate object keys are rejected instead of silently overwritten.
	dup := schema.New("s")
	dup.AddObjects(
		&View{Name: "v", Schema: dup, Def: "SELECT 1"},
		&View{Name: "v", Schema: dup, Def: "SELECT 2"},
	)
	_, err := d.SchemaObjectDiff(dup, schema.New("s"), nil)
	require.ErrorContains(t, err, `duplicate object view "v"`)
}

func TestTableAttrDiffDeterministic(t *testing.T) {
	from, to := &schema.Table{Name: "t"}, &schema.Table{Name: "t"}
	from.AddChecks(
		&schema.Check{Name: "c_mod", Expr: "a > 0"},
		&schema.Check{Name: "c_drop", Expr: "b > 0"},
	)
	from.AddAttrs(
		&Projection{Name: "p_mod", Query: "SELECT a ORDER BY a"},
		&Projection{Name: "p_drop", Query: "SELECT b ORDER BY b"},
	)
	to.AddChecks(
		&schema.Check{Name: "c_add", Expr: "c > 0"},
		&schema.Check{Name: "c_mod", Expr: "a > 1"},
	)
	to.AddAttrs(
		&Projection{Name: "p_add", Query: "SELECT c ORDER BY c"},
		&Projection{Name: "p_mod", Query: "SELECT a ORDER BY a, 1"},
	)
	want := []string{
		"ModifyCheck:c_mod",
		"DropCheck:c_drop",
		"AddCheck:c_add",
		"ModifyProjection:p_mod",
		"DropProjection:p_drop",
		"AddProjection:p_add",
	}
	d := &diff{}
	for i := 0; i < 50; i++ {
		changes, err := d.TableAttrDiff(from, to, nil)
		require.NoError(t, err)
		got := make([]string, 0, len(changes))
		for _, c := range changes {
			switch c := c.(type) {
			case *schema.ModifyCheck:
				got = append(got, "ModifyCheck:"+c.From.Name)
			case *schema.DropCheck:
				got = append(got, "DropCheck:"+c.C.Name)
			case *schema.AddCheck:
				got = append(got, "AddCheck:"+c.C.Name)
			case *ModifyProjection:
				got = append(got, "ModifyProjection:"+c.From.Name)
			case *DropProjection:
				got = append(got, "DropProjection:"+c.P.Name)
			case *AddProjection:
				got = append(got, "AddProjection:"+c.P.Name)
			}
		}
		require.Equal(t, want, got)
	}
	// Duplicate check and projection names are rejected explicitly.
	dupChecks := &schema.Table{Name: "t"}
	dupChecks.AddChecks(
		&schema.Check{Name: "c", Expr: "a > 0"},
		&schema.Check{Name: "c", Expr: "b > 0"},
	)
	_, err := d.TableAttrDiff(dupChecks, &schema.Table{Name: "t"}, nil)
	require.ErrorContains(t, err, `duplicate check "c"`)
	dupProj := &schema.Table{Name: "t"}
	dupProj.AddAttrs(
		&Projection{Name: "p", Query: "SELECT 1"},
		&Projection{Name: "p", Query: "SELECT 2"},
	)
	_, err = d.TableAttrDiff(dupProj, &schema.Table{Name: "t"}, nil)
	require.ErrorContains(t, err, `duplicate projection "p"`)
}

func TestDiffMaterializedViewTarget(t *testing.T) {
	s := schema.New("s")
	local := &MaterializedView{Name: "mv", Schema: s, To: "users", Def: "SELECT 1"}
	qualified := &MaterializedView{Name: "mv", Schema: s, To: "`s`.`users`", Def: "SELECT 1"}
	require.True(t, objectsEqual(local, qualified))
	remote := &MaterializedView{Name: "mv", Schema: s, To: "other.users", Def: "SELECT 1"}
	require.False(t, objectsEqual(local, remote))
	otherRemote := &MaterializedView{Name: "mv", Schema: s, To: "warehouse.users", Def: "SELECT 1"}
	require.False(t, objectsEqual(remote, otherRemote))
	// `a.b` is one identifier, unlike `a`.`b`.
	dottedLocal := &MaterializedView{Name: "mv", Schema: s, To: "`a.b`", Def: "SELECT 1"}
	dottedQualified := &MaterializedView{Name: "mv", Schema: s, To: "a.b", Def: "SELECT 1"}
	require.False(t, objectsEqual(dottedLocal, dottedQualified))
	require.False(t, objectsEqual(local, dottedQualified))

	from, to := schema.New("s"), schema.New("s")
	from.AddObjects(remote)
	to.AddObjects(otherRemote)
	changes, err := (&diff{}).SchemaObjectDiff(from, to, nil)
	require.NoError(t, err)
	require.Len(t, changes, 1)
	mo, ok := changes[0].(*schema.ModifyObject)
	require.True(t, ok)
	require.Equal(t, remote, mo.From)
	require.Equal(t, otherRemote, mo.To)
}

func TestDiffDictionaryLifetime(t *testing.T) {
	dictHCL := func(block string) *Dictionary {
		r := evalRealm(t, fmt.Sprintf(`
schema "s" {}
dictionary "d" {
  schema = schema.s
  source = sql("CLICKHOUSE(TABLE 'users')")
  layout = sql("HASH()")
  key "id" { type = UInt64 }
  attribute "name" { type = String }
%s
}`, block))
		d, ok := r.Schemas[0].Objects[0].(*Dictionary)
		require.True(t, ok)
		return d
	}
	inspected := func(expr string) *Dictionary {
		s := schema.New("s")
		ddl := "CREATE DICTIONARY s.d (`id` UInt64, `name` String) PRIMARY KEY id SOURCE(CLICKHOUSE(TABLE 'users')) LAYOUT(HASH()) LIFETIME(" + expr + ")"
		require.NoError(t, addDictionary(s, tableRow{name: "d", engine: "Dictionary", create: ddl}))
		d, ok := s.Objects[0].(*Dictionary)
		require.True(t, ok)
		return d
	}
	diffObjects := func(t *testing.T, from, to *Dictionary) []schema.Change {
		t.Helper()
		fs, ts := schema.New("s"), schema.New("s")
		fs.AddObjects(from)
		ts.AddObjects(to)
		changes, err := (&diff{}).SchemaObjectDiff(fs, ts, nil)
		require.NoError(t, err)
		return changes
	}

	omitted := dictHCL("")
	require.Nil(t, omitted.Lifetime)
	require.Empty(t, diffObjects(t, omitted, inspected("0")))
	require.Empty(t, diffObjects(t, dictHCL("  lifetime {}"), inspected("0")))

	// Scalar LIFETIME(300) must parse as MIN 0 MAX 300, matching the
	// server-formatted DDL and a max-only HCL lifetime block.
	scalar, server := inspected("300"), inspected("MIN 0 MAX 300")
	require.NotNil(t, scalar.Lifetime)
	require.Equal(t, 0, scalar.Lifetime.Min)
	require.Equal(t, 300, scalar.Lifetime.Max)
	require.True(t, objectsEqual(scalar, server))
	require.Empty(t, diffObjects(t, dictHCL("  lifetime {\n    max = 300\n  }"), server))
	require.Empty(t, diffObjects(t, dictHCL("  lifetime {\n    min = 0\n    max = 300\n  }"), scalar))
}

func TestRealmDiffApplyOrder(t *testing.T) {
	to := evalRealm(t, `
schema "s" {}
table "users" {
  schema = schema.s
  engine = MergeTree
  column "id" {
    type = UInt64
  }
  sort {
    columns = [column.id]
  }
}
view "v_users" {
  schema = schema.s
  as = "SELECT id FROM users"
}
materialized "mv_users" {
  schema = schema.s
  to = table.users
  as = "SELECT id FROM users"
}
dictionary "user_names" {
  schema = schema.s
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
}`)
	empty := schema.NewRealm(schema.New("s"))
	d := &sqlx.Diff{DiffDriver: &diff{conn: &conn{}}}
	changes, err := d.RealmDiff(empty, to)
	require.NoError(t, err)
	drv := newDriver(&conn{})
	plan, err := drv.PlanChanges(nil, "apply", changes)
	require.NoError(t, err)
	var cmds []string
	for _, c := range plan.Changes {
		cmds = append(cmds, c.Cmd)
	}
	idxOf := func(sub string) int {
		for i, c := range cmds {
			if strings.Contains(c, sub) {
				return i
			}
		}
		return -1
	}
	it, id, iv, im := idxOf("CREATE TABLE `s`.`users`"), idxOf("CREATE DICTIONARY `s`.`user_names`"), idxOf("CREATE VIEW `s`.`v_users`"), idxOf("CREATE MATERIALIZED VIEW `s`.`mv_users`")
	require.True(t, it >= 0 && id >= 0 && iv >= 0 && im >= 0, "cmds: %v", cmds)
	require.Less(t, it, id)
	require.Less(t, id, iv)
	require.Less(t, iv, im)
}

func TestRealmDiffUnsupportedSchemaDrop(t *testing.T) {
	from := schema.NewRealm(schema.New("s"))
	from.Schemas[0].AddObjects(&UnsupportedObject{
		Name: "opaque", SchemaName: "s", Kind: "table", Engine: "Log",
		Create: "CREATE TABLE s.opaque (`id` UInt64) ENGINE = Log",
	})
	to := schema.NewRealm()
	drv := newDriver(&conn{})
	_, err := drv.RealmDiff(from, to)
	require.ErrorContains(t, err, "cannot be dropped")
	require.ErrorContains(t, err, "Log")
	// The schema still exists but the opaque object is omitted: still errors.
	to2 := schema.NewRealm(schema.New("s"))
	_, err = drv.RealmDiff(from, to2)
	require.ErrorContains(t, err, "cannot be dropped")
}
