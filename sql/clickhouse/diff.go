// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package clickhouse

import (
	"fmt"
	"reflect"
	"sort"
	"strings"

	"ariga.io/atlas/sql/internal/sqlx"
	"ariga.io/atlas/sql/schema"
)

// diff implements sqlx.DiffDriver for ClickHouse.
type diff struct{ *conn }

var (
	_ sqlx.DiffDriver = (*diff)(nil)
	_ sqlx.Normalizer = (*diff)(nil)
)

// AddProjection describes adding a projection to a table.
type AddProjection struct {
	schema.Change
	T *schema.Table
	P *Projection
}

// DropProjection describes dropping a projection from a table.
type DropProjection struct {
	schema.Change
	T *schema.Table
	P *Projection
}

// ModifyProjection describes modifying a projection.
type ModifyProjection struct {
	schema.Change
	T        *schema.Table
	From, To *Projection
}

// differ wraps sqlx.Diff and guards realm-level schema drops against
// schemas that contain opaque unsupported objects.
type differ struct{ *sqlx.Diff }

// RealmDiff implements schema.Differ.
func (d *differ) RealmDiff(from, to *schema.Realm, opts ...schema.DiffOption) ([]schema.Change, error) {
	for _, s := range from.Schemas {
		if _, ok := to.Schema(s.Name); ok {
			continue
		}
		for _, o := range s.Objects {
			if u, ok := o.(*UnsupportedObject); ok {
				return nil, fmt.Errorf("clickhouse: schema %q contains unsupported object %q (%s %s) and cannot be dropped", s.Name, u.Name, u.Kind, u.Engine)
			}
		}
	}
	for _, o := range from.Objects {
		if u, ok := o.(*UnsupportedObject); ok {
			return nil, fmt.Errorf("clickhouse: realm contains unsupported object %q (%s %s) and cannot be dropped", u.Name, u.Kind, u.Engine)
		}
	}
	return d.Diff.RealmDiff(from, to, opts...)
}

// SchemaDiff implements schema.Differ.
func (d *differ) SchemaDiff(from, to *schema.Schema, opts ...schema.DiffOption) ([]schema.Change, error) {
	return d.Diff.SchemaDiff(from, to, opts...)
}

// TableDiff implements schema.Differ.
func (d *differ) TableDiff(from, to *schema.Table, opts ...schema.DiffOption) ([]schema.Change, error) {
	return d.Diff.TableDiff(from, to, opts...)
}

// RealmObjectDiff implements sqlx.DiffDriver. ClickHouse has no realm-level objects.
func (*diff) RealmObjectDiff(_, _ *schema.Realm) ([]schema.Change, error) { return nil, nil }

// SchemaAttrDiff implements sqlx.DiffDriver.
func (*diff) SchemaAttrDiff(from, to *schema.Schema) []schema.Change {
	var changes []schema.Change
	fe, fHas := attrOr[*Engine](from.Attrs)
	te, tHas := attrOr[*Engine](to.Attrs)
	f, t := attrValue(fHas, func() schema.Attr { return fe }), attrValue(tHas, func() schema.Attr { return te })
	switch {
	case fHas && tHas:
		if fe.Name != te.Name || fe.Expr != te.Expr {
			changes = append(changes, &schema.ModifyAttr{From: f, To: t})
		}
	case tHas:
		changes = append(changes, &schema.AddAttr{A: t})
	case fHas:
		changes = append(changes, &schema.DropAttr{A: f})
	}
	if c := sqlx.CommentDiff(from.Attrs, to.Attrs); c != nil {
		changes = append(changes, c)
	}
	return changes
}

func attrValue(has bool, f func() schema.Attr) schema.Attr {
	if !has {
		return nil
	}
	return f()
}

