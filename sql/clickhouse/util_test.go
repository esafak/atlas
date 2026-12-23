// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package clickhouse

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStripSchemaQualifier(t *testing.T) {
	for _, tt := range []struct {
		in, schema, want string
	}{
		{"SELECT id FROM demo.users", "demo", "SELECT id FROM users"},
		{"SELECT id FROM `demo`.`users` JOIN demo.orders ON 1", "demo", "SELECT id FROM `users` JOIN orders ON 1"},
		{"SELECT 'demo.users' FROM other.users", "demo", "SELECT 'demo.users' FROM other.users"},
		{"SELECT id FROM x.demo.users", "demo", "SELECT id FROM x.demo.users"},
		{"SELECT id FROM CASE WHEN 1 THEN demo.users END", "demo", "SELECT id FROM CASE WHEN 1 THEN users END"},
		{"SELECT $tag$demo.users$tag$ FROM demo.users", "demo", "SELECT $tag$demo.users$tag$ FROM users"},
	} {
		require.Equal(t, tt.want, stripSchemaQualifier(tt.in, tt.schema))
	}
}
