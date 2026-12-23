// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package clickhouse

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"ariga.io/atlas/sql/clickhouse/internal/chparse"
	"ariga.io/atlas/sql/migrate"
)

const (
	revisionTable = "atlas_schema_revisions"
	revisionID    = ".atlas_cloud_identifier"
)

// revisions stores migration revisions in an insert-only ClickHouse table.
// Updates are represented by appending rows and reads select the latest row
// per version, avoiding asynchronous ALTER UPDATE mutations.
type revisions struct {
	conn   *conn
	schema string
}

var (
	_ migrate.RevisionReadWriter = (*revisions)(nil)
)

// RevisionsReadWriter returns a migrate.RevisionReadWriter for ClickHouse.
// The returned type also implements the CLI's RevisionReadWriter methods.
func (d *Driver) RevisionsReadWriter(_ context.Context, schema string) (migrate.RevisionReadWriter, error) {
	if schema == "" {
		return nil, fmt.Errorf("clickhouse: missing revision schema")
	}
	return &revisions{conn: d.conn, schema: schema}, nil
}

// Ident returns the revision table identifier.
func (r *revisions) Ident() *migrate.TableIdent {
	return &migrate.TableIdent{Name: revisionTable, Schema: r.schema}
}

// CurrentRevision returns the current (latest) revision in the revisions table.
func (r *revisions) CurrentRevision(ctx context.Context) (*migrate.Revision, error) {
	revs, err := r.ReadRevisions(ctx)
	if err != nil {
		return nil, err
	}
	if len(revs) == 0 {
		return nil, migrate.ErrRevisionNotExist
	}
	return revs[len(revs)-1], nil
}

// ID returns the current target identifier, inserting one if it does not exist.
func (r *revisions) ID(ctx context.Context, operatorV string) (string, error) {
	row, err := r.readVersion(ctx, revisionID)
	if err != nil && !errors.Is(err, migrate.ErrRevisionNotExist) {
		return "", err
	}
	if row == nil || row.deleted {
		id := newUUID()
		now := time.Now()
		if err := r.insert(ctx, &migrate.Revision{
			Version:         revisionID,
			Description:     id,
			ExecutedAt:      now,
			OperatorVersion: operatorV,
		}, false); err != nil {
			return "", fmt.Errorf("clickhouse: insert revision-table identifier: %w", err)
		}
		return id, nil
	}
	if !isUUID(row.rev.Description) {
		return "", fmt.Errorf("clickhouse: parse revision-table identifier: invalid UUID %q", row.rev.Description)
	}
	return row.rev.Description, nil
}

// Migrate creates the revision database and table if they do not exist.
func (r *revisions) Migrate(ctx context.Context) error {
	db := chparse.QuoteIdent(r.schema)
	if _, err := r.conn.ExecContext(ctx, "CREATE DATABASE IF NOT EXISTS "+db); err != nil {
		return fmt.Errorf("clickhouse: creating revision database: %w", err)
	}
	q := fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
  version String,
  description String,
  type UInt8,
  applied UInt32,
  total UInt32,
  executed_at DateTime64(9),
  execution_time Int64,
  error String,
  error_stmt String,
  hash String,
  partial_hashes String,
  operator_version String,
  deleted UInt8 DEFAULT 0,
  write_time DateTime64(9) DEFAULT now64(9)
) ENGINE = MergeTree ORDER BY (version, write_time, applied, total, deleted)`, r.table())
	if _, err := r.conn.ExecContext(ctx, q); err != nil {
		return fmt.Errorf("clickhouse: creating revision table: %w", err)
	}
	return nil
}

func (r *revisions) table() string {
	return chparse.QuoteIdent(r.schema) + "." + chparse.QuoteIdent(revisionTable)
}

// ReadRevisions implements migrate.RevisionReadWriter.
func (r *revisions) ReadRevisions(ctx context.Context) ([]*migrate.Revision, error) {
	rows, err := r.conn.QueryContext(ctx,
		fmt.Sprintf(`SELECT version, description, type, applied, total, executed_at, execution_time, error, error_stmt, hash, partial_hashes, operator_version, deleted
