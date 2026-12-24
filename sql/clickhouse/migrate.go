// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package clickhouse

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"ariga.io/atlas/sql/clickhouse/internal/chparse"
	"ariga.io/atlas/sql/internal/sqlx"
	"ariga.io/atlas/sql/migrate"
	"ariga.io/atlas/sql/schema"
)

// planApply implements migrate.PlanApplier for ClickHouse.
type planApply struct{ *conn }

var (
	_ migrate.PlanApplier = (*planApply)(nil)
	_ migrate.StmtScanner = (*Driver)(nil)
)

// PlanChanges returns a migration plan for the given changeset.
func (p *planApply) PlanChanges(_ context.Context, name string, changes []schema.Change, opts ...migrate.PlanOption) (*migrate.Plan, error) {
	s := &state{
		conn: p.conn,
		Plan: migrate.Plan{
			Name:          name,
			Transactional: false,
		},
	}
	for _, o := range opts {
		o(&s.PlanOptions)
	}
	if s.SchemaQualifier != nil {
		if err := sqlx.CheckChangesScope(s.PlanOptions, changes); err != nil {
			return nil, err
		}
	}
	if err := s.plan(orderChanges(changes)); err != nil {
		return nil, err
	}
	if err := sqlx.SetReversible(&s.Plan); err != nil {
		return nil, err
	}
	return &s.Plan, nil
}

// ApplyChanges applies the changes on the database.
func (p *planApply) ApplyChanges(ctx context.Context, changes []schema.Change, opts ...migrate.PlanOption) error {
	return sqlx.ApplyChanges(ctx, changes, p, opts...)
}

type state struct {
	*conn
	migrate.Plan
	migrate.PlanOptions
}

func (s *state) plan(changes []schema.Change) error {
	for _, c := range changes {
		if err := s.change(c); err != nil {
			return err
		}
	}
	return nil
}

func (s *state) add(cmd string, source schema.Change, reverse any) {
	s.Changes = append(s.Changes, &migrate.Change{
		Cmd:     cmd,
		Reverse: reverse,
		Source:  source,
	})
}

func (s *state) change(c schema.Change) error {
	switch c := c.(type) {
	case *schema.AddSchema:
		return s.addSchema(c)
	case *schema.DropSchema:
		return s.dropSchema(c)
	case *schema.ModifySchema:
		return fmt.Errorf("clickhouse: modifying database attributes is not supported")
	case *schema.AddTable:
		return s.addTable(c)
	case *schema.DropTable:
		return s.dropTable(c)
	case *schema.ModifyTable:
		return s.modifyTable(c)
	case *schema.RenameTable:
		return s.renameTable(c)
	case *schema.AddObject:
		return s.addObject(c.O, c)
	case *schema.DropObject:
		return s.dropObject(c.O, c)
	case *schema.ModifyObject:
		return s.modifyObject(c)
	case *schema.AddAttr:
		return fmt.Errorf("clickhouse: unsupported top-level attribute change %T", c.A)
	case *schema.DropAttr:
		return fmt.Errorf("clickhouse: unsupported top-level attribute change %T", c.A)
	case *schema.ModifyAttr:
		return fmt.Errorf("clickhouse: unsupported top-level attribute change %T", c.From)
	default:
		return fmt.Errorf("clickhouse: unsupported change %T", c)
	}
}

func (s *state) qualify(schemaName, name string) string {
	var q string
	switch {
	case s.SchemaQualifier != nil:
		q = *s.SchemaQualifier
	default:
		q = schemaName
	}
	if q == "" {
		return chparse.QuoteIdent(name)
	}
	return chparse.QuoteIdent(q) + "." + chparse.QuoteIdent(name)
}

func (s *state) tableName(t *schema.Table) string {
	sn := ""
	if t.Schema != nil {
		sn = t.Schema.Name
	}
	return s.qualify(sn, t.Name)
}

func (s *state) objectName(o schema.Object) (string, error) {
	var name, sn string
	switch o := o.(type) {
	case *View:
		name = o.Name
		if o.Schema != nil {
			sn = o.Schema.Name
		}
	case *MaterializedView:
		name = o.Name
		if o.Schema != nil {
			sn = o.Schema.Name
		}
	case *Dictionary:
		name = o.Name
		if o.Schema != nil {
			sn = o.Schema.Name
		}
	default:
		return "", fmt.Errorf("clickhouse: unsupported object type %T", o)
	}
	return s.qualify(sn, name), nil
}

