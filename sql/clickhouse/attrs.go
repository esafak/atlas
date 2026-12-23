// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package clickhouse

import "ariga.io/atlas/sql/schema"

type (
	// Engine describes a ClickHouse table or database engine.
	Engine struct {
		schema.Attr
		// Name is the engine name without parameters (e.g. MergeTree).
		Name string
		// Expr is the full engine expression including parameters.
		Expr string
	}

	// OrderBy describes a table sorting key (ORDER BY).
	OrderBy struct {
		schema.Attr
		Parts []*schema.IndexPart
		Raw   string
	}

	// PartitionBy describes a table partitioning key (PARTITION BY).
	PartitionBy struct {
		schema.Attr
		X string
	}

	// SampleBy describes a table sampling key (SAMPLE BY).
	SampleBy struct {
		schema.Attr
		X string
	}

	// TTL describes a table TTL expression.
	TTL struct {
		schema.Attr
		X string
	}

	// Setting is a single table setting.
	Setting struct {
		Key   string
		Value string
	}

	// Settings describes table settings.
	Settings struct {
		schema.Attr
		Values []Setting
	}

	// DefaultKind describes a column's default expression kind:
	// DEFAULT, MATERIALIZED, ALIAS or EPHEMERAL.
	DefaultKind struct {
		schema.Attr
		K string
	}

	// ColumnCodec describes a column compression codec expression (without CODEC()).
	ColumnCodec struct {
		schema.Attr
		X string
	}

	// ColumnTTL describes a column TTL expression.
	ColumnTTL struct {
		schema.Attr
		X string
	}

	// IndexType describes a data skipping index type (e.g. minmax, bloom_filter(0.01)).
	IndexType struct {
		schema.Attr
		T string
	}

	// Granularity describes a data skipping index granularity.
	Granularity struct {
		schema.Attr
		N int
	}

	// IndexCreation describes if an index was created explicitly or implicitly.
	IndexCreation struct {
		schema.Attr
		V string
	}

	// Projection describes a projection defined on a table.
	Projection struct {
		schema.Attr
		Name     string
		Query    string
		Sorting  []string
		Settings []Setting
	}

	// Unsupported marks an object that is intentionally out of scope. Such
	// objects are preserved as opaque and diff/planning touching them returns
	// an error instead of generating DDL.
	Unsupported struct {
		schema.Attr
		Kind   string
		Create string
	}
)

// Ptr returns a pointer to a copy of v.
func Ptr[T any](v T) *T { return &v }

// attrOr returns the first attribute of the given type from attrs.
func attrOr[T schema.Attr](attrs []schema.Attr) (T, bool) {
	var zero T
	for _, a := range attrs {
		if v, ok := a.(T); ok {
			return v, true
		}
	}
	return zero, false
}
