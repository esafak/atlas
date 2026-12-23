// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package cmdapi

import (
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

type testTxSupport bool

func (t testTxSupport) SupportsTx() bool { return bool(t) }

func TestEffectiveTxMode(t *testing.T) {
	newCmd := func() *cobra.Command {
		cmd := &cobra.Command{Use: "test"}
		cmd.Flags().String(flagTxMode, txModeFile, "")
		return cmd
	}
	// Default flag value is file; transactionless drivers resolve to none.
	require.Equal(t, txModeNone, effectiveTxMode(newCmd(), testTxSupport(false), txModeFile))
	// Transaction-capable drivers keep file.
	require.Equal(t, txModeFile, effectiveTxMode(newCmd(), testTxSupport(true), txModeFile))
	// Explicitly setting --tx-mode file is preserved (and will then error in applyChanges).
	cmd := newCmd()
	require.NoError(t, cmd.Flags().Set(flagTxMode, txModeFile))
	require.Equal(t, txModeFile, effectiveTxMode(cmd, testTxSupport(false), txModeFile))
	// Explicit none is preserved.
	require.Equal(t, txModeNone, effectiveTxMode(newCmd(), testTxSupport(true), txModeNone))
}