func (s *state) addSchema(c *schema.AddSchema) error {
	var b strings.Builder
	b.WriteString("CREATE DATABASE ")
	if hasClause(c.Extra, &schema.IfNotExists{}) {
		b.WriteString("IF NOT EXISTS ")
	}
	b.WriteString(chparse.QuoteIdent(c.S.Name))
	if e, ok := attrOr[*Engine](c.S.Attrs); ok && e.Name != "" && e.Name != "Atomic" {
		expr := e.Expr
		if expr == "" {
			expr = e.Name
		}
		b.WriteString(" ENGINE = " + expr)
	}
	if cm := commentOf(c.S.Attrs); cm != "" {
		b.WriteString(" COMMENT " + quoteString(cm))
	}
	s.add(b.String(), c, "DROP DATABASE "+chparse.QuoteIdent(c.S.Name))
	return nil
}

func (s *state) dropSchema(c *schema.DropSchema) error {
	cmd := "DROP DATABASE "
	if hasClause(c.Extra, &schema.IfExists{}) {
		cmd += "IF EXISTS "
	}
	cmd += chparse.QuoteIdent(c.S.Name)
	s.add(cmd, c, nil)
	return nil
}

func hasClause(clauses []schema.Clause, target schema.Clause) bool {
	for _, c := range clauses {
		if fmt.Sprintf("%T", c) == fmt.Sprintf("%T", target) {
			return true
		}
	}
	return false
}

func (s *state) addTable(c *schema.AddTable) error {
	sql, err := s.createTableSQL(c.T)
	if err != nil {
		return err
	}
	s.add(sql, c, "DROP TABLE "+s.tableName(c.T))
	return nil
}

func (s *state) dropTable(c *schema.DropTable) error {
	cmd := "DROP TABLE "
	if hasClause(c.Extra, &schema.IfExists{}) {
		cmd += "IF EXISTS "
	}
	cmd += s.tableName(c.T)
	var rev any
	if sql, err := s.createTableSQL(c.T); err == nil {
		rev = sql
	}
	s.add(cmd, c, rev)
	return nil
}

func (s *state) renameTable(c *schema.RenameTable) error {
	cmd := fmt.Sprintf("RENAME TABLE %s TO %s", s.tableName(c.From), s.tableName(c.To))
	s.add(cmd, c, fmt.Sprintf("RENAME TABLE %s TO %s", s.tableName(c.To), s.tableName(c.From)))
	return nil
}

func (s *state) modifyTable(c *schema.ModifyTable) error {
	t := c.T
	for _, change := range c.Changes {
		if err := s.tableChange(t, change); err != nil {
			return err
		}
	}
	return nil
}

