// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package database

import (
	"crypto/sha256"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/merkle"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// TestARestoreToAnEmptyChainClearsItsRestoredCount: a restore that leaves a
// chain at Count 0 clears any earlier RestoredAt, so that the record never
// stands above the head and exempts entries appended later.
func TestARestoreToAnEmptyChainClearsItsRestoredCount(t *testing.T) {
	pool := protocol.PartitionUrl("BVN0").JoinPath(protocol.AnchorPool)
	db := OpenInMemory(nil)
	batch := db.Begin(true)
	defer batch.Discard()
	require.NoError(t, batch.Account(pool).Main().Put(&protocol.AnchorLedger{Url: pool}))
	chain, err := batch.Account(pool).AnchorChain(protocol.Directory).Root().Get()
	require.NoError(t, err)
	for i := 0; i < 7; i++ {
		r := sha256.Sum256([]byte(fmt.Sprintf("root %d", i)))
		require.NoError(t, chain.AddEntry(r[:], false))
	}
	require.NoError(t, batch.UpdateBPT())
	require.NoError(t, batch.Commit())

	// As an earlier restore left it, and a later one restored the chain to
	// Count 0.
	batch = db.Begin(true)
	inner := batch.Account(pool).AnchorChain(protocol.Directory).Root().Inner()
	require.NoError(t, inner.RestoredAt().Put(7))
	require.NoError(t, inner.Head().Put(new(merkle.State)))
	require.NoError(t, batch.Commit())

	require.NoError(t, recordRestoredCounts(db))

	view := db.Begin(false)
	defer view.Discard()
	at, err := view.Account(pool).AnchorChain(protocol.Directory).Root().Inner().RestoredAt().Get()
	require.NoError(t, err)
	require.Zero(t, at, "a restore to Count 0 kept an earlier restored count")
}
