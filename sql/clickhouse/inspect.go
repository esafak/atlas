// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package clickhouse

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"ariga.io/atlas/sql/clickhouse/internal/chparse"
	"ariga.io/atlas/sql/clickhouse/internal/chversion"
	"ariga.io/atlas/sql/internal/sqlx"
	"ariga.io/atlas/sql/schema"
)

// inspect implements schema.Inspector for ClickHouse.
type inspect struct{ *conn }

var _ schema.Inspector = (*inspect)(nil)

// InspectRealm returns schema descriptions of all resources in the realm.
func (i *inspect) InspectRealm(ctx context.Context, opts *schema.InspectRealmOption) (_ *schema.Realm, err error) {
	schemas, err := i.schemas(ctx, opts)
	if err != nil {
		return nil, err
	}
	r := schema.NewRealm(schemas...)
	mode := sqlx.ModeInspectRealm(opts)
	if mode.Is(schema.InspectTables) || mode.Is(schema.InspectViews) || mode.Is(schema.InspectObjects) {
		for _, s := range schemas {
			if err := i.inspectSchema(ctx, s, nil); err != nil {
				return nil, err
			}
		}
		sqlx.LinkSchemaTables(schemas)
	}
	if opts != nil && len(opts.Exclude) > 0 {
		r, err = schema.ExcludeRealm(r, opts.Exclude)
		if err != nil {
			return nil, err
		}
	}
	return r, nil
}

// InspectSchema returns schema descriptions of the tables in the given schema.
func (i *inspect) InspectSchema(ctx context.Context, name string, opts *schema.InspectOptions) (*schema.Schema, error) {
	if name == "" {
		name = i.schema
	}
	if name == "" {
		return nil, fmt.Errorf("clickhouse: missing schema name")
	}
	schemas, err := i.schemas(ctx, &schema.InspectRealmOption{Schemas: []string{name}})
	if err != nil {
		return nil, err
	}
	switch n := len(schemas); {
	case n == 0:
		return nil, &schema.NotExistError{Err: fmt.Errorf("clickhouse: schema %q was not found", name)}
	case n > 1:
		return nil, fmt.Errorf("clickhouse: %d schemas were found for %q", n, name)
	}
	s := schemas[0]
	r := schema.NewRealm(s)
	mode := sqlx.ModeInspectSchema(opts)
	if mode.Is(schema.InspectTables) || mode.Is(schema.InspectViews) || mode.Is(schema.InspectObjects) {
		if err := i.inspectSchema(ctx, s, opts); err != nil {
			return nil, err
		}
	}
	if opts != nil && len(opts.Exclude) > 0 {
		if _, err := schema.ExcludeSchema(s, opts.Exclude); err != nil {
			return nil, err
		}
	}
	_ = r
	return s, nil
}

func (i *inspect) schemas(ctx context.Context, opts *schema.InspectRealmOption) ([]*schema.Schema, error) {
	q := "SELECT name, engine, comment FROM system.databases"
	var (
		args  []any
		conds = []string{"name NOT IN ('system', 'information_schema', 'INFORMATION_SCHEMA')"}
	)
	if opts != nil && len(opts.Schemas) > 0 {
		switch n := len(opts.Schemas); {
		case n == 1 && opts.Schemas[0] != "":
			conds = append(conds, "name = ?")
			args = append(args, opts.Schemas[0])
		case n >= 1:
			conds = append(conds, "name IN ("+strings.TrimSuffix(strings.Repeat("?,", len(opts.Schemas)), ",")+")")
			for _, s := range opts.Schemas {
				args = append(args, s)
			}
		}
	}
	q += " WHERE " + strings.Join(conds, " AND ") + " ORDER BY name"
	rows, err := i.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("clickhouse: querying databases: %w", err)
	}
	defer rows.Close()
	var schemas []*schema.Schema
	for rows.Next() {
		var name, engine string
		var comment sql.NullString
		if err := rows.Scan(&name, &engine, &comment); err != nil {
			return nil, fmt.Errorf("clickhouse: scanning databases: %w", err)
		}
		s := schema.New(name)
		if engine != "" && engine != "Atomic" {
			s.AddAttrs(&Engine{Name: engine, Expr: engine})
		}
		if comment.Valid && comment.String != "" {
			s.AddAttrs(&schema.Comment{Text: comment.String})
		}
		schemas = append(schemas, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("clickhouse: iterating databases: %w", err)
	}
	return schemas, nil
}

