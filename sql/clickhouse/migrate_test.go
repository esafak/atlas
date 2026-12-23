// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package clickhouse

import (
	"testing"

	"ariga.io/atlas/sql/migrate"
	"ariga.io/atlas/sql/schema"

	"github.com/stretchr/testify/require"
)

func planSQL(t *testing.T, changes ...schema.Change) string {
	t.Helper()
	drv := newDriver(&conn{})
	plan, err := drv.PlanChanges(nil, "apply", changes)
	require.NoError(t, err)
	require.False(t, plan.Transactional)
	out := ""
	for _, c := range plan.Changes {
		out += c.Cmd + ";\n"
	}
	return out
}

func TestPlanCreateTable(t *testing.T) {
	t.Run("sort only", func(t *testing.T) {
		tbl := evalTable(t, `
schema "s" {}
table "users" {
  schema = schema.s
  engine = MergeTree
  column "id" {
    type = UInt64
  }
  column "name" {
    null = true
    type = String
    default = sql("'x'")
  }
  sort {
    columns = [column.id, column.name]
  }
  index "idx_name" {
    type = minmax
    granularity = 4
    on {
      column = column.name
    }
  }
  settings = {
    index_granularity = 4096
  }
  ttl = sql("id + INTERVAL 1 DAY")
  comment = "users table"
}`)
		plan, err := newDriver(&conn{}).PlanChanges(nil, "apply", []schema.Change{&schema.AddTable{T: tbl}})
		require.NoError(t, err)
		require.False(t, plan.Transactional)
		require.True(t, plan.Reversible)
		sql := plan.Changes[0].Cmd
		require.Contains(t, sql, "CREATE TABLE `s`.`users` (")
		require.Contains(t, sql, "`id` UInt64")
		require.Contains(t, sql, "`name` Nullable(String) DEFAULT 'x'")
		require.Contains(t, sql, "INDEX `idx_name` `name` TYPE minmax GRANULARITY 4")
		require.Contains(t, sql, "ENGINE = MergeTree")
		require.Contains(t, sql, "ORDER BY (`id`, `name`)")
		require.NotContains(t, sql, "PRIMARY KEY")
		require.Contains(t, sql, "TTL id + INTERVAL 1 DAY")
		require.Contains(t, sql, "SETTINGS index_granularity = 4096")
		require.Contains(t, sql, "COMMENT 'users table'")
	})
	t.Run("primary key only", func(t *testing.T) {
		tbl := evalTable(t, `
schema "s" {}
table "t" {
  schema = schema.s
  engine = MergeTree
  column "id" {
    type = UInt64
  }
  primary_key {
    columns = [column.id]
  }
}`)
		sql := planSQL(t, &schema.AddTable{T: tbl})
		require.Contains(t, sql, "ORDER BY (`id`)")
		require.NotContains(t, sql, "PRIMARY KEY")
	})
	t.Run("primary key differs from sort", func(t *testing.T) {
		tbl := evalTable(t, `
schema "s" {}
table "t" {
  schema = schema.s
  engine = MergeTree
  column "id" {
    type = UInt64
  }
  column "name" {
    type = String
  }
  sort {
    columns = [column.id, column.name]
  }
  primary_key {
    columns = [column.id]
  }
}`)
		sql := planSQL(t, &schema.AddTable{T: tbl})
		require.Contains(t, sql, "PRIMARY KEY (`id`)")
		require.Contains(t, sql, "ORDER BY (`id`, `name`)")
	})
	t.Run("memory engine no order by", func(t *testing.T) {
		tbl := evalTable(t, `
schema "s" {}
table "t" {
  schema = schema.s
  engine = Memory
  column "id" {
    type = UInt64
  }
}`)
		sql := planSQL(t, &schema.AddTable{T: tbl})
		require.Contains(t, sql, "ENGINE = Memory")
		require.NotContains(t, sql, "ORDER BY")
	})
	t.Run("cloud engine rejected", func(t *testing.T) {
		tbl := evalTable(t, `
schema "s" {}
table "t" {
  schema = schema.s
  engine = Memory
  column "id" {
    type = UInt64
  }
}`)
		if e, ok := attrOr[*Engine](tbl.Attrs); ok {
			e.Name = "SharedMergeTree"
			e.Expr = "SharedMergeTree"
		}
		_, err := newDriver(&conn{}).PlanChanges(nil, "apply", []schema.Change{&schema.AddTable{T: tbl}})
		require.ErrorContains(t, err, "Cloud-only")
	})
}