func (s *state) tableChange(t *schema.Table, change schema.Change) error {
	tn := s.tableName(t)
	switch change := change.(type) {
	case *schema.AddColumn:
		def, err := s.columnDef(change.C)
		if err != nil {
			return err
		}
		s.add(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s", tn, def), change, fmt.Sprintf("ALTER TABLE %s DROP COLUMN %s", tn, chparse.QuoteIdent(change.C.Name)))
	case *schema.DropColumn:
		s.add(fmt.Sprintf("ALTER TABLE %s DROP COLUMN %s", tn, chparse.QuoteIdent(change.C.Name)), change, nil)
	case *schema.ModifyColumn:
		def, err := s.columnDef(change.To)
		if err != nil {
			return err
		}
		old, err := s.columnDef(change.From)
		if err != nil {
			old = ""
		}
		var rev any
		if old != "" {
			rev = fmt.Sprintf("ALTER TABLE %s MODIFY COLUMN %s", tn, old)
		}
		s.add(fmt.Sprintf("ALTER TABLE %s MODIFY COLUMN %s", tn, def), change, rev)
	case *schema.RenameColumn:
		s.add(fmt.Sprintf("ALTER TABLE %s RENAME COLUMN %s TO %s", tn, chparse.QuoteIdent(change.From.Name), chparse.QuoteIdent(change.To.Name)), change,
			fmt.Sprintf("ALTER TABLE %s RENAME COLUMN %s TO %s", tn, chparse.QuoteIdent(change.To.Name), chparse.QuoteIdent(change.From.Name)))
	case *schema.AddIndex:
		cmd, err := s.addIndexSQL(t, change.I)
		if err != nil {
			return err
		}
		s.add(cmd, change, fmt.Sprintf("ALTER TABLE %s DROP INDEX %s", tn, chparse.QuoteIdent(change.I.Name)))
		// Materialize the new index so it applies to existing parts as well.
		s.add(fmt.Sprintf("ALTER TABLE %s MATERIALIZE INDEX %s", tn, chparse.QuoteIdent(change.I.Name)), change, nil)
	case *schema.DropIndex:
		s.add(fmt.Sprintf("ALTER TABLE %s DROP INDEX %s", tn, chparse.QuoteIdent(change.I.Name)), change, nil)
	case *schema.ModifyIndex:
		return fmt.Errorf("clickhouse: modifying index %q in place is not supported; drop and recreate the index", change.From.Name)
	case *schema.AddPrimaryKey, *schema.DropPrimaryKey, *schema.ModifyPrimaryKey:
		return fmt.Errorf("clickhouse: primary key changes are not supported in place for table %q; recreate the table", t.Name)
	case *schema.AddCheck:
		s.add(fmt.Sprintf("ALTER TABLE %s ADD CONSTRAINT %s CHECK %s", tn, chparse.QuoteIdent(change.C.Name), normalizeExpr(change.C.Expr)), change,
			fmt.Sprintf("ALTER TABLE %s DROP CONSTRAINT %s", tn, chparse.QuoteIdent(change.C.Name)))
	case *schema.DropCheck:
		s.add(fmt.Sprintf("ALTER TABLE %s DROP CONSTRAINT %s", tn, chparse.QuoteIdent(change.C.Name)), change, nil)
	case *schema.ModifyCheck:
		// Recreate the constraint.
		s.add(fmt.Sprintf("ALTER TABLE %s DROP CONSTRAINT %s", tn, chparse.QuoteIdent(change.From.Name)), change, nil)
		s.add(fmt.Sprintf("ALTER TABLE %s ADD CONSTRAINT %s CHECK %s", tn, chparse.QuoteIdent(change.To.Name), normalizeExpr(change.To.Expr)), change, nil)
	case *schema.AddAttr:
		return s.addTableAttr(t, change.A, change)
	case *schema.DropAttr:
		return s.dropTableAttr(t, change.A, change)
	case *schema.ModifyAttr:
		return s.modifyTableAttr(t, change.From, change.To, change)
	case *AddProjection:
		s.add(fmt.Sprintf("ALTER TABLE %s ADD PROJECTION %s (%s)", tn, chparse.QuoteIdent(change.P.Name), change.P.Query), change,
			fmt.Sprintf("ALTER TABLE %s DROP PROJECTION %s", tn, chparse.QuoteIdent(change.P.Name)))
		s.add(fmt.Sprintf("ALTER TABLE %s MATERIALIZE PROJECTION %s", tn, chparse.QuoteIdent(change.P.Name)), change, nil)
	case *DropProjection:
		s.add(fmt.Sprintf("ALTER TABLE %s DROP PROJECTION %s", tn, chparse.QuoteIdent(change.P.Name)), change, nil)
	case *ModifyProjection:
		// Recreate the projection to support all versions.
		s.add(fmt.Sprintf("ALTER TABLE %s DROP PROJECTION %s", tn, chparse.QuoteIdent(change.From.Name)), change, nil)
		s.add(fmt.Sprintf("ALTER TABLE %s ADD PROJECTION %s (%s)", tn, chparse.QuoteIdent(change.To.Name), change.To.Query), change, nil)
		s.add(fmt.Sprintf("ALTER TABLE %s MATERIALIZE PROJECTION %s", tn, chparse.QuoteIdent(change.To.Name)), change, nil)
	case *schema.AddForeignKey, *schema.DropForeignKey, *schema.ModifyForeignKey:
		return fmt.Errorf("clickhouse: foreign keys are not supported")
	default:
		return fmt.Errorf("clickhouse: unsupported table change %T", change)
	}
	return nil
}

func (s *state) addIndexSQL(t *schema.Table, idx *schema.Index) (string, error) {
	if len(idx.Parts) != 1 {
		return "", fmt.Errorf("clickhouse: index %q must have exactly one expression", idx.Name)
	}
	it, ok := attrOr[*IndexType](idx.Attrs)
	if !ok || it.T == "" {
		return "", fmt.Errorf("clickhouse: index %q is missing type", idx.Name)
	}
	expr := ""
	p := idx.Parts[0]
	switch {
	case p.C != nil:
		expr = chparse.QuoteIdent(p.C.Name)
	case p.X != nil:
		expr = exprString(p.X)
	default:
		return "", fmt.Errorf("clickhouse: index %q has an empty expression", idx.Name)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "ALTER TABLE %s ADD INDEX %s %s TYPE %s", s.tableName(t), chparse.QuoteIdent(idx.Name), expr, it.T)
	if g, ok := attrOr[*Granularity](idx.Attrs); ok && g.N > 0 {
		fmt.Fprintf(&b, " GRANULARITY %d", g.N)
	}
	return b.String(), nil
}

func (s *state) addTableAttr(t *schema.Table, attr schema.Attr, source schema.Change) error {
	tn := s.tableName(t)
	switch attr := attr.(type) {
	case *schema.Check:
		// Checks are normally emitted as AddCheck; support AddAttr as well.
		s.add(fmt.Sprintf("ALTER TABLE %s ADD CONSTRAINT %s CHECK %s", tn, chparse.QuoteIdent(attr.Name), normalizeExpr(attr.Expr)), source, nil)
	case *TTL:
		s.add(fmt.Sprintf("ALTER TABLE %s MODIFY TTL %s", tn, normalizeExpr(attr.X)), source, nil)
	case *Settings:
		return s.modifySettings(t, nil, attr.Values, source)
	case *schema.Comment:
		s.add(fmt.Sprintf("ALTER TABLE %s MODIFY COMMENT %s", tn, quoteString(attr.Text)), source, nil)
	case *Engine, *OrderBy, *PartitionBy, *SampleBy:
		return fmt.Errorf("clickhouse: modifying table %q %T in place is not supported; recreate the table", t.Name, attr)
	default:
		return fmt.Errorf("clickhouse: unsupported table attribute addition %T", attr)
	}
	return nil
}

func (s *state) dropTableAttr(t *schema.Table, attr schema.Attr, source schema.Change) error {
	tn := s.tableName(t)
	switch attr := attr.(type) {
	case *TTL:
		s.add(fmt.Sprintf("ALTER TABLE %s REMOVE TTL", tn), source, nil)
	case *schema.Comment:
		s.add(fmt.Sprintf("ALTER TABLE %s MODIFY COMMENT ''", tn), source, nil)
	case *Settings:
		return s.modifySettings(t, attr.Values, nil, source)
	case *Engine, *OrderBy, *PartitionBy, *SampleBy:
		return fmt.Errorf("clickhouse: modifying table %q %T in place is not supported; recreate the table", t.Name, attr)
	default:
		return fmt.Errorf("clickhouse: unsupported table attribute drop %T", attr)
	}
	return nil
}

func (s *state) modifyTableAttr(t *schema.Table, from, to schema.Attr, source schema.Change) error {
	tn := s.tableName(t)
	switch to := to.(type) {
	case *schema.Comment:
		s.add(fmt.Sprintf("ALTER TABLE %s MODIFY COMMENT %s", tn, quoteString(to.Text)), source, nil)
	case *TTL:
		s.add(fmt.Sprintf("ALTER TABLE %s MODIFY TTL %s", tn, normalizeExpr(to.X)), source, nil)
	case *Settings:
		f, _ := from.(*Settings)
		var old []Setting
		if f != nil {
			old = f.Values
		}
		return s.modifySettings(t, old, to.Values, source)
	case *Engine, *OrderBy, *PartitionBy, *SampleBy:
		return fmt.Errorf("clickhouse: modifying table %q %T in place is not supported; recreate the table", t.Name, to)
	default:
		return fmt.Errorf("clickhouse: unsupported table attribute modification %T -> %T", from, to)
	}
	return nil
}

func (s *state) modifySettings(t *schema.Table, old, next []Setting, source schema.Change) error {
	tn := s.tableName(t)
	oldMap := make(map[string]string, len(old))
	for _, v := range old {
		oldMap[v.Key] = v.Value
	}
	nextMap := make(map[string]string, len(next))
	for _, v := range next {
		nextMap[v.Key] = v.Value
	}
	var mod []string
	keys := make([]string, 0, len(nextMap))
	for k := range nextMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if oldMap[k] != nextMap[k] {
			mod = append(mod, k+" = "+nextMap[k])
		}
	}
	var oldKeys []string
	for k := range oldMap {
		if _, ok := nextMap[k]; !ok {
			oldKeys = append(oldKeys, k)
		}
	}
	sort.Strings(oldKeys)
	if len(mod) > 0 {
		s.add(fmt.Sprintf("ALTER TABLE %s MODIFY SETTING %s", tn, strings.Join(mod, ", ")), source, nil)
	}
	for _, k := range oldKeys {
		s.add(fmt.Sprintf("ALTER TABLE %s RESET SETTING %s", tn, chparse.QuoteIdent(k)), source, nil)
	}
	return nil
}

