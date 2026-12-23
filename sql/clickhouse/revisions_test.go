// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package clickhouse

import (
	"context"
	"database/sql/driver"
	"regexp"
	"testing"
	"time"

	"ariga.io/atlas/sql/migrate"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func revRows(vals ...[]driver.Value) *sqlmock.Rows {
	r := sqlmock.NewRows([]string{"version", "description", "type", "applied", "total", "executed_at", "execution_time", "error", "error_stmt", "hash", "partial_hashes", "operator_version", "deleted"})
	for _, v := range vals {
		r.AddRow(v...)
	}
	return r
}

func revRow(version, desc string, applied int, executed time.Time, partial string, deleted int) []driver.Value {
	return []driver.Value{version, desc, int64(1), int64(applied), int64(2), executed, int64(0), "", "", "h1", partial, "op", int64(deleted)}
}

func TestRevisionsMigrate(t *testing.T) {
	db, m, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	d := newDriver(&conn{ExecQuerier: db})
	rrw, err := d.RevisionsReadWriter(context.Background(), "atlas_schema_revisions")
	require.NoError(t, err)
	m.ExpectExec(regexp.QuoteMeta("CREATE DATABASE IF NOT EXISTS `atlas_schema_revisions`")).WillReturnResult(sqlmock.NewResult(0, 0))
	m.ExpectExec("(?s)" + regexp.QuoteMeta("CREATE TABLE IF NOT EXISTS `atlas_schema_revisions`.`atlas_schema_revisions`")).WillReturnResult(sqlmock.NewResult(0, 0))
	require.NoError(t, rrw.(interface{ Migrate(context.Context) error }).Migrate(context.Background()))
	require.NoError(t, m.ExpectationsWereMet())
	require.Equal(t, "atlas_schema_revisions", rrw.Ident().Name)
}

func TestRevisionsReadWrite(t *testing.T) {
	ctx := context.Background()
	db, m, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	r := &revisions{conn: &conn{ExecQuerier: db}, schema: "atlas_schema_revisions"}
	t0 := time.Now().Add(-time.Hour)
	t1 := t0.Add(time.Minute)

	m.ExpectQuery("(?s)SELECT version, description.*FROM .*WHERE version = \\?").
		WithArgs("1").
		WillReturnRows(revRows(
			revRow("1", "first", 0, t0, "h1:a", 0),
			revRow("1", "first", 1, t1, "", 0),
		))
	rev, err := r.ReadRevision(ctx, "1")
	require.NoError(t, err)
	require.Equal(t, "1", rev.Version)
	require.Equal(t, 1, rev.Applied)
	require.Equal(t, "h1", rev.Hash)

	// Write appends a row.
	rev.ExecutedAt = t1
	rev.PartialHashes = []string{"h1:a", "h1:b"}
	rev.OperatorVersion = "op"
	m.ExpectExec("(?s)"+regexp.QuoteMeta("INSERT INTO `atlas_schema_revisions`.`atlas_schema_revisions` (version, description, type, applied, total, executed_at, execution_time, error, error_stmt, hash, partial_hashes, operator_version, deleted) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)")).
		WithArgs("1", "first", sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), "h1:a\nh1:b", "op", sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	require.NoError(t, r.WriteRevision(ctx, rev))

	// Identifier cannot be written/deleted/read as revision.
	require.Error(t, r.WriteRevision(ctx, &migrate.Revision{Version: revisionID}))
	require.Error(t, r.DeleteRevision(ctx, revisionID))
	_, err = r.ReadRevision(ctx, revisionID)
	require.Error(t, err)

	// Delete appends a tombstone.
	m.ExpectExec("(?s)INSERT INTO .*VALUES").
		WithArgs("1", sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	require.NoError(t, r.DeleteRevision(ctx, "1"))

	// ReadRevisions returns only latest non-deleted rows, sorted by version.
	m.ExpectQuery("(?s)SELECT version, description.*WHERE version != \\?").
		WithArgs(revisionID).
		WillReturnRows(revRows(
			revRow("1", "first", 0, t0, "", 0),
			revRow("1", "first", 1, t1, "", 1),
			revRow("2", "second", 2, t1, "", 0),
		))
	revs, err := r.ReadRevisions(ctx)
	require.NoError(t, err)
	require.Len(t, revs, 1)
	require.Equal(t, "2", revs[0].Version)

	m.ExpectQuery("(?s)SELECT version, description.*WHERE version != \\?").
		WithArgs(revisionID).
		WillReturnRows(revRows(revRow("2", "second", 2, t1, "", 0)))
	cur, err := r.CurrentRevision(ctx)
	require.NoError(t, err)
	require.Equal(t, "2", cur.Version)

	m.ExpectQuery("(?s)SELECT version, description.*WHERE version != \\?").
		WithArgs(revisionID).
		WillReturnRows(revRows())
	_, err = r.CurrentRevision(ctx)
	require.ErrorIs(t, err, migrate.ErrRevisionNotExist)

	// Tombstone read returns ErrRevisionNotExist.
	m.ExpectQuery("(?s)SELECT version, description.*WHERE version = \\?").
		WithArgs("1").
		WillReturnRows(revRows(revRow("1", "first", 1, t1, "", 1)))
	_, err = r.ReadRevision(ctx, "1")
	require.ErrorIs(t, err, migrate.ErrRevisionNotExist)

	require.NoError(t, m.ExpectationsWereMet())
}

func TestRevisionsID(t *testing.T) {
	ctx := context.Background()
	db, m, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	r := &revisions{conn: &conn{ExecQuerier: db}, schema: "atlas_schema_revisions"}

	// Missing identifier gets inserted.
	m.ExpectQuery("(?s)SELECT version, description.*WHERE version = \\?").
		WithArgs(revisionID).
		WillReturnRows(revRows())
	m.ExpectExec("(?s)INSERT INTO .*VALUES").
		WithArgs(revisionID, sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), "op1", sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	id, err := r.ID(ctx, "op1")
	require.NoError(t, err)
	require.True(t, isUUID(id))

	// Existing identifier is reused.
	existing := "7f2a3f4b-8c5d-4e6f-9a1b-2c3d4e5f6a7b"
	m.ExpectQuery("(?s)SELECT version, description.*WHERE version = \\?").
		WithArgs(revisionID).
		WillReturnRows(revRows(revRow(revisionID, existing, 0, time.Now(), "", 0)))
	id2, err := r.ID(ctx, "op2")
	require.NoError(t, err)
	require.Equal(t, existing, id2)
	require.NoError(t, m.ExpectationsWereMet())
}