// tablesQuery returns the system.tables query adapted to the effective server
// version. Columns added in newer versions are projected as empty strings when
// the server predates them.
func (i *inspect) tablesQuery() string {
	owner := "'' AS owner_table"
	if i.version.GTE(chversion.CapSystemTablesOwnerTable.Min.String()) {
		owner = "owner_table"
	}
	target := "'' AS target_database, '' AS target_table"
	if i.version.GTE(chversion.CapSystemTablesTargetColumns.Min.String()) {
		target = "target_database, target_table"
	}
	return fmt.Sprintf("SELECT name, engine, create_table_query, comment, %s, %s, sorting_key, primary_key, partition_key, sampling_key, as_select FROM system.tables WHERE database = ? AND is_temporary = 0 ORDER BY name", owner, target)
}

type tableRow struct {
	name, engine      string
	create, comment   string
	owner             string
	targetDB, targetT string
	sorting, primary  string
	partition, sample string
	asSelect          string
}

func (i *inspect) inspectSchema(ctx context.Context, s *schema.Schema, opts *schema.InspectOptions) error {
	rows, err := i.QueryContext(ctx, i.tablesQuery(), s.Name)
	if err != nil {
		return fmt.Errorf("clickhouse: querying tables for %q: %w", s.Name, err)
	}
	defer rows.Close()
	var list []tableRow
	for rows.Next() {
		var (
			name, engine, create, comment, owner, targetDB, targetT, sorting, primary, partition, sample, asSelect sql.NullString
		)
		if err := rows.Scan(&name, &engine, &create, &comment, &owner, &targetDB, &targetT, &sorting, &primary, &partition, &sample, &asSelect); err != nil {
			return fmt.Errorf("clickhouse: scanning tables for %q: %w", s.Name, err)
		}
		list = append(list, tableRow{
			name: name.String, engine: engine.String, create: create.String, comment: comment.String,
			owner: owner.String, targetDB: targetDB.String, targetT: targetT.String,
			sorting: sorting.String, primary: primary.String, partition: partition.String,
			sample: sample.String, asSelect: asSelect.String,
		})
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("clickhouse: iterating tables for %q: %w", s.Name, err)
	}
	filter := func(name string) bool {
		if opts == nil || len(opts.Tables) == 0 {
			return true
		}
		for _, t := range opts.Tables {
			if t == name {
				return true
			}
		}
		return false
	}
	for _, row := range list {
		if row.owner != "" || strings.HasPrefix(row.name, ".inner") {
			// Inner table of a materialized view.
			continue
		}
		if !filter(row.name) {
			continue
		}
		if err := i.addTable(s, row); err != nil {
			return err
		}
	}
	return nil
}

