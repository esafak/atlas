// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

// Package chversion provides version parsing, comparison and capability
// reporting for ClickHouse servers.
package chversion

import (
	"fmt"
	"strconv"
	"strings"
)

// V represents a ClickHouse version in its CalVer format: YY.M[.patch[.build]].
// The -stable/-lts suffix and an optional leading "v" are accepted while parsing
// and are not part of the normalized value.
type V string

// Supported version boundaries of the driver.
var (
	// MinSupported is the oldest ClickHouse version line supported by the driver.
	MinSupported = V("26.3")
	// LatestVerified is the latest ClickHouse version line verified by the driver.
	LatestVerified = V("26.12")
)

// Version is a parsed ClickHouse version. Only the first three components
// (YY, M, patch) take part in comparisons; build and release suffix are
// informational.
type Version struct {
	Major int // YY (last two digits of the year)
	Month int // M (1..12)
	Patch int
	Build int
	// Raw is the original version string without the optional "v" prefix and suffix.
	Raw string
}

// Parse parses a ClickHouse version string such as "26.8.73.10", "v26.8.2.7-lts"
// or "26.3". Two components are allowed (pinning to a release line).
func Parse(s string) (V, error) {
	p, err := parse(s)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d.%d", p.Major, p.Month)
	if p.Patch != 0 || len(strings.Split(p.Raw, ".")) > 2 {
		fmt.Fprintf(&b, ".%d", p.Patch)
	}
	if p.Build != 0 || len(strings.Split(p.Raw, ".")) > 3 {
		fmt.Fprintf(&b, ".%d", p.Build)
	}
	return V(b.String()), nil
}

// ParseVersion parses a ClickHouse version string and returns its components.
func ParseVersion(s string) (*Version, error) {
	return parse(s)
}

func parse(s string) (*Version, error) {
	raw := strings.TrimSpace(s)
	if raw == "" {
		return nil, fmt.Errorf("chversion: empty version")
	}
	// Strip optional "v" prefix.
	raw = strings.TrimPrefix(strings.TrimPrefix(raw, "v"), "V")
	// Strip optional release suffix (-stable, -lts, etc.).
	name := raw
	if i := strings.IndexByte(name, '-'); i > 0 {
		suffix := strings.ToLower(name[i+1:])
		switch {
		case strings.HasPrefix(suffix, "stable"), strings.HasPrefix(suffix, "lts"):
		default:
			return nil, fmt.Errorf("chversion: unexpected version suffix in %q", s)
		}
		name = name[:i]
	}
	parts := strings.Split(name, ".")
	if len(parts) < 2 || len(parts) > 4 {
		return nil, fmt.Errorf("chversion: malformed version %q", s)
	}
	nums := make([]int, len(parts))
	for i, part := range parts {
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			return nil, fmt.Errorf("chversion: malformed version %q", s)
		}
		nums[i] = n
	}
	if nums[1] < 1 || nums[1] > 12 {
		return nil, fmt.Errorf("chversion: malformed version %q: month out of range", s)
	}
	v := &Version{Major: nums[0], Month: nums[1], Raw: name}
	if len(nums) > 2 {
		v.Patch = nums[2]
	}
	if len(nums) > 3 {
		v.Build = nums[3]
	}
	return v, nil
}

// Compare returns -1, 0 or 1 comparing v to w. Only YY.M.patch are compared.
func (v V) Compare(w string) int {
	a, errA := parse(string(v))
	b, errB := parse(w)
	if errA != nil || errB != nil {
		return strings.Compare(string(v), w)
	}
	for _, p := range [][2]int{
		{a.Major, b.Major},
		{a.Month, b.Month},
		{a.Patch, b.Patch},
	} {
		switch {
		case p[0] < p[1]:
			return -1
		case p[0] > p[1]:
			return 1
		}
	}
	return 0
}

// GTE reports if the version is greater than or equal to w.
func (v V) GTE(w string) bool { return v.Compare(w) >= 0 }

// LT reports if the version is less than w.
func (v V) LT(w string) bool { return v.Compare(w) < 0 }

// CompareLine compares only the YY.M release line of v and w.
func (v V) CompareLine(w string) int {
	a, errA := parse(string(v))
	b, errB := parse(w)
	if errA != nil || errB != nil {
		return strings.Compare(string(v), w)
	}
	switch {
	case a.Major < b.Major:
		return -1
	case a.Major > b.Major:
		return 1
	case a.Month < b.Month:
		return -1
	case a.Month > b.Month:
		return 1
	default:
		return 0
	}
}

// LineGTE reports if v is on the same or a newer release line than w.
func (v V) LineGTE(w string) bool { return v.CompareLine(w) >= 0 }

// LineLT reports if v is on an older release line than w.
func (v V) LineLT(w string) bool { return v.CompareLine(w) < 0 }

// LineEQ reports if v and w are on the same release line.
func (v V) LineEQ(w string) bool { return v.CompareLine(w) == 0 }

// String implements fmt.Stringer.
func (v V) String() string { return string(v) }