// SchemaObjectDiff implements sqlx.DiffDriver for ClickHouse objects.
func (*diff) SchemaObjectDiff(from, to *schema.Schema, _ *schema.DiffOptions) ([]schema.Change, error) {
	type (
		key struct {
			kind, name string
		}
		objectEntry struct {
			key key
			obj schema.Object
		}
	)
	keyOf := func(o schema.Object) (key, error) {
		switch o := o.(type) {
		case *View:
			return key{"view", o.Name}, nil
		case *MaterializedView:
			return key{"materialized", o.Name}, nil
		case *Dictionary:
			return key{"dictionary", o.Name}, nil
		case *UnsupportedObject:
			return key{"unsupported:" + o.Kind, o.Name}, nil
		default:
			return key{}, fmt.Errorf("clickhouse: unsupported object type %T", o)
		}
	}
	buildEntries := func(objects []schema.Object) ([]objectEntry, map[key]schema.Object, error) {
		entries := make([]objectEntry, 0, len(objects))
		byKey := make(map[key]schema.Object, len(objects))
		for _, o := range objects {
			k, err := keyOf(o)
			if err != nil {
				return nil, nil, err
			}
			if _, dup := byKey[k]; dup {
				return nil, nil, fmt.Errorf("clickhouse: duplicate object %s %q", k.kind, k.name)
			}
			byKey[k] = o
			entries = append(entries, objectEntry{key: k, obj: o})
		}
		return entries, byKey, nil
	}
	fromEntries, fromObjs, err := buildEntries(from.Objects)
	if err != nil {
		return nil, err
	}
	toEntries, toObjs, err := buildEntries(to.Objects)
	if err != nil {
		return nil, err
	}
	var changes []schema.Change
	// Unsupported objects are preserved-but-untouchable: identical
	// definitions are equal; any other difference (including omission) errors.
	for _, entry := range fromEntries {
		k, o := entry.key, entry.obj
		if u, ok := o.(*UnsupportedObject); ok {
			other, exists := toObjs[k]
			if !exists {
				return nil, fmt.Errorf("clickhouse: object %q (%s %s) is outside supported OSS features and cannot be dropped", u.Name, u.Kind, u.Engine)
			}
			uo, ok := other.(*UnsupportedObject)
			if !ok || !unsupportedEqual(u, uo) {
				return nil, fmt.Errorf("clickhouse: object %q (%s %s) is outside supported OSS features and cannot be modified", u.Name, u.Kind, u.Engine)
			}
			continue
		}
		other, exists := toObjs[k]
		if !exists {
			changes = append(changes, &schema.DropObject{O: o})
			continue
		}
		if _, unsupported := other.(*UnsupportedObject); unsupported {
			return nil, fmt.Errorf("clickhouse: cannot replace object %q with an unsupported object", k.name)
		}
		if !objectsEqual(o, other) {
			changes = append(changes, &schema.ModifyObject{From: o, To: other})
		}
	}
	for _, entry := range toEntries {
		k, o := entry.key, entry.obj
		if u, unsupported := o.(*UnsupportedObject); unsupported {
			if f, ok := fromObjs[k]; ok {
				if fu, ok := f.(*UnsupportedObject); ok && unsupportedEqual(fu, u) {
					continue
				}
			}
			return nil, fmt.Errorf("clickhouse: object %q (%s %s) is outside supported OSS features", u.Name, u.Kind, u.Engine)
		}
		if _, ok := fromObjs[k]; !ok {
			changes = append(changes, &schema.AddObject{O: o})
		}
	}
	return changes, nil
}

func unsupportedEqual(a, b *UnsupportedObject) bool {
	return a.Kind == b.Kind && a.Name == b.Name && a.Engine == b.Engine &&
		normalizeExpr(a.Create) == normalizeExpr(b.Create)
}

func objectsEqual(a, b schema.Object) bool {
	switch a := a.(type) {
	case *View:
		b, ok := b.(*View)
		if !ok {
			return false
		}
		return normalizeExpr(a.Def) == normalizeExpr(b.Def) &&
			commentOf(a.Attrs) == commentOf(b.Attrs)
	case *MaterializedView:
		b, ok := b.(*MaterializedView)
		if !ok {
			return false
		}
		return normalizeExpr(a.Def) == normalizeExpr(b.Def) &&
			mvTargetEqual(a, b) &&
			normalizeExpr(a.Engine) == normalizeExpr(b.Engine) &&
			a.Populate == b.Populate &&
			commentOf(a.Attrs) == commentOf(b.Attrs)
	case *Dictionary:
		b, ok := b.(*Dictionary)
		if !ok {
			return false
		}
		return normalizeExpr(a.Source) == normalizeExpr(b.Source) &&
			normalizeExpr(a.Layout) == normalizeExpr(b.Layout) &&
			reflect.DeepEqual(a.Keys, b.Keys) &&
			reflect.DeepEqual(a.Attributes, b.Attributes) &&
			lifetimesEqual(a.Lifetime, b.Lifetime) &&
			reflect.DeepEqual(normalizeSettings(a.Settings), normalizeSettings(b.Settings)) &&
			commentOf(a.Attrs) == commentOf(b.Attrs)
	default:
		return false
	}
}

