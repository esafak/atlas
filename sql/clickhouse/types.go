// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package clickhouse

import (
	"fmt"
	"strings"

	"ariga.io/atlas/sql/clickhouse/internal/chparse"
	"ariga.io/atlas/sql/schema"
)

// canonicalTypes maps documented ClickHouse SQL-standard type aliases and
// case variants to their canonical ClickHouse names.
// https://clickhouse.com/docs/reference/data-types/index
var canonicalTypes = map[string]string{
	"bool":                    "Bool",
	"boolean":                 "Bool",
	"tinyint":                 "Int8",
	"smallint":                "Int16",
	"int":                     "Int32",
	"integer":                 "Int32",
	"bigint":                  "Int64",
	"float":                   "Float32",
	"double":                  "Float64",
	"real":                    "Float64",
	"char":                    "String",
	"varchar":                 "String",
	"text":                    "String",
	"binary":                  "String",
	"varbinary":               "String",
	"blob":                    "String",
	"date":                    "Date",
	"datetime":                "DateTime",
	"timestamp":               "DateTime",
	"uint8":                   "UInt8",
	"uint16":                  "UInt16",
	"uint32":                  "UInt32",
	"uint64":                  "UInt64",
	"uint128":                 "UInt128",
	"uint256":                 "UInt256",
	"int8":                    "Int8",
	"int16":                   "Int16",
	"int32":                   "Int32",
	"int64":                   "Int64",
	"int128":                  "Int128",
	"int256":                  "Int256",
	"float32":                 "Float32",
	"float64":                 "Float64",
	"string":                  "String",
	"uuid":                    "UUID",
	"date32":                  "Date32",
	"datetime64":              "DateTime64",
	"decimal":                 "Decimal",
	"nullable":                "Nullable",
	"lowcardinality":          "LowCardinality",
	"array":                   "Array",
	"tuple":                   "Tuple",
	"map":                     "Map",
	"nested":                  "Nested",
	"fixedstring":             "FixedString",
	"enum8":                   "Enum8",
	"enum16":                  "Enum16",
	"ipv4":                    "IPv4",
	"ipv6":                    "IPv6",
	"json":                    "JSON",
	"dynamic":                 "Dynamic",
	"variant":                 "Variant",
	"aggregatefunction":       "AggregateFunction",
	"simpleaggregatefunction": "SimpleAggregateFunction",
}

// canonicalScalar lists zero-argument types registered as plain HCL identifiers.
var canonicalScalar = []string{
	"UInt8", "UInt16", "UInt32", "UInt64", "UInt128", "UInt256",
	"Int8", "Int16", "Int32", "Int64", "Int128", "Int256",
	"Float32", "Float64", "String", "UUID", "Date", "Date32", "DateTime",
	"Bool", "IPv4", "IPv6", "JSON", "Dynamic",
	"Point", "Ring", "LineString", "MultiLineString", "Polygon", "MultiPolygon",
}

var scalarSet = func() map[string]bool {
	m := make(map[string]bool, len(canonicalScalar))
	for _, t := range canonicalScalar {
		m[t] = true
	}
	return m
}()

// canonicalizeType normalizes the outermost type constructor of a ClickHouse
// type expression and recurses into single-type wrappers.
func canonicalizeType(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return raw
	}
	// Split the outer constructor name and its argument list.
	name, args, hasArgs := splitType(raw)
	canon := canonicalName(name)
	if !hasArgs {
		return normalizeTypeWhitespace(canon)
	}
	switch canon {
	case "Nullable", "LowCardinality", "Array":
		return normalizeTypeWhitespace(canon + "(" + canonicalizeType(args) + ")")
	case "Tuple", "Nested", "Map", "Variant", "AggregateFunction", "SimpleAggregateFunction":
		return normalizeTypeWhitespace(canon + "(" + canonicalizeArgs(canon, args) + ")")
	default:
		return normalizeTypeWhitespace(canon + "(" + args + ")")
	}
}