func (s *state) addObject(o schema.Object, source schema.Change) error {
	if u, ok := o.(*UnsupportedObject); ok {
		return fmt.Errorf("clickhouse: object %q (%s %s) is outside supported OSS features and cannot be created", u.Name, u.Kind, u.Engine)
	}
	name, err := s.objectName(o)
	if err != nil {
		return err
	}
	switch o := o.(type) {
	case *View:
		if strings.TrimSpace(o.Def) == "" {
			return fmt.Errorf("clickhouse: view %q has an empty definition", o.Name)
		}
		var b strings.Builder
		fmt.Fprintf(&b, "CREATE VIEW %s", name)
		if cm := commentOf(o.Attrs); cm != "" {
			fmt.Fprintf(&b, " COMMENT %s", quoteString(cm))
		}
		fmt.Fprintf(&b, " AS %s", normalizeExpr(o.Def))
		s.add(b.String(), source, "DROP VIEW "+name)
	case *MaterializedView:
		create, err := s.createMaterializedViewSQL(o, name)
		if err != nil {
			return err
		}
		s.add(create, source, "DROP VIEW "+name)
	case *Dictionary:
		create, err := s.createDictionarySQL(o, name)
		if err != nil {
			return err
		}
		s.add(create, source, "DROP DICTIONARY "+name)
	case *UnsupportedObject:
		return fmt.Errorf("clickhouse: object %q (%s %s) is outside supported OSS features and cannot be created", o.Name, o.Kind, o.Engine)
	default:
		return fmt.Errorf("clickhouse: unsupported object %T", o)
	}
	return nil
}

