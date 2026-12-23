// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package integration

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"testing"
	"time"

	"ariga.io/atlas/sql/clickhouse"
	"ariga.io/atlas/sql/migrate"
	"ariga.io/atlas/sql/schema"
	"ariga.io/atlas/sql/sqlclient"

	_ "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/stretchr/testify/require"
)

type chTest struct {
	*testing.T
	db      *sql.DB
	client  *sqlclient.Client
	drv     migrate.Driver
	version string
	port    int
	once    sync.Once
}

var chTests = map[string]*chTest{
	"clickhouse263":  {port: 9100},
	"clickhouse268":  {port: 9101},
	"clickhouse2612": {port: 9102},
}

func chRun(t *testing.T, fn func(*chTest)) {
	for version, tt := range chTests {
		if flagVersion == "" || flagVersion == version {
			t.Run(version, func(t *testing.T) {
				tt.once.Do(func() {
					var err error
					tt.version = version
					tt.client, err = sqlclient.Open(context.Background(), fmt.Sprintf("clickhouse://default:pass@localhost:%d/test", tt.port))
					require.NoError(t, err)
					tt.drv, tt.db = tt.client.Driver, tt.client.DB
					dbs = append(dbs, tt.db)
				})
				tt := &chTest{T: t, db: tt.db, client: tt.client, drv: tt.drv, version: version, port: tt.port}
				fn(tt)
			})
		}
	}
}

func chDrop(t testing.TB, db *sql.DB, queries ...string) {
	t.Helper()
	for _, q := range queries {
		_, _ = db.ExecContext(context.Background(), q)
	}
}

func TestClickHouse_InspectApplyDiff(t *testing.T) {
	chRun(t, func(t *chTest) {
		ctx := context.Background()
		chDrop(t, t.db,
			"DROP VIEW IF EXISTS test.ch_users_mv",
			"DROP VIEW IF EXISTS test.ch_users_view",
			"DROP DICTIONARY IF EXISTS test.ch_users_dict",
			"DROP TABLE IF EXISTS test.ch_users",
		)
		_, err := t.db.ExecContext(ctx, "CREATE TABLE test.ch_users ("+
			"`id` UInt64, "+
			"`name` Nullable(String) DEFAULT 'x' COMMENT 'name column' CODEC(ZSTD(3)), "+
			"`ts` DateTime, "+
			"`expires` DateTime TTL expires + INTERVAL 1 DAY, "+
			"`lc` LowCardinality(Nullable(String)), "+
			"`m` Map(String, Array(Tuple(UInt8, String))), "+
			"`mat` UInt64 MATERIALIZED id + 1, "+
			"INDEX `idx_name` name TYPE minmax GRANULARITY 1, "+
			"PROJECTION `p1` (SELECT id ORDER BY id), "+
			"CONSTRAINT `c_id` CHECK id > 0"+
			") ENGINE = MergeTree PARTITION BY toYYYYMM(ts) ORDER BY (id) SETTINGS index_granularity = 8192 COMMENT 'users table'")
		require.NoError(t, err)

		current, err := t.drv.InspectSchema(ctx, "test", nil)
		require.NoError(t, err)
		tbl, ok := current.Table("ch_users")
		require.True(t, ok)
		id, ok := tbl.Column("id")
		require.True(t, ok)
		require.Equal(t, "UInt64", id.Type.Raw)
		name, ok := tbl.Column("name")
		require.True(t, ok)
		require.True(t, name.Type.Null)
		require.Equal(t, "Nullable(String)", name.Type.Raw)
		require.Equal(t, "'x'", fmt.Sprint(name.Default.(*schema.RawExpr).X))
		require.Equal(t, "name column", chComment(name.Attrs))
		codec, ok := chColumnCodec(name)
		require.True(t, ok)
		require.Equal(t, "ZSTD(3)", codec)
		mat, ok := tbl.Column("mat")
		require.True(t, ok)
		require.Equal(t, "MATERIALIZED", chDefaultKind(mat))
		lc, ok := tbl.Column("lc")
		require.True(t, ok)
		require.True(t, lc.Type.Null)
		require.Equal(t, "LowCardinality(Nullable(String))", lc.Type.Raw)
		exp, ok := tbl.Column("expires")
		require.True(t, ok)
		ttl, ok := chColumnTTL(exp)
		require.True(t, ok)
		require.NotEmpty(t, ttl)
		require.Equal(t, "users table", chComment(tbl.Attrs))
		require.Len(t, tbl.Indexes, 1)
		require.Equal(t, "idx_name", tbl.Indexes[0].Name)
		require.Len(t, tbl.Checks(), 1)
		proj, ok := chProjection(tbl.Attrs)
		require.True(t, ok)
		require.Equal(t, "p1", proj.Name)

		// Add a column through diff + plan + apply and ensure no phantom diff.
		desired, err := t.drv.InspectSchema(ctx, "test", nil)
		require.NoError(t, err)
		dt, ok := desired.Table("ch_users")
		require.True(t, ok)
		age := &schema.Column{
			Name: "age",
			Type: &schema.ColumnType{Type: &schema.UnsupportedType{T: "UInt32"}, Raw: "UInt32"},
		}
		dt.AddColumns(age)
		idx := schema.NewIndex("idx_age")
		idx.AddAttrs(&clickhouse.IndexType{T: "minmax"}, &clickhouse.Granularity{N: 2})
		idx.AddColumns(age)
		dt.AddIndexes(idx)
		changes, err := t.drv.SchemaDiff(current, desired)
		require.NoError(t, err)
		require.NotEmpty(t, changes)
		require.NoError(t, t.drv.ApplyChanges(ctx, changes))

		after, err := t.drv.InspectSchema(ctx, "test", nil)
		require.NoError(t, err)
		at, ok := after.Table("ch_users")
		require.True(t, ok)
		_, ok = at.Column("age")
		require.True(t, ok)
		gotIdx, ok := at.Index("idx_age")
		require.True(t, ok, "idx_age was not created")
		it, ok := chIndexType(gotIdx)
		require.True(t, ok)
		require.Equal(t, "minmax", it)
		// Re-inspecting and diffing against the same state must yield no changes.
		again, err := t.drv.InspectSchema(ctx, "test", nil)
		require.NoError(t, err)
		diff, err := t.drv.SchemaDiff(after, again)
		require.NoError(t, err)
		require.Empty(t, diff)

		// Drop the table through a plan as well.
		require.NoError(t, t.drv.ApplyChanges(ctx, []schema.Change{&schema.DropTable{T: at}}))
		_, err = t.drv.InspectSchema(ctx, "test", nil)
		require.NoError(t, err)
	})
}

