// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/FactomProject/factomd/common/interfaces"
	"github.com/FactomProject/factomd/common/primitives"
	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/internal/logging"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/keyvalue/memory"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// A receipt built for every leaf of trees of every size up to 40 proves it
// against the root Factom computes.
func TestFactomReceipt(t *testing.T) {
	for n := 1; n <= 40; n++ {
		var leaves []interfaces.IHash
		for i := 0; i < n; i++ {
			leaves = append(leaves, primitives.Sha([]byte{byte(n), byte(i)}))
		}
		root := primitives.ComputeMerkleRoot(leaves).Bytes()
		for i := range leaves {
			r := factomReceipt(leaves, i)
			require.True(t, bytes.Equal(root, r.Anchor), "n=%d i=%d: anchor", n, i)
			require.True(t, r.Validate(nil), "n=%d i=%d: validate", n, i)
		}
	}
}

// The first object file of the Factom dump, when this machine holds it:
// every factoid transaction is built, proven and written, reads back, and a
// tampered record fails the check.
func TestFactomTokensFromDump(t *testing.T) {
	const dump = "/mnt/secondary/fork-test/factom-objects/FactomObjects/objects-0.dat"
	if _, err := os.Stat(dump); err != nil {
		t.Skip("no Factom dump on this machine")
	}
	dir := t.TempDir()
	require.NoError(t, os.Symlink(dump, filepath.Join(dir, "objects-0.dat")))

	ft, err := BuildFactomTokens(dir)
	require.NoError(t, err)
	require.NotEmpty(t, ft.Transactions)
	require.Equal(t, 2000, ft.Coinbase)

	db := database.New(memory.New(nil), logging.Nop{})
	r, err := WriteFactomTokens(db, ft)
	require.NoError(t, err)
	require.Equal(t, len(ft.Transactions), r.Transactions)

	// Written twice is refused
	_, err = WriteFactomTokens(db, ft)
	require.Error(t, err)

	// Tampering is caught
	tx := ft.Transactions[len(ft.Transactions)-1].Copy()
	tx.Transaction[len(tx.Transaction)-1] ^= 1
	require.Error(t, protocol.VerifyFactomTokenTransaction(tx))
	tx = ft.Transactions[len(ft.Transactions)-1].Copy()
	tx.Inclusions[0].DirectoryBlockKeyMR[0] ^= 1
	require.Error(t, protocol.VerifyFactomTokenTransaction(tx))
	tx = ft.Transactions[len(ft.Transactions)-1].Copy()
	tx.Inclusions[0].FactoidBlockHeader[40] ^= 1
	require.Error(t, protocol.VerifyFactomTokenTransaction(tx))
}
