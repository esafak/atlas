// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

// Package chparse implements a small, balanced parser for ClickHouse DDL
// fragments needed by the Atlas ClickHouse driver: CREATE TABLE statements,
// engine_full clauses and key expressions.
package chparse

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
)

// Table holds the parsed parts of a ClickHouse CREATE TABLE statement or engine_full.
type Table struct {
	Name        string
	Engine      string // Engine name only, e.g. MergeTree.
	EngineExpr  string // Engine name with parameters, e.g. ReplicatedMergeTree('/p', 'r').
	Columns     []Column
	Indexes     []Index
	Projections []Projection
	Checks      []Check

	OrderBy        []string // Raw key expressions, top-level comma split.
	PartitionBy    string
	PrimaryKey     []string
	PrimaryKeyRaw  string
	SampleBy       string
	TTL            string
	Settings       []Setting
	Comment        string
	HasComment     bool
	HasOrderBy     bool
	HasPrimaryKey  bool
	HasPartitionBy bool
	HasSampleBy    bool
	HasTTL         bool
	AsSelect       string
	Rest           string // Unrecognized trailing clause, if any.
}

// Column is a parsed column definition inside CREATE TABLE.
type Column struct {
	Name        string
	Type        string
	DefaultKind string // DEFAULT, MATERIALIZED, ALIAS or EPHEMERAL.
	DefaultExpr string
	Comment     string
	Codec       string
	TTL         string
	PrimaryKey  bool
	Statistics  string
}

// Index is a parsed data skipping index definition.
type Index struct {
	Name        string
	Expr        string
	Type        string
	Granularity int
	Comment     string
}

// Projection is a parsed projection definition.
type Projection struct {
	Name     string
	Query    string
	Settings []Setting
}

// Check is a parsed CHECK constraint definition.
type Check struct {
	Name string
	Expr string
}

// Setting is a key=value table setting.
type Setting struct {
	Key   string
	Value string
}

// ParseCreateTable parses a ClickHouse CREATE TABLE ... statement.
func ParseCreateTable(query string) (*Table, error) {
	s := strings.TrimSpace(query)
	if s == "" {
		return nil, fmt.Errorf("chparse: empty CREATE TABLE statement")
	}
	// Strip trailing semicolon if present.
	s = strings.TrimSpace(strings.TrimSuffix(s, ";"))
	lower := strings.ToLower(s)
	if !strings.HasPrefix(lower, "create ") {
		return nil, fmt.Errorf("chparse: expected CREATE TABLE statement")
	}
	i := len("create ")
	i = skipSpaces(s, i)
	// Optional OR REPLACE / TEMPORARY / TABLE keyword.
	for {
		kw, next := peekWord(s, i)
		switch strings.ToUpper(kw) {
		case "OR":
			i = skipSpaces(s, next)
			w, n := peekWord(s, i)
			if strings.ToUpper(w) != "REPLACE" {
				return nil, fmt.Errorf("chparse: unexpected token %q in CREATE statement", w)
			}
			i = skipSpaces(s, n)
		case "TEMPORARY":
			i = skipSpaces(s, next)
		case "TABLE":
			i = skipSpaces(s, next)
			goto tableName
		default:
			return nil, fmt.Errorf("chparse: unsupported CREATE statement (expected TABLE, got %q)", kw)
		}
	}

tableName:
	// Read [IF NOT EXISTS] [db.]name
	if kw, next := peekWord(s, i); strings.EqualFold(kw, "IF") {
		i = skipSpaces(s, next)
		if kw, next := peekWord(s, i); strings.EqualFold(kw, "NOT") {
			i = skipSpaces(s, next)
			if kw, next := peekWord(s, i); strings.EqualFold(kw, "EXISTS") {
				i = skipSpaces(s, next)
			}
		}
	}
	name, next, err := readQualifiedName(s, i)
	if err != nil {
		return nil, err
	}
	i = skipSpaces(s, next)
	t := &Table{Name: name}
	if i < len(s) && s[i] == '(' {
		end, err := matchingParen(s, i)
		if err != nil {
			return nil, err
		}
		inside := s[i+1 : end]
		if err := parseDefinitions(t, inside); err != nil {
			return nil, err
		}
		i = skipSpaces(s, end+1)
	}
	// Remaining engine/AS clauses.
	rest := strings.TrimSpace(s[i:])
	if err := parseClauses(t, rest); err != nil {
		return nil, err
	}
	return t, nil
}