func TestClickHouse_ObjectsHCLApply(t *testing.T) {
	chRun(t, func(t *chTest) {
		ctx := context.Background()
		chDrop(t, t.db,
			"DROP VIEW IF EXISTS test.ch_users_mv",
			"DROP VIEW IF EXISTS test.ch_users_view",
			"DROP DICTIONARY IF EXISTS test.ch_users_dict",
			"DROP TABLE IF EXISTS test.ch_users",
		)
		const spec = `
schema "test" {}
table "ch_users" {
  schema = schema.test
  engine = MergeTree
  column "id" {
    type = UInt64
  }
  column "name" {
    null = true
    type = String
  }
  sort {
    columns = [column.id]
  }
}
view "ch_users_view" {
  schema = schema.test
  as = "SELECT id FROM ch_users"
}
materialized "ch_users_mv" {
  schema = schema.test
  to = table.ch_users
  as = "SELECT id FROM ch_users"
}
dictionary "ch_users_dict" {
  schema = schema.test
  source = sql("CLICKHOUSE(TABLE 'ch_users')")
  layout = sql("HASHED()")
  key "id" {
    type = UInt64
  }
  attribute "name" {
    null = true
    type = String
  }
  lifetime {
    min = 0
    max = 100
  }
  settings = {
    max_threads = "2"
  }
}
`
		desired := &schema.Realm{}
		require.NoError(t, clickhouse.EvalHCLBytes([]byte(spec), desired, nil))
		empty := schema.NewRealm(schema.New("test"))
		changes, err := t.drv.RealmDiff(empty, desired)
		require.NoError(t, err)
		require.NoError(t, t.drv.ApplyChanges(ctx, changes))

		current, err := t.drv.InspectSchema(ctx, "test", nil)
		require.NoError(t, err)
		_, ok := current.Table("ch_users")
		require.True(t, ok)
		found := map[string]bool{}
		for _, o := range current.Objects {
			switch o := o.(type) {
			case *clickhouse.View:
				found["view:"+o.Name] = true
			case *clickhouse.MaterializedView:
				found["mv:"+o.Name] = true
			case *clickhouse.Dictionary:
				found["dict:"+o.Name] = true
			}
		}
		require.True(t, found["view:ch_users_view"], "objects: %#v", found)
		require.True(t, found["mv:ch_users_mv"], "objects: %#v", found)
		require.True(t, found["dict:ch_users_dict"], "objects: %#v", found)
		for _, o := range current.Objects {
			if d, ok := o.(*clickhouse.Dictionary); ok && d.Name == "ch_users_dict" {
				require.Equal(t, []clickhouse.Setting{{Key: "max_threads", Value: "2"}}, d.Settings)
			}
		}

		// Diff against freshly inspected state is empty.
		again, err := t.drv.InspectSchema(ctx, "test", nil)
		require.NoError(t, err)
		diff, err := t.drv.SchemaDiff(current, again)
		require.NoError(t, err)
		require.Empty(t, diff)

		chDrop(t, t.db,
			"DROP VIEW IF EXISTS test.ch_users_mv",
			"DROP VIEW IF EXISTS test.ch_users_view",
			"DROP DICTIONARY IF EXISTS test.ch_users_dict",
			"DROP TABLE IF EXISTS test.ch_users",
		)
	})
}

