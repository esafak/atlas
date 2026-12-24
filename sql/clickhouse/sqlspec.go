// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package clickhouse

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"ariga.io/atlas/schemahcl"
	"ariga.io/atlas/sql/internal/specutil"
	"ariga.io/atlas/sql/schema"
	"ariga.io/atlas/sql/sqlspec"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclparse"
	"github.com/zclconf/go-cty/cty"
)

type (
	// Codec is the schemahcl codec for ClickHouse.
	Codec struct {
		State *schemahcl.State
	}

	doc struct {
		Schemas      []*sqlspec.Schema   `spec:"schema"`
		Tables       []*sqlspec.Table    `spec:"table"`
		Views        []*viewSpec         `spec:"view"`
		Materialized []*materializedSpec `spec:"materialized"`
		Dictionaries []*dictionarySpec   `spec:"dictionary"`
	}

	viewSpec struct {
		Name      string            `spec:",name"`
		Qualifier string            `spec:",qualifier"`
		Schema    *schemahcl.Ref    `spec:"schema"`
		As        string            `spec:"as"`
		Columns   []*sqlspec.Column `spec:"column"`
		schemahcl.DefaultExtension
		Range *hcl.Range `spec:",range"`
	}

	materializedSpec struct {
		Name      string            `spec:",name"`
		Qualifier string            `spec:",qualifier"`
		Schema    *schemahcl.Ref    `spec:"schema"`
		As        string            `spec:"as"`
		Columns   []*sqlspec.Column `spec:"column"`
		schemahcl.DefaultExtension
		Range *hcl.Range `spec:",range"`
	}

	dictionarySpec struct {
		Name       string           `spec:",name"`
		Qualifier  string           `spec:",qualifier"`
		Schema     *schemahcl.Ref   `spec:"schema"`
		Keys       []*dictFieldSpec `spec:"key"`
		Attributes []*dictFieldSpec `spec:"attribute"`
		Lifetime   *lifetimeSpec    `spec:"lifetime"`
		schemahcl.DefaultExtension
		Range *hcl.Range `spec:",range"`
	}

	dictFieldSpec struct {
		Name string          `spec:",name"`
		Type *schemahcl.Type `spec:"type"`
		Null bool            `spec:"null"`
		schemahcl.DefaultExtension
		Range *hcl.Range `spec:",range"`
	}

	lifetimeSpec struct {
		schemahcl.DefaultExtension
		Range *hcl.Range `spec:",range"`
	}

	sortSpec struct {
		Columns []*schemahcl.Ref `spec:"columns"`
		On      []*onSpec        `spec:"on"`
		schemahcl.DefaultExtension
	}

	onSpec struct {
		Column *schemahcl.Ref `spec:"column"`
		Expr   string         `spec:"expr"`
		schemahcl.DefaultExtension
	}

	projectionSpec struct {
		Name     string            `spec:",name"`
		Query    string            `spec:"query"`
		Settings map[string]string `spec:"settings"`
		schemahcl.DefaultExtension
	}
)

func init() {
	schemahcl.Register("view", &viewSpec{})
	schemahcl.Register("materialized", &materializedSpec{})
	schemahcl.Register("dictionary", &dictionarySpec{})
	schemahcl.Register("key", &dictFieldSpec{})
	schemahcl.Register("attribute", &dictFieldSpec{})
	schemahcl.Register("lifetime", &lifetimeSpec{})
	schemahcl.Register("sort", &sortSpec{})
	schemahcl.Register("on", &onSpec{})
	schemahcl.Register("projection", &projectionSpec{})
}

// Label/SchemaRef methods for specutil qualification.
func (v *viewSpec) Label() string             { return v.Name }
func (v *viewSpec) QualifierLabel() string    { return v.Qualifier }
func (v *viewSpec) SetQualifier(q string)     { v.Qualifier = q }
func (v *viewSpec) SchemaRef() *schemahcl.Ref { return v.Schema }

func (m *materializedSpec) Label() string             { return m.Name }
func (m *materializedSpec) QualifierLabel() string    { return m.Qualifier }
func (m *materializedSpec) SetQualifier(q string)     { m.Qualifier = q }
func (m *materializedSpec) SchemaRef() *schemahcl.Ref { return m.Schema }

func (d *dictionarySpec) Label() string             { return d.Name }
func (d *dictionarySpec) QualifierLabel() string    { return d.Qualifier }
func (d *dictionarySpec) SetQualifier(q string)     { d.Qualifier = q }
func (d *dictionarySpec) SchemaRef() *schemahcl.Ref { return d.Schema }

var (
	tableEngines = []string{
		"MergeTree", "ReplacingMergeTree", "SummingMergeTree", "AggregatingMergeTree",
		"CollapsingMergeTree", "VersionedCollapsingMergeTree", "GraphiteMergeTree",
		"ReplicatedMergeTree", "ReplicatedReplacingMergeTree", "ReplicatedSummingMergeTree",
		"ReplicatedAggregatingMergeTree", "ReplicatedCollapsingMergeTree",
		"ReplicatedVersionedCollapsingMergeTree", "ReplicatedGraphiteMergeTree",
		"Memory", "Null", "Buffer", "Merge",
	}
	databaseEngines = []string{"Atomic", "Lazy"}
	indexTypes      = []string{"minmax", "set", "bloom_filter", "ngrambf_v1", "tokenbf_v1", "text", "vector_similarity"}
	codecs          = []string{"NONE", "ZSTD", "LZ4", "LZ4HC", "DoubleDelta", "Gorilla", "FPC", "T64", "AES_128_GCM_SIV", "AES_256_GCM_SIV"}
	defaultKinds    = []string{"DEFAULT", "MATERIALIZED", "ALIAS", "EPHEMERAL"}
)

func scalarTypeSpecs() []*schemahcl.TypeSpec {
	specs := make([]*schemahcl.TypeSpec, 0, len(canonicalScalar))
	for _, t := range canonicalScalar {
		specs = append(specs, &schemahcl.TypeSpec{Name: t, T: t})
	}
	return specs
}