// ParseEngineFull parses the contents of system.tables.engine_full.
func ParseEngineFull(engineFull string) (*Table, error) {
	t := &Table{}
	if err := parseClauses(t, strings.TrimSpace(engineFull)); err != nil {
		return nil, err
	}
	if t.Engine == "" {
		return nil, fmt.Errorf("chparse: missing engine in %q", engineFull)
	}
	return t, nil
}

func parseClauses(t *Table, rest string) error {
	s := strings.TrimSpace(rest)
	if s == "" {
		return nil
	}
	// Remove a leading ENGINE keyword.
	if kw, next := peekWord(s, 0); strings.EqualFold(kw, "ENGINE") {
		s = strings.TrimSpace(s[next:])
		if strings.HasPrefix(s, "=") {
			s = strings.TrimSpace(s[1:])
		}
	}
	if s == "" {
		return nil
	}
	// Parse engine name and optional parameter list.
	engName, next, err := readIdent(s, 0)
	if err != nil {
		// Maybe a clause such as AS SELECT without engine (e.g. materialized view).
		return parseAfterEngine(t, s)
	}
	eng := engName
	j := skipSpaces(s, next)
	if j < len(s) && s[j] == '(' {
		end, err := matchingParen(s, j)
		if err != nil {
			return err
		}
		eng = s[:next] + s[j:end+1]
		j = skipSpaces(s, end+1)
	}
	t.Engine = engName
	t.EngineExpr = eng
	return parseAfterEngine(t, s[j:])
}

func parseAfterEngine(t *Table, rest string) error {
	s := strings.TrimSpace(rest)
	for s != "" {
		kw, kwLen := peekClauseKeyword(s)
		if kw == "" {
			t.Rest = strings.TrimSpace(s)
			return nil
		}
		after := s[kwLen:]
		switch kw {
		case "ORDER BY":
			t.HasOrderBy = true
			expr, rem := takeClauseExpr(after)
			t.OrderBy = parseKeyParts(expr)
			s = strings.TrimSpace(rem)
		case "PRIMARY KEY":
			t.HasPrimaryKey = true
			expr, rem := takeClauseExpr(after)
			t.PrimaryKeyRaw = strings.TrimSpace(expr)
			t.PrimaryKey = parseKeyParts(expr)
			s = strings.TrimSpace(rem)
		case "PARTITION BY":
			t.HasPartitionBy = true
			expr, rem := takeClauseExpr(after)
			t.PartitionBy = strings.TrimSpace(expr)
			s = strings.TrimSpace(rem)
		case "SAMPLE BY":
			t.HasSampleBy = true
			expr, rem := takeClauseExpr(after)
			t.SampleBy = strings.TrimSpace(expr)
			s = strings.TrimSpace(rem)
		case "TTL":
			t.HasTTL = true
			expr, rem := takeClauseExpr(after)
			t.TTL = strings.TrimSpace(expr)
			s = strings.TrimSpace(rem)
		case "SETTINGS":
			expr, rem := takeSettingsExpr(after)
			var err error
			t.Settings, err = ParseSettings(expr)
			if err != nil {
				return err
			}
			s = strings.TrimSpace(rem)
		case "COMMENT":
			after = strings.TrimSpace(after)
			c, rem, err := readStringLiteral(after)
			if err != nil {
				return err
			}
			t.Comment = c
			t.HasComment = true
			s = strings.TrimSpace(rem)
		case "AS":
			t.AsSelect = strings.TrimSpace(after)
			return nil
		case "POPULATE", "EMPTY":
			// Flags handled by the caller if needed; keep in Rest for views.
			t.Rest = strings.TrimSpace(s)
			return nil
		default:
			t.Rest = strings.TrimSpace(s)
			return nil
		}
	}
	return nil
}

// FindTopLevelKeyword returns the index of the first occurrence of kw at
// parenthesis depth 0 outside quoted strings, or -1.
func FindTopLevelKeyword(s, kw string) int {
	return findClauseStart(s, 0, []string{kw})
}

