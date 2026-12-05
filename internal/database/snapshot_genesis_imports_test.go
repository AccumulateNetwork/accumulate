// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package database_test

import (
	"context"
	"crypto/sha256"
	"log/slog"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/exp/ioutil"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/keyvalue/memory"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/record"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// failedCollects counts the "Failed to collect message" errors collect logs.
type failedCollects struct {
	slog.Handler
	n *atomic.Int64
}

func (h failedCollects) Handle(ctx context.Context, r slog.Record) error {
	if r.Message == "Failed to collect message" {
		h.n.Add(1)
	}
	return nil
}

// Mainnet's genesis imported whole chains into lite data accounts: the Factom
// entries, whose transactions no node holds (#4656), and an earlier network's
// history, which nodes do hold. With CountGenesisImports, collect counts an
// imported entry whose message is not held apart from missing messages,
// still collects an imported entry whose message is held, and still reports
// a missing message after genesis.
func TestCollect_CountGenesisImports(t *testing.T) {
	t.Run("Indexed", func(t *testing.T) { testCountGenesisImports(t, true) })

	// Mainnet's v1.4 stores hold no element index for the genesis entry of
	// the imported chains
	t.Run("Unindexed", func(t *testing.T) { testCountGenesisImports(t, false) })
}

func testCountGenesisImports(t *testing.T, indexed bool) {
	partition := protocol.PartitionUrl("BVN0")
	ledgerUrl := partition.JoinPath(protocol.Ledger)

	msg := func(memo string) messaging.Message {
		txn := new(protocol.Transaction)
		txn.Header.Principal = protocol.AcmeUrl()
		txn.Header.Memo = memo
		txn.Body = new(protocol.SystemGenesis)
		return &messaging.TransactionMessage{Transaction: txn}
	}
	genesis := msg("genesis")
	after := msg("after")
	old := msg("an earlier network's history")
	gh, ah, oh := genesis.Hash(), after.Hash(), old.Hash()
	// More than a mark set, so some are read from a mark point's hash list
	const imported = 300
	var factom [][32]byte
	for i := 0; i < imported; i++ {
		factom = append(factom, sha256.Sum256([]byte{byte(i), byte(i >> 8)}))
	}
	lost := sha256.Sum256([]byte("lost after genesis"))

	kv := memory.New(nil)
	db := database.New(kv, nil)
	b := db.Begin(true)
	defer b.Discard()
	ledger := new(protocol.SystemLedger)
	ledger.Url = ledgerUrl
	require.NoError(t, b.Account(ledgerUrl).Main().Put(ledger))
	c, err := b.Account(ledgerUrl).MainChain().Get()
	require.NoError(t, err)
	require.NoError(t, c.AddEntry(gh[:], false))

	chainID := sha256.Sum256([]byte("chain"))
	lda := new(protocol.LiteDataAccount)
	lda.Url, err = protocol.LiteDataAddress(chainID[:])
	require.NoError(t, err)
	require.NoError(t, b.Account(lda.Url).Main().Put(lda))
	c, err = b.Account(lda.Url).MainChain().Get()
	require.NoError(t, err)
	// Mainnet's chains hold genesis twice in a row
	for _, h := range append(append([][32]byte{oh}, factom...), gh, gh, ah, lost) {
		require.NoError(t, c.AddEntry(h[:], false))
	}
	// An account with a main chain but no state, as mainnet has: not a lite
	// data account, and no reason to fail
	c, err = b.Account(protocol.AccountUrl("stateless.acme", "book", "2")).MainChain().Get()
	require.NoError(t, err)
	require.NoError(t, c.AddEntry(ah[:], false))

	require.NoError(t, b.Message(gh).Main().Put(genesis))
	require.NoError(t, b.Message(ah).Main().Put(after))
	require.NoError(t, b.Message(oh).Main().Put(old))
	require.NoError(t, b.UpdateBPT())
	require.NoError(t, b.Commit())
	if !indexed {
		b = db.Begin(false)
		key := b.Account(lda.Url).MainChain().Inner().ElementIndex(gh[:]).Key()
		b.Discard()
		cs := kv.Begin(nil, true)
		require.NoError(t, cs.Delete(key))
		require.NoError(t, cs.Commit())
	}

	collect := func(count bool) (imports int, failed int64) {
		n := new(atomic.Int64)
		old := slog.Default()
		slog.SetDefault(slog.New(failedCollects{old.Handler(), n}))
		defer slog.SetDefault(old)
		var m database.CollectMetrics
		buf := new(ioutil.Buffer)
		_, err := db.Collect(buf, partition, &database.CollectOptions{Metrics: &m, CountGenesisImports: count})
		require.NoError(t, err)

		// The imported message that is held reaches the snapshot
		rdb := database.OpenInMemory(nil)
		require.NoError(t, database.Restore(rdb, buf, nil))
		rb := rdb.Begin(false)
		defer rb.Discard()
		_, err = rb.Message(oh).Main().Get()
		require.NoError(t, err, "a held message before genesis must be collected")
		return m.Messages.GenesisImports, n.Load()
	}

	imports, failed := collect(false)
	require.Zero(t, imports)
	require.EqualValues(t, imported+1, failed, "the Factom entries and the lost one are looked up and fail")

	imports, failed = collect(true)
	require.Equal(t, imported, imports, "the entries before genesis that are not held are imports")
	require.EqualValues(t, 1, failed, "the entry lost after genesis is still reported")
}

// A v1.4.6 head that stopped on a mark-set boundary with its mark point
// missing cannot give its last entries back. Looking for the genesis entry
// there must not fail the collection: the chain skips nothing.
func TestCollect_CountGenesisImportsBoundaryHead(t *testing.T) {
	partition := protocol.PartitionUrl("BVN0")
	ledgerUrl := partition.JoinPath(protocol.Ledger)
	genesis := sha256.Sum256([]byte("genesis"))

	kv := memory.New(nil)
	db := database.New(kv, nil)
	b := db.Begin(true)
	defer b.Discard()
	ledger := new(protocol.SystemLedger)
	ledger.Url = ledgerUrl
	require.NoError(t, b.Account(ledgerUrl).Main().Put(ledger))
	c, err := b.Account(ledgerUrl).MainChain().Get()
	require.NoError(t, err)
	require.NoError(t, c.AddEntry(genesis[:], false))

	chainID := sha256.Sum256([]byte("chain"))
	lda := new(protocol.LiteDataAccount)
	lda.Url, err = protocol.LiteDataAddress(chainID[:])
	require.NoError(t, err)
	require.NoError(t, b.Account(lda.Url).Main().Put(lda))
	c, err = b.Account(lda.Url).MainChain().Get()
	require.NoError(t, err)
	for i := 0; i < 254; i++ {
		h := sha256.Sum256([]byte{byte(i)})
		require.NoError(t, c.AddEntry(h[:], false))
	}
	require.NoError(t, c.AddEntry(genesis[:], false))
	require.NoError(t, c.AddEntry(genesis[:], false))
	require.NoError(t, b.UpdateBPT())
	require.NoError(t, b.Commit())

	// The shape of mainnet's unreadable chains: no mark point for the last
	// set and nothing in the head's hash list, so its entries cannot be
	// located; and no element index for genesis
	b = db.Begin(true)
	inner := b.Account(lda.Url).MainChain().Inner()
	head, err := inner.Head().Get()
	require.NoError(t, err)
	require.EqualValues(t, 256, head.Count)
	h := head.Copy()
	h.HashList = nil
	require.NoError(t, inner.Head().Put(h))
	// v1.4.6 kept no per-position element records either
	keys := []*record.Key{inner.States(255).Key(), inner.ElementIndex(genesis[:]).Key()}
	for i := uint64(0); i < 256; i++ {
		keys = append(keys, inner.Element(i).Key())
	}
	require.NoError(t, b.Commit())
	cs := kv.Begin(nil, true)
	for _, k := range keys {
		require.NoError(t, cs.Delete(k))
	}
	require.NoError(t, cs.Commit())

	var m database.CollectMetrics
	_, err = db.Collect(new(ioutil.Buffer), partition, &database.CollectOptions{Metrics: &m, CountGenesisImports: true})
	require.NoError(t, err)
	require.Zero(t, m.Messages.GenesisImports)
}