func (s *state) dropObject(o schema.Object, source schema.Change) error {
	if u, ok := o.(*UnsupportedObject); ok {
		return fmt.Errorf("clickhouse: object %q (%s %s) is outside supported OSS features and cannot be dropped", u.Name, u.Kind, u.Engine)
	}
	name, err := s.objectName(o)
	if err != nil {
		return err
	}
	switch o := o.(type) {
	case *View:
		s.add("DROP VIEW "+name, source, nil)
	case *MaterializedView:
		s.add("DROP VIEW "+name, source, nil)
	case *Dictionary:
		s.add("DROP DICTIONARY "+name, source, nil)
	case *UnsupportedObject:
		return fmt.Errorf("clickhouse: object %q (%s %s) is outside supported OSS features and cannot be dropped", o.Name, o.Kind, o.Engine)
	default:
		return fmt.Errorf("clickhouse: unsupported object %T", o)
	}
	return nil
}

func (s *state) modifyObject(c *schema.ModifyObject) error {
	// Recreate views/MVs/dictionaries for any definition change. This works on
	// all supported versions and relies on MATERIALIZE where applicable.
	switch to := c.To.(type) {
	case *View:
		// Drop and recreate.
		if err := s.dropObject(c.From, c); err != nil {
			return err
		}
		return s.addObject(to, c)
	case *MaterializedView, *Dictionary:
		if err := s.dropObject(c.From, c); err != nil {
			return err
		}
		return s.addObject(c.To, c)
	case *UnsupportedObject:
		return fmt.Errorf("clickhouse: object %q (%s %s) is outside supported OSS features and cannot be modified", to.Name, to.Kind, to.Engine)
	default:
		return fmt.Errorf("clickhouse: unsupported object modification %T -> %T", c.From, c.To)
	}
}