func TestPlanTableChanges(t *testing.T) {
	tbl := evalTable(t, `
schema "s" {}
table "t" {
  schema = schema.s
  engine = MergeTree
  column "id" {
    type = UInt64
  }
  column "name" {
    type = String
  }
  sort {
    columns = [column.id]
  }
  index "old_idx" {
    type = minmax
    granularity = 1
    on {
      column = column.name
    }
  }
}`)
	col := func(name, typ string) *schema.Column {
		return &schema.Column{
			Name: name,
			Type: &schema.ColumnType{Type: &schema.UnsupportedType{T: typ}, Raw: typ},
		}
	}
	age := col("age", "UInt32")
	oldIdx := tbl.Indexes[0]
	newIdx := schema.NewIndex("new_idx")
	newIdx.AddAttrs(&IndexType{T: "set"}, &Granularity{N: 2})
	newIdx.AddColumns(tbl.Columns[1])
	proj := &Projection{Name: "p1", Query: "SELECT id ORDER BY id"}
	dropProj := &Projection{Name: "p0", Query: "SELECT id ORDER BY id"}
	check := &schema.Check{Name: "c1", Expr: "id > 0"}
	modAge := &schema.ModifyColumn{
		From:   age,
		To:     col("age", "UInt64"),
		Change: schema.ChangeType,
	}
	changes := []schema.Change{
		&schema.ModifyTable{
			T: tbl,
			Changes: []schema.Change{
				&schema.AddColumn{C: age},
				&schema.DropColumn{C: col("name", "String")},
				modAge,
				&schema.RenameColumn{From: col("a", "UInt8"), To: col("b", "UInt8")},
				&schema.AddIndex{I: newIdx},
				&schema.DropIndex{I: oldIdx},
				&AddProjection{T: tbl, P: proj},
				&DropProjection{T: tbl, P: dropProj},
				&ModifyProjection{T: tbl, From: dropProj, To: proj},
				&schema.AddCheck{C: check},
				&schema.DropCheck{C: check},
				&schema.ModifyCheck{From: check, To: &schema.Check{Name: "c1", Expr: "id > 1"}, Change: schema.ChangeAttr},
				&schema.ModifyAttr{From: &schema.Comment{Text: "a"}, To: &schema.Comment{Text: "b"}},
				&schema.ModifyAttr{
					From: &Settings{Values: []Setting{{Key: "a", Value: "1"}, {Key: "b", Value: "2"}}},
					To:   &Settings{Values: []Setting{{Key: "a", Value: "3"}, {Key: "c", Value: "4"}}},
				},
			},
		},
	}
	sql := planSQL(t, changes...)
	for _, want := range []string{
		"ALTER TABLE `s`.`t` ADD COLUMN `age` UInt32",
		"ALTER TABLE `s`.`t` DROP COLUMN `name`",
		"ALTER TABLE `s`.`t` MODIFY COLUMN `age` UInt64",
		"ALTER TABLE `s`.`t` RENAME COLUMN `a` TO `b`",
		"ALTER TABLE `s`.`t` ADD INDEX `new_idx` `name` TYPE set GRANULARITY 2",
		"ALTER TABLE `s`.`t` MATERIALIZE INDEX `new_idx`",
		"ALTER TABLE `s`.`t` DROP INDEX `old_idx`",
		"ALTER TABLE `s`.`t` ADD PROJECTION `p1` (SELECT id ORDER BY id)",
		"ALTER TABLE `s`.`t` MATERIALIZE PROJECTION `p1`",
		"ALTER TABLE `s`.`t` DROP PROJECTION `p0`",
		"ALTER TABLE `s`.`t` DROP PROJECTION `p0`;", // drop before add for ModifyProjection
		"ALTER TABLE `s`.`t` ADD CONSTRAINT `c1` CHECK id > 0",
		"ALTER TABLE `s`.`t` DROP CONSTRAINT `c1`",
		"ALTER TABLE `s`.`t` MODIFY COMMENT 'b'",
		"ALTER TABLE `s`.`t` MODIFY SETTING a = 3, c = 4",
		"ALTER TABLE `s`.`t` RESET SETTING `b`",
	} {
		require.Contains(t, sql, want)
	}
}