var (
	codec = &Codec{
		State: schemahcl.New(
			schemahcl.WithTypes("table.column.type", scalarTypeSpecs()),
			schemahcl.WithTypes("materialized.column.type", scalarTypeSpecs()),
			schemahcl.WithTypes("view.column.type", scalarTypeSpecs()),
			schemahcl.WithTypes("dictionary.key.type", scalarTypeSpecs()),
			schemahcl.WithTypes("dictionary.attribute.type", scalarTypeSpecs()),
			schemahcl.WithScopedEnums("schema.engine", databaseEngines...),
			schemahcl.WithScopedEnums("table.engine", tableEngines...),
			schemahcl.WithScopedEnums("materialized.engine", tableEngines...),
			schemahcl.WithScopedEnums("table.column.codec", codecs...),
			schemahcl.WithScopedEnums("table.column.default_kind", defaultKinds...),
			schemahcl.WithScopedEnums("table.index.type", indexTypes...),
		),
	}
	// MarshalHCL marshals into an Atlas HCL DDL document.
	MarshalHCL = schemahcl.MarshalerFunc(codec.MarshalSpec)
	// EvalHCL implements the schemahcl.Evaluator interface.
	EvalHCL = schemahcl.EvalFunc(codec.Eval)
	// EvalHCLBytes evaluates HCL from bytes.
	EvalHCLBytes = specutil.HCLBytesFunc(codec)
)

// Eval implements schemahcl.Evaluator by decoding HCL into a Realm or Schema.
func (c *Codec) Eval(p *hclparse.Parser, v any, input map[string]cty.Value) error {
	return c.EvalOptions(p, v, &schemahcl.EvalOptions{Variables: input})
}

// EvalOptions decodes HCL into v with the given options.
func (c *Codec) EvalOptions(p *hclparse.Parser, v any, opts *schemahcl.EvalOptions) error {
	var d doc
	if err := c.State.EvalOptions(p, &d, opts); err != nil {
		return err
	}
	switch v := v.(type) {
	case *schema.Realm:
		return c.evalRealm(&d, v)
	case *schema.Schema:
		if len(d.Schemas) != 1 {
			return fmt.Errorf("clickhouse: expecting document to contain a single schema, got %d", len(d.Schemas))
		}
		r := &schema.Realm{}
		if err := c.evalRealm(&d, r); err != nil {
			return err
		}
		*v = *r.Schemas[0]
		return nil
	case schema.Schema, schema.Realm:
		return fmt.Errorf("clickhouse: Eval expects a pointer: received %[1]T, expected *%[1]T", v)
	default:
		return fmt.Errorf("clickhouse: unexpected type %T", v)
	}
}

type (
	// tableRefKey matches table references using the encoded components
	// produced by schemahcl.Ref.Path for bracket-label references.
	tableRefKey struct {
		qualifier, name string
	}
	tableRefTarget struct {
		schema, name string
	}
)

func tableRefKeyOf(path []string) (tableRefKey, error) {
	ref := schemahcl.BuildRef([]schemahcl.PathIndex{{T: "table", V: path}})
	parsed, err := (&schemahcl.Ref{V: ref.V}).Path()
	if err != nil {
		return tableRefKey{}, err
	}
	if len(parsed) != 1 || len(parsed[0].V) < 1 || len(parsed[0].V) > 2 {
		return tableRefKey{}, fmt.Errorf("invalid table reference path %q", path)
	}
	key := tableRefKey{name: parsed[0].V[len(parsed[0].V)-1]}
	if len(parsed[0].V) == 2 {
		key.qualifier = parsed[0].V[0]
	}
	return key, nil
}

func resolveTableRefs(tables []*sqlspec.Table) (map[tableRefKey][]tableRefTarget, error) {
	refs := make(map[tableRefKey][]tableRefTarget, len(tables))
	for _, t := range tables {
		sn, err := specutil.SchemaName(t.Schema)
		if err != nil {
			return nil, err
		}
		path := []string{t.Name}
		if t.Qualifier != "" {
			path = []string{t.Qualifier, t.Name}
		}
		k, err := tableRefKeyOf(path)
		if err != nil {
			return nil, err
		}
		refs[k] = append(refs[k], tableRefTarget{schema: sn, name: t.Name})
	}
	return refs, nil
}

func (c *Codec) evalRealm(d *doc, r *schema.Realm) error {
	if err := specutil.Scan(r, &specutil.ScanDoc{Schemas: d.Schemas, Tables: d.Tables}, &specutil.ScanFuncs{Table: convertTable}); err != nil {
		return fmt.Errorf("clickhouse: failed converting to *schema.Realm: %w", err)
	}
	tableRefs, err := resolveTableRefs(d.Tables)
	if err != nil {
		return fmt.Errorf("clickhouse: failed resolving table references: %w", err)
	}
	// Apply schema-level attributes (engine, comment handled by specutil).
	for _, ss := range d.Schemas {
		s, ok := r.Schema(ss.Name)
		if !ok {
			return fmt.Errorf("clickhouse: schema %q was not found", ss.Name)
		}
		if err := applySchemaAttrs(ss, s); err != nil {
			return err
		}
	}
	// Views, materialized views and dictionaries.
	for _, vs := range d.Views {
		s, err := schemaForRef(r, vs.Schema, vs.Name)
		if err != nil {
			return err
		}
		v := &View{Name: vs.Name, Schema: s, Def: stripSchemaQualifier(strings.TrimSpace(vs.As), s.Name)}
		if err := convertCommentFromAttrs(vs, &v.Attrs); err != nil {
			return err
		}
		for _, cs := range vs.Columns {
			col, err := convertColumn(cs, nil)
			if err != nil {
				return fmt.Errorf("clickhouse: view %q column %q: %w", vs.Name, cs.Name, err)
			}
			v.Columns = append(v.Columns, col)
		}
		s.AddObjects(v)
	}
	for _, ms := range d.Materialized {
		s, err := schemaForRef(r, ms.Schema, ms.Name)
		if err != nil {
			return err
		}
		mv := &MaterializedView{Name: ms.Name, Schema: s, Def: stripSchemaQualifier(strings.TrimSpace(ms.As), s.Name)}
		if err := convertMaterializedAttrs(ms, mv, tableRefs); err != nil {
			return err
		}
		for _, cs := range ms.Columns {
			col, err := convertColumn(cs, nil)
			if err != nil {
				return fmt.Errorf("clickhouse: materialized %q column %q: %w", ms.Name, cs.Name, err)
			}
			mv.Columns = append(mv.Columns, col)
		}
		s.AddObjects(mv)
	}
	for _, ds := range d.Dictionaries {
		s, err := schemaForRef(r, ds.Schema, ds.Name)
		if err != nil {
			return err
		}
		dict, err := convertDictionary(ds)
		if err != nil {
			return err
		}
		dict.Schema = s
		s.AddObjects(dict)
	}
	return nil
}