func (s *state) createTableSQL(t *schema.Table) (string, error) {
	e, ok := attrOr[*Engine](t.Attrs)
	if !ok || e.Name == "" {
		return "", fmt.Errorf("clickhouse: table %q is missing engine", t.Name)
	}
	if !supportedTableEngine(e.Name) {
		if strings.HasPrefix(e.Name, "Shared") {
			return "", fmt.Errorf("clickhouse: table %q uses Cloud-only engine %q (OSS features only)", t.Name, e.Name)
		}
		return "", fmt.Errorf("clickhouse: table %q uses unsupported or external engine %q", t.Name, e.Name)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "CREATE TABLE %s (", s.tableName(t))
	for i, c := range t.Columns {
		def, err := s.columnDef(c)
		if err != nil {
			return "", err
		}
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString("\n  ")
		b.WriteString(def)
	}
	for _, idx := range t.Indexes {
		def, err := indexInlineDef(idx)
		if err != nil {
			return "", err
		}
		b.WriteString(",\n  ")
		b.WriteString(def)
	}
	for _, ck := range t.Checks() {
		b.WriteString(",\n  ")
		fmt.Fprintf(&b, "CONSTRAINT %s CHECK %s", chparse.QuoteIdent(ck.Name), ck.Expr)
	}
	for _, a := range t.Attrs {
		if pj, ok := a.(*Projection); ok {
			fmt.Fprintf(&b, ",\n  PROJECTION %s (%s)", chparse.QuoteIdent(pj.Name), pj.Query)
		}
	}
	b.WriteString("\n)\n")
	engExpr := e.Expr
	if engExpr == "" {
		engExpr = e.Name
	}
	fmt.Fprintf(&b, "ENGINE = %s", engExpr)
	if pb, ok := attrOr[*PartitionBy](t.Attrs); ok && pb.X != "" {
		fmt.Fprintf(&b, "\nPARTITION BY %s", normalizeExpr(pb.X))
	}
	// Primary key clause: emit only if explicitly different from the sort key.
	orderAttr, hasOrder := attrOr[*OrderBy](t.Attrs)
	var orderParts, pkParts []*schema.IndexPart
	if hasOrder {
		orderParts = orderAttr.Parts
	}
	if t.PrimaryKey != nil {
		pkParts = t.PrimaryKey.Parts
	}
	if len(orderParts) == 0 && len(pkParts) > 0 {
		// PRIMARY KEY without ORDER BY: sort key defaults to the PK.
		orderParts = pkParts
	}
	if len(pkParts) > 0 && len(orderParts) > 0 && !keyPartsEqual(pkParts, orderParts) {
		fmt.Fprintf(&b, "\nPRIMARY KEY (%s)", joinKeyParts(pkParts))
	}
	if len(orderParts) > 0 {
		fmt.Fprintf(&b, "\nORDER BY (%s)", joinKeyParts(orderParts))
	} else if isMergeTree(e.Name) {
		fmt.Fprintf(&b, "\nORDER BY tuple()")
	}
	if sb, ok := attrOr[*SampleBy](t.Attrs); ok && sb.X != "" {
		fmt.Fprintf(&b, "\nSAMPLE BY %s", normalizeExpr(sb.X))
	}
	if ttl, ok := attrOr[*TTL](t.Attrs); ok && ttl.X != "" {
		fmt.Fprintf(&b, "\nTTL %s", normalizeExpr(ttl.X))
	}
	if st, ok := attrOr[*Settings](t.Attrs); ok && len(st.Values) > 0 {
		vals := make([]string, 0, len(st.Values))
		for _, v := range st.Values {
			vals = append(vals, v.Key+" = "+v.Value)
		}
		fmt.Fprintf(&b, "\nSETTINGS %s", strings.Join(vals, ", "))
	}
	if cm := commentOf(t.Attrs); cm != "" {
		fmt.Fprintf(&b, "\nCOMMENT %s", quoteString(cm))
	}
	return b.String(), nil
}

func isMergeTree(name string) bool {
	switch {
	case strings.HasSuffix(name, "MergeTree"):
		return true
	default:
		return false
	}
}