func mvTargetEqual(a, b *MaterializedView) bool {
	sn := func(mv *MaterializedView) string {
		if mv.Schema != nil {
			return mv.Schema.Name
		}
		return ""
	}
	at, aerr := canonicalMVTarget(a.To, sn(a))
	bt, berr := canonicalMVTarget(b.To, sn(b))
	if aerr != nil || berr != nil {
		return strings.TrimSpace(a.To) == strings.TrimSpace(b.To)
	}
	return at == bt
}

func lifetimesEqual(a, b *Lifetime) bool {
	amin, amax, aerr := canonicalLifetime(a)
	bmin, bmax, berr := canonicalLifetime(b)
	if aerr != nil || berr != nil {
		return reflect.DeepEqual(a, b)
	}
	return amin == bmin && amax == bmax
}

func commentOf(attrs []schema.Attr) string {
	c, _ := attrOr[*schema.Comment](attrs)
	if c == nil {
		return ""
	}
	return c.Text
}

func columnSignature(c *schema.Column) string {
	cc, _ := attrOr[*ColumnCodec](c.Attrs)
	ttl, _ := attrOr[*ColumnTTL](c.Attrs)
	codec, t := "", ""
	if cc != nil {
		codec = normalizeExpr(cc.X)
	}
	if ttl != nil {
		t = normalizeExpr(ttl.X)
	}
	return strings.Join([]string{
		c.Name,
		columnTypeFull(c),
		defaultKind(c),
		normalizeExpr(exprString(c.Default)),
		commentOf(c.Attrs),
		codec,
		t,
	}, "\x00")
}

func columnsEqual(a, b []*schema.Column) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Name != b[i].Name || columnSignature(a[i]) != columnSignature(b[i]) {
			return false
		}
	}
	return true
}

// Normalize implements sqlx.Normalizer.
func (*diff) Normalize(from, to *schema.Table, _ *schema.DiffOptions) error {
	normalizeTable(from)
	normalizeTable(to)
	return nil
}

func normalizeTable(t *schema.Table) {
	// Columns.
	for _, c := range t.Columns {
		normalizeColumn(c)
	}
	// Key pairs: canonicalize and synthesize the omitted side.
	normalizeKeys(t)
	// Table clause attrs.
	if pb, ok := attrOr[*PartitionBy](t.Attrs); ok && pb.X != "" {
		pb.X = normalizeExpr(pb.X)
	}
	if sb, ok := attrOr[*SampleBy](t.Attrs); ok && sb.X != "" {
		sb.X = normalizeExpr(sb.X)
	}
	if ttl, ok := attrOr[*TTL](t.Attrs); ok && ttl.X != "" {
		ttl.X = normalizeExpr(ttl.X)
	}
	if st, ok := attrOr[*Settings](t.Attrs); ok {
		st.Values = normalizeSettings(st.Values)
		if len(st.Values) == 0 {
			removeAttr(&t.Attrs, &Settings{})
		}
	}
	// Indexes.
	for _, idx := range t.Indexes {
		normalizeIndex(t, idx)
	}
	// Projections.
	for _, a := range t.Attrs {
		if pj, ok := a.(*Projection); ok {
			pj.Query = normalizeExpr(pj.Query)
			pj.Settings = normalizeSettings(pj.Settings)
			if len(pj.Sorting) > 0 {
				sort.Strings(pj.Sorting)
			}
		}
	}
	// Checks.
	for _, c := range t.Checks() {
		c.Expr = normalizeExpr(c.Expr)
	}
}