func schemaForRef(r *schema.Realm, ref *schemahcl.Ref, name string) (*schema.Schema, error) {
	sname, err := specutil.SchemaName(ref)
	if err != nil {
		return nil, fmt.Errorf("clickhouse: object %q: %w", name, err)
	}
	s, ok := r.Schema(sname)
	if !ok {
		return nil, fmt.Errorf("clickhouse: schema %q not found for %q", sname, name)
	}
	return s, nil
}

func applySchemaAttrs(spec *sqlspec.Schema, s *schema.Schema) error {
	if attr, ok := spec.Attr("engine"); ok {
		expr, err := attrExpr(attr)
		if err != nil {
			return fmt.Errorf("clickhouse: schema %q engine: %w", s.Name, err)
		}
		name := engineName(expr)
		if name == "" {
			return fmt.Errorf("clickhouse: schema %q has empty engine", s.Name)
		}
		if name != "Atomic" {
			s.AddAttrs(&Engine{Name: name, Expr: strings.TrimSpace(expr)})
		}
	}
	return nil
}

// MarshalSpec implements schemahcl.Marshaler.
func (c *Codec) MarshalSpec(v any) ([]byte, error) {
	var d doc
	switch v := v.(type) {
	case *schema.Schema:
		if err := c.marshalSchema(&d, v); err != nil {
			return nil, err
		}
	case *schema.Realm:
		for _, s := range v.Schemas {
			if err := c.marshalSchemaSpec(&d, s); err != nil {
				return nil, err
			}
		}
		for _, s := range v.Schemas {
			if err := c.marshalSchemaTables(&d, s); err != nil {
				return nil, err
			}
		}
		if len(d.Tables) > 0 {
			if err := specutil.QualifyObjects(d.Tables); err != nil {
				return nil, err
			}
		}
		for _, s := range v.Schemas {
			if err := c.marshalSchemaObjects(&d, s); err != nil {
				return nil, err
			}
		}
		if len(d.Views) > 0 {
			if err := specutil.QualifyObjects(d.Views); err != nil {
				return nil, err
			}
		}
		if len(d.Materialized) > 0 {
			if err := specutil.QualifyObjects(d.Materialized); err != nil {
				return nil, err
			}
		}
		if len(d.Dictionaries) > 0 {
			if err := specutil.QualifyObjects(d.Dictionaries); err != nil {
				return nil, err
			}
		}
	default:
		return nil, fmt.Errorf("clickhouse: failed marshaling spec. %T is not supported", v)
	}
	return c.State.MarshalSpec(&d)
}

func (c *Codec) marshalSchema(d *doc, s *schema.Schema) error {
	if err := c.marshalSchemaSpec(d, s); err != nil {
		return err
	}
	if err := c.marshalSchemaTables(d, s); err != nil {
		return err
	}
	return c.marshalSchemaObjects(d, s)
}

func (c *Codec) marshalSchemaSpec(d *doc, s *schema.Schema) error {
	ss := &sqlspec.Schema{Name: s.Name}
	if c, ok := attrOr[*schema.Comment](s.Attrs); ok && c.Text != "" {
		ss.Extra.SetAttr(schemahcl.StringAttr("comment", c.Text))
	}
	if e, ok := attrOr[*Engine](s.Attrs); ok && e.Name != "" {
		if e.Name == "Atomic" || e.Name == "Lazy" {
			ss.Extra.SetAttr(specutil.VarAttr("engine", e.Name))
		} else {
			expr := e.Expr
			if expr == "" {
				expr = e.Name
			}
			ss.Extra.SetAttr(schemahcl.RawAttr("engine", expr))
		}
	}
	d.Schemas = append(d.Schemas, ss)
	return nil
}

func (c *Codec) marshalSchemaTables(d *doc, s *schema.Schema) error {
	for _, t := range s.Tables {
		ts, err := tableSpec(t)
		if err != nil {
			return err
		}
		d.Tables = append(d.Tables, ts)
	}
	return nil
}

func (c *Codec) marshalSchemaObjects(d *doc, s *schema.Schema) error {
	for _, o := range s.Objects {
		switch o := o.(type) {
		case *View:
			vs := &viewSpec{Name: o.Name, Schema: specutil.SchemaRef(s.Name), As: o.Def}
			if c, ok := attrOr[*schema.Comment](o.Attrs); ok && c.Text != "" {
				vs.Extra.SetAttr(schemahcl.StringAttr("comment", c.Text))
			}
			for _, col := range o.Columns {
				cs, err := columnSpec(col, o)
				if err != nil {
					return err
				}
				vs.Columns = append(vs.Columns, cs)
			}
			d.Views = append(d.Views, vs)
		case *MaterializedView:
			ms := &materializedSpec{Name: o.Name, Schema: specutil.SchemaRef(s.Name), As: o.Def}
			if o.To != "" {
				target, err := canonicalMVTarget(o.To, s.Name)
				if err != nil {
					return fmt.Errorf("clickhouse: materialized view %q target: %w", o.Name, err)
				}
				parts, err := splitQualifiedIdent(target)
				if err != nil {
					return fmt.Errorf("clickhouse: materialized view %q target: %w", o.Name, err)
				}
				if len(parts) == 1 {
					path, ok, err := tableRefPath(d.Tables, s.Name, parts[0])
					if err != nil {
						return fmt.Errorf("clickhouse: materialized view %q target: %w", o.Name, err)
					}
					if ok && safeTableRefPath(path) {
						ref := schemahcl.BuildRef([]schemahcl.PathIndex{{T: "table", V: path}})
						ms.Extra.SetAttr(schemahcl.RefAttr("to", ref))
					} else {
						ms.Extra.SetAttr(schemahcl.StringAttr("to", target))
					}
				} else {
					ms.Extra.SetAttr(schemahcl.StringAttr("to", target))
				}
			}
			if o.Engine != "" {
				ms.Extra.SetAttr(engineAttr(&Engine{Name: engineName(o.Engine), Expr: o.Engine}))
			}
			if o.Populate {
				ms.Extra.SetAttr(schemahcl.BoolAttr("populate", true))
			}
			if c, ok := attrOr[*schema.Comment](o.Attrs); ok && c.Text != "" {
				ms.Extra.SetAttr(schemahcl.StringAttr("comment", c.Text))
			}
			for _, col := range o.Columns {
				cs, err := columnSpec(col, o)
				if err != nil {
					return err
				}
				ms.Columns = append(ms.Columns, cs)
			}
			d.Materialized = append(d.Materialized, ms)
		case *Dictionary:
			ds, err := dictionarySpecOf(o, s.Name)
			if err != nil {
				return err
			}
			d.Dictionaries = append(d.Dictionaries, ds)
		case *UnsupportedObject:
			// Unsupported objects are not emitted in HCL.
		}
	}
	return nil
}