// ParseKeyParts splits a ClickHouse key expression (ORDER BY / PRIMARY KEY)
// into its top-level parts, stripping an enclosing parenthesis pair.
func ParseKeyParts(expr string) []string { return parseKeyParts(expr) }

func parseKeyParts(expr string) []string {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return nil
	}
	// Strip an enclosing pair of parentheses that wraps the whole key list.
	if strings.HasPrefix(expr, "(") {
		if end, err := matchingParen(expr, 0); err == nil && end == len(expr)-1 {
			expr = strings.TrimSpace(expr[1:end])
		}
	}
	parts := SplitTopLevel(expr, ',')
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func takeSettingsExpr(s string) (string, string) {
	s = strings.TrimSpace(s)
	end := findClauseStart(s, 0, clauseKeywordsWithout("SETTINGS"))
	if end < 0 {
		return s, ""
	}
	return strings.TrimSpace(s[:end]), s[end:]
}

func takeClauseExpr(s string) (string, string) {
	s = strings.TrimSpace(s)
	end := findClauseStart(s, 0, clauseKeywordsWithout(""))
	if end < 0 {
		return s, ""
	}
	return strings.TrimSpace(s[:end]), s[end:]
}

// clauseKeywords lists clause openers after the engine expression.
var clauseKeywords = []string{
	"ORDER BY",
	"PRIMARY KEY",
	"PARTITION BY",
	"SAMPLE BY",
	"TTL",
	"SETTINGS",
	"COMMENT",
	"AS",
}

func clauseKeywordsWithout(drop string) []string {
	out := make([]string, 0, len(clauseKeywords))
	for _, k := range clauseKeywords {
		if k != drop {
			out = append(out, k)
		}
	}
	return out
}

// peekClauseKeyword returns the clause keyword at the start of s (case-insensitive).
func peekClauseKeyword(s string) (string, int) {
	s = strings.TrimLeftFunc(s, unicode.IsSpace)
	trimmed := len(s)
	_ = trimmed
	for _, k := range clauseKeywords {
		if len(s) >= len(k) && strings.EqualFold(s[:len(k)], k) {
			// Require a word boundary after the keyword.
			if len(s) == len(k) || !isIdentChar(rune(s[len(k)])) {
				return k, len(k)
			}
		}
	}
	return "", 0
}

// findClauseStart returns the index of the first top-level clause keyword in s.
func findClauseStart(s string, from int, keywords []string) int {
	depth := 0
	for i := from; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\'' || c == '"' || c == '`':
			n := skipQuoted(s, i)
			if n < 0 {
				return -1
			}
			i = n
		case c == '$':
			if n := skipHeredoc(s, i); n > 0 {
				i = n
				continue
			}
		case c == '(':
			depth++
		case c == ')':
			if depth > 0 {
				depth--
			}
		case depth == 0 && (i == 0 || unicode.IsSpace(rune(s[i-1]))):
			for _, k := range keywords {
				if i+len(k) <= len(s) && strings.EqualFold(s[i:i+len(k)], k) {
					if i+len(k) == len(s) || !isIdentChar(rune(s[i+len(k)])) {
						return i
					}
				}
			}
		}
	}
	return -1
}

func parseDefinitions(t *Table, inside string) error {
	for _, def := range SplitTopLevel(inside, ',') {
		def = strings.TrimSpace(def)
		if def == "" {
			continue
		}
		switch {
		case hasLeadingWord(def, "INDEX"):
			idx, err := parseIndex(def[len("INDEX"):])
			if err != nil {
				return err
			}
			t.Indexes = append(t.Indexes, idx)
		case hasLeadingWord(def, "PROJECTION"):
			p, err := parseProjection(def[len("PROJECTION"):])
			if err != nil {
				return err
			}
			t.Projections = append(t.Projections, p)
		case hasLeadingWord(def, "CONSTRAINT"):
			c, err := parseConstraint(def[len("CONSTRAINT"):])
			if err != nil {
				return err
			}
			t.Checks = append(t.Checks, c)
		default:
			c, err := parseColumn(def)
			if err != nil {
				return err
			}
			t.Columns = append(t.Columns, c)
		}
	}
	return nil
}