func (i *inspect) addTable(s *schema.Schema, row tableRow) error {
	if row.engine == "Dictionary" || strings.HasPrefix(strings.ToUpper(strings.TrimSpace(row.create)), "CREATE DICTIONARY") {
		return addDictionary(s, row)
	}
	switch row.engine {
	case "View":
		v := &View{Name: row.name, Schema: s, Def: row.asSelect}
		if v.Def == "" {
			v.Def = sqlAfterTopLevel(row.create, "AS")
		}
		v.Def = stripSchemaQualifier(strings.TrimSpace(v.Def), s.Name)
		if row.comment != "" {
			v.AddAttrs(&schema.Comment{Text: row.comment})
		}
		s.AddObjects(v)
		return nil
	case "MaterializedView":
		mv := &MaterializedView{Name: row.name, Schema: s, Def: row.asSelect}
		if mv.Def == "" {
			mv.Def = sqlAfterTopLevel(row.create, "AS")
		}
		mv.Def = stripSchemaQualifier(strings.TrimSpace(mv.Def), s.Name)
		if err := parseMaterializedHeader(row.create, row, mv); err != nil {
			return err
		}
		if row.comment != "" {
			mv.AddAttrs(&schema.Comment{Text: row.comment})
		}
		s.AddObjects(mv)
		return nil
	case "WindowView", "LiveView":
		s.AddObjects(&UnsupportedObject{
			Name: row.name, SchemaName: s.Name, Kind: "view", Engine: row.engine, Create: row.create,
		})
		return nil
	}
	if !supportedTableEngine(row.engine) {
		s.AddObjects(&UnsupportedObject{
			Name: row.name, SchemaName: s.Name, Kind: "table", Engine: row.engine, Create: row.create,
		})
		return nil
	}
	parsed, err := chparse.ParseCreateTable(row.create)
	if err != nil {
		return fmt.Errorf("clickhouse: parsing CREATE TABLE for %q: %w", row.name, err)
	}
	parsed.Engine = row.engine
	if parsed.EngineExpr == "" {
		parsed.EngineExpr = row.engine
	}
	t := &schema.Table{Name: row.name, Schema: s}
	for _, pc := range parsed.Columns {
		ti := parseTypeInfo(pc.Type)
		c := &schema.Column{
			Name: pc.Name,
			Type: &schema.ColumnType{
				Type: &schema.UnsupportedType{T: ti.Base},
				Raw:  ti.Full,
				Null: ti.Null,
			},
		}
		if pc.DefaultExpr != "" {
			c.Default = &schema.RawExpr{X: pc.DefaultExpr}
		}
		if pc.DefaultKind != "" && !strings.EqualFold(pc.DefaultKind, "DEFAULT") {
			c.AddAttrs(&DefaultKind{K: strings.ToUpper(pc.DefaultKind)})
		}
		if pc.Comment != "" {
			c.AddAttrs(&schema.Comment{Text: pc.Comment})
		}
		if pc.Codec != "" {
			c.AddAttrs(&ColumnCodec{X: pc.Codec})
		}
		if pc.TTL != "" {
			c.AddAttrs(&ColumnTTL{X: pc.TTL})
		}
		t.AddColumns(c)
	}
	// Engine and table clauses.
	t.AddAttrs(&Engine{Name: parsed.Engine, Expr: parsed.EngineExpr})
	sortParts := parsed.OrderBy
	if len(sortParts) == 0 && row.sorting != "" {
		sortParts = chparse.ParseKeyParts(row.sorting)
	}
	if parts := buildKeyParts(t, sortParts); len(parts) > 0 {
		t.AddAttrs(&OrderBy{Parts: parts, Raw: joinParts(sortParts)})
	}
	pkParts := parsed.PrimaryKey
	if len(pkParts) == 0 && row.primary != "" {
		pkParts = chparse.ParseKeyParts(row.primary)
	}
	if parts := buildKeyParts(t, pkParts); len(parts) > 0 {
		pk := &schema.Index{}
		pk.AddParts(parts...)
		t.SetPrimaryKey(pk)
	}
	if parsed.PartitionBy != "" {
		t.AddAttrs(&PartitionBy{X: parsed.PartitionBy})
	} else if row.partition != "" {
		t.AddAttrs(&PartitionBy{X: row.partition})
	}
	if parsed.SampleBy != "" {
		t.AddAttrs(&SampleBy{X: parsed.SampleBy})
	} else if row.sample != "" {
		t.AddAttrs(&SampleBy{X: row.sample})
	}
	if parsed.HasTTL && parsed.TTL != "" {
		t.AddAttrs(&TTL{X: parsed.TTL})
	}
	if len(parsed.Settings) > 0 {
		vals := make([]Setting, 0, len(parsed.Settings))
		for _, s := range parsed.Settings {
			vals = append(vals, Setting{Key: s.Key, Value: s.Value})
		}
		if vals = normalizeSettings(vals); len(vals) > 0 {
			t.AddAttrs(&Settings{Values: vals})
		}
	}
	comment := row.comment
	if comment == "" && parsed.HasComment {
		comment = parsed.Comment
	}
	if comment != "" {
		t.AddAttrs(&schema.Comment{Text: comment})
	}
	for _, c := range parsed.Checks {
		t.AddChecks(&schema.Check{Name: c.Name, Expr: c.Expr})
	}
	for _, pi := range parsed.Indexes {
		idx := schema.NewIndex(pi.Name)
		idx.AddAttrs(&IndexType{T: pi.Type})
		if pi.Granularity > 0 {
			idx.AddAttrs(&Granularity{N: pi.Granularity})
		}
		if pi.Comment != "" {
			idx.AddAttrs(&schema.Comment{Text: pi.Comment})
		}
		if c := simpleColumnRef(t, pi.Expr); c != nil {
			idx.AddColumns(c)
		} else {
			idx.AddExprs(&schema.RawExpr{X: strings.TrimSpace(pi.Expr)})
		}
		t.AddIndexes(idx)
	}
	for _, pj := range parsed.Projections {
		var vals []Setting
		for _, s := range pj.Settings {
			vals = append(vals, Setting{Key: s.Key, Value: s.Value})
		}
		t.AddAttrs(&Projection{Name: pj.Name, Query: pj.Query, Settings: vals})
	}
	s.AddTables(t)
	return nil
}