func TestPlanUnsupportedChanges(t *testing.T) {
	tbl := evalTable(t, `
schema "s" {}
table "t" {
  schema = schema.s
  engine = MergeTree
  column "id" {
    type = UInt64
  }
  sort {
    columns = [column.id]
  }
}`)
	drv := newDriver(&conn{})
	_, err := drv.PlanChanges(nil, "apply", []schema.Change{
		&schema.ModifyTable{T: tbl, Changes: []schema.Change{
			&schema.ModifyAttr{From: &Engine{Name: "MergeTree", Expr: "MergeTree"}, To: &Engine{Name: "Memory", Expr: "Memory"}},
		}},
	})
	require.ErrorContains(t, err, "recreate the table")

	_, err = drv.PlanChanges(nil, "apply", []schema.Change{
		&schema.ModifyTable{T: tbl, Changes: []schema.Change{&schema.AddPrimaryKey{P: &schema.Index{}}}},
	})
	require.ErrorContains(t, err, "primary key changes")

	idx := schema.NewIndex("i")
	_, err = drv.PlanChanges(nil, "apply", []schema.Change{
		&schema.ModifyTable{T: tbl, Changes: []schema.Change{&schema.ModifyIndex{From: idx, To: idx}}},
	})
	require.ErrorContains(t, err, "modifying index")

	_, err = drv.PlanChanges(nil, "apply", []schema.Change{
		&schema.AddObject{O: &UnsupportedObject{Name: "d", Kind: "table", Engine: "Distributed"}},
	})
	require.ErrorContains(t, err, "cannot be created")

	_, err = drv.PlanChanges(nil, "apply", []schema.Change{
		&schema.DropObject{O: &UnsupportedObject{Name: "d", Kind: "table", Engine: "Distributed"}},
	})
	require.ErrorContains(t, err, "cannot be dropped")
}