func parseColumn(def string) (Column, error) {
	var c Column
	name, next, err := readIdent(def, 0)
	if err != nil {
		return c, fmt.Errorf("chparse: parsing column %q: %w", def, err)
	}
	c.Name = name
	i := skipSpaces(def, next)
	typ, next := readType(def, i)
	if typ == "" {
		return c, fmt.Errorf("chparse: missing type for column %q", c.Name)
	}
	c.Type = typ
	rem := strings.TrimSpace(def[next:])
	// Parse modifiers in order. Look for top-level modifier keywords.
	for rem != "" {
		kw, n := peekModifier(rem)
		if kw == "" {
			// Unknown trailing modifier; keep as statistics/raw? Return error to avoid silent drops.
			return c, fmt.Errorf("chparse: unexpected modifier %q for column %q", rem, c.Name)
		}
		rest := strings.TrimLeftFunc(rem[n:], unicode.IsSpace)
		switch kw {
		case "DEFAULT", "MATERIALIZED", "ALIAS":
			c.DefaultKind = kw
			expr, nextRem := takeModifierExpr(rest)
			c.DefaultExpr = strings.TrimSpace(expr)
			rem = strings.TrimSpace(nextRem)
		case "EPHEMERAL":
			c.DefaultKind = kw
			expr, nextRem := takeModifierExpr(rest)
			c.DefaultExpr = strings.TrimSpace(expr)
			rem = strings.TrimSpace(nextRem)
		case "COMMENT":
			val, nextRem, err := readStringLiteral(rest)
			if err != nil {
				return c, fmt.Errorf("chparse: column %q comment: %w", c.Name, err)
			}
			c.Comment = val
			rem = strings.TrimSpace(nextRem)
		case "CODEC":
			if !strings.HasPrefix(rest, "(") {
				return c, fmt.Errorf("chparse: column %q CODEC missing '('", c.Name)
			}
			end, err := matchingParen(rest, 0)
			if err != nil {
				return c, err
			}
			c.Codec = strings.TrimSpace(rest[1:end])
			rem = strings.TrimSpace(rest[end+1:])
		case "TTL":
			expr, nextRem := takeModifierExpr(rest)
			c.TTL = strings.TrimSpace(expr)
			rem = strings.TrimSpace(nextRem)
		case "PRIMARY KEY":
			c.PrimaryKey = true
			rem = rest
		case "STATISTICS":
			if strings.HasPrefix(rest, "(") {
				end, err := matchingParen(rest, 0)
				if err != nil {
					return c, err
				}
				c.Statistics = strings.TrimSpace(rest[:end+1])
				rem = strings.TrimSpace(rest[end+1:])
			} else {
				c.Statistics = strings.TrimSpace(rest)
				rem = ""
			}
		}
	}
	return c, nil
}

func readType(s string, i int) (string, int) {
	i = skipSpaces(s, i)
	start := i
	depth := 0
	for i < len(s) {
		c := s[i]
		switch {
		case c == '\'' || c == '"' || c == '`':
			n := skipQuoted(s, i)
			if n < 0 {
				return "", len(s)
			}
			i = n + 1
			continue
		case c == '(':
			depth++
		case c == ')':
			if depth == 0 {
				return strings.TrimSpace(s[start:i]), i
			}
			depth--
		case unicode.IsSpace(rune(c)) && depth == 0:
			return strings.TrimSpace(s[start:i]), i
		}
		i++
	}
	return strings.TrimSpace(s[start:i]), i
}

func peekModifier(s string) (string, int) {
	s = strings.TrimLeftFunc(s, unicode.IsSpace)
	for _, k := range []string{"DEFAULT", "MATERIALIZED", "ALIAS", "EPHEMERAL", "COMMENT", "CODEC", "TTL", "PRIMARY KEY", "STATISTICS"} {
		if len(s) >= len(k) && strings.EqualFold(s[:len(k)], k) {
			if len(s) == len(k) || !isIdentChar(rune(s[len(k)])) {
				return k, len(k)
			}
		}
	}
	return "", 0
}

func takeModifierExpr(s string) (string, string) {
	s = strings.TrimLeftFunc(s, unicode.IsSpace)
	end := findClauseStart(s, 0, []string{"DEFAULT", "MATERIALIZED", "ALIAS", "EPHEMERAL", "COMMENT", "CODEC", "TTL", "PRIMARY KEY", "STATISTICS"})
	if end < 0 {
		return s, ""
	}
	return strings.TrimSpace(s[:end]), s[end:]
}