func normalizeColumn(c *schema.Column) {
	if c.Type == nil {
		return
	}
	ti := columnTypeInfo(c)
	c.Type.Type = &schema.UnsupportedType{T: ti.Base}
	c.Type.Raw = ti.Full
	c.Type.Null = ti.Null
	if c.Default != nil {
		x := exprString(c.Default)
		c.Default = &schema.RawExpr{X: normalizeExpr(x)}
	}
	if cc, ok := attrOr[*ColumnCodec](c.Attrs); ok {
		cc.X = normalizeExpr(cc.X)
	}
	if ttl, ok := attrOr[*ColumnTTL](c.Attrs); ok {
		ttl.X = normalizeExpr(ttl.X)
	}
}

func normalizeKeys(t *schema.Table) {
	var order *OrderBy
	if ob, ok := attrOr[*OrderBy](t.Attrs); ok {
		order = ob
		normalizeKeyParts(t, order.Parts)
		if isEmptyKey(order.Parts) {
			removeAttr(&t.Attrs, &OrderBy{})
			order = nil
		}
	}
	if t.PrimaryKey != nil {
		normalizeKeyParts(t, t.PrimaryKey.Parts)
		if isEmptyKey(t.PrimaryKey.Parts) {
			t.PrimaryKey = nil
		}
	}
	switch {
	case order == nil && t.PrimaryKey != nil:
		// PRIMARY KEY without ORDER BY: sort key defaults to the PK.
		ob := &OrderBy{Parts: cloneParts(t.PrimaryKey.Parts)}
		ob.Raw = joinParts(partsExpr(ob.Parts))
		schema.ReplaceOrAppend(&t.Attrs, ob)
	case order != nil && t.PrimaryKey == nil:
		// ORDER BY without PRIMARY KEY: PK defaults to the sort key.
		pk := &schema.Index{}
		pk.AddParts(cloneParts(order.Parts)...)
		t.SetPrimaryKey(pk)
	}
}

func isEmptyKey(parts []*schema.IndexPart) bool {
	if len(parts) == 0 {
		return true
	}
	if len(parts) == 1 && parts[0].C == nil && parts[0].X != nil {
		x := exprString(parts[0].X)
		return strings.EqualFold(strings.ReplaceAll(strings.TrimSpace(x), " ", ""), "tuple()")
	}
	return false
}

func cloneParts(parts []*schema.IndexPart) []*schema.IndexPart {
	out := make([]*schema.IndexPart, len(parts))
	for i, p := range parts {
		out[i] = &schema.IndexPart{SeqNo: i, Desc: p.Desc, C: p.C, Attrs: p.Attrs}
		if p.X != nil {
			out[i].X = &schema.RawExpr{X: exprString(p.X)}
		}
	}
	return out
}

func partsExpr(parts []*schema.IndexPart) []string {
	out := make([]string, len(parts))
	for i, p := range parts {
		if p.C != nil {
			out[i] = p.C.Name
		} else if p.X != nil {
			out[i] = exprString(p.X)
		}
	}
	return out
}

func normalizeKeyParts(t *schema.Table, parts []*schema.IndexPart) {
	for _, p := range parts {
		if p.C != nil {
			continue
		}
		if p.X == nil {
			continue
		}
		x := normalizeExpr(exprString(p.X))
		if c := simpleColumnRef(t, x); c != nil {
			p.C = c
			p.X = nil
			continue
		}
		p.X = &schema.RawExpr{X: x}
	}
}

func normalizeIndex(t *schema.Table, idx *schema.Index) {
	normalizeKeyParts(t, idx.Parts)
	if it, ok := attrOr[*IndexType](idx.Attrs); ok {
		it.T = normalizeExpr(it.T)
	}
	if g, ok := attrOr[*Granularity](idx.Attrs); !ok {
		idx.AddAttrs(&Granularity{N: 1})
	} else if g.N == 0 {
		g.N = 1
	}
}

