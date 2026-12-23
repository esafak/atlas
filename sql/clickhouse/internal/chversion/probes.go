// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package chversion

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
)

// Querier is the subset of schema.ExecQuerier used by runtime probes.
type Querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// Prober checks runtime availability of server features. It is created per
// connection and caches results keyed by effective version, probe kind and name.
type Prober struct {
	q     Querier
	v     V
	mu    sync.Mutex
	cache map[string]bool
}

// NewProber returns a new Prober bound to the given querier and effective version.
func NewProber(q Querier, v V) *Prober {
	return &Prober{q: q, v: v, cache: make(map[string]bool)}
}

type probeKind string

const (
	probeSetting  probeKind = "setting"
	probeFunction probeKind = "function"
	probeEngine   probeKind = "engine"
	probeDataType probeKind = "type"
)

var probeQueries = map[probeKind]string{
	probeSetting:  "SELECT count() FROM system.settings WHERE name = ?",
	probeFunction: "SELECT count() FROM system.functions WHERE name = ?",
	probeEngine:   "SELECT count() FROM system.table_engines WHERE name = ?",
	probeDataType: "SELECT count() FROM system.data_type_families WHERE name = ?",
}

// HasSetting reports if the named server/session setting is known to the server.
func (p *Prober) HasSetting(ctx context.Context, name string) (bool, error) {
	return p.has(ctx, probeSetting, name)
}

// HasFunction reports if the named function is known to the server.
func (p *Prober) HasFunction(ctx context.Context, name string) (bool, error) {
	return p.has(ctx, probeFunction, name)
}

// HasTableEngine reports if the named table engine is known to the server.
func (p *Prober) HasTableEngine(ctx context.Context, name string) (bool, error) {
	return p.has(ctx, probeEngine, name)
}

// HasDataType reports if the named data type is known to the server.
func (p *Prober) HasDataType(ctx context.Context, name string) (bool, error) {
	return p.has(ctx, probeDataType, name)
}

// Has reports whether the named object of the given kind exists on the server.
func (p *Prober) Has(ctx context.Context, kind, name string) (bool, error) {
	return p.has(ctx, probeKind(kind), name)
}

func (p *Prober) has(ctx context.Context, kind probeKind, name string) (bool, error) {
	query, ok := probeQueries[kind]
	if !ok {
		return false, fmt.Errorf("chversion: unknown probe kind %q", kind)
	}
	key := string(p.v) + "\x00" + string(kind) + "\x00" + name
	p.mu.Lock()
	if v, ok := p.cache[key]; ok {
		p.mu.Unlock()
		return v, nil
	}
	p.mu.Unlock()
	rows, err := p.q.QueryContext(ctx, query, name)
	if err != nil {
		return false, fmt.Errorf("chversion: probing %s %q: %w", kind, name, err)
	}
	defer rows.Close()
	var count uint64
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return false, fmt.Errorf("chversion: probing %s %q: %w", kind, name, err)
		}
		return false, fmt.Errorf("chversion: probing %s %q: no rows returned", kind, name)
	}
	if err := rows.Scan(&count); err != nil {
		return false, fmt.Errorf("chversion: probing %s %q: %w", kind, name, err)
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("chversion: probing %s %q: %w", kind, name, err)
	}
	found := count > 0
	p.mu.Lock()
	p.cache[key] = found
	p.mu.Unlock()
	return found, nil
}
