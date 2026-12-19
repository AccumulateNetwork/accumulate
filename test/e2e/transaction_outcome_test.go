// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package e2e

import (
	"crypto/sha256"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/internal/database/indexing"
	"gitlab.com/accumulatenetwork/accumulate/internal/node/config"
	"gitlab.com/accumulatenetwork/accumulate/pkg/build"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/network"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	. "gitlab.com/accumulatenetwork/accumulate/protocol"
	. "gitlab.com/accumulatenetwork/accumulate/test/harness"
	. "gitlab.com/accumulatenetwork/accumulate/test/helpers"
	"gitlab.com/accumulatenetwork/accumulate/test/simulator"
	acctesting "gitlab.com/accumulatenetwork/accumulate/test/testing"
)

// Once the network turns on KourouPatch1, the outcome of every transaction a
// partition executes, delivered or failed, is an entry of the outcome chain of
// the partition's ledger, so the status is committed under the state root.
// Under v2-kourou without the patch the chain stays empty, so blocks executed
// before the patch replay as they did.
func TestTransactionOutcomeCommitted(t *testing.T) {
	t.Run("Patched", func(t *testing.T) {
		entries, want := outcomesAfterTwoTransactions(t, network.KourouPatch1)
		for _, w := range want {
			require.Contains(t, entries, w)
		}
	})
	t.Run("Kourou", func(t *testing.T) {
		entries, _ := outcomesAfterTwoTransactions(t, 0)
		require.Empty(t, entries)
	})
}

// Every entry of the outcome chain is provable by a receipt into the
// partition's root chain, as an entry of the bpt chain is (#4272), and not only
// through the ledger's state hash. The chain is anchored only in blocks that
// add to it, so no two index entries cover the same source.
func TestOutcomeChainIsAnchored(t *testing.T) {
	sim, part, _ := outcomeSim(t, network.KourouPatch1)
	sim.StepN(5)
	net := config.NetworkUrl{URL: PartitionUrl(part)}

	var checked int
	View(t, sim.Database(part), func(batch *database.Batch) {
		ledger := batch.Account(PartitionUrl(part).JoinPath(Ledger))
		c := ledger.OutcomeChain()
		head, err := c.Head().Get()
		require.NoError(t, err)
		require.NotZero(t, head.Count, "the outcome chain must be written")

		idx, err := c.Index().Head().Get()
		require.NoError(t, err)
		require.NotZero(t, idx.Count, "the outcome chain must be anchored, so it has an index chain")

		var prev *IndexEntry
		for i := int64(0); i < idx.Count; i++ {
			e := new(IndexEntry)
			require.NoError(t, c.Index().EntryAs(i, e))
			if prev != nil {
				require.Greater(t, e.Source, prev.Source, "index entry %d: anchored only when the chain grows", i)
			}
			prev = e
		}
		require.Equal(t, uint64(head.Count-1), prev.Source, "the last outcome must be anchored")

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

// outcomeSim executes one transaction that is delivered and one that fails,
// and returns the simulator, the partition that executed them, and their IDs.
func outcomeSim(t *testing.T, patch uint64) (*Sim, string, []*url.TxID) {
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

	// One that is delivered and one that fails in execution
	ok := sim.BuildAndSubmitTxnSuccessfully(
		build.Transaction().For(alice, "tokens").
			BurnTokens(1, 0).
			SignWith(alice, "book", "1").Version(1).Timestamp(1).PrivateKey(aliceKey))
	bad := sim.BuildAndSubmitTxnSuccessfully(
		build.Transaction().For(alice, "tokens").
			BurnTokens(1000, 0).
			SignWith(alice, "book", "1").Version(1).Timestamp(2).PrivateKey(aliceKey))
	sim.StepUntil(
		Txn(ok.TxID).Succeeds(),
		Txn(bad.TxID).Fails())

	part, err := sim.S.Router().RouteAccount(alice)
	require.NoError(t, err)
	return sim, part, []*url.TxID{ok.TxID, bad.TxID}
}

func outcomesAfterTwoTransactions(t *testing.T, patch uint64) (entries, want [][32]byte) {
	sim, part, ids := outcomeSim(t, patch)
	ok, bad := ids[0], ids[1]
	View(t, sim.Database(part), func(batch *database.Batch) {
		for _, id := range ids {
			h := id.Hash()
			st, err := batch.Transaction(h[:]).Status().Get()
			require.NoError(t, err)
			require.True(t, st.Delivered())
			o := &TransactionOutcome{TxID: st.TxID, Code: st.Code, BlockIndex: st.Received}
			if st.Result != nil {
				o.ResultHash = sha256.Sum256(must(st.Result.MarshalBinary()))
			}
			want = append(want, sha256.Sum256(must(o.MarshalBinary())))
		}
		require.Equal(t, errors.Delivered, mustStatus(t, batch, ok).Code)
		require.NotEqual(t, errors.Delivered, mustStatus(t, batch, bad).Code)

		chain := batch.Account(PartitionUrl(part).JoinPath(Ledger)).OutcomeChain()
		head, err := chain.Head().Get()
		require.NoError(t, err)
		for i := int64(0); i < head.Count; i++ {
			e, err := chain.Entry(i)
			require.NoError(t, err)
			entries = append(entries, [32]byte(e))
		}
	})
	return entries, want
}

func mustStatus(t *testing.T, batch *database.Batch, id *url.TxID) *TransactionStatus {
	h := id.Hash()
	st, err := batch.Transaction(h[:]).Status().Get()
	require.NoError(t, err)
	return st
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}
