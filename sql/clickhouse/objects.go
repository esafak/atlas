// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package clickhouse

import "ariga.io/atlas/sql/schema"

// Object kinds represented in schema.Schema.Objects. Views, materialized views,
// dictionaries and unsupported objects are stored as schema.Objects because
// sqlx.Diff and sqlx.DevDriver do not process schema.Views.
type (
	// View represents a ClickHouse regular view.
	View struct {
		schema.Object
		Name    string
		Schema  *schema.Schema
		Def     string
		Columns []*schema.Column
		Attrs   []schema.Attr
		Deps    []schema.Object
	}
	// MaterializedView represents a ClickHouse materialized view.
	MaterializedView struct {
		schema.Object
		Name     string
		Schema   *schema.Schema
		Def      string
		Columns  []*schema.Column
		To       string // Explicit TO target table, if any.
		Engine   string // Engine expression when TO is not set.
		Populate bool
		Attrs    []schema.Attr
		Deps     []schema.Object
	}
	// Dictionary represents a ClickHouse dictionary.
	Dictionary struct {
		schema.Object
		Name       string
		Schema     *schema.Schema
		Source     string
		Layout     string
		Keys       []DictionaryField
		Attributes []DictionaryField
		Lifetime   *Lifetime
		Settings   []Setting
		Attrs      []schema.Attr
		Deps       []schema.Object
	}
	// DictionaryField describes a dictionary key or attribute.
	DictionaryField struct {
		Name    string
		Type    string
		Default string
		Null    bool
	}
	// Lifetime describes a dictionary lifetime block.
	Lifetime struct {
		Min, Max int
		SetMin   bool
		SetMax   bool
		Raw      string // Expression form e.g. "0" or "MIN 0 MAX 1000".
	}
	// UnsupportedObject represents an out-of-scope object preserved as opaque.
	UnsupportedObject struct {
		schema.Object
		Name       string
		SchemaName string
		Kind       string // table, view, ...
		Engine     string
		Create     string
	}
)

// SpecType/SpecName implement specutil.SpecTypeNamer for object qualification.
func (*View) SpecType() string             { return "view" }
func (v *View) SpecName() string           { return v.Name }
func (*MaterializedView) SpecType() string { return "materialized" }
func (m *MaterializedView) SpecName() string {
	return m.Name
}
func (*Dictionary) SpecType() string   { return "dictionary" }
func (d *Dictionary) SpecName() string { return d.Name }

func (*UnsupportedObject) SpecType() string { return "unsupported" }
func (u *UnsupportedObject) SpecName() string {
	return u.Name
}

// AddAttrs appends attributes to a view.
func (v *View) AddAttrs(attrs ...schema.Attr) *View {
	v.Attrs = append(v.Attrs, attrs...)
	return v
}

// AddDeps appends dependencies to a view.
func (v *View) AddDeps(deps ...schema.Object) *View {
	v.Deps = append(v.Deps, deps...)
	return v
}

// AddAttrs appends attributes to a materialized view.
func (m *MaterializedView) AddAttrs(attrs ...schema.Attr) *MaterializedView {
	m.Attrs = append(m.Attrs, attrs...)
	return m
}

// AddDeps appends dependencies to a materialized view.
func (m *MaterializedView) AddDeps(deps ...schema.Object) *MaterializedView {
	m.Deps = append(m.Deps, deps...)
	return m
}

// AddAttrs appends attributes to a dictionary.
func (d *Dictionary) AddAttrs(attrs ...schema.Attr) *Dictionary {
	d.Attrs = append(d.Attrs, attrs...)
	return d
}

// AddDeps appends dependencies to a dictionary.
func (d *Dictionary) AddDeps(deps ...schema.Object) *Dictionary {
	d.Deps = append(d.Deps, deps...)
	return d
}
