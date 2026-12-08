// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package database_test

import (
	"crypto/sha256"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/exp/ioutil"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// TestAChainRestoredFromASnapshotIsNotTorn: genesis restores every chain from
// a snapshot, which leaves the restored entries with no Element records. A
// node restarted in its network's first blocks checks its store with
// CheckRecords; the restored chain, and the same chain with entries appended
// after the restore, must not be reported torn.
func TestAChainRestoredFromASnapshotIsNotTorn(t *testing.T) {
	pool := protocol.PartitionUrl("BVN0").JoinPath(protocol.AnchorPool)
	root := func(i int) []byte {
		r := sha256.Sum256([]byte(fmt.Sprintf("root %d", i)))
		return r[:]
	}

	db := database.OpenInMemory(nil)
	batch := db.Begin(true)
	defer batch.Discard()
	require.NoError(t, batch.Account(pool).Main().Put(&protocol.AnchorLedger{Url: pool}))
	chain, err := batch.Account(pool).AnchorChain(protocol.Directory).Root().Get()
	require.NoError(t, err)
	for i := 0; i < 7; i++ {
		require.NoError(t, chain.AddEntry(root(i), false))
	}
	require.NoError(t, batch.UpdateBPT())
	require.NoError(t, batch.Commit())

	buf := new(ioutil.Buffer)
	_, err = db.Collect(buf, nil, nil)
	require.NoError(t, err)
	restored := database.OpenInMemory(nil)
	require.NoError(t, database.Restore(restored, ioutil.NewBuffer(buf.Bytes()), nil))

	view := restored.Begin(false)
	inner := view.Account(pool).AnchorChain(protocol.Directory).Root().Inner()
	require.NoError(t, inner.CheckRecords(64), "a chain a snapshot restored is torn")
	view.Discard()

	// The first blocks after the restore append to the chain
	batch = restored.Begin(true)
	defer batch.Discard()
	chain, err = batch.Account(pool).AnchorChain(protocol.Directory).Root().Get()
	require.NoError(t, err)
	for i := 7; i < 10; i++ {
		require.NoError(t, chain.AddEntry(root(i), false))
	}
	require.NoError(t, batch.Commit())

	view = restored.Begin(false)
	defer view.Discard()
	inner = view.Account(pool).AnchorChain(protocol.Directory).Root().Inner()
	require.NoError(t, inner.CheckRecords(64), "a chain appended to after a restore is torn")
	for i := 0; i < 10; i++ {
		h, err := inner.Entry(int64(i))
		require.NoError(t, err)
		require.Equal(t, root(i), h, "entry %d", i)
	}
}