FROM %s WHERE version != ? ORDER BY version, write_time, applied, total, deleted`, r.table()),
		revisionID)
	if err != nil {
		return nil, fmt.Errorf("clickhouse: reading revisions: %w", err)
	}
	defer rows.Close()
	latest := make(map[string]*revisionRow)
	for rows.Next() {
		row, err := scanRevisionRow(rows)
		if err != nil {
			return nil, err
		}
		latest[row.rev.Version] = row
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("clickhouse: iterating revisions: %w", err)
	}
	versions := make([]string, 0, len(latest))
	for v := range latest {
		versions = append(versions, v)
	}
	sort.Strings(versions)
	out := make([]*migrate.Revision, 0, len(versions))
	for _, v := range versions {
		if row := latest[v]; !row.deleted {
			out = append(out, row.rev)
		}
	}
	return out, nil
}

// ReadRevision implements migrate.RevisionReadWriter.
func (r *revisions) ReadRevision(ctx context.Context, v string) (*migrate.Revision, error) {
	if v == revisionID {
		return nil, errors.New("cannot read revision-table identifier as revision")
	}
	row, err := r.readVersion(ctx, v)
	if err != nil {
		return nil, err
	}
	if row.deleted {
		return nil, migrate.ErrRevisionNotExist
	}
	return row.rev, nil
}

type revisionRow struct {
	rev     *migrate.Revision
	deleted bool
}

func (r *revisions) readVersion(ctx context.Context, v string) (*revisionRow, error) {
	rows, err := r.conn.QueryContext(ctx,
		fmt.Sprintf(`SELECT version, description, type, applied, total, executed_at, execution_time, error, error_stmt, hash, partial_hashes, operator_version, deleted
FROM %s WHERE version = ? ORDER BY write_time, applied, total, deleted`, r.table()),
		v)
	if err != nil {
		return nil, fmt.Errorf("clickhouse: reading revision %q: %w", v, err)
	}
	defer rows.Close()
	var latest *revisionRow
	for rows.Next() {
		row, err := scanRevisionRow(rows)
		if err != nil {
			return nil, err
		}
		latest = row
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("clickhouse: iterating revision %q: %w", v, err)
	}
	if latest == nil {
		return nil, migrate.ErrRevisionNotExist
	}
	return latest, nil
}

// WriteRevision implements migrate.RevisionReadWriter. It appends a new row.
func (r *revisions) WriteRevision(ctx context.Context, rev *migrate.Revision) error {
	if rev.Version == revisionID {
		return errors.New("writing the revision-table identifier is not allowed")
	}
	return r.insert(ctx, rev, false)
}

// DeleteRevision appends a tombstone row for the given version.
func (r *revisions) DeleteRevision(ctx context.Context, v string) error {
	if v == revisionID {
		return errors.New("deleting the revision-table identifier is not allowed")
	}
	return r.insert(ctx, &migrate.Revision{Version: v, ExecutedAt: time.Now()}, true)
}

func (r *revisions) insert(ctx context.Context, rev *migrate.Revision, deleted bool) error {
	q := fmt.Sprintf(`INSERT INTO %s (version, description, type, applied, total, executed_at, execution_time, error, error_stmt, hash, partial_hashes, operator_version, deleted) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, r.table())
	del := uint8(0)
	if deleted {
		del = 1
	}
	executed := rev.ExecutedAt
	if executed.IsZero() {
		executed = time.Now()
	}
	_, err := r.conn.ExecContext(ctx, q,
		rev.Version,
		rev.Description,
		uint8(rev.Type),     //nolint:gosec // RevisionType is a small bitmask.
		uint32(rev.Applied), //nolint:gosec // Applied is bounded by statement count.
		uint32(rev.Total),   //nolint:gosec // Total is bounded by statement count.
		executed,
		int64(rev.ExecutionTime),
		rev.Error,
		rev.ErrorStmt,
		rev.Hash,
		strings.Join(rev.PartialHashes, "\n"),
		rev.OperatorVersion,
		del,
	)
	if err != nil {
		return fmt.Errorf("clickhouse: writing revision %q: %w", rev.Version, err)
	}
	return nil
}

type scanner interface {
	Scan(dest ...any) error
}

func scanRevisionRow(s scanner) (*revisionRow, error) {
	var (
		version, partial                    string
		description, errText, errStmt, hash sql.NullString
		operator                            sql.NullString
		typ, applied, total, execTime, del  sql.NullInt64
		executed                            sql.NullTime
	)
	if err := s.Scan(&version, &description, &typ, &applied, &total, &executed, &execTime, &errText, &errStmt, &hash, &partial, &operator, &del); err != nil {
		return nil, fmt.Errorf("clickhouse: scanning revision: %w", err)
	}
	rev := &migrate.Revision{
		Version:         version,
		Description:     description.String,
		Type:            migrate.RevisionType(typ.Int64), //nolint:gosec // Stored as UInt8. Only non-negative values are read.
		Applied:         int(applied.Int64),
		Total:           int(total.Int64),
		ExecutedAt:      executed.Time,
		ExecutionTime:   time.Duration(execTime.Int64),
		Error:           errText.String,
		ErrorStmt:       errStmt.String,
		Hash:            hash.String,
		OperatorVersion: operator.String,
	}
	if partial != "" {
		rev.PartialHashes = strings.Split(partial, "\n")
	}
	return &revisionRow{rev: rev, deleted: del.Int64 != 0}, nil
}

func newUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// Fallback to a timestamp-based value; this should never happen in practice.
		now := time.Now().UnixNano()
		for i := range b {
			b[i] = byte(now >> (uint(i) * 8)) //nolint:gosec // Deterministic fallback UUID bytes.
		}
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, c := range s {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
				return false
			}
		}
	}
	return true
}
