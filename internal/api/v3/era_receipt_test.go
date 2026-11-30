// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package api_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/pkg/api/v3"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

func rHash(s string) []byte {
	h := sha256.Sum256([]byte(s))
	return h[:]
}

func rAppendRoot(t *testing.T, ledger *database.Account, anchor []byte, block uint64) uint64 {
	t.Helper()
	root := ledger.RootChain()
	require.NoError(t, root.Inner().AddEntry(anchor, false))
	chain, err := root.Get()
	require.NoError(t, err)
	pos := uint64(chain.Height() - 1)
	b, err := (&protocol.IndexEntry{Source: pos, BlockIndex: block}).MarshalBinary()
	require.NoError(t, err)
	require.NoError(t, root.Index().Inner().AddEntry(b, false))
	return pos
}

func rAddIndexed(t *testing.T, acct, ledger *database.Account, entry []byte, block uint64) *protocol.IndexEntry {
	t.Helper()
	main := acct.MainChain()
	require.NoError(t, main.Inner().AddEntry(entry, false))
	chain, err := main.Get()
	require.NoError(t, err)
	source := uint64(chain.Height() - 1)
	anchor, err := chain.AnchorAt(source)
	require.NoError(t, err)
	ie := &protocol.IndexEntry{Source: source, Anchor: rAppendRoot(t, ledger, anchor, block), BlockIndex: block}
	b, err := ie.MarshalBinary()
	require.NoError(t, err)
	require.NoError(t, main.Index().Inner().AddEntry(b, false))
	return ie
}

// newReceiptFixture puts in the sidecar an account's chain as it was before
// the reorg on Apollo, with Apollo's root chain, a major block, and the
// routing table then; and in the live store the same chain since the reorg
// on Cyclops, its index chain kept whole.
func newReceiptFixture(t *testing.T) (*sidecarFixture, *url.URL) {
	f := newSidecarFixtureNoRoute(t)
	account := url.MustParse("acc://moved.acme/tokens")
	apollo := protocol.PartitionUrl("Apollo")

	old := database.New(f.side, nil).Begin(true)
	defer old.Discard()
	for i := 0; i < 5; i++ {
		rAppendRoot(t, old.Account(apollo.JoinPath(protocol.Ledger)), rHash(fmt.Sprint("other", i)), uint64(1000+i))
	}
	var olds []*protocol.IndexEntry
	for i := 0; i < 2; i++ {
		olds = append(olds, rAddIndexed(t, old.Account(account), old.Account(apollo.JoinPath(protocol.Ledger)), rHash(fmt.Sprint("entry ", i)), uint64(6552823+i)))
	}
	// Enough major blocks that finding one takes more than one read
	for k := uint64(1); k <= 64; k++ {
		major, err := (&protocol.IndexEntry{Source: k, RootIndexIndex: 2 * k, BlockIndex: 40 + k}).MarshalBinary()
		require.NoError(t, err)
		require.NoError(t, old.Account(apollo.JoinPath(protocol.AnchorPool)).MajorBlockChain().Inner().AddEntry(major, false))
	}
	table := &protocol.RoutingTable{
		Overrides: []protocol.RouteOverride{{Account: account.RootIdentity(), Partition: "Apollo"}},
		Routes:    []protocol.Route{{Length: 0, Value: 0, Partition: "Cyclops"}},
	}
	tb, err := table.MarshalBinary()
	require.NoError(t, err)
	routing := protocol.DnUrl().JoinPath(protocol.Routing)
	require.NoError(t, old.Account(routing).Main().Put(&protocol.DataAccount{Url: routing, Entry: &protocol.AccumulateDataEntry{Data: [][]byte{tb}}}))
	require.NoError(t, old.Commit())

	live := database.New(f.live, nil).Begin(true)
	defer live.Discard()
	main := live.Account(account).MainChain()
	for i := 0; i < 2; i++ {
		require.NoError(t, main.Inner().AddEntry(rHash(fmt.Sprint("entry ", i)), false))
	}
	for _, ie := range olds {
		b, err := ie.MarshalBinary()
		require.NoError(t, err)
		require.NoError(t, main.Index().Inner().AddEntry(b, false))
	}
	require.NoError(t, live.Commit())
	return f, account
}

func (f *sidecarFixture) receipt(account *url.URL) (*api.Receipt, error) {
	index := uint64(0)
	r, err := f.q.Query(context.Background(), account, &api.ChainQuery{Name: "main", Index: &index, IncludeReceipt: &api.ReceiptOptions{ForAny: true}})
	if err != nil {
		return nil, err
	}
	return r.(*api.ChainEntryRecord[api.Record]).Receipt, nil
}

// A receipt for a pre-reorg entry is proved through the era. Fail each of the
// sidecar reads the query makes, one at a time: the query either fails or
// answers as the healthy query does, never with part of its answer read
// across the failure (#4567).
func TestEraReceiptEachReadFailing(t *testing.T) {
	f, account := newReceiptFixture(t)

	f.requests.Store(0)
	want, err := f.receipt(account)
	require.NoError(t, err)
	require.Equal(t, "Apollo", want.Partition)
	require.EqualValues(t, 43, want.MajorBlock, "the major block is read from the era")
	reads := f.requests.Load()
	t.Logf("reads=%d", reads)
	require.Greater(t, reads, int32(3))

	check := func(how string, i int32) {
		t.Helper()
		f.requests.Store(0)
		got, err := f.receipt(account)
		if err != nil {
			return // without the era the entry cannot be proved
		}
		require.Equal(t, want.Partition, got.Partition, "%s %d", how, i)
		require.Equal(t, want.MajorBlock, got.MajorBlock, "%s %d: the major block was read across the failure", how, i)
		require.Equal(t, want.Receipt.Anchor, got.Receipt.Anchor, "%s %d", how, i)
	}
	for i := int32(1); i <= reads; i++ {
		f.failAt.Store(i)
		check("read failing:", i)
	}
	f.failAt.Store(0)
	for i := int32(1); i <= reads; i++ {
		f.failFrom.Store(i)
		check("outage from read", i)
	}
	f.failFrom.Store(0)

	got, err := f.receipt(account)
	require.NoError(t, err, "the sidecar is back")
	require.Equal(t, want.MajorBlock, got.MajorBlock)
}