func parseIndex(s string) (Index, error) {
	var idx Index
	name, next, err := readIdent(s, 0)
	if err != nil {
		return idx, fmt.Errorf("chparse: parsing index: %w", err)
	}
	idx.Name = name
	rest := s[next:]
	// Find top-level TYPE keyword.
	ti := findClauseStart(rest, 0, []string{"TYPE"})
	if ti < 0 {
		return idx, fmt.Errorf("chparse: index %q missing TYPE", idx.Name)
	}
	idx.Expr = strings.TrimSpace(rest[:ti])
	after := strings.TrimSpace(rest[ti+len("TYPE"):])
	// Type expression ends at top-level GRANULARITY or COMMENT.
	gi := findClauseStart(after, 0, []string{"GRANULARITY", "COMMENT"})
	if gi >= 0 {
		idx.Type = strings.TrimSpace(after[:gi])
		tail := strings.TrimSpace(after[gi:])
		for tail != "" {
			kw, n := peekWord(tail, 0)
			rest := strings.TrimSpace(tail[n:])
			switch strings.ToUpper(kw) {
			case "GRANULARITY":
				g, next, err := readIdent(rest, 0)
				if err != nil {
					return idx, err
				}
				idx.Granularity, err = strconv.Atoi(g)
				if err != nil {
					return idx, fmt.Errorf("chparse: invalid GRANULARITY %q", g)
				}
				tail = strings.TrimSpace(rest[next:])
			case "COMMENT":
				c, next, err := readStringLiteral(rest)
				if err != nil {
					return idx, err
				}
				idx.Comment = c
				tail = strings.TrimSpace(next)
			default:
				return idx, fmt.Errorf("chparse: unexpected index clause %q", tail)
			}
		}
	} else {
		idx.Type = strings.TrimSpace(after)
	}
	return idx, nil
}

func parseProjection(s string) (Projection, error) {
	var p Projection
	name, next, err := readIdent(s, 0)
	if err != nil {
		return p, fmt.Errorf("chparse: parsing projection: %w", err)
	}
	p.Name = name
	rest := strings.TrimSpace(s[next:])
	if !strings.HasPrefix(rest, "(") {
		p.Query = rest
		return p, nil
	}
	end, err := matchingParen(rest, 0)
	if err != nil {
		return p, err
	}
	p.Query = strings.TrimSpace(rest[1:end])
	rem := strings.TrimSpace(rest[end+1:])
	if kw, n := peekClauseKeyword(rem); kw == "SETTINGS" {
		expr, _ := takeSettingsExpr(rem[n:])
		p.Settings, err = ParseSettings(expr)
		if err != nil {
			return p, err
		}
	}
	return p, nil
}

func parseConstraint(s string) (Check, error) {
	var c Check
	name, next, err := readIdent(s, 0)
	if err != nil {
		return c, fmt.Errorf("chparse: parsing constraint: %w", err)
	}
	c.Name = name
	rest := strings.TrimSpace(s[next:])
	kw, n := peekWord(rest, 0)
	if !strings.EqualFold(kw, "CHECK") {
		return c, fmt.Errorf("chparse: constraint %q missing CHECK", name)
	}
	c.Expr = strings.TrimSpace(rest[n:])
	return c, nil
}

// ParseSettings parses a ClickHouse SETTINGS list.
func ParseSettings(s string) ([]Setting, error) {
	var out []Setting
	for _, p := range SplitTopLevel(strings.TrimSpace(s), ',') {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		eq := indexTopLevel(p, '=')
		if eq < 0 {
			return nil, fmt.Errorf("chparse: invalid setting %q", p)
		}
		out = append(out, Setting{
			Key:   unquoteIdent(strings.TrimSpace(p[:eq])),
			Value: strings.TrimSpace(p[eq+1:]),
		})
	}
	return out, nil
}

// SplitTopLevel splits s on sep at parenthesis depth 0, outside quoted strings.
func SplitTopLevel(s string, sep byte) []string {
	var (
		out   []string
		start int
		depth int
	)
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\'' || c == '"' || c == '`':
			n := skipQuoted(s, i)
			if n < 0 {
				i = len(s)
				continue
			}
			i = n
		case c == '$':
			if n := skipHeredoc(s, i); n > 0 {
				i = n
			}
		case c == '(':
			depth++
		case c == ')':
			if depth > 0 {
				depth--
			}
		case c == sep && depth == 0:
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	out = append(out, s[start:])
	return out
}