func supportedTableEngine(name string) bool {
	switch name {
	case "MergeTree", "ReplacingMergeTree", "SummingMergeTree", "AggregatingMergeTree",
		"CollapsingMergeTree", "VersionedCollapsingMergeTree", "GraphiteMergeTree",
		"ReplicatedMergeTree", "ReplicatedReplacingMergeTree", "ReplicatedSummingMergeTree",
		"ReplicatedAggregatingMergeTree", "ReplicatedCollapsingMergeTree",
		"ReplicatedVersionedCollapsingMergeTree", "ReplicatedGraphiteMergeTree",
		"Memory", "Null", "Buffer", "Merge":
		return true
	}
	return false
}

func buildKeyParts(t *schema.Table, raw []string) []*schema.IndexPart {
	var parts []*schema.IndexPart
	for _, r := range raw {
		r = strings.TrimSpace(r)
		if r == "" {
			continue
		}
		p := &schema.IndexPart{}
		if c := simpleColumnRef(t, r); c != nil {
			p.C = c
		} else {
			p.X = &schema.RawExpr{X: r}
		}
		parts = append(parts, p)
	}
	return parts
}

func simpleColumnRef(t *schema.Table, expr string) *schema.Column {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return nil
	}
	// Strip optional ASC/DESC for matching a column reference.
	upper := strings.ToUpper(expr)
	for _, suffix := range []string{" DESC", " ASC"} {
		if strings.HasSuffix(upper, suffix) {
			expr = strings.TrimSpace(expr[:len(expr)-len(suffix)])
			break
		}
	}
	name := chparse.UnquoteIdent(expr)
	c, ok := t.Column(name)
	if !ok {
		return nil
	}
	return c
}

func joinParts(parts []string) string {
	return strings.Join(parts, ", ")
}

var (
	reEngine = regexp.MustCompile(`(?i)\bENGINE\s*=\s*`)
)

func parseMaterializedHeader(create string, row tableRow, mv *MaterializedView) error {
	sn := ""
	if mv.Schema != nil {
		sn = mv.Schema.Name
	}
	target, ok, header, err := scanMaterializedHeader(create, sn)
	if err != nil {
		// Invalid metadata should not abort schema inspection. Fall back to the
		// system.tables target columns and avoid scanning arbitrary DDL text
		// (such as the SELECT body) for header attributes.
		header = ""
	} else if ok {
		mv.To = target
	}
	if loc := reEngine.FindStringIndex(header); loc != nil {
		// Engine expression runs until POPULATE/TO/comment/end of header.
		rest := strings.TrimSpace(header[loc[1]:])
		for _, kw := range []string{" POPULATE", " TO ", " COMMENT"} {
			if i := strings.Index(strings.ToUpper(rest), kw); i >= 0 {
				rest = strings.TrimSpace(rest[:i])
			}
		}
		mv.Engine = rest
	}
	mv.Populate = regexp.MustCompile(`(?i)\bPOPULATE\b`).MatchString(header)
	if mv.To == "" && row.targetT != "" && !strings.HasPrefix(row.targetT, ".inner") {
		parts := []string{row.targetT}
		if row.targetDB != "" {
			parts = []string{row.targetDB, row.targetT}
		}
		target, err := canonicalMVTargetParts(parts, sn)
		if err != nil {
			return fmt.Errorf("clickhouse: materialized view %q target: %w", mv.Name, err)
		}
		mv.To = target
	}
	return nil
}