func tableRefPath(tables []*sqlspec.Table, schemaName, tableName string) ([]string, bool, error) {
	for _, t := range tables {
		if t.Name != tableName {
			continue
		}
		sn, err := specutil.SchemaName(t.Schema)
		if err != nil {
			return nil, false, err
		}
		if sn != schemaName {
			continue
		}
		if t.Qualifier != "" {
			return []string{t.Qualifier, t.Name}, true, nil
		}
		return []string{t.Name}, true, nil
	}
	return nil, false, nil
}

// safeTableRefPath reports whether path components can be represented as a
// plain HCL reference without bracket-label escaping.
func safeTableRefPath(path []string) bool {
	if len(path) == 0 || len(path) > 2 {
		return false
	}
	for _, p := range path {
		if !simpleHCLIdent(p) {
			return false
		}
	}
	return true
}

func simpleHCLIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c == '_':
		case i > 0 && c >= '0' && c <= '9':
		default:
			return false
		}
	}
	return true
}

func tableSpec(t *schema.Table) (*sqlspec.Table, error) {
	ts := &sqlspec.Table{Name: t.Name, Schema: specutil.SchemaRef(t.Schema.Name)}
	for _, c := range t.Columns {
		cs, err := columnSpec(c, t)
		if err != nil {
			return nil, err
		}
		ts.Columns = append(ts.Columns, cs)
	}
	if t.PrimaryKey != nil {
		pk, err := primaryKeySpec(t.PrimaryKey)
		if err != nil {
			return nil, err
		}
		ts.PrimaryKey = pk
	}
	for _, idx := range t.Indexes {
		is, err := indexSpec(idx)
		if err != nil {
			return nil, err
		}
		ts.Indexes = append(ts.Indexes, is)
	}
	for _, ck := range t.Checks() {
		ts.Checks = append(ts.Checks, &sqlspec.Check{Name: ck.Name, Expr: ck.Expr})
	}
	if e, ok := attrOr[*Engine](t.Attrs); ok && e.Name != "" {
		ts.Extra.SetAttr(engineAttr(e))
	}
	if ob, ok := attrOr[*OrderBy](t.Attrs); ok && len(ob.Parts) > 0 {
		rs, err := keyBlockSpec("sort", ob.Parts)
		if err != nil {
			return nil, err
		}
		ts.Extra.Children = append(ts.Extra.Children, rs)
	}
	if pb, ok := attrOr[*PartitionBy](t.Attrs); ok && pb.X != "" {
		ts.Extra.SetAttr(schemahcl.RawAttr("partition_by", pb.X))
	}
	if sb, ok := attrOr[*SampleBy](t.Attrs); ok && sb.X != "" {
		ts.Extra.SetAttr(schemahcl.RawAttr("sample_by", sb.X))
	}
	if ttl, ok := attrOr[*TTL](t.Attrs); ok && ttl.X != "" {
		ts.Extra.SetAttr(schemahcl.RawAttr("ttl", ttl.X))
	}
	if st, ok := attrOr[*Settings](t.Attrs); ok && len(st.Values) > 0 {
		ts.Extra.SetAttr(settingsAttr(st.Values))
	}
	if c, ok := attrOr[*schema.Comment](t.Attrs); ok && c.Text != "" {
		ts.Extra.SetAttr(schemahcl.StringAttr("comment", c.Text))
	}
	for _, a := range t.Attrs {
		if pj, ok := a.(*Projection); ok {
			ps := &schemahcl.Resource{Type: "projection", Name: pj.Name}
			ps.SetAttr(schemahcl.StringAttr("query", pj.Query))
			if len(pj.Settings) > 0 {
				ps.SetAttr(settingsAttr(pj.Settings))
			}
			ts.Extra.Children = append(ts.Extra.Children, ps)
		}
	}
	return ts, nil
}

func settingsAttr(vals []Setting) *schemahcl.Attr {
	m := make(map[string]cty.Value, len(vals))
	for _, v := range vals {
		m[v.Key] = cty.StringVal(v.Value)
	}
	return &schemahcl.Attr{K: "settings", V: cty.ObjectVal(m)}
}

func primaryKeySpec(pk *schema.Index) (*sqlspec.PrimaryKey, error) {
	allCols := true
	for _, p := range pk.Parts {
		if p.C == nil {
			allCols = false
			break
		}
	}
	sp := &sqlspec.PrimaryKey{}
	if allCols {
		for _, p := range pk.Parts {
			sp.Columns = append(sp.Columns, specutil.ColumnRef(p.C.Name))
		}
		return sp, nil
	}
	for _, p := range pk.Parts {
		ip := &sqlspec.IndexPart{}
		if p.C != nil {
			ip.Column = specutil.ColumnRef(p.C.Name)
		} else {
			ip.Expr = exprString(p.X)
		}
		sp.Parts = append(sp.Parts, ip)
	}
	return sp, nil
}

func keyBlockSpec(typ string, parts []*schema.IndexPart) (*schemahcl.Resource, error) {
	r := &schemahcl.Resource{Type: typ}
	allCols := true
	for _, p := range parts {
		if p.C == nil {
			allCols = false
			break
		}
	}
	if allCols {
		refs := make([]*schemahcl.Ref, 0, len(parts))
		for _, p := range parts {
			refs = append(refs, specutil.ColumnRef(p.C.Name))
		}
		r.SetAttr(schemahcl.RefsAttr("columns", refs...))
		return r, nil
	}
	for _, p := range parts {
		on := &schemahcl.Resource{Type: "on"}
		if p.C != nil {
			on.SetAttr(schemahcl.RefAttr("column", specutil.ColumnRef(p.C.Name)))
		} else {
			on.SetAttr(schemahcl.StringAttr("expr", exprString(p.X)))
		}
		r.Children = append(r.Children, on)
	}
	return r, nil
}

func indexSpec(idx *schema.Index) (*sqlspec.Index, error) {
	if len(idx.Parts) != 1 {
		return nil, fmt.Errorf("clickhouse: index %q must have exactly one expression", idx.Name)
	}
	sp := &sqlspec.Index{Name: idx.Name}
	p := idx.Parts[0]
	if p.C != nil {
		sp.Columns = []*schemahcl.Ref{specutil.ColumnRef(p.C.Name)}
	} else {
		sp.Parts = []*sqlspec.IndexPart{{Expr: exprString(p.X)}}
	}
	if it, ok := attrOr[*IndexType](idx.Attrs); ok && it.T != "" {
		if simpleIndexType(it.T) {
			sp.Extra.SetAttr(specutil.VarAttr("type", indexTypeName(it.T)))
		} else {
			sp.Extra.SetAttr(schemahcl.RawAttr("type", it.T))
		}
	}
	if g, ok := attrOr[*Granularity](idx.Attrs); ok && g.N > 0 {
		sp.Extra.SetAttr(schemahcl.IntAttr("granularity", g.N))
	}
	if c, ok := attrOr[*schema.Comment](idx.Attrs); ok && c.Text != "" {
		sp.Extra.SetAttr(schemahcl.StringAttr("comment", c.Text))
	}
	return sp, nil
}