func indexTopLevel(s string, sep byte) int {
	parts := SplitTopLevel(s, sep)
	if len(parts) < 2 {
		return -1
	}
	return len(parts[0])
}

func skipSpaces(s string, i int) int {
	for i < len(s) && unicode.IsSpace(rune(s[i])) {
		i++
	}
	return i
}

func isIdentChar(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '$'
}

func hasLeadingWord(s, word string) bool {
	if len(s) < len(word) || !strings.EqualFold(s[:len(word)], word) {
		return false
	}
	return len(s) == len(word) || unicode.IsSpace(rune(s[len(word)]))
}

func peekWord(s string, i int) (string, int) {
	i = skipSpaces(s, i)
	start := i
	for i < len(s) && isIdentChar(rune(s[i])) {
		i++
	}
	return s[start:i], i
}

func readIdent(s string, i int) (string, int, error) {
	i = skipSpaces(s, i)
	if i >= len(s) {
		return "", i, fmt.Errorf("chparse: unexpected end of input")
	}
	if s[i] == '`' || s[i] == '"' {
		n := skipQuoted(s, i)
		if n < 0 {
			return "", i, fmt.Errorf("chparse: unterminated quoted identifier")
		}
		return unquoteIdent(s[i : n+1]), n + 1, nil
	}
	start := i
	for i < len(s) && isIdentChar(rune(s[i])) {
		i++
	}
	if i == start {
		return "", i, fmt.Errorf("chparse: expected identifier at %q", s[i:])
	}
	return s[start:i], i, nil
}

func readQualifiedName(s string, i int) (string, int, error) {
	first, next, err := readIdent(s, i)
	if err != nil {
		return "", i, err
	}
	name := first
	j := skipSpaces(s, next)
	if j < len(s) && s[j] == '.' {
		second, end, err := readIdent(s, j+1)
		if err != nil {
			return "", j, err
		}
		name += "." + second
		next = end
	}
	return name, next, nil
}

func matchingParen(s string, open int) (int, error) {
	if open >= len(s) || s[open] != '(' {
		return -1, fmt.Errorf("chparse: expected '('")
	}
	depth := 0
	for i := open; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\'' || c == '"' || c == '`':
			n := skipQuoted(s, i)
			if n < 0 {
				return -1, fmt.Errorf("chparse: unterminated quote")
			}
			i = n
		case c == '$':
			if n := skipHeredoc(s, i); n > 0 {
				i = n
			}
		case c == '(':
			depth++
		case c == ')':
			depth--
			if depth == 0 {
				return i, nil
			}
		}
	}
	return -1, fmt.Errorf("chparse: unbalanced parentheses")
}

// skipQuoted returns the index of the closing quote, or -1.
func skipQuoted(s string, i int) int {
	q := s[i]
	for j := i + 1; j < len(s); j++ {
		switch s[j] {
		case '\\':
			if q != '`' {
				j++
				continue
			}
		case q:
			if j+1 < len(s) && s[j+1] == q {
				j++
				continue
			}
			return j
		}
	}
	return -1
}

func skipHeredoc(s string, i int) int {
	if i >= len(s) || s[i] != '$' {
		return -1
	}
	// $tag$ ... $tag$; tag is word characters.
	j := i + 1
	for j < len(s) && (isIdentChar(rune(s[j])) && s[j] != '$') {
		j++
	}
	if j >= len(s) || s[j] != '$' {
		return -1
	}
	tag := s[i : j+1]
	end := strings.Index(s[j+1:], tag)
	if end < 0 {
		return -1
	}
	return j + 1 + end + len(tag) - 1
}

