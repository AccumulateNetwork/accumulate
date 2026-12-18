// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

//go:build !debug

// Not built with -tags debug: the debug observer collapses an account's state
// components into one hash, so no body is served beside a historical receipt,
// and these tests are about the body.

package indexing_test

import (
	"bytes"
	"crypto/sha256"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/internal/database/indexing"
	"gitlab.com/accumulatenetwork/accumulate/internal/node/config"
	"gitlab.com/accumulatenetwork/accumulate/pkg/build"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/merkle"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	. "gitlab.com/accumulatenetwork/accumulate/protocol"
	. "gitlab.com/accumulatenetwork/accumulate/test/harness"
	. "gitlab.com/accumulatenetwork/accumulate/test/helpers"
	"gitlab.com/accumulatenetwork/accumulate/test/simulator"
	acctesting "gitlab.com/accumulatenetwork/accumulate/test/testing"
)

// receiptPassesThrough reports whether the hash is the receipt's start or one
// of the values it computes on the way to its anchor.
func receiptPassesThrough(r *merkle.Receipt, want []byte) bool {
	cur := append([]byte{}, r.Start...)
	if bytes.Equal(cur, want) {
		return true
	}
	for _, e := range r.Entries {
		var h [32]byte
		if e.Right {
			h = sha256.Sum256(append(append([]byte{}, cur...), e.Hash...))
		} else {
			h = sha256.Sum256(append(append([]byte{}, e.Hash...), cur...))
		}
		cur = h[:]
		if bytes.Equal(cur, want) {
			return true
		}
	}
	return false
}

