// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package database_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/exp/ioutil"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/keyvalue/memory"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// A chain whose count is on a mark boundary has no open set: its last set is
// closed. Collect must take that set's messages too, from its mark point, or,
// on a v1.4.6 head that stopped there with no mark point, from the head's
// hash list.
func TestCollect_LastFullMarkSet(t *testing.T) {
	for _, c := range []struct {
		name     string
		boundary bool
	}{{"MarkPoint", false}, {"V146BoundaryHead", true}} {
		t.Run(c.name, func(t *testing.T) { testCollectLastFullMarkSet(t, c.boundary) })
	}
}

func testCollectLastFullMarkSet(t *testing.T, boundary bool) {
	partition := protocol.PartitionUrl("BVN0")
	ledgerUrl := partition.JoinPath(protocol.Ledger)
	kv := memory.New(nil)
	db := database.New(kv, nil)
	b := db.Begin(true)
	defer b.Discard()
	require.NoError(t, b.Account(ledgerUrl).Main().Put(&protocol.SystemLedger{Url: ledgerUrl}))

	u := protocol.AccountUrl("foo.acme", "data")
	require.NoError(t, b.Account(u).Main().Put(&protocol.DataAccount{Url: u}))
	chain, err := b.Account(u).MainChain().Get()
	require.NoError(t, err)
	for i := 0; i < 256; i++ {
		txn := new(protocol.Transaction)
		txn.Header.Principal = u
		txn.Body = &protocol.WriteData{Entry: &protocol.DoubleHashDataEntry{Data: [][]byte{{byte(i)}}}}
		msg := &messaging.TransactionMessage{Transaction: txn}
		h := msg.Hash()
		require.NoError(t, b.Message(h).Main().Put(msg))
		require.NoError(t, chain.AddEntry(h[:], false))
	}
	require.NoError(t, b.UpdateBPT())
	require.NoError(t, b.Commit())

	inner := db.Begin(false).Account(u).MainChain().Inner()
	head, err := inner.Head().Get()
	require.NoError(t, err)
	require.EqualValues(t, 256, head.Count)
	if boundary {
		// The v1.4.6 shape: the closed set in the head, no mark point
		b = db.Begin(true)
		inner = b.Account(u).MainChain().Inner()
		s, err := inner.States(255).Get()
		require.NoError(t, err)
		h := head.Copy()
		h.HashList = s.HashList
		require.NoError(t, inner.Head().Put(h))
		key := inner.States(255).Key()
		require.NoError(t, b.Commit())
		cs := kv.Begin(nil, true)
		require.NoError(t, cs.Delete(key))
		require.NoError(t, cs.Commit())
	}

	var m database.CollectMetrics
	_, err = db.Collect(new(ioutil.Buffer), partition, &database.CollectOptions{Metrics: &m})
	require.NoError(t, err)
	require.Equal(t, 256, m.Messages.Count, "every message of the last, closed set")
}