func readStringLiteral(s string) (string, string, error) {
	s = strings.TrimLeftFunc(s, unicode.IsSpace)
	if s == "" || s[0] != '\'' {
		return "", s, fmt.Errorf("chparse: expected string literal")
	}
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			if i+1 < len(s) {
				i++
				switch s[i] {
				case 'n':
					b.WriteByte('\n')
				case 't':
					b.WriteByte('\t')
				case 'r':
					b.WriteByte('\r')
				case '0':
					b.WriteByte(0)
				default:
					b.WriteByte(s[i])
				}
				continue
			}
			b.WriteByte('\\')
		case '\'':
			if i+1 < len(s) && s[i+1] == '\'' {
				b.WriteByte('\'')
				i++
				continue
			}
			return b.String(), s[i+1:], nil
		default:
			b.WriteByte(s[i])
		}
	}
	return "", s, fmt.Errorf("chparse: unterminated string literal")
}

// UnquoteIdent removes backtick/double quote quoting and unescapes doubled quotes.
func UnquoteIdent(s string) string { return unquoteIdent(strings.TrimSpace(s)) }

func unquoteIdent(s string) string {
	if len(s) >= 2 && ((s[0] == '`' && s[len(s)-1] == '`') || (s[0] == '"' && s[len(s)-1] == '"')) {
		q := s[0]
		inner := s[1 : len(s)-1]
		inner = strings.ReplaceAll(inner, string([]byte{q, q}), string(q))
		// ClickHouse allows backslash escaping in quoted identifiers as well.
		inner = strings.ReplaceAll(inner, `\`+string(q), string(q))
		return inner
	}
	return s
}

// QuoteIdent quotes an identifier with backticks, escaping embedded backticks.
func QuoteIdent(s string) string {
	return "`" + strings.ReplaceAll(s, "`", "``") + "`"
}

// IsSimpleIdent reports if s is an unquoted simple identifier.
func IsSimpleIdent(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		if i == 0 && !(unicode.IsLetter(r) || r == '_') {
			return false
		}
		if !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_') {
			return false
		}
	}
	return true
}

// Dictionary holds the parsed parts of a ClickHouse CREATE DICTIONARY statement.
type Dictionary struct {
	Name        string
	Columns     []Column
	PrimaryKey  []string
	Source      string
	Layout      string
	HasLifetime bool
	LifetimeMin int
	LifetimeMax int
	SetMin      bool
	SetMax      bool
	Settings    []Setting
	Comment     string
	HasComment  bool
}

// ParseCreateDictionary parses a ClickHouse CREATE DICTIONARY statement.
func ParseCreateDictionary(query string) (*Dictionary, error) {
	s := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(query), ";"))
	if s == "" {
		return nil, fmt.Errorf("chparse: empty CREATE DICTIONARY statement")
	}
	// CREATE DICTIONARY [IF NOT EXISTS] [db.]name (...)
	words := []string{"CREATE", "DICTIONARY"}
	i := 0
	for _, w := range words {
		kw, next := peekWord(s, i)
		if !strings.EqualFold(kw, w) {
			return nil, fmt.Errorf("chparse: expected %s in CREATE DICTIONARY", w)
		}
		i = skipSpaces(s, next)
	}
	if kw, next := peekWord(s, i); strings.EqualFold(kw, "IF") {
		i = skipSpaces(s, next)
		kw, next = peekWord(s, i)
		if strings.EqualFold(kw, "NOT") {
			i = skipSpaces(s, next)
			kw, next = peekWord(s, i)
		}
		if strings.EqualFold(kw, "EXISTS") {
			i = skipSpaces(s, next)
		}
	}
	name, next, err := readQualifiedName(s, i)
	if err != nil {
		return nil, err
	}
	d := &Dictionary{Name: name}
	i = skipSpaces(s, next)
	if i < len(s) && s[i] == '(' {
		end, err := matchingParen(s, i)
		if err != nil {
			return nil, err
		}
		for _, def := range SplitTopLevel(s[i+1:end], ',') {
			def = strings.TrimSpace(def)
			if def == "" {
				continue
			}
			c, err := parseColumn(def)
			if err != nil {
				return nil, err
			}
			d.Columns = append(d.Columns, c)
		}
		i = skipSpaces(s, end+1)
	}
	rest := strings.TrimSpace(s[i:])
	for rest != "" {
		kw, n := peekDictKeyword(rest)
		if kw == "" {
			return nil, fmt.Errorf("chparse: unexpected dictionary clause %q", rest)
		}
		after := strings.TrimSpace(rest[n:])
		switch kw {
		case "PRIMARY KEY":
			expr, next := takeDictClause(after)
			d.PrimaryKey = parseKeyParts(expr)
			rest = strings.TrimSpace(next)
		case "SOURCE", "LAYOUT":
			inner, next, err := takeParenClause(after)
			if err != nil {
				return nil, fmt.Errorf("chparse: dictionary %s: %w", kw, err)
			}
			if kw == "SOURCE" {
				d.Source = inner
			} else {
				d.Layout = inner
			}
			rest = strings.TrimSpace(next)
		case "LIFETIME":
			inner, next, err := takeParenClause(after)
			if err != nil {
				return nil, fmt.Errorf("chparse: dictionary LIFETIME: %w", err)
			}
			d.HasLifetime = true
			parseLifetime(inner, d)
			rest = strings.TrimSpace(next)
		case "SETTINGS":
			inner := after
			next := ""
			if strings.HasPrefix(strings.TrimSpace(after), "(") {
				var err error
				inner, next, err = takeParenClause(after)
				if err != nil {
					return nil, fmt.Errorf("chparse: dictionary SETTINGS: %w", err)
				}
			} else {
				expr, nr := takeSettingsExpr(after)
				inner, next = expr, nr
			}
			d.Settings, err = ParseSettings(inner)
			if err != nil {
				return nil, err
			}
			rest = strings.TrimSpace(next)
		case "COMMENT":
			c, next, err := readStringLiteral(after)
			if err != nil {
				return nil, err
			}
			d.Comment = c
			d.HasComment = true
			rest = strings.TrimSpace(next)
		case "RANGE":
			_, next, err := takeParenClause(after)
			if err != nil {
				return nil, err
			}
			rest = strings.TrimSpace(next)
		}
	}
	return d, nil
}