func columnSpec(c *schema.Column, _ any) (*sqlspec.Column, error) {
	ti := columnTypeInfo(c)
	cs := &sqlspec.Column{
		Name: c.Name,
		Null: ti.Null,
		Type: &schemahcl.Type{T: ti.Base},
	}
	if c.Default != nil {
		switch d := c.Default.(type) {
		case *schema.RawExpr:
			cs.Extra.SetAttr(schemahcl.RawAttr("default", d.X))
		case *schema.Literal:
			cs.Extra.SetAttr(schemahcl.StringAttr("default", d.V))
		}
	}
	if dk, ok := attrOr[*DefaultKind](c.Attrs); ok && dk.K != "" {
		cs.Extra.SetAttr(specutil.VarAttr("default_kind", strings.ToUpper(dk.K)))
	}
	if cm, ok := attrOr[*schema.Comment](c.Attrs); ok && cm.Text != "" {
		cs.Extra.SetAttr(schemahcl.StringAttr("comment", cm.Text))
	}
	if cc, ok := attrOr[*ColumnCodec](c.Attrs); ok && cc.X != "" {
		cs.Extra.SetAttr(schemahcl.RawAttr("codec", cc.X))
	}
	if ttl, ok := attrOr[*ColumnTTL](c.Attrs); ok && ttl.X != "" {
		cs.Extra.SetAttr(schemahcl.RawAttr("ttl", ttl.X))
	}
	return cs, nil
}

func convertTable(spec *sqlspec.Table, parent *schema.Schema) (*schema.Table, error) {
	t, err := specutil.Table(spec, parent, convertColumn, convertPK, convertIndex, specutil.Check)
	if err != nil {
		return nil, err
	}
	if attr, ok := spec.Attr("engine"); ok {
		expr, err := attrExpr(attr)
		if err != nil {
			return nil, fmt.Errorf("clickhouse: table %q engine: %w", t.Name, err)
		}
		e, err := validateEngine(expr, t.Name)
		if err != nil {
			return nil, err
		}
		t.AddAttrs(e)
	} else {
		return nil, fmt.Errorf("clickhouse: table %q is missing engine", t.Name)
	}
	if s, ok := spec.Extra.Resource("sort"); ok {
		ob, err := convertKeyBlock(s, t)
		if err != nil {
			return nil, fmt.Errorf("clickhouse: table %q sort: %w", t.Name, err)
		}
		t.AddAttrs(ob)
	}
	if attr, ok := spec.Attr("partition_by"); ok {
		x, err := attrExpr(attr)
		if err != nil {
			return nil, err
		}
		t.AddAttrs(&PartitionBy{X: strings.TrimSpace(x)})
	}
	if attr, ok := spec.Attr("sample_by"); ok {
		x, err := attrExpr(attr)
		if err != nil {
			return nil, err
		}
		t.AddAttrs(&SampleBy{X: strings.TrimSpace(x)})
	}
	if attr, ok := spec.Attr("ttl"); ok {
		x, err := attrExpr(attr)
		if err != nil {
			return nil, err
		}
		t.AddAttrs(&TTL{X: strings.TrimSpace(x)})
	}
	if attr, ok := spec.Attr("settings"); ok {
		vals, err := settingsFromAttr(attr)
		if err != nil {
			return nil, fmt.Errorf("clickhouse: table %q settings: %w", t.Name, err)
		}
		if len(vals) > 0 {
			t.AddAttrs(&Settings{Values: vals})
		}
	}
	if err := convertProjectionSpecs(spec, t); err != nil {
		return nil, err
	}
	return t, nil
}

func convertProjectionSpecs(spec *sqlspec.Table, t *schema.Table) error {
	for _, r := range spec.Extra.Resources("projection") {
		var ps struct {
			Name     string            `spec:",name"`
			Query    string            `spec:"query"`
			Settings map[string]string `spec:"settings"`
			schemahcl.DefaultExtension
		}
		if err := r.As(&ps); err != nil {
			return fmt.Errorf("clickhouse: table %q projection: %w", t.Name, err)
		}
		p := &Projection{Name: ps.Name, Query: strings.TrimSpace(ps.Query)}
		// Settings may be a map of string values.
		if attr, ok := r.Attr("settings"); ok {
			vals, err := settingsFromAttr(attr)
			if err != nil {
				return fmt.Errorf("clickhouse: table %q projection %q settings: %w", t.Name, ps.Name, err)
			}
			p.Settings = vals
		}
		t.AddAttrs(p)
	}
	return nil
}

func convertColumn(spec *sqlspec.Column, _ *schema.Table) (*schema.Column, error) {
	if spec.Type == nil {
		return nil, fmt.Errorf("column %q is missing type", spec.Name)
	}
	rawType := spec.Type.T
	if rawType == "" {
		return nil, fmt.Errorf("column %q has empty type", spec.Name)
	}
	ti := parseTypeInfo(rawType)
	null := spec.Null || ti.Null
	base := ti.Base
	full := base
	if null {
		full = wrapNullable(base)
	}
	c := &schema.Column{
		Name: spec.Name,
		Type: &schema.ColumnType{
			Type: &schema.UnsupportedType{T: base},
			Raw:  full,
			Null: null,
		},
	}
	if attr, ok := spec.Attr("default"); ok {
		expr, err := defaultValue(attr)
		if err != nil {
			return nil, fmt.Errorf("clickhouse: column %q default: %w", spec.Name, err)
		}
		c.Default = &schema.RawExpr{X: expr}
	}
	if attr, ok := spec.Attr("default_kind"); ok {
		k, err := attrString(attr)
		if err != nil {
			return nil, err
		}
		k = strings.ToUpper(strings.TrimSpace(k))
		switch k {
		case "DEFAULT":
		case "MATERIALIZED", "ALIAS", "EPHEMERAL":
			c.AddAttrs(&DefaultKind{K: k})
		default:
			return nil, fmt.Errorf("clickhouse: column %q has unsupported default_kind %q", spec.Name, k)
		}
	}
	if attr, ok := spec.Attr("comment"); ok {
		s, err := attrString(attr)
		if err != nil {
			return nil, err
		}
		c.AddAttrs(&schema.Comment{Text: s})
	}
	if attr, ok := spec.Attr("codec"); ok {
		x, err := attrExpr(attr)
		if err != nil {
			return nil, err
		}
		c.AddAttrs(&ColumnCodec{X: strings.TrimSpace(x)})
	}
	if attr, ok := spec.Attr("ttl"); ok {
		x, err := attrExpr(attr)
		if err != nil {
			return nil, err
		}
		c.AddAttrs(&ColumnTTL{X: strings.TrimSpace(x)})
	}
	return c, nil
}

