// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package clickhouse

import (
	"context"
	"database/sql/driver"
	"net/url"
	"strings"
	"testing"

	"ariga.io/atlas/sql/clickhouse/internal/chversion"
	"ariga.io/atlas/sql/migrate"
	"ariga.io/atlas/sql/schema"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestResolveVersion(t *testing.T) {
	pin := func(s string) *chversion.V {
		v, err := chversion.Parse(s)
		require.NoError(t, err)
		return &v
	}
	tests := []struct {
		raw  string
		pin  *chversion.V
		want string
		err  string
	}{
		{raw: "26.3.83.10", want: "26.3.83.10"},
		{raw: "26.8.73.10", want: "26.8.73.10"},
		{raw: "26.12.4.14", want: "26.12.4.14"},
		{raw: "26.2.9.1", err: "minimum supported"},
		{raw: "27.1.1.1", err: "unverified"},
		{raw: "garbage", err: "unparseable"},
		{raw: "27.1.1.1", pin: pin("26.8"), want: "26.8"},
		{raw: "garbage", pin: pin("26.8"), want: "26.8"},
		{raw: "26.12.4.14", pin: pin("26.8"), want: "26.8"},
		{raw: "26.8.73.10", pin: pin("26.12"), want: "26.8.73.10"},
	}
	for _, tt := range tests {
		t.Run(tt.raw, func(t *testing.T) {
			got, err := resolveVersion(tt.raw, tt.pin)
			if tt.err != "" {
				require.ErrorContains(t, err, tt.err)
				return
			}
			require.NoError(t, err)
			require.True(t, got.Compare(tt.want) == 0, "got %q want %q", got, tt.want)
		})
	}
}

func TestParseAndURLParser(t *testing.T) {
	u, err := url.Parse("clickhouse://user:pass@localhost:9000/demo?server_version=26.8&secure=true")
	require.NoError(t, err)
	pin, err := parsePin(u)
	require.NoError(t, err)
	require.Equal(t, "26.8", pin.String())
	ur := parser{}.ParseURL(u)
	require.Equal(t, "demo", ur.Schema)
	require.NotContains(t, ur.DSN, "server_version")
	require.Contains(t, ur.DSN, "secure=true")
	require.Contains(t, ur.DSN, "clickhouse://user:pass@localhost:9000/demo")

	// Empty path means realm-bound.
	u2, err := url.Parse("clickhouse://localhost:9000/")
	require.NoError(t, err)
	ur2 := parser{}.ParseURL(u2)
	require.Equal(t, "", ur2.Schema)

	// Invalid pins.
	for _, raw := range []string{"", "26.2", "27.1", "bad"} {
		u3, _ := url.Parse("clickhouse://localhost:9000/db?server_version=" + raw)
		p, err := parsePin(u3)
		if raw == "" {
			require.NoError(t, err)
			require.Nil(t, p)
		} else {
			require.Error(t, err)
		}
	}

	// ChangeSchema preserves other parts.
	u4, _ := url.Parse("clickhouse://user:pass@localhost:9000/old?secure=true")
	changed := parser{}.ChangeSchema(u4, "new")
	require.Equal(t, "/new", changed.Path)
	require.Equal(t, "user:pass", changed.User.String())
}

func TestOpenVersionPolicy(t *testing.T) {
	t.Run("accepted", func(t *testing.T) {
		db, m, err := sqlmock.New()
		require.NoError(t, err)
		defer db.Close()
		m.ExpectQuery("SELECT version\\(\\)").
			WillReturnRows(sqlmock.NewRows([]string{"version"}).AddRow("26.12.4.14"))
		drv, err := Open(db)
		require.NoError(t, err)
		require.Equal(t, "26.12.4.14", drv.(*Driver).Version())
		require.NoError(t, m.ExpectationsWereMet())
	})
	t.Run("below min", func(t *testing.T) {
		db, m, err := sqlmock.New()
		require.NoError(t, err)
		defer db.Close()
		m.ExpectQuery("SELECT version\\(\\)").
			WillReturnRows(sqlmock.NewRows([]string{"version"}).AddRow("26.2.9.1"))
		_, err = Open(db)
		require.ErrorContains(t, err, "minimum supported is 26.3")
	})
	t.Run("future needs pin", func(t *testing.T) {
		db, m, err := sqlmock.New()
		require.NoError(t, err)
		defer db.Close()
		m.ExpectQuery("SELECT version\\(\\)").
			WillReturnRows(sqlmock.NewRows([]string{"version"}).AddRow("27.1.1.1"))
		_, err = Open(db)
		require.ErrorContains(t, err, "server_version")
	})
	t.Run("unparseable with pin", func(t *testing.T) {
		db, m, err := sqlmock.New()
		require.NoError(t, err)
		defer db.Close()
		m.ExpectQuery("SELECT version\\(\\)").
			WillReturnRows(sqlmock.NewRows([]string{"version"}).AddRow("garbage"))
		v := chversion.V("26.8")
		drv, err := open(context.Background(), db, openConfig{pin: &v})
		require.NoError(t, err)
		require.Equal(t, "26.8", drv.version.String())
		require.Equal(t, "garbage", drv.Version())
	})
	t.Run("pin caps capabilities", func(t *testing.T) {
		db, m, err := sqlmock.New()
		require.NoError(t, err)
		defer db.Close()
		m.ExpectQuery("SELECT version\\(\\)").
			WillReturnRows(sqlmock.NewRows([]string{"version"}).AddRow("26.12.4.14"))
		v := chversion.V("26.8")
		drv, err := open(context.Background(), db, openConfig{pin: &v})
		require.NoError(t, err)
		require.Equal(t, "26.8", drv.version.String())
	})
}

func TestLockIsNoop(t *testing.T) {
	d := &Driver{conn: &conn{}}
	unlock, err := d.Lock(context.Background(), "x", 0)
	require.NoError(t, err)
	require.NoError(t, unlock())
	require.False(t, d.SupportsTx())
}

const usersDDL = "CREATE TABLE demo.users (" +
	"`id` UInt64, " +
	"`name` String COMMENT 'name column', " +
	"`ts` DateTime, " +
	"`payload` Array(Tuple(String, UInt8)) DEFAULT tuple('a', 1), " +
	"INDEX idx_name name TYPE minmax GRANULARITY 4 COMMENT 'idx comment', " +
	"PROJECTION p1 (SELECT id ORDER BY id), " +
	"CONSTRAINT c1 CHECK id > 0" +
	") ENGINE = MergeTree PARTITION BY toYYYYMM(ts) PRIMARY KEY (id) ORDER BY (id, name) " +
	"TTL ts + INTERVAL 1 DAY SETTINGS index_granularity = 8192, storage_policy = 'default' COMMENT 'users table'"

func tableRowValues(name, engine, create, comment, owner, tdb, tt, sorting, primary, partition, sample, asSelect string) []driver.Value {
	return []driver.Value{name, engine, create, comment, owner, tdb, tt, sorting, primary, partition, sample, asSelect}
}

func expectSchema(m sqlmock.Sqlmock, name string) {
	m.ExpectQuery("SELECT name, engine, comment FROM system.databases WHERE name NOT IN \\('system', 'information_schema', 'INFORMATION_SCHEMA'\\) AND name = \\? ORDER BY name").
		WithArgs(name).
		WillReturnRows(sqlmock.NewRows([]string{"name", "engine", "comment"}).AddRow(name, "Atomic", ""))
}

func expectTables(m sqlmock.Sqlmock, name string, rows ...[]driver.Value) {
	r := sqlmock.NewRows([]string{"name", "engine", "create_table_query", "comment", "owner_table", "target_database", "target_table", "sorting_key", "primary_key", "partition_key", "sampling_key", "as_select"})
	for _, row := range rows {
		r.AddRow(row...)
	}
	m.ExpectQuery("SELECT name, engine, create_table_query, comment, owner_table, target_database, target_table, sorting_key, primary_key, partition_key, sampling_key, as_select FROM system.tables WHERE database = \\? AND is_temporary = 0 ORDER BY name").
		WithArgs(name).
		WillReturnRows(r)
}

func TestInspectSchema(t *testing.T) {
	db, m, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	d := newDriver(&conn{ExecQuerier: db, schema: "demo", version: "26.12.4.14"})
	expectSchema(m, "demo")
	expectTables(m, "demo",
		tableRowValues("users", "MergeTree", usersDDL, "users table", "", "", "", "id, name", "id", "toYYYYMM(ts)", "", ""),
		tableRowValues("v_users", "View", "CREATE VIEW demo.v_users AS SELECT id FROM demo.users", "", "", "", "", "", "", "", "", "SELECT id FROM demo.users"),
		tableRowValues("mv_users", "MaterializedView", "CREATE MATERIALIZED VIEW demo.mv_users TO demo.users AS SELECT id FROM demo.users", "", "", "demo", "users", "", "", "", "", "SELECT id FROM demo.users"),
		tableRowValues("dist", "Distributed", "CREATE TABLE demo.dist (`id` UInt64) ENGINE = Distributed(cluster, demo, users, rand())", "", "", "", "", "", "", "", "", ""),
		tableRowValues(".inner.mv_users", "MergeTree", "CREATE TABLE demo.`.inner.mv_users` (`id` UInt64) ENGINE = MergeTree ORDER BY id", "", "mv_users", "", "", "id", "id", "", "", ""),
		tableRowValues("d", "Dictionary", "CREATE DICTIONARY demo.d (`id` UInt64, `name` String) PRIMARY KEY id SOURCE(CLICKHOUSE(TABLE 'users')) LAYOUT(HASH()) LIFETIME(MIN 0 MAX 100)", "", "", "", "", "", "", "", "", ""),
		tableRowValues("ext", "Dictionary", "CREATE DICTIONARY demo.ext (`id` UInt64) PRIMARY KEY id SOURCE(MYSQL(HOST 'h' TABLE 't')) LAYOUT(HASH()) LIFETIME(0)", "", "", "", "", "", "", "", "", ""),
	)
	s, err := d.InspectSchema(context.Background(), "", nil)
	require.NoError(t, err)
	require.Equal(t, "demo", s.Name)
	if e, ok := attrOr[*Engine](s.Attrs); ok {
		t.Fatalf("unexpected schema engine %v", e)
	}
	require.Len(t, s.Tables, 1)
	tbl := s.Tables[0]
	require.Equal(t, "users", tbl.Name)
	require.Len(t, tbl.Columns, 4)
	id, _ := tbl.Column("id")
	require.Equal(t, "UInt64", columnTypeFull(id))
	require.False(t, id.Type.Null)
	name, _ := tbl.Column("name")
	require.Equal(t, "name column", commentOf(name.Attrs))
	payload, _ := tbl.Column("payload")
	require.Equal(t, "Array(Tuple(String,UInt8))", columnTypeFull(payload))
	require.Equal(t, "tuple('a', 1)", exprString(payload.Default))
	if e, ok := attrOr[*Engine](tbl.Attrs); ok {
		require.Equal(t, "MergeTree", e.Name)
		require.Equal(t, "MergeTree", e.Expr)
	} else {
		t.Fatal("missing table engine")
	}
	ob, ok := attrOr[*OrderBy](tbl.Attrs)
	require.True(t, ok)
	require.Len(t, ob.Parts, 2)
	require.Equal(t, "id", ob.Parts[0].C.Name)
	require.Equal(t, "name", ob.Parts[1].C.Name)
	require.NotNil(t, tbl.PrimaryKey)
	require.Len(t, tbl.PrimaryKey.Parts, 1)
	require.Equal(t, "id", tbl.PrimaryKey.Parts[0].C.Name)
	pb, ok := attrOr[*PartitionBy](tbl.Attrs)
	require.True(t, ok)
	require.Equal(t, "toYYYYMM(ts)", pb.X)
	ttl, ok := attrOr[*TTL](tbl.Attrs)
	require.True(t, ok)
	require.Equal(t, "ts + INTERVAL 1 DAY", ttl.X)
	st, ok := attrOr[*Settings](tbl.Attrs)
	require.True(t, ok)
	require.Equal(t, []Setting{{Key: "storage_policy", Value: "'default'"}}, st.Values)
	require.Equal(t, "users table", commentOf(tbl.Attrs))
	require.Len(t, tbl.Indexes, 1)
	idx := tbl.Indexes[0]
	require.Equal(t, "idx_name", idx.Name)
	it, _ := attrOr[*IndexType](idx.Attrs)
	require.Equal(t, "minmax", it.T)
	g, _ := attrOr[*Granularity](idx.Attrs)
	require.Equal(t, 4, g.N)
	require.Equal(t, "name", idx.Parts[0].C.Name)
	require.Equal(t, "idx comment", commentOf(idx.Attrs))
	require.Len(t, tbl.Checks(), 1)
	require.Equal(t, "c1", tbl.Checks()[0].Name)
	prot, ok := attrOr[*Projection](tbl.Attrs)
	require.True(t, ok)
	require.Equal(t, "p1", prot.Name)
	require.Equal(t, "SELECT id ORDER BY id", prot.Query)

	// Objects: view, materialized view, unsupported table, dictionary and
	// external dictionary (also unsupported). Inner tables are excluded.
	require.Len(t, s.Objects, 5)
	v, ok := s.Objects[0].(*View)
	require.True(t, ok)
	require.Equal(t, "v_users", v.Name)
	require.Equal(t, "SELECT id FROM users", v.Def)
	mv, ok := s.Objects[1].(*MaterializedView)
	require.True(t, ok)
	require.Equal(t, "mv_users", mv.Name)
	require.Equal(t, "users", mv.To)
	require.Equal(t, "SELECT id FROM users", strings.TrimSpace(mv.Def))
	u, ok := s.Objects[2].(*UnsupportedObject)
	require.True(t, ok)
	require.Equal(t, "dist", u.Name)
	require.Equal(t, "Distributed", u.Engine)
	dict, ok := s.Objects[3].(*Dictionary)
	require.True(t, ok)
	require.Equal(t, "d", dict.Name)
	require.Equal(t, "CLICKHOUSE(TABLE 'users')", dict.Source)
	require.Equal(t, "HASH()", dict.Layout)
	require.Len(t, dict.Keys, 1)
	require.Len(t, dict.Attributes, 1)
	require.Equal(t, 100, dict.Lifetime.Max)
	eu, ok := s.Objects[4].(*UnsupportedObject)
	require.True(t, ok)
	require.Equal(t, "ext", eu.Name)
	require.Equal(t, "dictionary", eu.Kind)
	require.NoError(t, m.ExpectationsWereMet())
}

func TestInspectMaterializedViewTargets(t *testing.T) {
	db, m, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	d := newDriver(&conn{ExecQuerier: db, schema: "demo", version: "26.12.4.14"})
	expectSchema(m, "demo")
	expectTables(m, "demo",
		tableRowValues("mv_remote", "MaterializedView", "CREATE MATERIALIZED VIEW demo.mv_remote TO other.users AS SELECT id FROM other.users", "", "", "other", "users", "", "", "", "", "SELECT id FROM other.users"),
		tableRowValues("mv_same_quoted", "MaterializedView", "CREATE MATERIALIZED VIEW demo.mv_same_quoted TO `demo`.`users` AS SELECT 1", "", "", "demo", "users", "", "", "", "", "SELECT 1"),
		tableRowValues("mv_weird", "MaterializedView", "CREATE MATERIALIZED VIEW demo.mv_weird TO `other.db`.`weird.table` AS SELECT 1", "", "", "", "", "", "", "", "", "SELECT 1"),
		tableRowValues("mv_dotted_local", "MaterializedView", "CREATE MATERIALIZED VIEW demo.mv_dotted_local TO `a.b` AS SELECT 1", "", "", "", "", "", "", "", "", "SELECT 1"),
		tableRowValues("mv_spaced", "MaterializedView", "CREATE MATERIALIZED VIEW demo.mv_spaced TO other . users AS SELECT 1", "", "", "", "", "", "", "", "", "SELECT 1"),
		tableRowValues("mv_doubled", "MaterializedView", "CREATE MATERIALIZED VIEW demo.mv_doubled TO `other``db`.`weird``table` AS SELECT 1", "", "", "", "", "", "", "", "", "SELECT 1"),
		tableRowValues("mv_escaped", "MaterializedView", "CREATE MATERIALIZED VIEW demo.mv_escaped TO `other\\`db`.`weird``table` AS SELECT 1", "", "", "", "", "", "", "", "", "SELECT 1"),
		tableRowValues("mv_target_as", "MaterializedView", "CREATE MATERIALIZED VIEW demo.mv_target_as TO other.as AS SELECT 1", "", "", "", "", "", "", "", "", "SELECT 1"),
		tableRowValues("mv_tab", "MaterializedView", "CREATE MATERIALIZED VIEW demo.mv_tab TO `other\\told`.`tab\\there` AS SELECT 1", "", "", "", "", "", "", "", "", "SELECT 1"),
		tableRowValues("mv_view_as", "MaterializedView", "CREATE MATERIALIZED VIEW demo.as TO other.users AS SELECT 1", "", "", "", "", "", "", "", "", "SELECT 1"),
		tableRowValues("mv_view_to", "MaterializedView", "CREATE MATERIALIZED VIEW demo.to TO other.users AS SELECT 1", "", "", "", "", "", "", "", "", "SELECT 1"),
		tableRowValues("mv_attach", "MaterializedView", "ATTACH MATERIALIZED VIEW demo.mv_attach TO other.users AS SELECT 1", "", "", "", "", "", "", "", "", "SELECT 1"),
		tableRowValues("mv_line_comment", "MaterializedView", "CREATE MATERIALIZED VIEW demo.mv_line_comment // AS ignored\n TO other.users AS SELECT 1", "", "", "", "", "", "", "", "", "SELECT 1"),
		tableRowValues("mv_fallback", "MaterializedView", "CREATE MATERIALIZED VIEW demo.mv_fallback TO // comment\n other.users AS SELECT 1", "", "", "other", "users", "", "", "", "", "SELECT 1"),
	)
	s, err := d.InspectSchema(context.Background(), "", nil)
	require.NoError(t, err)
	require.Len(t, s.Objects, 14)
	targets := make(map[string]string, len(s.Objects))
	for _, o := range s.Objects {
		mv, ok := o.(*MaterializedView)
		require.True(t, ok)
		targets[mv.Name] = mv.To
	}
	require.Equal(t, map[string]string{
		"mv_remote":       "other.users",
		"mv_same_quoted":  "users",
		"mv_weird":        "`other.db`.`weird.table`",
		"mv_dotted_local": "`a.b`",
		"mv_spaced":       "other.users",
		"mv_doubled":      "`other``db`.`weird``table`",
		"mv_escaped":      "`other``db`.`weird``table`",
		"mv_target_as":    "other.as",
		"mv_tab":          "`other\\told`.`tab\\there`",
		"mv_view_as":      "other.users",
		"mv_view_to":      "other.users",
		"mv_attach":       "other.users",
		"mv_line_comment": "other.users",
		"mv_fallback":     "other.users",
	}, targets)
	require.NoError(t, m.ExpectationsWereMet())
}

func TestInspectMaterializedViewGeneratedDDL(t *testing.T) {
	for _, tc := range []struct {
		name  string
		parts []string
	}{
		{name: "mv_backslash", parts: []string{`weird\db`, `weird\table`}},
		{name: "mv_quotes", parts: []string{"other`db", "weird`table"}},
		{name: "mv_local_backslash", parts: []string{`table\name`}},
		{name: "mv_dot", parts: []string{"a.b", "c.d"}},
		{name: "mv_tab", parts: []string{"other\told", "tab\there"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target, err := canonicalMVTargetParts(tc.parts, "demo")
			require.NoError(t, err)
			s := schema.New("demo")
			mv := &MaterializedView{Name: tc.name, Schema: s, To: target, Def: "SELECT 1"}
			plan, err := newDriver(&conn{}).PlanChanges(nil, "apply", []schema.Change{&schema.AddObject{O: mv}})
			require.NoError(t, err)
			require.Len(t, plan.Changes, 1)
			ddl := plan.Changes[0].Cmd

			db, m, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			d := newDriver(&conn{ExecQuerier: db, schema: "demo", version: "26.12.4.14"})
			expectSchema(m, "demo")
			expectTables(m, "demo",
				tableRowValues(tc.name, "MaterializedView", ddl, "", "", "", "", "", "", "", "", "SELECT 1"),
			)
			got, err := d.InspectSchema(context.Background(), "", nil)
			require.NoError(t, err)
			require.Len(t, got.Objects, 1)
			imv, ok := got.Objects[0].(*MaterializedView)
			require.True(t, ok)
			require.Equal(t, target, imv.To)
			require.NoError(t, m.ExpectationsWereMet())
		})
	}
}

func TestInspectSchemaNotFound(t *testing.T) {
	db, m, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	d := newDriver(&conn{ExecQuerier: db, version: "26.12.4.14"})
	m.ExpectQuery("SELECT name, engine, comment FROM system.databases").
		WithArgs("missing").
		WillReturnRows(sqlmock.NewRows([]string{"name", "engine", "comment"}))
	_, err = d.InspectSchema(context.Background(), "missing", nil)
	require.True(t, schema.IsNotExistError(err), "got %v", err)
}

func TestSnapshotAndCheckClean(t *testing.T) {
	ctx := context.Background()
	t.Run("clean schema restore", func(t *testing.T) {
		db, m, err := sqlmock.New()
		require.NoError(t, err)
		defer db.Close()
		d := newDriver(&conn{ExecQuerier: db, schema: "demo", version: "26.12.4.14"})
		expectSchema(m, "demo")
		expectTables(m, "demo")
		restore, err := d.Snapshot(ctx)
		require.NoError(t, err)
		require.NotNil(t, restore)
		// Restore inspects the schema again and diffs against the empty snapshot.
		expectSchema(m, "demo")
		expectTables(m, "demo")
		require.NoError(t, restore(ctx))
		require.NoError(t, m.ExpectationsWereMet())
	})
	t.Run("not clean", func(t *testing.T) {
		db, m, err := sqlmock.New()
		require.NoError(t, err)
		defer db.Close()
		d := newDriver(&conn{ExecQuerier: db, schema: "demo", version: "26.12.4.14"})
		expectSchema(m, "demo")
		expectTables(m, "demo",
			tableRowValues("users", "MergeTree", "CREATE TABLE demo.users (`id` UInt64) ENGINE = MergeTree ORDER BY id", "", "", "", "", "id", "id", "", "", ""),
		)
		_, err = d.Snapshot(ctx)
		require.ErrorAs(t, err, new(*migrate.NotCleanError))
		require.NoError(t, m.ExpectationsWereMet())
	})
	t.Run("check clean allows revision table", func(t *testing.T) {
		db, m, err := sqlmock.New()
		require.NoError(t, err)
		defer db.Close()
		d := newDriver(&conn{ExecQuerier: db, schema: "demo", version: "26.12.4.14"})
		revDDL := "CREATE TABLE demo.atlas_schema_revisions (`version` String) ENGINE = MergeTree ORDER BY version"
		expectSchema(m, "demo")
		expectTables(m, "demo",
			tableRowValues("atlas_schema_revisions", "MergeTree", revDDL, "", "", "", "", "version", "version", "", "", ""),
		)
		require.NoError(t, d.CheckClean(ctx, &migrate.TableIdent{Schema: "demo", Name: "atlas_schema_revisions"}))
		// A different revision table name is not clean.
		expectSchema(m, "demo")
		expectTables(m, "demo",
			tableRowValues("atlas_schema_revisions", "MergeTree", revDDL, "", "", "", "", "version", "version", "", "", ""),
		)
		err = d.CheckClean(ctx, &migrate.TableIdent{Schema: "demo", Name: "other"})
		require.ErrorAs(t, err, new(*migrate.NotCleanError))
		require.NoError(t, m.ExpectationsWereMet())
	})
}