func TestPlanObjects(t *testing.T) {
	r := evalRealm(t, `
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
}
`)
	s := r.Schemas[0]
	require.Len(t, s.Objects, 3)
	drv := newDriver(&conn{})
	plan, err := drv.PlanChanges(nil, "apply", []schema.Change{
		&schema.AddObject{O: s.Objects[0]},
		&schema.AddObject{O: s.Objects[1]},
		&schema.AddObject{O: s.Objects[2]},
	})
	require.NoError(t, err)
	require.False(t, plan.Transactional)
	var all string
	for _, c := range plan.Changes {
		all += c.Cmd + ";\n"
	}
	require.Contains(t, all, "CREATE VIEW `s`.`v_users` AS SELECT id FROM users")
	require.Contains(t, all, "CREATE MATERIALIZED VIEW `s`.`mv_users` TO `s`.`users` AS SELECT id FROM users")
	require.Contains(t, all, "CREATE DICTIONARY `s`.`user_names` (")
	require.Contains(t, all, "PRIMARY KEY (`id`)")
	require.Contains(t, all, "SOURCE(CLICKHOUSE(TABLE 'users'))")
	require.Contains(t, all, "LAYOUT(HASH())")
	require.Contains(t, all, "LIFETIME(MIN 0 MAX 100)")

	// Modify a view -> drop + create.
	v2 := &View{Name: "v_users", Schema: s, Def: "SELECT id, 1 FROM users"}
	modPlan, err := drv.PlanChanges(nil, "apply", []schema.Change{
		&schema.ModifyObject{From: s.Objects[0], To: v2},
	})
	require.NoError(t, err)
	require.Len(t, modPlan.Changes, 2)
	require.Contains(t, modPlan.Changes[0].Cmd, "DROP VIEW `s`.`v_users`")
	require.Contains(t, modPlan.Changes[1].Cmd, "CREATE VIEW `s`.`v_users` AS SELECT id, 1 FROM users")

	// Dictionary with external source is rejected.
	bad := &Dictionary{Name: "d", Source: "MYSQL(HOST 'localhost' TABLE 'x')", Layout: "HASH()", Keys: []DictionaryField{{Name: "id", Type: "UInt64"}}}
	_, err = drv.PlanChanges(nil, "apply", []schema.Change{&schema.AddObject{O: bad}})
	require.ErrorContains(t, err, "non-ClickHouse source")

	// Materialized view with both to and engine is rejected.
	badMV := &MaterializedView{Name: "m", Def: "SELECT 1", To: "t", Engine: "MergeTree"}
	_, err = drv.PlanChanges(nil, "apply", []schema.Change{&schema.AddObject{O: badMV}})
	require.ErrorContains(t, err, "both to and engine")
}

func TestOrderChangesStable(t *testing.T) {
	already := []schema.Change{
		&schema.AddSchema{S: schema.New("s")},
		&schema.AddTable{T: schema.NewTable("t")},
		&schema.AddObject{O: &Dictionary{Name: "d"}},
		&schema.AddObject{O: &View{Name: "v1"}},
		&schema.AddObject{O: &View{Name: "v2"}},
		&schema.AddObject{O: &MaterializedView{Name: "m"}},
		&schema.DropTable{T: schema.NewTable("old")},
		&schema.DropSchema{S: schema.New("old")},
	}
	require.Equal(t, already, orderChanges(already))
	mixed := []schema.Change{
		&schema.AddObject{O: &View{Name: "v1"}},
		&schema.AddObject{O: &View{Name: "v2"}},
		&schema.AddTable{T: schema.NewTable("t")},
	}
	require.Equal(t, []schema.Change{mixed[2], mixed[0], mixed[1]}, orderChanges(mixed))
}

func TestPlanMaterializedViewTargets(t *testing.T) {
	s := schema.New("demo")
	objects := []schema.Object{
		&MaterializedView{Name: "mv_local", Schema: s, To: "users", Def: "SELECT id FROM users"},
		&MaterializedView{Name: "mv_local_qualified", Schema: s, To: "`demo`.`users`", Def: "SELECT 1"},
		&MaterializedView{Name: "mv_remote", Schema: s, To: "other.users", Def: "SELECT id FROM other.users"},
		&MaterializedView{Name: "mv_quoted_remote", Schema: s, To: "`other.db`.`weird.table`", Def: "SELECT 1"},
	}
	changes := make([]schema.Change, 0, len(objects))
	for _, o := range objects {
		changes = append(changes, &schema.AddObject{O: o})
	}
	q := "override"
	plan, err := newDriver(&conn{}).PlanChanges(nil, "apply", changes, func(o *migrate.PlanOptions) {
		o.SchemaQualifier = &q
	})
	require.NoError(t, err)
	var all string
	for _, c := range plan.Changes {
		all += c.Cmd + ";\n"
	}
	require.Contains(t, all, "CREATE MATERIALIZED VIEW `override`.`mv_local` TO `override`.`users` AS SELECT id FROM users")
	require.Contains(t, all, "CREATE MATERIALIZED VIEW `override`.`mv_local_qualified` TO `override`.`users` AS SELECT 1")
	require.Contains(t, all, "CREATE MATERIALIZED VIEW `override`.`mv_remote` TO `other`.`users` AS SELECT id FROM other.users")
	require.Contains(t, all, "CREATE MATERIALIZED VIEW `override`.`mv_quoted_remote` TO `other.db`.`weird.table` AS SELECT 1")
	require.NotContains(t, all, "`override`.`other`")
}