// ColumnChange implements sqlx.DiffDriver.
func (*diff) ColumnChange(_ *schema.Table, from, to *schema.Column, _ *schema.DiffOptions) (schema.Change, error) {
	var change schema.ChangeKind
	if from.Type.Null != to.Type.Null {
		change |= schema.ChangeNull
	}
	if columnTypeFull(from) != columnTypeFull(to) {
		change |= schema.ChangeType
	}
	if defaultKind(from) != defaultKind(to) || exprString(from.Default) != exprString(to.Default) {
		change |= schema.ChangeDefault
	}
	if (from.Default != nil) != (to.Default != nil) {
		change |= schema.ChangeDefault
	}
	if c1, c2 := commentOf(from.Attrs), commentOf(to.Attrs); c1 != c2 {
		change |= schema.ChangeComment
	}
	c1, _ := attrOr[*ColumnCodec](from.Attrs)
	c2, _ := attrOr[*ColumnCodec](to.Attrs)
	x1, x2 := "", ""
	if c1 != nil {
		x1 = normalizeExpr(c1.X)
	}
	if c2 != nil {
		x2 = normalizeExpr(c2.X)
	}
	if x1 != x2 {
		change |= schema.ChangeAttr
	}
	t1, _ := attrOr[*ColumnTTL](from.Attrs)
	t2, _ := attrOr[*ColumnTTL](to.Attrs)
	y1, y2 := "", ""
	if t1 != nil {
		y1 = normalizeExpr(t1.X)
	}
	if t2 != nil {
		y2 = normalizeExpr(t2.X)
	}
	if y1 != y2 {
		change |= schema.ChangeAttr
	}
	if change == schema.NoChange {
		return sqlx.NoChange, nil
	}
	return &schema.ModifyColumn{From: from, To: to, Change: change}, nil
}

func defaultKind(c *schema.Column) string {
	if dk, ok := attrOr[*DefaultKind](c.Attrs); ok && dk.K != "" {
		return strings.ToUpper(dk.K)
	}
	return "DEFAULT"
}