func convertPK(spec *sqlspec.PrimaryKey, parent *schema.Table) (*schema.Index, error) {
	pk := &schema.Index{}
	if len(spec.Columns) > 0 && len(spec.Parts) > 0 {
		return nil, fmt.Errorf("clickhouse: primary_key cannot define both columns and on expressions")
	}
	for _, ref := range spec.Columns {
		c, err := columnByRef(parent, ref)
		if err != nil {
			return nil, err
		}
		pk.AddColumns(c)
	}
	for _, p := range spec.Parts {
		if p.Column != nil {
			c, err := columnByRef(parent, p.Column)
			if err != nil {
				return nil, err
			}
			pk.AddColumns(c)
		} else if p.Expr != "" {
			pk.AddExprs(&schema.RawExpr{X: strings.TrimSpace(p.Expr)})
		} else {
			return nil, fmt.Errorf("clickhouse: primary_key on block requires column or expr")
		}
	}
	return pk, nil
}

func convertIndex(spec *sqlspec.Index, parent *schema.Table) (*schema.Index, error) {
	idx := &schema.Index{Name: spec.Name, Table: parent}
	if len(spec.Parts)+len(spec.Columns) != 1 {
		return nil, fmt.Errorf("clickhouse: index %q must define exactly one expression", spec.Name)
	}
	if len(spec.Columns) == 1 {
		c, err := columnByRef(parent, spec.Columns[0])
		if err != nil {
			return nil, err
		}
		idx.AddColumns(c)
	} else {
		p := spec.Parts[0]
		switch {
		case p.Column != nil:
			c, err := columnByRef(parent, p.Column)
			if err != nil {
				return nil, err
			}
			idx.AddColumns(c)
		case p.Expr != "":
			idx.AddExprs(&schema.RawExpr{X: strings.TrimSpace(p.Expr)})
		default:
			return nil, fmt.Errorf("clickhouse: index %q on block requires column or expr", spec.Name)
		}
	}
	if attr, ok := spec.Attr("type"); ok {
		t, err := attrExpr(attr)
		if err != nil {
			return nil, fmt.Errorf("clickhouse: index %q type: %w", spec.Name, err)
		}
		t = strings.TrimSpace(t)
		if name := indexTypeName(t); name == "" || !simpleIndexType(t) && !validIndexType(name) {
			return nil, fmt.Errorf("clickhouse: index %q has unsupported type %q", spec.Name, t)
		}
		idx.AddAttrs(&IndexType{T: t})
	} else {
		return nil, fmt.Errorf("clickhouse: index %q is missing type", spec.Name)
	}
	if attr, ok := spec.Attr("granularity"); ok {
		n, err := attr.Int()
		if err != nil {
			return nil, fmt.Errorf("clickhouse: index %q granularity: %w", spec.Name, err)
		}
		if n > 0 {
			idx.AddAttrs(&Granularity{N: n})
		}
	}
	if attr, ok := spec.Attr("comment"); ok {
		s, err := attrString(attr)
		if err != nil {
			return nil, err
		}
		idx.AddAttrs(&schema.Comment{Text: s})
	}
	return idx, nil
}

func convertKeyBlock(r *schemahcl.Resource, t *schema.Table) (*OrderBy, error) {
	var s sortSpec
	if err := r.As(&s); err != nil {
		return nil, err
	}
	if len(s.Columns) > 0 && len(s.On) > 0 {
		return nil, fmt.Errorf("cannot define both columns and on")
	}
	ob := &OrderBy{}
	var raws []string
	for _, ref := range s.Columns {
		c, err := columnByRef(t, ref)
		if err != nil {
			return nil, err
		}
		ob.Parts = append(ob.Parts, &schema.IndexPart{C: c})
		raws = append(raws, c.Name)
	}
	for _, on := range s.On {
		switch {
		case on.Column != nil:
			c, err := columnByRef(t, on.Column)
			if err != nil {
				return nil, err
			}
			ob.Parts = append(ob.Parts, &schema.IndexPart{C: c})
			raws = append(raws, c.Name)
		case on.Expr != "":
			x := strings.TrimSpace(on.Expr)
			ob.Parts = append(ob.Parts, &schema.IndexPart{X: &schema.RawExpr{X: x}})
			raws = append(raws, x)
		default:
			return nil, fmt.Errorf("on block requires column or expr")
		}
	}
	for i, p := range ob.Parts {
		p.SeqNo = i
	}
	ob.Raw = strings.Join(raws, ", ")
	return ob, nil
}

