// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package e2e

import (
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/internal/database/indexing"
	"gitlab.com/accumulatenetwork/accumulate/internal/node/config"
	"gitlab.com/accumulatenetwork/accumulate/pkg/build"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/network"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	. "gitlab.com/accumulatenetwork/accumulate/protocol"
	. "gitlab.com/accumulatenetwork/accumulate/test/harness"
	. "gitlab.com/accumulatenetwork/accumulate/test/helpers"
	"gitlab.com/accumulatenetwork/accumulate/test/simulator"
	acctesting "gitlab.com/accumulatenetwork/accumulate/test/testing"
)

// Once the network turns on KourouPatch1, the hash of every block that changes
// state is an entry of the block hash chain of the partition's ledger, beside
// the BPT chain, which records the previous state hash of the same blocks.
// Under v2-kourou without the patch the chain stays empty, so blocks executed
// before the patch replay as they did.
func TestBlockHashChain(t *testing.T) {
	t.Run("Patched", func(t *testing.T) {
		hashes, bpt := blockHashes(t, network.KourouPatch1)
		require.NotEmpty(t, hashes)
		seen := map[[32]byte]bool{}
		for _, h := range hashes {
			require.NotZero(t, h)
			require.False(t, seen[h], "block hashes are distinct")
			seen[h] = true
		}
		// One entry per state-changing block, as on the BPT chain
		require.Equal(t, bpt, len(hashes))
	})
	t.Run("Kourou", func(t *testing.T) {
		hashes, bpt := blockHashes(t, 0)
		require.Empty(t, hashes)
		require.NotZero(t, bpt)
	})
}

// Every entry of the block hash chain is provable by a receipt into the
// partition's root chain, as an entry of the bpt chain is (#4272), and not only
// through the ledger's state hash.
func TestBlockHashChainIsAnchored(t *testing.T) {
	sim, part := blockHashSim(t, network.KourouPatch1)
	net := config.NetworkUrl{URL: PartitionUrl(part)}

	var checked int
	View(t, sim.Database(part), func(batch *database.Batch) {
		ledger := batch.Account(PartitionUrl(part).JoinPath(Ledger))
		c := ledger.BlockHashChain()
		head, err := c.Head().Get()
		require.NoError(t, err)
		require.NotZero(t, head.Count, "the block hash chain must be written")

		idx, err := c.Index().Head().Get()
		require.NoError(t, err)
		require.NotZero(t, idx.Count, "the block hash chain must be anchored, so it has an index chain")

		rootChain, err := ledger.RootChain().Get()
		require.NoError(t, err)

		for i := int64(0); i < head.Count; i++ {
			entry, err := c.Entry(i)
			require.NoError(t, err)

			rootEntry, _, receipt, err := indexing.ReceiptForChainIndex(net, batch, c, i, nil)
			require.NoError(t, err, "entry %d", i)
			require.Equal(t, entry, receipt.Start, "entry %d: the receipt must start at the entry", i)
			require.True(t, receipt.Validate(nil), "entry %d: the receipt must verify", i)

			// The receipt ends at the root chain's anchor for the block that
			// anchored the entry
			root, err := rootChain.Receipt(int64(rootEntry.Source), int64(rootEntry.Source))
			require.NoError(t, err)
			require.Equal(t, root.Anchor, receipt.Anchor, "entry %d: the receipt must end at a root chain anchor", i)
			checked++
		}
	})
	require.NotZero(t, checked)
}

func blockHashes(t *testing.T, patch uint64) ([][32]byte, int) {
	sim, part := blockHashSim(t, patch)
	var hashes [][32]byte
	var bptCount int
	View(t, sim.Database(part), func(batch *database.Batch) {
		ledger := batch.Account(PartitionUrl(part).JoinPath(Ledger))
		chain := ledger.BlockHashChain()
		head, err := chain.Head().Get()
		require.NoError(t, err)
		for i := int64(0); i < head.Count; i++ {
			e, err := chain.Entry(i)
			require.NoError(t, err)
			hashes = append(hashes, [32]byte(e))
		}
		bpt, err := ledger.BptChain().Head().Get()
		require.NoError(t, err)
		bptCount = int(bpt.Count)
	})
	return hashes, bptCount
}

// blockHashSim runs a few state-changing blocks and returns the simulator and
// the partition that executed them.
func blockHashSim(t *testing.T, patch uint64) (*Sim, string) {
	alice := url.MustParse("alice")
	aliceKey := acctesting.GenerateKey(alice)
	sim := NewSim(t,
		simulator.SimpleNetwork(t.Name(), 1, 1),
		simulator.GenesisWith(GenesisTime, &core.GlobalValues{
			ExecutorVersion: ExecutorVersionV2Kourou,
			Globals:         &NetworkGlobals{KourouPatch: patch},
		}),
	)
	MakeIdentity(t, sim.DatabaseFor(alice), alice, aliceKey[32:])
	CreditCredits(t, sim.DatabaseFor(alice), alice.JoinPath("book", "1"), 1e9)
	MakeAccount(t, sim.DatabaseFor(alice), &TokenAccount{Url: alice.JoinPath("tokens"), TokenUrl: AcmeUrl(), Balance: *big.NewInt(100)})

	st := sim.BuildAndSubmitTxnSuccessfully(
		build.Transaction().For(alice, "tokens").
			BurnTokens(1, 0).
			SignWith(alice, "book", "1").Version(1).Timestamp(1).PrivateKey(aliceKey))
	sim.StepUntil(
		Txn(st.TxID).Succeeds())
	sim.StepN(5)

	part, err := sim.S.Router().RouteAccount(alice)
	require.NoError(t, err)
	return sim, part
}