// TableAttrDiff implements sqlx.DiffDriver.
func (*diff) TableAttrDiff(from, to *schema.Table, _ *schema.DiffOptions) ([]schema.Change, error) {
	var changes []schema.Change
	if c := sqlx.CommentDiff(from.Attrs, to.Attrs); c != nil {
		changes = append(changes, c)
	}
	attrChange := func(fromHas bool, fromA schema.Attr, toHas bool, toA schema.Attr, changed func() bool) {
		if !fromHas && !toHas {
			return
		}
		if fromHas && toHas {
			if !changed() {
				return
			}
			changes = append(changes, &schema.ModifyAttr{From: fromA, To: toA})
			return
		}
		if toHas {
			changes = append(changes, &schema.AddAttr{A: toA})
		} else {
			changes = append(changes, &schema.DropAttr{A: fromA})
		}
	}
	// Engine.
	fEng, fHas := attrOr[*Engine](from.Attrs)
	tEng, tHas := attrOr[*Engine](to.Attrs)
	attrChange(fHas, fEng, tHas, tEng, func() bool {
		return fEng.Name != tEng.Name || normalizeExpr(fEng.Expr) != normalizeExpr(tEng.Expr)
	})
	// Sort key (ORDER BY).
	fOrd, fHas := attrOr[*OrderBy](from.Attrs)
	tOrd, tHas := attrOr[*OrderBy](to.Attrs)
	attrChange(fHas, fOrd, tHas, tOrd, func() bool {
		return !keyPartsEqual(fOrd.Parts, tOrd.Parts)
	})
	// Partition key.
	fPart, fHas := attrOr[*PartitionBy](from.Attrs)
	tPart, tHas := attrOr[*PartitionBy](to.Attrs)
	attrChange(fHas, fPart, tHas, tPart, func() bool {
		return fPart.X != tPart.X
	})
	// Sampling key.
	fSmp, fHas := attrOr[*SampleBy](from.Attrs)
	tSmp, tHas := attrOr[*SampleBy](to.Attrs)
	attrChange(fHas, fSmp, tHas, tSmp, func() bool {
		return fSmp.X != tSmp.X
	})
	// TTL.
	fTTL, fHas := attrOr[*TTL](from.Attrs)
	tTTL, tHas := attrOr[*TTL](to.Attrs)
	attrChange(fHas, fTTL, tHas, tTTL, func() bool {
		return fTTL.X != tTTL.X
	})
	// Settings.
	fSet, fHas := attrOr[*Settings](from.Attrs)
	tSet, tHas := attrOr[*Settings](to.Attrs)
	attrChange(fHas, fSet, tHas, tSet, func() bool {
		return !reflect.DeepEqual(fSet.Values, tSet.Values)
	})
	// Checks.
	fromChecks := from.Checks()
	fromChecksByName := make(map[string]*schema.Check, len(fromChecks))
	for _, c := range fromChecks {
		if _, dup := fromChecksByName[c.Name]; dup {
			return nil, fmt.Errorf("clickhouse: duplicate check %q", c.Name)
		}
		fromChecksByName[c.Name] = c
	}
	toChecks := to.Checks()
	toChecksByName := make(map[string]*schema.Check, len(toChecks))
	for _, c := range toChecks {
		if _, dup := toChecksByName[c.Name]; dup {
			return nil, fmt.Errorf("clickhouse: duplicate check %q", c.Name)
		}
		toChecksByName[c.Name] = c
	}
	for _, c := range fromChecks {
		tc, ok := toChecksByName[c.Name]
		if !ok {
			changes = append(changes, &schema.DropCheck{C: c})
			continue
		}
		if c.Expr != tc.Expr {
			changes = append(changes, &schema.ModifyCheck{From: c, To: tc, Change: schema.ChangeAttr})
		}
	}
	for _, c := range toChecks {
		if _, ok := fromChecksByName[c.Name]; !ok {
			changes = append(changes, &schema.AddCheck{C: c})
		}
	}
	// Projections.
	var fromProjList, toProjList []*Projection
	fromProj := make(map[string]*Projection)
	for _, a := range from.Attrs {
		if p, ok := a.(*Projection); ok {
			if _, dup := fromProj[p.Name]; dup {
				return nil, fmt.Errorf("clickhouse: duplicate projection %q", p.Name)
			}
			fromProj[p.Name] = p
			fromProjList = append(fromProjList, p)
		}
	}
	toProj := make(map[string]*Projection)
	for _, a := range to.Attrs {
		if p, ok := a.(*Projection); ok {
			if _, dup := toProj[p.Name]; dup {
				return nil, fmt.Errorf("clickhouse: duplicate projection %q", p.Name)
			}
			toProj[p.Name] = p
			toProjList = append(toProjList, p)
		}
	}
	for _, p := range fromProjList {
		tp, ok := toProj[p.Name]
		if !ok {
			changes = append(changes, &DropProjection{T: to, P: p})
			continue
		}
		if normalizeExpr(p.Query) != normalizeExpr(tp.Query) || !reflect.DeepEqual(p.Settings, tp.Settings) {
			changes = append(changes, &ModifyProjection{T: to, From: p, To: tp})
		}
	}
	for _, p := range toProjList {
		if _, ok := fromProj[p.Name]; !ok {
			changes = append(changes, &AddProjection{T: to, P: p})
		}
	}
	return changes, nil
}

func keyPartsEqual(a, b []*schema.IndexPart) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		switch {
		case (a[i].C != nil) != (b[i].C != nil):
			return false
		case a[i].C != nil && a[i].C.Name != b[i].C.Name:
			return false
		case a[i].X != nil && b[i].X != nil && exprString(a[i].X) != exprString(b[i].X):
			return false
		}
	}
	return true
}

// IndexAttrChanged implements sqlx.DiffDriver.
func (*diff) IndexAttrChanged(from, to []schema.Attr) bool {
	fT, _ := attrOr[*IndexType](from)
	tT, _ := attrOr[*IndexType](to)
	fx, tx := "", ""
	if fT != nil {
		fx = normalizeExpr(fT.T)
	}
	if tT != nil {
		tx = normalizeExpr(tT.T)
	}
	if fx != tx {
		return true
	}
	fG, _ := attrOr[*Granularity](from)
	tG, _ := attrOr[*Granularity](to)
	fn, tn := 0, 0
	if fG != nil {
		fn = fG.N
	}
	if tG != nil {
		tn = tG.N
	}
	if fn != tn {
		return true
	}
	return commentOf(from) != commentOf(to)
}

