// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package main

import (
	"crypto/sha256"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/keyvalue/memory"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// The data index is copied from the source as it is, and a lite data
// account's genesis imports are indexed ahead of it, in chain order. An
// import that is not held is not indexed. No account's hash changes.
func TestWriteDataIndexes(t *testing.T) {
	part := protocol.PartitionUrl("X")
	genesis := sha256.Sum256([]byte("genesis"))
	lda, err := protocol.LiteDataAddress(make([]byte, 32))
	require.NoError(t, err)
	adi := protocol.AccountUrl("foo.acme", "data")
	hash := func(s string) [32]byte { return sha256.Sum256([]byte(s)) }

	// The converted store: the chains, the held imports' statuses
	dst := database.New(memory.New(nil), nil)
	b := dst.Begin(true)
	require.NoError(t, b.Account(part.JoinPath(protocol.Ledger)).Main().Put(&protocol.SystemLedger{Url: part.JoinPath(protocol.Ledger)}))
	require.NoError(t, b.Account(part.JoinPath(protocol.Ledger)).MainChain().Inner().AddEntry(genesis[:], false))
	require.NoError(t, b.Account(lda).Main().Put(&protocol.LiteDataAccount{Url: lda}))
	require.NoError(t, b.Account(adi).Main().Put(&protocol.DataAccount{Url: adi}))
	for _, e := range [][32]byte{hash("imp1"), hash("lost"), hash("imp2"), genesis, genesis, hash("later")} {
		require.NoError(t, b.Account(lda).MainChain().Inner().AddEntry(e[:], false))
	}
	for _, s := range []string{"imp1", "imp2"} {
		require.NoError(t, b.Transaction2(hash(s)).Status().Put(&protocol.TransactionStatus{
			Code:   errors.Delivered,
			Result: &protocol.WriteDataResult{EntryHash: hash("entry " + s)},
		}))
	}
	require.NoError(t, b.UpdateBPT())
	require.NoError(t, b.Commit())

	// The source: the indexes mainnet holds
	src := database.New(memory.New(nil), nil)
	b = src.Begin(true)
	require.NoError(t, b.Account(lda).Data().Entry().Put(hash("entry later")))
	require.NoError(t, b.Account(lda).Data().Transaction(hash("entry later")).Put(hash("later")))
	for _, s := range []string{"a", "b"} {
		require.NoError(t, b.Account(adi).Data().Entry().Put(hash("entry "+s)))
		require.NoError(t, b.Account(adi).Data().Transaction(hash("entry "+s)).Put(hash(s)))
	}
	require.NoError(t, b.Commit())

	before := map[*url.URL][32]byte{}
	b = dst.Begin(false)
	for _, u := range []*url.URL{lda, adi} {
		h, err := b.Account(u).Hash()
		require.NoError(t, err)
		before[u] = h
	}
	b.Discard()

	r, err := WriteDataIndexes(src, dst, part, true)
	require.NoError(t, err)
	require.EqualValues(t, 3, r.Copied)
	require.EqualValues(t, 2, r.Imports)
	require.EqualValues(t, 1, r.ImportAccounts)
	require.EqualValues(t, 1, r.Unindexed, "the import that is not held")
	require.Equal(t, []string{lda.String()}, r.Shifted)

	b = dst.Begin(false)
	defer b.Discard()
	d := b.Account(lda).Data()
	for i, s := range []string{"imp1", "imp2", "later"} {
		e, err := d.Entry().Get(i)
		require.NoError(t, err)
		require.Equal(t, hash("entry "+s), e, "entry %d", i)
		tx, err := d.Transaction(e).Get()
		require.NoError(t, err)
		require.Equal(t, hash(s), tx)
	}
	n, err := b.Account(adi).Data().Entry().Count()
	require.NoError(t, err)
	require.Equal(t, 2, n)
	for u, h := range before {
		got, err := b.Account(u).Hash()
		require.NoError(t, err)
		require.Equal(t, h, got, "the hash of %s", u)
	}

	// Written once: a second run refuses
	_, err = WriteDataIndexes(src, dst, part, true)
	require.ErrorContains(t, err, "already holds a data index")
}