// TestHistoricalStateProof_SystemLedger requires that a node retaining BPT
// history can prove the partition's own system ledger at a past block, exactly
// as it can prove any other account.
//
// The ledger is the one account whose main state changes in every
// state-changing block (SystemLedger.Index is the block's height), and it is the
// only account that records the active executor version. Its state is
// self-dating: the body proven for block B must carry Index == B.
//
// The ledger also differs from every other account in a way that matters to the
// read path: its main chain is never indexed (block_end.go skips the ledger when
// it processes chain updates), so it has no main-index chain. A lookup that
// registers the chain it asks about therefore modifies the ledger - and the
// ledger is the account the proof's binding step reads.
func TestHistoricalStateProof_SystemLedger(t *testing.T) {
	liteKey := acctesting.GenerateKey("lite")
	lite := acctesting.AcmeLiteAddressStdPriv(liteKey).RootIdentity().JoinPath(ACME)

	sim := NewSim(t,
		simulator.SimpleNetwork(t.Name(), 1, 1),
		simulator.Genesis(GenesisTime),
		simulator.BPTHistoryDepth(10_000),
	)
	MakeLiteTokenAccount(t, sim.DatabaseFor(lite), liteKey[32:], AcmeUrl())
	CreditCredits(t, sim.DatabaseFor(lite), lite.RootIdentity(), 1e9)
	CreditTokens(t, sim.DatabaseFor(lite), lite, big.NewInt(1e12))

	partition := config.NetworkUrl{URL: PartitionUrl("BVN0")}

	// After every step, record what the partition actually held: the BPT root
	// (which is the app hash the block returns, and so the app hash of the next
	// header), the ledger's main state, and the receipt a current-state query
	// for the ledger returns at that moment - all keyed by the ledger's own
	// block index.
	rootAtBlock := map[uint64][32]byte{}
	ledgerAtBlock := map[uint64][]byte{}
	receiptAtBlock := map[uint64]*merkle.Receipt{}
	capture := func() {
		View(t, sim.DatabaseFor(lite), func(batch *database.Batch) {
			var ledger *SystemLedger
			require.NoError(t, batch.Account(partition.Ledger()).Main().GetAs(&ledger))
			root, err := batch.BPT().GetRootHash()
			require.NoError(t, err)
			body, err := ledger.MarshalBinary()
			require.NoError(t, err)
			receipt, err := batch.Account(partition.Ledger()).StateReceipt()
			require.NoError(t, err)
			rootAtBlock[ledger.Index] = root
			ledgerAtBlock[ledger.Index] = body
			receiptAtBlock[ledger.Index] = receipt.Copy()
		})
	}

	// The helpers above wrote to the database outside block execution, so let a
	// block commit before anything is captured (see TestBPTRootAt_RealLedger)
	sim.StepN(2)
	var firstCaptured uint64
	View(t, sim.DatabaseFor(lite), func(batch *database.Batch) {
		var ledger *SystemLedger
		require.NoError(t, batch.Account(partition.Ledger()).Main().GetAs(&ledger))
		firstCaptured = ledger.Index
	})

	for i := 0; i < 12; i++ {
		sim.BuildAndSubmitTxnSuccessfully(
			build.Transaction().For(lite).
				AddCredits().Spend(1).To(lite.RootIdentity()).WithOracle(InitialAcmeOracle).
				SignWith(lite.RootIdentity()).Version(1).Timestamp(uint64(i + 1)).PrivateKey(liteKey))
		for j := 0; j < 3; j++ {
			sim.StepN(1)
			capture()
		}
	}
	delete(rootAtBlock, firstCaptured)
	delete(ledgerAtBlock, firstCaptured)
	delete(receiptAtBlock, firstCaptured)

	// Each check runs as its own subtest, in its own read-only batch
	view := func(name string, fn func(t *testing.T, batch *database.Batch)) {
		t.Run(name, func(t *testing.T) {
			View(t, sim.DatabaseFor(lite), func(batch *database.Batch) { fn(t, batch) })
		})
	}

	var retained indexing.BlockRange
	View(t, sim.DatabaseFor(lite), func(batch *database.Batch) {
		var err error
		retained, err = indexing.RetainedBlockRange(partition, batch)
		require.NoError(t, err)
		require.False(t, retained.IsEmpty(), "retention did not take effect")
	})

	// An ordinary account is provable at every retained height. This is the
	// control: it shows the fixture retains history and the proof path works.
	view("OrdinaryAccount", func(t *testing.T, batch *database.Batch) {
		// From the first block the node has a record of the account in; a
		// height before that is refused as NotFound, which is correct
		first, ok, err := indexing.AccountFirstIndexedBlock(batch.Account(lite.RootIdentity()))
		require.NoError(t, err)
		require.True(t, ok)

		checked := 0
		for h := max(first, retained.Earliest); h <= retained.Latest; h++ {
			proof, err := indexing.HistoricalAccountStateProof(partition, batch, batch.Account(lite.RootIdentity()), h)
			require.NoErrorf(t, err, "ordinary account, height %d", h)
			require.Truef(t, proof.Receipt.Validate(nil), "ordinary account, height %d", h)
			checked++
		}
		require.Greater(t, checked, 5)
	})

	// Looking up the ledger's first indexed block must not modify the ledger.
	// A read that dirties the account it reads makes every later receipt for
	// that account in the same batch impossible.
	view("LookupDoesNotModify", func(t *testing.T, batch *database.Batch) {
		ledger := batch.Account(partition.Ledger())
		require.False(t, ledger.IsDirty())
		_, ok, err := indexing.AccountFirstIndexedBlock(ledger)
		require.NoError(t, err)
		require.False(t, ok, "the ledger's main chain is not indexed, so the node cannot tell")
		require.False(t, ledger.IsDirty(), "asking for the ledger's first indexed block modified the ledger")
	})

	// The ledger itself, at every retained height
	view("Ledger", func(t *testing.T, batch *database.Batch) {
		current, err := batch.BPT().GetRootHash()
		require.NoError(t, err)

		checked, exact := 0, 0
		for h := retained.Earliest; h <= retained.Latest; h++ {
			if h <= firstCaptured {
				continue
			}
			proof, err := indexing.HistoricalAccountStateProof(partition, batch, batch.Account(partition.Ledger()), h)
			require.NoErrorf(t, err, "system ledger, height %d", h)

			// It validates offline and terminates at the current root
			require.Truef(t, proof.Receipt.Validate(nil), "height %d", h)
			require.Equalf(t, current[:], proof.Receipt.Anchor, "height %d", h)
			require.LessOrEqualf(t, proof.Block, h, "height %d resolved forward", h)

			// It carries the body, and the body dates itself: the ledger proven
			// for block B says it is the ledger of block B
			require.Truef(t, proof.StartsAtMainState, "height %d: no body served", h)
			ledger, ok := proof.State.(*SystemLedger)
			require.Truef(t, ok, "height %d: body is %T", h, proof.State)
			require.Equalf(t, proof.Block, ledger.Index, "height %d: the ledger body is not the one for the proven block", h)

			// The body is the one the partition held at the end of that block
			body, err := ledger.MarshalBinary()
			require.NoError(t, err)
			want, ok := ledgerAtBlock[proof.Block]
			require.Truef(t, ok, "block %d was not captured", proof.Block)
			require.Equalf(t, want, body, "height %d: wrong ledger body for block %d", h, proof.Block)

			// The receipt starts at the hash of that body...
			start := sha256.Sum256(body)
			require.Equalf(t, start[:], proof.Receipt.Start, "height %d", h)

			// ...and passes through the BPT root the partition had at the end
			// of that block, which is the app hash of the following header
			root, ok := rootAtBlock[proof.Block]
			require.Truef(t, ok, "block %d was not captured", proof.Block)
			require.Equalf(t, root, proof.HistoricalRoot, "height %d: wrong historical root for block %d", h, proof.Block)
			require.Truef(t, receiptPassesThrough(proof.Receipt, root[:]),
				"height %d: the receipt does not pass through the root of block %d", h, proof.Block)

			// Up to that root it is, entry for entry, the receipt a
			// current-state query returned while that block was the newest. So
			// a client that reads the ledger late gets exactly what it would
			// have got by reading it on time, followed by the binding of that
			// root to the current one.
			then := receiptAtBlock[proof.Block]
			require.NotNilf(t, then, "block %d was not captured", proof.Block)
			require.Equalf(t, root[:], then.Anchor, "block %d", proof.Block)
			require.Equalf(t, then.Start, proof.Receipt.Start, "height %d", h)
			require.Greaterf(t, len(proof.Receipt.Entries), len(then.Entries), "height %d", h)
			for i, e := range then.Entries {
				require.Equalf(t, e.Right, proof.Receipt.Entries[i].Right, "height %d: entry %d", h, i)
				require.Equalf(t, e.Hash, proof.Receipt.Entries[i].Hash, "height %d: entry %d", h, i)
			}

			checked++
			if ledger.Index == h {
				exact++
			}
		}
		require.Greaterf(t, checked, 5, "only %d heights checked; the test proved little", checked)
		require.Greaterf(t, exact, 5, "only %d heights returned the ledger of exactly the block asked for", exact)
		t.Logf("proved the system ledger at %d heights in %v, %d of them with Index equal to the height asked", checked, retained, exact)
	})

	// Refusals are unchanged: past the tip is still "not yet"
	view("RefusalsUnchanged", func(t *testing.T, batch *database.Batch) {
		indexed, err := indexing.IndexedBlockRange(partition, batch)
		require.NoError(t, err)
		_, err = indexing.HistoricalAccountStateProof(partition, batch, batch.Account(partition.Ledger()), indexed.Latest+1)
		require.Error(t, err)
		require.Equal(t, errors.NotReady, errors.Code(err))
	})
}