var dictClauseKeywords = []string{"PRIMARY KEY", "SOURCE", "LAYOUT", "LIFETIME", "SETTINGS", "COMMENT", "RANGE"}

func peekDictKeyword(s string) (string, int) {
	s = strings.TrimLeftFunc(s, unicode.IsSpace)
	for _, k := range dictClauseKeywords {
		if len(s) >= len(k) && strings.EqualFold(s[:len(k)], k) {
			if len(s) == len(k) || !isIdentChar(rune(s[len(k)])) {
				return k, len(k)
			}
		}
	}
	return "", 0
}

func takeDictClause(s string) (string, string) {
	s = strings.TrimLeftFunc(s, unicode.IsSpace)
	end := findClauseStart(s, 0, dictClauseKeywords)
	if end < 0 {
		return s, ""
	}
	return strings.TrimSpace(s[:end]), s[end:]
}

func takeParenClause(s string) (string, string, error) {
	s = strings.TrimLeftFunc(s, unicode.IsSpace)
	if !strings.HasPrefix(s, "(") {
		return "", s, fmt.Errorf("expected '('")
	}
	end, err := matchingParen(s, 0)
	if err != nil {
		return "", s, err
	}
	return strings.TrimSpace(s[1:end]), s[end+1:], nil
}

func parseLifetime(inner string, d *Dictionary) {
	inner = strings.TrimSpace(inner)
	fields := strings.Fields(inner)
	// Scalar lifetime LIFETIME(n) is equivalent to MIN 0 MAX n, and
	// ClickHouse formats it in that expanded form.
	if len(fields) == 1 {
		if n, err := strconv.Atoi(fields[0]); err == nil {
			d.LifetimeMin = 0
			d.LifetimeMax = n
			d.SetMin = true
			d.SetMax = true
		}
		return
	}
	// MIN x MAX y
	for i := 0; i < len(fields); i++ {
		switch strings.ToUpper(fields[i]) {
		case "MIN":
			if i+1 < len(fields) {
				if n, err := strconv.Atoi(fields[i+1]); err == nil {
					d.LifetimeMin = n
					d.SetMin = true
					i++
				}
			}
		case "MAX":
			if i+1 < len(fields) {
				if n, err := strconv.Atoi(fields[i+1]); err == nil {
					d.LifetimeMax = n
					d.SetMax = true
					i++
				}
			}
		default:
			if n, err := strconv.Atoi(fields[i]); err == nil {
				d.LifetimeMin = 0
				d.LifetimeMax = n
				d.SetMin = true
				d.SetMax = true
			}
		}
	}
}
