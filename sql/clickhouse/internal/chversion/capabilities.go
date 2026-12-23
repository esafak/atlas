// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package chversion

// Capability describes a ClickHouse feature that is gated by a minimum server
// version and a code path in the driver. Only capabilities that actually
// discriminate between versions within [MinSupported, LatestVerified] belong in
// the registry; historical version facts are documented in tests/comments.
type Capability struct {
	Name string
	Min  V
	// Doc is the documentation or changelog URL that supports Min.
	Doc string
}

// Supports reports whether v supports the given capability.
func (v V) Supports(c Capability) bool {
	return v.GTE(string(c.Min))
}

// Capabilities returns the registered capability gates. Entries are added
// alongside the code paths that depend on them.
func Capabilities() []Capability {
	return append([]Capability(nil), capabilities...)
}

// Capabilities that discriminate between versions inside the supported range.
var (
	// SystemTablesTargetColumns indicates that system.tables exposes
	// target_database and target_table (materialized view targets).
	CapSystemTablesTargetColumns = Capability{
		Name: "system_tables_target_columns",
		Min:  "26.8",
		Doc:  "https://clickhouse.com/docs/reference/system-tables/tables",
	}
	// SystemTablesOwnerTable indicates that system.tables exposes owner_table
	// (used to identify inner tables of materialized views).
	CapSystemTablesOwnerTable = Capability{
		Name: "system_tables_owner_table",
		Min:  "26.12",
		Doc:  "https://clickhouse.com/docs/reference/system-tables/tables",
	}
)

var capabilities = []Capability{
	CapSystemTablesTargetColumns,
	CapSystemTablesOwnerTable,
}
