// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

// Package clickhouse implements an Atlas schema driver for ClickHouse.
package clickhouse

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"strings"
	"time"

	"ariga.io/atlas/sql/clickhouse/internal/chversion"
	"ariga.io/atlas/sql/internal/sqlx"
	"ariga.io/atlas/sql/migrate"
	"ariga.io/atlas/sql/schema"
	"ariga.io/atlas/sql/sqlclient"
)

type (
	// Driver represents a ClickHouse driver for introspecting database schemas,
	// generating diff between schema elements and applying migrations changes.
	Driver struct {
		*conn
		schema.Differ
		schema.Inspector
		migrate.PlanApplier
		typeParser
		typeFormatter
	}

	// conn holds the connection and its metadata.
	conn struct {
		schema.ExecQuerier
		// The schema (database) bound to this connection, if the URL path was set.
		schema string
		// rawServerVersion is the version reported by SELECT version().
		rawServerVersion string
		// pin is the explicit server_version capability cap, if any.
		pin *chversion.V
		// version is the effective capability version.
		version chversion.V
		// prober checks runtime feature availability for this connection.
		prober *chversion.Prober
	}
)

var (
	_ migrate.Driver            = (*Driver)(nil)
	_ schema.Normalizer         = (*Driver)(nil)
	_ schema.TypeParseFormatter = (*Driver)(nil)
	_ migrate.StmtScanner       = (*Driver)(nil)
)

// DriverName holds the name used for registration.
const DriverName = "clickhouse"

// sqlOpen is a hook for tests replacing sql.Open.
var sqlOpen = sql.Open

func init() {
	sqlclient.Register(
		DriverName,
		sqlclient.OpenerFunc(opener),
		sqlclient.RegisterDriverOpener(Open),
		sqlclient.RegisterURLParser(parser{}),
		sqlclient.RegisterCodec(codec, codec),
		sqlclient.RegisterTxOpener(txOpener),
	)
}

func opener(ctx context.Context, u *url.URL) (*sqlclient.Client, error) {
	ur := parser{}.ParseURL(u)
	pin, err := parsePin(u)
	if err != nil {
		return nil, err
	}
	db, err := sqlOpen(DriverName, ur.DSN)
	if err != nil {
		return nil, err
	}
	drv, err := open(ctx, db, openConfig{pin: pin, schema: ur.Schema})
	if err != nil {
		if cerr := db.Close(); cerr != nil {
			err = fmt.Errorf("%w: %v", err, cerr)
		}
		return nil, err
	}
	return &sqlclient.Client{
		Name:   DriverName,
		DB:     db,
		URL:    ur,
		Driver: drv,
	}, nil
}

type openConfig struct {
	pin    *chversion.V
	schema string
}

// Open opens a new ClickHouse driver. It is registered as the driver opener used
// for re-opening connections from an existing schema.ExecQuerier.
func Open(db schema.ExecQuerier) (migrate.Driver, error) {
	return open(context.Background(), db, openConfig{})
}

func open(ctx context.Context, db schema.ExecQuerier, cfg openConfig) (*Driver, error) {
	rows, err := db.QueryContext(ctx, "SELECT version()")
	if err != nil {
		return nil, fmt.Errorf("clickhouse: query version: %w", err)
	}
	var raw string
	if err := sqlx.ScanOne(rows, &raw); err != nil {
		return nil, fmt.Errorf("clickhouse: scan version: %w", err)
	}
	effective, err := resolveVersion(raw, cfg.pin)
	if err != nil {
		return nil, err
	}
	c := &conn{
		ExecQuerier:      db,
		schema:           cfg.schema,
		rawServerVersion: raw,
		pin:              cfg.pin,
		version:          effective,
	}
	c.prober = chversion.NewProber(db, effective)
	return newDriver(c), nil
}

func newDriver(c *conn) *Driver {
	d := &Driver{conn: c}
	d.Differ = &differ{Diff: &sqlx.Diff{DiffDriver: &diff{conn: c}}}
	d.Inspector = &inspect{conn: c}
	d.PlanApplier = &planApply{conn: c}
	return d
}