func (s *state) columnDef(c *schema.Column) (string, error) {
	var b strings.Builder
	b.WriteString(chparse.QuoteIdent(c.Name))
	b.WriteString(" ")
	b.WriteString(columnTypeFull(c))
	kind := defaultKind(c)
	if c.Default != nil {
		b.WriteString(" ")
		b.WriteString(kind)
		b.WriteString(" ")
		b.WriteString(exprString(c.Default))
	} else if kind != "DEFAULT" {
		// e.g. EPHEMERAL without an expression.
		b.WriteString(" ")
		b.WriteString(kind)
	}
	if cm := commentOf(c.Attrs); cm != "" {
		b.WriteString(" COMMENT ")
		b.WriteString(quoteString(cm))
	}
	if cc, ok := attrOr[*ColumnCodec](c.Attrs); ok && cc.X != "" {
		b.WriteString(" CODEC(")
		b.WriteString(cc.X)
		b.WriteString(")")
	}
	if ttl, ok := attrOr[*ColumnTTL](c.Attrs); ok && ttl.X != "" {
		b.WriteString(" TTL ")
		b.WriteString(normalizeExpr(ttl.X))
	}
	return b.String(), nil
}

func indexInlineDef(idx *schema.Index) (string, error) {
	if len(idx.Parts) != 1 {
		return "", fmt.Errorf("clickhouse: index %q must have exactly one expression", idx.Name)
	}
	it, ok := attrOr[*IndexType](idx.Attrs)
	if !ok || it.T == "" {
		return "", fmt.Errorf("clickhouse: index %q is missing type", idx.Name)
	}
	expr := ""
	switch p := idx.Parts[0]; {
	case p.C != nil:
		expr = chparse.QuoteIdent(p.C.Name)
	case p.X != nil:
		expr = exprString(p.X)
	default:
		return "", fmt.Errorf("clickhouse: index %q has an empty expression", idx.Name)
	}
	def := fmt.Sprintf("INDEX %s %s TYPE %s", chparse.QuoteIdent(idx.Name), expr, it.T)
	if g, ok := attrOr[*Granularity](idx.Attrs); ok && g.N > 0 {
		def += fmt.Sprintf(" GRANULARITY %d", g.N)
	}
	if cm := commentOf(idx.Attrs); cm != "" {
		def += " COMMENT " + quoteString(cm)
	}
	return def, nil
}

func joinKeyParts(parts []*schema.IndexPart) string {
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p.C != nil {
			out = append(out, chparse.QuoteIdent(p.C.Name))
		} else if p.X != nil {
			out = append(out, exprString(p.X))
		}
	}
	return strings.Join(out, ", ")
}

func (s *state) createMaterializedViewSQL(mv *MaterializedView, name string) (string, error) {
	if strings.TrimSpace(mv.Def) == "" {
		return "", fmt.Errorf("clickhouse: materialized view %q has an empty definition", mv.Name)
	}
	if mv.To != "" && mv.Engine != "" {
		return "", fmt.Errorf("clickhouse: materialized view %q cannot define both to and engine", mv.Name)
	}
	if mv.To != "" && mv.Populate {
		return "", fmt.Errorf("clickhouse: materialized view %q cannot use POPULATE with TO", mv.Name)
	}
	if mv.To == "" && mv.Engine == "" {
		return "", fmt.Errorf("clickhouse: materialized view %q requires to or engine", mv.Name)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "CREATE MATERIALIZED VIEW %s", name)
	if mv.To != "" {
		target, err := s.materializedTargetSQL(mv)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&b, " TO %s", target)
	}
	if mv.Engine != "" {
		e, err := validateEngine(mv.Engine, mv.Name)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&b, " ENGINE = %s", e.Expr)
	}
	if mv.Populate {
		b.WriteString(" POPULATE")
	}
	if cm := commentOf(mv.Attrs); cm != "" {
		fmt.Fprintf(&b, " COMMENT %s", quoteString(cm))
	}
	fmt.Fprintf(&b, " AS %s", normalizeExpr(mv.Def))
	return b.String(), nil
}

func (s *state) materializedTargetSQL(mv *MaterializedView) (string, error) {
	sn := ""
	if mv.Schema != nil {
		sn = mv.Schema.Name
	}
	target, err := canonicalMVTarget(mv.To, sn)
	if err != nil {
		return "", fmt.Errorf("clickhouse: materialized view %q target: %w", mv.Name, err)
	}
	parts, err := splitQualifiedIdent(target)
	if err != nil {
		return "", fmt.Errorf("clickhouse: materialized view %q target: %w", mv.Name, err)
	}
	if len(parts) == 2 {
		// A cross-database target keeps its explicit database and bypasses
		// SchemaQualifier, which applies only to the object's schema.
		return quoteTargetIdent(parts[0]) + "." + quoteTargetIdent(parts[1]), nil
	}
	q := sn
	if s.SchemaQualifier != nil {
		q = *s.SchemaQualifier
	}
	if q == "" {
		return quoteTargetIdent(parts[0]), nil
	}
	return quoteTargetIdent(q) + "." + quoteTargetIdent(parts[0]), nil
}