func TestPlanDictionaryLifetime(t *testing.T) {
	s := schema.New("s")
	dict := func(name string, l *Lifetime) *Dictionary {
		return &Dictionary{
			Name:     name,
			Schema:   s,
			Source:   "CLICKHOUSE(TABLE 'users')",
			Layout:   "HASH()",
			Keys:     []DictionaryField{{Name: "id", Type: "UInt64"}},
			Lifetime: l,
		}
	}
	for _, tt := range []struct {
		name string
		l    *Lifetime
		want string
	}{
		{name: "nil", l: nil, want: "LIFETIME(0)"},
		{name: "empty", l: &Lifetime{}, want: "LIFETIME(0)"},
		{name: "zero", l: &Lifetime{Min: 0, Max: 0, SetMin: true, SetMax: true}, want: "LIFETIME(0)"},
		{name: "max only", l: &Lifetime{Max: 300, SetMax: true}, want: "LIFETIME(MIN 0 MAX 300)"},
		{name: "both", l: &Lifetime{Min: 10, Max: 300, SetMin: true, SetMax: true}, want: "LIFETIME(MIN 10 MAX 300)"},
		{name: "programmatic scalar", l: &Lifetime{Min: 10, Max: 300}, want: "LIFETIME(300)"},
		{name: "programmatic scalar zero", l: &Lifetime{Min: 10, Max: 0}, want: "LIFETIME(0)"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			plan, err := newDriver(&conn{}).PlanChanges(nil, "apply", []schema.Change{
				&schema.AddObject{O: dict("d", tt.l)},
			})
			require.NoError(t, err)
			require.Contains(t, plan.Changes[0].Cmd, tt.want)
			require.NotContains(t, plan.Changes[0].Cmd, "LIFETIME(MAX")
			require.NotContains(t, plan.Changes[0].Cmd, "LIFETIME(MIN 300)")
			if tt.l != nil && !tt.l.SetMin && !tt.l.SetMax {
				require.NotContains(t, plan.Changes[0].Cmd, "MIN 10")
			}
		})
	}
	_, err := newDriver(&conn{}).PlanChanges(nil, "apply", []schema.Change{
		&schema.AddObject{O: dict("d", &Lifetime{Min: 300, SetMin: true})},
	})
	require.ErrorContains(t, err, "min requires max")
}

func TestScanStmts(t *testing.T) {
	input := `
-- leading comment
SELECT 'a;b';
SELECT 'it''s; ok';
SELECT 'x\'; y';
SELECT $tag$heredoc; text$tag$;
SELECT 1 // trailing comment ; ignored
;
# hash comment
/* nested /* comment; */ still ; comment */
SELECT 2;
`
	stmts, err := (&Driver{}).ScanStmts(input)
	require.NoError(t, err)
	var texts []string
	for _, s := range stmts {
		texts = append(texts, s.Text)
	}
	require.Len(t, texts, 6, "texts: %#v", texts)
	require.Contains(t, texts[0], "SELECT 'a;b'")
	require.Contains(t, texts[1], "SELECT 'it''s; ok'")
	require.Contains(t, texts[2], "SELECT 'x\\'; y'")
	require.Contains(t, texts[3], "SELECT $tag$heredoc; text$tag$")
	require.Contains(t, texts[4], "SELECT 1")
	require.Equal(t, "SELECT 2;", texts[5])
}