// resolveVersion applies the driver's version policy.
func resolveVersion(raw string, pin *chversion.V) (chversion.V, error) {
	detected, err := chversion.Parse(raw)
	if err != nil {
		if pin != nil {
			return *pin, nil
		}
		return "", fmt.Errorf("clickhouse: unparseable server version %q; pass ?server_version=YY.M to assume capabilities of a verified version", raw)
	}
	if detected.LineLT(chversion.MinSupported.String()) {
		return "", fmt.Errorf("clickhouse: unsupported ClickHouse version %s; minimum supported is %s", raw, chversion.MinSupported)
	}
	if detected.CompareLine(chversion.LatestVerified.String()) > 0 {
		if pin == nil {
			return "", fmt.Errorf("clickhouse: unverified ClickHouse version %s; latest verified is %s. Pass ?server_version=YY.M to assume capabilities of a verified version", raw, chversion.LatestVerified)
		}
		return *pin, nil
	}
	if pin != nil && pin.Compare(string(detected)) < 0 {
		return *pin, nil
	}
	return detected, nil
}

func parsePin(u *url.URL) (*chversion.V, error) {
	s := u.Query().Get("server_version")
	if s == "" {
		return nil, nil
	}
	v, err := chversion.Parse(s)
	if err != nil {
		return nil, fmt.Errorf("clickhouse: invalid server_version %q: %w", s, err)
	}
	if v.LineLT(chversion.MinSupported.String()) {
		return nil, fmt.Errorf("clickhouse: server_version %q is below minimum supported %s", s, chversion.MinSupported)
	}
	if v.CompareLine(chversion.LatestVerified.String()) > 0 {
		return nil, fmt.Errorf("clickhouse: server_version %q is above latest verified %s", s, chversion.LatestVerified)
	}
	return &v, nil
}

// Version returns the raw version of the connected database.
func (d *Driver) Version() string { return d.rawServerVersion }

// SupportsTx reports that ClickHouse does not support transactions.
func (*Driver) SupportsTx() bool { return false }

func txOpener(context.Context, *sql.DB, *sql.TxOptions) (*sqlclient.Tx, error) {
	return nil, fmt.Errorf("clickhouse: transactions are not supported; use --tx-mode=none (or add the atlas:txmode none file directive)")
}

type parser struct{}

// ParseURL implements the sqlclient.URLParser interface.
func (parser) ParseURL(u *url.URL) *sqlclient.URL {
	nu := *u
	q := nu.Query()
	// server_version is an Atlas-only parameter and must not be passed to the driver.
	q.Del("server_version")
	nu.RawQuery = q.Encode()
	return &sqlclient.URL{
		URL:    u,
		DSN:    nu.String(),
		Schema: strings.TrimPrefix(u.Path, "/"),
	}
}

// ChangeSchema implements the sqlclient.SchemaChanger interface.
func (parser) ChangeSchema(u *url.URL, s string) *url.URL {
	nu := *u
	nu.Path = "/" + s
	return &nu
}

// Lock implements the schema.Locker interface. ClickHouse has no named or
// advisory locks; the lock is a no-op for now (documented limitation).
func (d *Driver) Lock(context.Context, string, time.Duration) (schema.UnlockFunc, error) {
	return func() error { return nil }, nil
}

// Snapshot implements migrate.Snapshoter. It verifies that the connection is
// bound to an empty schema/realm and returns a restore function.
func (d *Driver) Snapshot(ctx context.Context) (migrate.RestoreFunc, error) {
	if d.schema != "" {
		s, err := d.InspectSchema(ctx, d.schema, nil)
		if err != nil && !schema.IsNotExistError(err) {
			return nil, err
		}
		if s == nil {
			return d.SchemaRestoreFunc(schema.New(d.schema)), nil
		}
		if len(s.Tables) > 0 || len(s.Objects) > 0 {
			var reason string
			if len(s.Tables) > 0 {
				reason = fmt.Sprintf("found table %q in schema %q", s.Tables[0].Name, s.Name)
			} else {
				reason = fmt.Sprintf("found %d objects in schema %q", len(s.Objects), s.Name)
			}
			return nil, &migrate.NotCleanError{State: schema.NewRealm(s), Reason: reason}
		}
		return d.SchemaRestoreFunc(s), nil
	}
	realm, err := d.InspectRealm(ctx, nil)
	if err != nil {
		return nil, err
	}
	for _, s := range realm.Schemas {
		if len(s.Tables) > 0 {
			return nil, &migrate.NotCleanError{State: realm, Reason: fmt.Sprintf("found table %q in schema %q", s.Tables[0].Name, s.Name)}
		}
		if len(s.Objects) > 0 {
			return nil, &migrate.NotCleanError{State: realm, Reason: fmt.Sprintf("found %d objects in schema %q", len(s.Objects), s.Name)}
		}
	}
	return d.RealmRestoreFunc(realm), nil
}