func TestClickHouse_Revisions(t *testing.T) {
	chRun(t, func(t *chTest) {
		ctx := context.Background()
		_, _ = t.db.ExecContext(ctx, "DROP TABLE IF EXISTS test.atlas_schema_revisions")
		rrw, err := t.drv.(interface {
			RevisionsReadWriter(context.Context, string) (migrate.RevisionReadWriter, error)
		}).RevisionsReadWriter(ctx, "test")
		require.NoError(t, err)
		require.NoError(t, rrw.(interface{ Migrate(context.Context) error }).Migrate(ctx))

		rev := &migrate.Revision{Version: "20260101000000", Description: "init", Type: migrate.RevisionTypeExecute, Applied: 1, Total: 1, Hash: "h1"}
		require.NoError(t, rrw.WriteRevision(ctx, rev))
		got, err := rrw.ReadRevision(ctx, rev.Version)
		require.NoError(t, err)
		require.Equal(t, 1, got.Applied)

		// Update by appending a new row; read latest.
		rev.Applied = 2
		rev.Total = 2
		rev.ExecutedAt = time.Now().Add(time.Second)
		require.NoError(t, rrw.WriteRevision(ctx, rev))
		got, err = rrw.ReadRevision(ctx, rev.Version)
		require.NoError(t, err)
		require.Equal(t, 2, got.Applied)

		require.NoError(t, rrw.DeleteRevision(ctx, rev.Version))
		_, err = rrw.ReadRevision(ctx, rev.Version)
		require.ErrorIs(t, err, migrate.ErrRevisionNotExist)
		revs, err := rrw.ReadRevisions(ctx)
		require.NoError(t, err)
		require.Empty(t, revs)

		_, _ = t.db.ExecContext(ctx, "DROP TABLE IF EXISTS test.atlas_schema_revisions")
	})
}

func chProjection(attrs []schema.Attr) (*clickhouse.Projection, bool) {
	for _, a := range attrs {
		if p, ok := a.(*clickhouse.Projection); ok {
			return p, true
		}
	}
	return nil, false
}

func chComment(attrs []schema.Attr) string {
	for _, a := range attrs {
		if c, ok := a.(*schema.Comment); ok {
			return c.Text
		}
	}
	return ""
}

func chColumnCodec(c *schema.Column) (string, bool) {
	for _, a := range c.Attrs {
		if v, ok := a.(*clickhouse.ColumnCodec); ok {
			return v.X, true
		}
	}
	return "", false
}

func chColumnTTL(c *schema.Column) (string, bool) {
	for _, a := range c.Attrs {
		if v, ok := a.(*clickhouse.ColumnTTL); ok {
			return v.X, true
		}
	}
	return "", false
}

func chDefaultKind(c *schema.Column) string {
	for _, a := range c.Attrs {
		if v, ok := a.(*clickhouse.DefaultKind); ok {
			return v.K
		}
	}
	return "DEFAULT"
}

func chIndexType(idx *schema.Index) (string, bool) {
	for _, a := range idx.Attrs {
		if v, ok := a.(*clickhouse.IndexType); ok {
			return v.T, true
		}
	}
	return "", false
}