// scanMaterializedHeader scans a CREATE MATERIALIZED VIEW statement up to the
// top-level AS query delimiter, consuming the view name and any TO target
// before checking for clause keywords so names such as demo.as and demo.to or
// targets such as other.as are not mistaken for delimiters.
func scanMaterializedHeader(create, schemaName string) (target string, hasTarget bool, header string, err error) {
	i, err := skipMaterializedViewName(create)
	if err != nil {
		return "", false, "", err
	}
	depth := 0
	header = create
	for i < len(create) {
		c := create[i]
		switch {
		case c == '\'':
			next, err := skipSingleQuoted(create, i)
			if err != nil {
				return "", false, "", err
			}
			i = next
		case c == '`' || c == '"':
			_, next, err := parseQuotedIdentAt(create, i)
			if err != nil {
				return "", false, "", err
			}
			i = next
		case c == '/' && i+1 < len(create) && create[i+1] == '*':
			next, err := skipBlockComment(create, i)
			if err != nil {
				return "", false, "", err
			}
			i = next
		case c == '/' && i+1 < len(create) && create[i+1] == '/':
			i += 2
			for i < len(create) && create[i] != '\n' {
				i++
			}
		case c == '-' && i+1 < len(create) && create[i+1] == '-':
			i += 2
			for i < len(create) && create[i] != '\n' {
				i++
			}
		case c == '#':
			i++
			for i < len(create) && create[i] != '\n' {
				i++
			}
		case c == '(':
			depth++
			i++
		case c == ')':
			if depth > 0 {
				depth--
			}
			i++
		case depth == 0 && !hasTarget && isTopLevelKeywordAt(create, i, "TO"):
			rest := create[i+len("TO"):]
			parts, remaining, err := parseQualifiedIdentPrefix(rest)
			if err != nil {
				return "", false, "", fmt.Errorf("parsing TO target: %w", err)
			}
			if target, err = canonicalMVTargetParts(parts, schemaName); err != nil {
				return "", false, "", fmt.Errorf("parsing TO target: %w", err)
			}
			hasTarget = true
			i += len("TO") + len(rest) - len(remaining)
		case depth == 0 && isTopLevelKeywordAt(create, i, "AS"):
			return target, hasTarget, create[:i], nil
		default:
			i++
		}
	}
	return target, hasTarget, header, nil
}

// skipMaterializedViewName consumes the CREATE MATERIALIZED VIEW declaration
// through the qualified view name, returning the index of the remaining text.
func skipMaterializedViewName(s string) (int, error) {
	i := skipIdentSpaces(s, 0)
	word, next := peekHeaderWord(s, i)
	if !strings.EqualFold(word, "CREATE") && !strings.EqualFold(word, "ATTACH") {
		return 0, fmt.Errorf("expected CREATE or ATTACH, got %q", word)
	}
	i = next
	for {
		word, next = peekHeaderWord(s, i)
		switch {
		case strings.EqualFold(word, "OR"), strings.EqualFold(word, "REPLACE"), strings.EqualFold(word, "TEMPORARY"):
			i = next
		case strings.EqualFold(word, "MATERIALIZED"):
			w, n := peekHeaderWord(s, next)
			if !strings.EqualFold(w, "VIEW") {
				return 0, fmt.Errorf("expected VIEW after MATERIALIZED, got %q", w)
			}
			i = n
			goto name
		default:
			return 0, fmt.Errorf("expected MATERIALIZED VIEW, got %q", word)
		}
	}
name:
	word, next = peekHeaderWord(s, i)
	if strings.EqualFold(word, "IF") {
		w, n := peekHeaderWord(s, next)
		if strings.EqualFold(w, "NOT") {
			w, n = peekHeaderWord(s, n)
			if !strings.EqualFold(w, "EXISTS") {
				return 0, fmt.Errorf("expected EXISTS after IF NOT, got %q", w)
			}
			i = n
		}
	}
	i = skipIdentSpaces(s, i)
	_, rest, err := parseQualifiedIdentPrefix(s[i:])
	if err != nil {
		return 0, fmt.Errorf("parsing materialized view name: %w", err)
	}
	return i + len(s[i:]) - len(rest), nil
}