func canonicalizeArgs(canon, args string) string {
	parts := chparse.SplitTopLevel(args, ',')
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	switch canon {
	case "Tuple", "Nested":
		for i := range parts {
			parts[i] = canonicalizeTupleElement(parts[i])
		}
	case "Map", "Variant":
		for i := range parts {
			parts[i] = canonicalizeType(parts[i])
		}
	case "AggregateFunction", "SimpleAggregateFunction":
		// The first argument is the aggregate function name (possibly
		// parameterized); remaining arguments are value types.
		for i := 1; i < len(parts); i++ {
			parts[i] = canonicalizeType(parts[i])
		}
	}
	return strings.Join(parts, ",")
}

func canonicalizeTupleElement(arg string) string {
	arg = strings.TrimSpace(arg)
	if i := topLevelSpace(arg); i > 0 {
		name, rest := strings.TrimSpace(arg[:i]), strings.TrimSpace(arg[i:])
		if validFieldName(name) && rest != "" {
			return name + " " + canonicalizeType(rest)
		}
	}
	return canonicalizeType(arg)
}

func topLevelSpace(s string) int {
	depth := 0
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if c == quote {
				if i+1 < len(s) && s[i+1] == quote {
					i++
					continue
				}
				quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"', '`':
			quote = c
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		case ' ', '\t', '\n', '\r':
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func validFieldName(s string) bool {
	if s == "" {
		return false
	}
	if s[0] == '`' || s[0] == '"' {
		return true
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '$') {
			return false
		}
	}
	return true
}

// normalizeTypeWhitespace produces a canonical whitespace form for a type
// expression while preserving string literals.
func normalizeTypeWhitespace(s string) string {
	var b strings.Builder
	space := false
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			b.WriteByte(c)
			if c == '\\' && i+1 < len(s) {
				i++
				b.WriteByte(s[i])
				continue
			}
			if c == quote {
				if i+1 < len(s) && s[i+1] == quote {
					i++
					b.WriteByte(s[i])
					continue
				}
				quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"', '`':
			if space && b.Len() > 0 {
				last := b.String()[b.Len()-1]
				if last != '(' && last != ',' && last != '=' {
					b.WriteByte(' ')
				}
			}
			space = false
			quote = c
			b.WriteByte(c)
		case ' ', '\t', '\n', '\r':
			space = true
		case '(', ')', ',':
			space = false
			b.WriteByte(c)
		case '=':
			// Trim a preceding space and skip spaces after '='.
			space = false
			if b.Len() > 0 && b.String()[b.Len()-1] == ' ' {
				cur := b.String()
				b.Reset()
				b.WriteString(strings.TrimRight(cur, " "))
			}
			b.WriteByte('=')
			for i+1 < len(s) && (s[i+1] == ' ' || s[i+1] == '\t') {
				i++
			}
		default:
			if space && b.Len() > 0 {
				last := b.String()[b.Len()-1]
				if last != '(' && last != ',' && last != '=' {
					b.WriteByte(' ')
				}
			}
			space = false
			b.WriteByte(c)
		}
	}
	return strings.TrimSpace(b.String())
}

func canonicalName(name string) string {
	if c, ok := canonicalTypes[strings.ToLower(name)]; ok {
		return c
	}
	return name
}

// splitType splits "Name(args)" into name and args. If raw has no outer
// argument list, hasArgs is false.
func splitType(raw string) (name, args string, hasArgs bool) {
	raw = strings.TrimSpace(raw)
	open := strings.IndexByte(raw, '(')
	if open < 0 {
		return raw, "", false
	}
	if !strings.HasSuffix(raw, ")") {
		return raw, "", false
	}
	// Ensure the opening paren matches the final character.
	depth := 0
	for i := open; i < len(raw); i++ {
		switch raw[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 && i != len(raw)-1 {
				return raw, "", false
			}
		}
	}
	return strings.TrimSpace(raw[:open]), strings.TrimSpace(raw[open+1 : len(raw)-1]), true
}

// typeInfo holds the parsed nullability and canonical full/inner forms of a type.
type typeInfo struct {
	Base string // canonical type without top-level nullability wrapper.
	Full string // canonical full type including Nullable wrapper if Null.
	Null bool
}