// IndexPartAttrChanged implements sqlx.DiffDriver.
func (*diff) IndexPartAttrChanged(_, _ *schema.Index, _ int) bool { return false }

// IsGeneratedIndexName implements sqlx.DiffDriver.
func (*diff) IsGeneratedIndexName(*schema.Table, *schema.Index) bool { return false }

// ReferenceChanged implements sqlx.DiffDriver.
func (*diff) ReferenceChanged(_, _ schema.ReferenceOption) bool { return false }

// ForeignKeyAttrChanged implements sqlx.DiffDriver.
func (*diff) ForeignKeyAttrChanged(_, _ []schema.Attr) bool { return false }

func normalizeSettings(vals []Setting) []Setting {
	// Drop server defaults so omitted and default settings compare equal.
	m := map[string]string{
		"index_granularity": "8192",
	}
	filtered := make([]Setting, 0, len(vals))
	for _, s := range vals {
		s.Key = strings.TrimSpace(unquoteSettingKey(s.Key))
		s.Value = strings.TrimSpace(s.Value)
		if def, ok := m[strings.ToLower(s.Key)]; ok && s.Value == def {
			continue
		}
		filtered = append(filtered, s)
	}
	sort.Slice(filtered, func(i, j int) bool { return filtered[i].Key < filtered[j].Key })
	if len(filtered) == 0 {
		return nil
	}
	return filtered
}

func unquoteSettingKey(k string) string {
	if len(k) >= 2 && ((k[0] == '`' && k[len(k)-1] == '`') || (k[0] == '"' && k[len(k)-1] == '"')) {
		return k[1 : len(k)-1]
	}
	return k
}

// normalizeExpr collapses whitespace outside quotes, trims outer spaces and
// canonicalizes known redundant wrappers.
func normalizeExpr(x string) string {
	x = strings.TrimSpace(x)
	if x == "" {
		return x
	}
	// Unwrap a whole-expression assumeNotNull(...) wrapper used by ClickHouse
	// for skip indexes on nullable columns. It is semantically equivalent for
	// the non-null domain and causes phantom diffs otherwise.
	if inner, ok := unwrapFunc(x, "assumeNotNull"); ok {
		return normalizeExpr(inner)
	}
	var b strings.Builder
	var quote byte
	space := false
	for i := 0; i < len(x); i++ {
		c := x[i]
		if quote != 0 {
			b.WriteByte(c)
			if c == '\\' && i+1 < len(x) {
				i++
				b.WriteByte(x[i])
				continue
			}
			if c == quote {
				if i+1 < len(x) && x[i+1] == quote {
					i++
					b.WriteByte(x[i])
					continue
				}
				quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"', '`':
			if space && b.Len() > 0 {
				b.WriteByte(' ')
			}
			space = false
			quote = c
			b.WriteByte(c)
		case ' ', '\t', '\n', '\r':
			space = true
		default:
			if space && b.Len() > 0 {
				b.WriteByte(' ')
			}
			space = false
			b.WriteByte(c)
		}
	}
	return strings.TrimSpace(b.String())
}

func unwrapFunc(x, name string) (string, bool) {
	x = strings.TrimSpace(x)
	if len(x) <= len(name)+1 || !strings.EqualFold(x[:len(name)], name) || x[len(name)] != '(' {
		return "", false
	}
	// Ensure the final ')' closes the opening one.
	depth := 0
	for i := len(name); i < len(x); i++ {
		switch x[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 && i != len(x)-1 {
				return "", false
			}
		}
	}
	if depth != 0 {
		return "", false
	}
	return strings.TrimSpace(x[len(name)+1 : len(x)-1]), true
}

func removeAttr(attrs *[]schema.Attr, target schema.Attr) {
	out := (*attrs)[:0]
	for _, a := range *attrs {
		if reflect.TypeOf(a) == reflect.TypeOf(target) {
			continue
		}
		out = append(out, a)
	}
	*attrs = out
}