func (s *state) createDictionarySQL(d *Dictionary, name string) (string, error) {
	src := strings.TrimSpace(d.Source)
	if !strings.HasPrefix(strings.ToUpper(src), "CLICKHOUSE") {
		return "", fmt.Errorf("clickhouse: dictionary %q uses a non-ClickHouse source; only ClickHouse table sources are supported", d.Name)
	}
	if len(d.Keys) == 0 {
		return "", fmt.Errorf("clickhouse: dictionary %q has no keys", d.Name)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "CREATE DICTIONARY %s (", name)
	first := true
	for _, f := range append(append([]DictionaryField{}, d.Keys...), d.Attributes...) {
		if !first {
			b.WriteString(",")
		}
		first = false
		fmt.Fprintf(&b, "\n  %s %s", chparse.QuoteIdent(f.Name), f.Type)
		if f.Default != "" {
			fmt.Fprintf(&b, " DEFAULT %s", f.Default)
		}
	}
	b.WriteString("\n)\n")
	var keys []string
	for _, k := range d.Keys {
		keys = append(keys, chparse.QuoteIdent(k.Name))
	}
	fmt.Fprintf(&b, "PRIMARY KEY (%s)\n", strings.Join(keys, ", "))
	fmt.Fprintf(&b, "SOURCE(%s)\n", src)
	fmt.Fprintf(&b, "LAYOUT(%s)\n", d.Layout)
	if d.Lifetime != nil {
		min, max, err := canonicalLifetime(d.Lifetime)
		if err != nil {
			return "", fmt.Errorf("clickhouse: dictionary %q lifetime: %w", d.Name, err)
		}
		switch {
		case min == 0 && max == 0:
			b.WriteString("LIFETIME(0)\n")
		case !d.Lifetime.SetMin && !d.Lifetime.SetMax:
			// Preserve the scalar form for programmatic lifetimes without
			// explicit presence flags.
			fmt.Fprintf(&b, "LIFETIME(%d)\n", max)
		default:
			fmt.Fprintf(&b, "LIFETIME(MIN %d MAX %d)\n", min, max)
		}
	} else {
		b.WriteString("LIFETIME(0)\n")
	}
	if len(d.Settings) > 0 {
		vals := make([]string, 0, len(d.Settings))
		for _, v := range d.Settings {
			vals = append(vals, v.Key+" = "+v.Value)
		}
		fmt.Fprintf(&b, "SETTINGS(%s)\n", strings.Join(vals, ", "))
	}
	if cm := commentOf(d.Attrs); cm != "" {
		fmt.Fprintf(&b, "COMMENT %s", quoteString(cm))
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

func quoteString(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `'`, `''`)
	return "'" + s + "'"
}

// orderChanges orders top-level changes so objects are handled in dependency
// order relative to tables.
func orderChanges(changes []schema.Change) []schema.Change {
	out := append([]schema.Change(nil), changes...)
	rank := func(c schema.Change) int {
		switch c := c.(type) {
		case *schema.AddTable:
			return 10
		case *schema.AddObject:
			switch c.O.(type) {
			case *Dictionary:
				return 20
			case *View:
				return 30
			case *MaterializedView:
				return 40
			default:
				return 50
			}
		case *schema.DropObject:
			switch c.O.(type) {
			case *MaterializedView:
				return 10
			case *View:
				return 20
			case *Dictionary:
				return 30
			default:
				return 40
			}
		case *schema.DropTable:
			return 50
		case *schema.AddSchema:
			return 0
		case *schema.DropSchema:
			return 60
		default:
			return 15
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return rank(out[i]) < rank(out[j]) })
	return out
}

// ScanStmts implements migrate.StmtScanner for ClickHouse.
func (*Driver) ScanStmts(input string) ([]*migrate.Stmt, error) {
	return (&migrate.Scanner{
		ScannerOptions: migrate.ScannerOptions{
			MatchBegin:          false,
			MatchBeginAtomic:    false,
			MatchBeginTryCatch:  false,
			MatchDollarQuote:    true,
			BackslashEscapes:    true,
			HashComments:        true,
			DoubleSlashComments: true,
			NestedBlockComments: true,
		},
	}).Scan(input)
}