// SchemaRestoreFunc returns a function that restores the given schema to its desired state.
func (d *Driver) SchemaRestoreFunc(desired *schema.Schema) migrate.RestoreFunc {
	return func(ctx context.Context) error {
		current, err := d.InspectSchema(ctx, desired.Name, nil)
		if err != nil && !schema.IsNotExistError(err) {
			return err
		}
		if current == nil {
			current = schema.New(desired.Name)
		}
		changes, err := d.SchemaDiff(current, desired)
		if err != nil {
			return err
		}
		return d.ApplyChanges(ctx, changes)
	}
}

// RealmRestoreFunc returns a function that restores the given realm to its desired state.
func (d *Driver) RealmRestoreFunc(desired *schema.Realm) migrate.RestoreFunc {
	return func(ctx context.Context) error {
		current, err := d.InspectRealm(ctx, nil)
		if err != nil {
			return err
		}
		changes, err := d.RealmDiff(current, desired)
		if err != nil {
			return err
		}
		return d.ApplyChanges(ctx, changes)
	}
}

// CheckClean implements migrate.CleanChecker.
func (d *Driver) CheckClean(ctx context.Context, revT *migrate.TableIdent) error {
	if revT == nil {
		revT = &migrate.TableIdent{}
	}
	if d.schema != "" {
		switch s, err := d.InspectSchema(ctx, d.schema, nil); {
		case err != nil && !schema.IsNotExistError(err):
			return err
		case err != nil || len(s.Tables) == 0 && len(s.Objects) == 0:
			return nil
		case (revT.Schema == "" || s.Name == revT.Schema) && len(s.Tables) == 1 && s.Tables[0].Name == revT.Name && len(s.Objects) == 0:
			return nil
		default:
			return &migrate.NotCleanError{State: schema.NewRealm(s), Reason: fmt.Sprintf("found table %q in schema %q", firstTable(s), s.Name)}
		}
	}
	r, err := d.InspectRealm(ctx, nil)
	if err != nil {
		return err
	}
	for _, s := range r.Schemas {
		if len(s.Objects) > 0 {
			return &migrate.NotCleanError{State: r, Reason: fmt.Sprintf("found objects in schema %q", s.Name)}
		}
		switch {
		case len(s.Tables) == 0:
		case len(s.Tables) == 1 && s.Name == revT.Schema && s.Tables[0].Name == revT.Name:
		case len(s.Tables) == 1:
			return &migrate.NotCleanError{State: r, Reason: fmt.Sprintf("found table %q in schema %q", s.Tables[0].Name, s.Name)}
		default:
			return &migrate.NotCleanError{State: r, Reason: fmt.Sprintf("found %d tables in schema %q", len(s.Tables), s.Name)}
		}
	}
	return nil
}

func firstTable(s *schema.Schema) string {
	if len(s.Tables) > 0 {
		return s.Tables[0].Name
	}
	if len(s.Objects) > 0 {
		return fmt.Sprintf("%T", s.Objects[0])
	}
	return ""
}

// NormalizeRealm implements schema.Normalizer.
func (d *Driver) NormalizeRealm(ctx context.Context, r *schema.Realm) (*schema.Realm, error) {
	return (&sqlx.DevDriver{Driver: d}).NormalizeRealm(ctx, r)
}

// NormalizeSchema implements schema.Normalizer.
func (d *Driver) NormalizeSchema(ctx context.Context, s *schema.Schema) (*schema.Schema, error) {
	return (&sqlx.DevDriver{Driver: d}).NormalizeSchema(ctx, s)
}