func convertMaterializedAttrs(spec *materializedSpec, mv *MaterializedView, tableRefs map[tableRefKey][]tableRefTarget) error {
	sn := ""
	if mv.Schema != nil {
		sn = mv.Schema.Name
	}
	if attr, ok := spec.Attr("to"); ok {
		var target string
		if attr.IsRef() {
			v, err := attr.Ref()
			if err != nil {
				return fmt.Errorf("clickhouse: materialized %q to: %w", mv.Name, err)
			}
			path, err := (&schemahcl.Ref{V: v}).Path()
			if err != nil {
				return fmt.Errorf("clickhouse: materialized %q to: %w", mv.Name, err)
			}
			if len(path) != 1 || path[0].T != "table" || len(path[0].V) < 1 || len(path[0].V) > 2 {
				return fmt.Errorf("clickhouse: materialized %q to: reference %q must refer to a table", mv.Name, v)
			}
			key := tableRefKey{name: path[0].V[0]}
			if len(path[0].V) == 2 {
				key = tableRefKey{qualifier: path[0].V[0], name: path[0].V[1]}
			}
			candidates := tableRefs[key]
			switch len(candidates) {
			case 0:
				return fmt.Errorf("clickhouse: materialized %q to: table reference %q was not found", mv.Name, v)
			case 1:
			default:
				return fmt.Errorf("clickhouse: materialized %q to: ambiguous table reference %q", mv.Name, v)
			}
			t := candidates[0]
			if target, err = canonicalMVTargetParts([]string{t.schema, t.name}, sn); err != nil {
				return fmt.Errorf("clickhouse: materialized %q to: %w", mv.Name, err)
			}
		} else if s, err := attrString(attr); err == nil {
			if target, err = canonicalMVTarget(s, sn); err != nil {
				return fmt.Errorf("clickhouse: materialized %q to: %w", mv.Name, err)
			}
		} else {
			return fmt.Errorf("clickhouse: materialized %q to: %w", mv.Name, err)
		}
		mv.To = target
	}
	if attr, ok := spec.Attr("engine"); ok {
		expr, err := attrExpr(attr)
		if err != nil {
			return fmt.Errorf("clickhouse: materialized %q engine: %w", mv.Name, err)
		}
		e, err := validateEngine(expr, mv.Name)
		if err != nil {
			return err
		}
		mv.Engine = e.Expr
	}
	if attr, ok := spec.Attr("populate"); ok {
		b, err := attr.Bool()
		if err != nil {
			return err
		}
		mv.Populate = b
	}
	if attr, ok := spec.Attr("comment"); ok {
		s, err := attrString(attr)
		if err != nil {
			return err
		}
		mv.Attrs = append(mv.Attrs, &schema.Comment{Text: s})
	}
	if mv.To != "" && mv.Engine != "" {
		return fmt.Errorf("clickhouse: materialized %q cannot define both to and engine", mv.Name)
	}
	if mv.To == "" && mv.Engine == "" {
		return fmt.Errorf("clickhouse: materialized %q requires to or engine", mv.Name)
	}
	return nil
}

func convertDictionary(spec *dictionarySpec) (*Dictionary, error) {
	d := &Dictionary{Name: spec.Name}
	if attr, ok := spec.Attr("source"); ok {
		x, err := attrExpr(attr)
		if err != nil {
			return nil, fmt.Errorf("clickhouse: dictionary %q source: %w", spec.Name, err)
		}
		d.Source = strings.TrimSpace(x)
	} else {
		return nil, fmt.Errorf("clickhouse: dictionary %q is missing source", spec.Name)
	}
	if attr, ok := spec.Attr("layout"); ok {
		x, err := attrExpr(attr)
		if err != nil {
			return nil, fmt.Errorf("clickhouse: dictionary %q layout: %w", spec.Name, err)
		}
		d.Layout = strings.TrimSpace(x)
	} else {
		return nil, fmt.Errorf("clickhouse: dictionary %q is missing layout", spec.Name)
	}
	if attr, ok := spec.Attr("comment"); ok {
		s, err := attrString(attr)
		if err != nil {
			return nil, err
		}
		d.Attrs = append(d.Attrs, &schema.Comment{Text: s})
	}
	if attr, ok := spec.Attr("settings"); ok {
		vals, err := settingsFromAttr(attr)
		if err != nil {
			return nil, err
		}
		d.Settings = vals
	}
	for _, ks := range spec.Keys {
		k, err := convertDictField(ks)
		if err != nil {
			return nil, fmt.Errorf("clickhouse: dictionary %q key %q: %w", spec.Name, ks.Name, err)
		}
		d.Keys = append(d.Keys, k)
	}
	for _, as := range spec.Attributes {
		a, err := convertDictField(as)
		if err != nil {
			return nil, fmt.Errorf("clickhouse: dictionary %q attribute %q: %w", spec.Name, as.Name, err)
		}
		d.Attributes = append(d.Attributes, a)
	}
	if spec.Lifetime != nil {
		l := &Lifetime{}
		if attr, ok := spec.Lifetime.Attr("min"); ok {
			n, err := attr.Int()
			if err != nil {
				return nil, fmt.Errorf("clickhouse: dictionary %q lifetime min: %w", spec.Name, err)
			}
			l.Min, l.SetMin = n, true
		}
		if attr, ok := spec.Lifetime.Attr("max"); ok {
			n, err := attr.Int()
			if err != nil {
				return nil, fmt.Errorf("clickhouse: dictionary %q lifetime max: %w", spec.Name, err)
			}
			l.Max, l.SetMax = n, true
		}
		switch {
		case l.SetMin && !l.SetMax:
			return nil, fmt.Errorf("clickhouse: dictionary %q lifetime: min requires max", spec.Name)
		case l.SetMax && !l.SetMin:
			// ClickHouse only accepts scalar or full MIN/MAX lifetime syntax;
			// a max-only lifetime is normalized to MIN 0 MAX n.
			l.Min = 0
		}
		d.Lifetime = l
	}
	return d, nil
}

func convertDictField(spec *dictFieldSpec) (DictionaryField, error) {
	f := DictionaryField{Name: spec.Name, Null: spec.Null}
	if spec.Type == nil {
		return f, errors.New("missing type")
	}
	ti := parseTypeInfo(spec.Type.T)
	f.Type = ti.Base
	if spec.Null && !ti.Null {
		f.Type = wrapNullable(f.Type)
		f.Null = true
	}
	if attr, ok := spec.Attr("default"); ok {
		v, err := defaultValue(attr)
		if err != nil {
			return f, err
		}
		f.Default = v
	}
	return f, nil
}

func dictionarySpecOf(d *Dictionary, schemaName string) (*dictionarySpec, error) {
	ds := &dictionarySpec{Name: d.Name, Schema: specutil.SchemaRef(schemaName)}
	ds.Extra.SetAttr(schemahcl.RawAttr("source", d.Source))
	ds.Extra.SetAttr(schemahcl.RawAttr("layout", d.Layout))
	if c, ok := attrOr[*schema.Comment](d.Attrs); ok && c.Text != "" {
		ds.Extra.SetAttr(schemahcl.StringAttr("comment", c.Text))
	}
	if len(d.Settings) > 0 {
		ds.Extra.SetAttr(settingsAttr(d.Settings))
	}
	for _, k := range d.Keys {
		kf, err := dictFieldSpecOf(k)
		if err != nil {
			return nil, err
		}
		ds.Keys = append(ds.Keys, kf)
	}
	for _, a := range d.Attributes {
		af, err := dictFieldSpecOf(a)
		if err != nil {
			return nil, err
		}
		ds.Attributes = append(ds.Attributes, af)
	}
	if d.Lifetime != nil {
		min, max, err := canonicalLifetime(d.Lifetime)
		if err != nil {
			return nil, fmt.Errorf("clickhouse: dictionary %q lifetime: %w", d.Name, err)
		}
		ls := &lifetimeSpec{}
		switch {
		case d.Lifetime.SetMin && d.Lifetime.SetMax:
			ls.Extra.SetAttr(schemahcl.IntAttr("min", min))
			ls.Extra.SetAttr(schemahcl.IntAttr("max", max))
		case d.Lifetime.SetMax:
			ls.Extra.SetAttr(schemahcl.IntAttr("max", max))
		case d.Lifetime.SetMin:
			// canonicalLifetime rejects min-only lifetimes above.
			return nil, fmt.Errorf("clickhouse: dictionary %q lifetime: min requires max", d.Name)
		case max != 0:
			// Preserve the scalar effective bound for programmatic lifetimes
			// without explicit presence flags.
			ls.Extra.SetAttr(schemahcl.IntAttr("max", max))
		}
		ds.Lifetime = ls
	}
	return ds, nil
}