func peekHeaderWord(s string, i int) (string, int) {
	i = skipIdentSpaces(s, i)
	start := i
	for i < len(s) {
		r, size := utf8.DecodeRuneInString(s[i:])
		if !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '$') {
			break
		}
		i += size
	}
	return s[start:i], i
}

func isTopLevelKeywordAt(s string, i int, keyword string) bool {
	if len(s)-i < len(keyword) || !strings.EqualFold(s[i:i+len(keyword)], keyword) {
		return false
	}
	if i > 0 && isIdentRuneBefore(s, i) {
		return false
	}
	if i+len(keyword) < len(s) && isIdentRuneAt(s, i+len(keyword)) {
		return false
	}
	return true
}

func isIdentRuneBefore(s string, i int) bool {
	r, _ := utf8.DecodeLastRuneInString(s[:i])
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '$'
}

func isIdentRuneAt(s string, i int) bool {
	r, _ := utf8.DecodeRuneInString(s[i:])
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '$'
}

func skipSingleQuoted(s string, i int) (int, error) {
	for j := i + 1; j < len(s); j++ {
		switch s[j] {
		case '\\':
			if j+1 < len(s) {
				j++
			}
		case '\'':
			if j+1 < len(s) && s[j+1] == '\'' {
				j++
				continue
			}
			return j + 1, nil
		}
	}
	return i, fmt.Errorf("unterminated string")
}

func skipBlockComment(s string, i int) (int, error) {
	depth, j := 1, i+2
	for j+1 < len(s) {
		switch {
		case strings.HasPrefix(s[j:], "/*"):
			depth++
			j += 2
		case strings.HasPrefix(s[j:], "*/"):
			depth--
			j += 2
			if depth == 0 {
				return j, nil
			}
		default:
			j++
		}
	}
	return i, fmt.Errorf("unterminated block comment")
}

func sqlAfterTopLevel(create, keyword string) string {
	if idx := chparse.FindTopLevelKeyword(create, keyword); idx >= 0 {
		return strings.TrimSpace(create[idx+len(keyword):])
	}
	return ""
}

func addDictionary(s *schema.Schema, row tableRow) error {
	pd, err := chparse.ParseCreateDictionary(row.create)
	if err != nil {
		return fmt.Errorf("clickhouse: parsing CREATE DICTIONARY for %q: %w", row.name, err)
	}
	src := strings.TrimSpace(pd.Source)
	if !strings.HasPrefix(strings.ToUpper(src), "CLICKHOUSE") {
		s.AddObjects(&UnsupportedObject{
			Name: row.name, SchemaName: s.Name, Kind: "dictionary", Engine: "Dictionary", Create: row.create,
		})
		return nil
	}
	d := &Dictionary{
		Name:   row.name,
		Schema: s,
		Source: src,
		Layout: strings.TrimSpace(pd.Layout),
	}
	keySet := make(map[string]bool, len(pd.PrimaryKey))
	for _, k := range pd.PrimaryKey {
		keySet[chparse.UnquoteIdent(strings.TrimSpace(k))] = true
	}
	for _, c := range pd.Columns {
		ti := parseTypeInfo(c.Type)
		f := DictionaryField{Name: c.Name, Type: ti.Full, Default: c.DefaultExpr, Null: ti.Null}
		if keySet[c.Name] {
			d.Keys = append(d.Keys, f)
		} else {
			d.Attributes = append(d.Attributes, f)
		}
	}
	if pd.HasLifetime {
		d.Lifetime = &Lifetime{Min: pd.LifetimeMin, Max: pd.LifetimeMax, SetMin: pd.SetMin, SetMax: pd.SetMax}
	}
	for _, st := range pd.Settings {
		d.Settings = append(d.Settings, Setting{Key: st.Key, Value: st.Value})
	}
	if pd.HasComment && pd.Comment != "" {
		d.Attrs = append(d.Attrs, &schema.Comment{Text: pd.Comment})
	} else if row.comment != "" {
		d.Attrs = append(d.Attrs, &schema.Comment{Text: row.comment})
	}
	s.AddObjects(d)
	return nil
}