func parseTypeInfo(raw string) typeInfo {
	canon := canonicalizeType(raw)
	if inner, ok := unwrapNullable(canon); ok {
		return typeInfo{Base: inner, Full: "Nullable(" + inner + ")", Null: true}
	}
	// LowCardinality(Nullable(T)) ⇔ LowCardinality(T) + null.
	if name, args, has := splitType(canon); has && name == "LowCardinality" {
		if inner, ok := unwrapNullable(strings.TrimSpace(args)); ok {
			base := "LowCardinality(" + inner + ")"
			return typeInfo{Base: base, Full: "LowCardinality(Nullable(" + inner + "))", Null: true}
		}
	}
	return typeInfo{Base: canon, Full: canon}
}

func unwrapNullable(s string) (string, bool) {
	name, args, has := splitType(strings.TrimSpace(s))
	if !has || name != "Nullable" {
		return "", false
	}
	inner := strings.TrimSpace(args)
	if inner == "" {
		return "", false
	}
	return canonicalizeType(inner), true
}

// wrapNullable wraps base with nullability preserving LowCardinality.
func wrapNullable(base string) string {
	if name, args, has := splitType(base); has && name == "LowCardinality" {
		if _, ok := unwrapNullable(args); !ok {
			return "LowCardinality(Nullable(" + canonicalizeType(args) + "))"
		}
		return base
	}
	if _, ok := unwrapNullable(base); ok {
		return base
	}
	return "Nullable(" + base + ")"
}

// columnTypeInfo extracts type info from a schema column.
func columnTypeInfo(c *schema.Column) typeInfo {
	if c.Type == nil {
		return typeInfo{}
	}
	if c.Type.Raw != "" {
		ti := parseTypeInfo(c.Type.Raw)
		// Keep the explicit Null flag in sync with the raw type.
		if c.Type.Null && !ti.Null {
			ti.Null = true
			ti.Full = wrapNullable(ti.Base)
		}
		return ti
	}
	base := baseType(c.Type.Type)
	if c.Type.Null {
		return typeInfo{Base: base, Full: wrapNullable(base), Null: true}
	}
	return typeInfo{Base: base, Full: base}
}

func baseType(t schema.Type) string {
	switch t := t.(type) {
	case nil:
		return ""
	case *schema.UnsupportedType:
		return canonicalizeType(t.T)
	default:
		return canonicalizeType(fmt.Sprint(t))
	}
}

// columnTypeFull returns the canonical ClickHouse type string for a column.
func columnTypeFull(c *schema.Column) string {
	return columnTypeInfo(c).Full
}

type (
	// TypeParser implements schema.TypeParser for ClickHouse.
	typeParser struct{}
	// TypeFormatter implements schema.TypeFormatter for ClickHouse.
	typeFormatter struct{}
)

// ParseType implements schema.TypeParser.
func (typeParser) ParseType(raw string) (schema.Type, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, fmt.Errorf("clickhouse: empty type")
	}
	ti := parseTypeInfo(raw)
	return &schema.UnsupportedType{T: ti.Base}, nil
}

// FormatType implements schema.TypeFormatter.
func (typeFormatter) FormatType(t schema.Type) (string, error) {
	if t == nil {
		return "", fmt.Errorf("clickhouse: nil type")
	}
	switch t := t.(type) {
	case *schema.UnsupportedType:
		return canonicalizeType(t.T), nil
	default:
		return canonicalizeType(fmt.Sprint(t)), nil
	}
}

// ParseType parses a ClickHouse type string.
func (Driver) ParseType(raw string) (schema.Type, error) { return typeParser{}.ParseType(raw) }

// FormatType formats a ClickHouse schema type.
func (Driver) FormatType(t schema.Type) (string, error) { return typeFormatter{}.FormatType(t) }

var (
	_ schema.TypeParseFormatter = (*Driver)(nil)
	_ schema.TypeParser         = typeParser{}
	_ schema.TypeFormatter      = typeFormatter{}
)