func dictFieldSpecOf(f DictionaryField) (*dictFieldSpec, error) {
	ti := parseTypeInfo(f.Type)
	fs := &dictFieldSpec{
		Name: f.Name,
		Null: f.Null,
		Type: &schemahcl.Type{T: ti.Base},
	}
	if f.Default != "" {
		fs.Extra.SetAttr(schemahcl.StringAttr("default", f.Default))
	}
	return fs, nil
}

func attrExpr(a *schemahcl.Attr) (string, error) {
	if a.IsRawExpr() {
		x, err := a.RawExpr()
		if err != nil {
			return "", err
		}
		return x.X, nil
	}
	if a.IsRef() {
		// Plain enum identifiers may be represented as scalar strings.
		if a.V.Type() == cty.String {
			return a.V.AsString(), nil
		}
	}
	return a.String()
}

func attrString(a *schemahcl.Attr) (string, error) {
	if a.IsRawExpr() {
		x, err := a.RawExpr()
		if err != nil {
			return "", err
		}
		return x.X, nil
	}
	return a.String()
}

func settingsFromAttr(a *schemahcl.Attr) ([]Setting, error) {
	if !a.V.CanIterateElements() {
		return nil, fmt.Errorf("expected a map")
	}
	m := a.V.AsValueMap()
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	vals := make([]Setting, 0, len(keys))
	for _, k := range keys {
		v := m[k]
		switch {
		case v.Type() == cty.String:
			vals = append(vals, Setting{Key: k, Value: v.AsString()})
		case v.Type() == cty.Number:
			vf, _ := v.AsBigFloat().Float64()
			vals = append(vals, Setting{Key: k, Value: fmt.Sprintf("%v", vf)})
		case v.Type() == cty.Bool:
			vals = append(vals, Setting{Key: k, Value: fmt.Sprintf("%v", v.True())})
		default:
			return nil, fmt.Errorf("setting %q has unsupported value type", k)
		}
	}
	return vals, nil
}

func defaultValue(a *schemahcl.Attr) (string, error) {
	if a.IsRawExpr() {
		x, err := a.RawExpr()
		if err != nil {
			return "", err
		}
		return x.X, nil
	}
	switch a.V.Type() {
	case cty.String:
		return "'" + strings.ReplaceAll(a.V.AsString(), "'", "''") + "'", nil
	case cty.Bool:
		if a.V.True() {
			return "true", nil
		}
		return "false", nil
	case cty.Number:
		f := a.V.AsBigFloat()
		if f.IsInt() {
			return f.Text('f', -1), nil
		}
		return f.String(), nil
	}
	return "", fmt.Errorf("unsupported default value type %s", a.V.Type().FriendlyName())
}

func convertCommentFromAttrs(spec interface {
	Attr(string) (*schemahcl.Attr, bool)
}, attrs *[]schema.Attr) error {
	if c, ok := spec.Attr("comment"); ok {
		s, err := attrString(c)
		if err != nil {
			return err
		}
		*attrs = append(*attrs, &schema.Comment{Text: s})
	}
	return nil
}

func columnByRef(t *schema.Table, ref *schemahcl.Ref) (*schema.Column, error) {
	if ref == nil {
		return nil, errors.New("nil column reference")
	}
	// Local column refs have the form "$column.<name>" or plain names.
	v := strings.TrimPrefix(ref.V, "$")
	if i := strings.LastIndex(v, "."); i >= 0 {
		v = v[i+1:]
	}
	name := strings.Trim(v, "[]\"")
	if c, ok := t.Column(name); ok {
		return c, nil
	}
	return nil, fmt.Errorf("column %q referenced in %q was not found", name, ref.V)
}

func exprString(x schema.Expr) string {
	switch x := x.(type) {
	case *schema.RawExpr:
		return x.X
	case *schema.Literal:
		return x.V
	default:
		return fmt.Sprint(x)
	}
}

// engineAttr returns the HCL attribute for an engine, preserving parameters
// via sql() and using the bare-name enum only for parameterless allowlisted engines.
func engineAttr(e *Engine) *schemahcl.Attr {
	expr := strings.TrimSpace(e.Expr)
	if expr == "" {
		expr = e.Name
	}
	if isTableEngineName(e.Name) && expr == e.Name {
		return specutil.VarAttr("engine", e.Name)
	}
	return schemahcl.RawAttr("engine", expr)
}

func engineName(expr string) string {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return ""
	}
	end := 0
	for end < len(expr) {
		c := expr[end]
		if c == '(' || c == ' ' || c == '\t' || c == '\n' {
			break
		}
		end++
	}
	return strings.TrimSpace(expr[:end])
}

func isTableEngineName(name string) bool {
	for _, e := range tableEngines {
		if e == name {
			return true
		}
	}
	return false
}

func validateEngine(expr, object string) (*Engine, error) {
	expr = strings.TrimSpace(expr)
	name := engineName(expr)
	if name == "" {
		return nil, fmt.Errorf("clickhouse: %q has an empty engine", object)
	}
	if !supportedTableEngine(name) {
		// Cloud-only, experimental and external engines are not supported.
		if strings.HasPrefix(name, "Shared") {
			return nil, fmt.Errorf("clickhouse: %q: Cloud-only engine %q is not supported (OSS features only)", object, name)
		}
		return nil, fmt.Errorf("clickhouse: %q: unsupported or external engine %q", object, name)
	}
	return &Engine{Name: name, Expr: expr}, nil
}

func simpleIndexType(t string) bool {
	return validIndexType(t)
}

func validIndexType(t string) bool {
	for _, it := range indexTypes {
		if it == t {
			return true
		}
	}
	return false
}

func indexTypeName(t string) string {
	t = strings.TrimSpace(t)
	if i := strings.IndexByte(t, '('); i >= 0 {
		return strings.TrimSpace(t[:i])
	}
	return t
}
