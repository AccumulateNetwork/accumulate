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
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// v146Shape gives the chain of chainWithStore (n entries, n a multiple of
// 256) the shape v1.4.6 left: the last set in the head's hash list and no
// mark point for it.
func v146Shape(t *testing.T, db *database.Database, kv *memory.Database) {
	b := db.Begin(true)
	c := b.Account(protocol.AccountUrl("foo.acme")).MainChain().Inner()
	head, err := c.Head().Get()
	require.NoError(t, err)
	last := uint64(head.Count - 1)
	mark, err := c.States(last).Get()
	require.NoError(t, err)
	require.Len(t, mark.HashList, 256)
	h := head.Copy()
	h.HashList = mark.HashList
	require.NoError(t, c.Head().Put(h))
	key := c.States(last).Key()
	require.NoError(t, b.Commit())

	cs := kv.Begin(nil, true)
	require.NoError(t, cs.Delete(key))
	require.NoError(t, cs.Commit())
}

func appendOne(db *database.Database) error {
	b := db.Begin(true)
	defer b.Discard()
	h := sha256.Sum256([]byte("next"))
	err := b.Account(protocol.AccountUrl("foo.acme")).MainChain().Inner().AddEntry(h[:], false)
	if err != nil {
		return err
	}
	return b.Commit()
}

func TestRepairMarks(t *testing.T) {
	// The bug: the DAG-BFT line cannot append to the v1.4.6 shape
	t.Run("unrepaired", func(t *testing.T) {
		db, kv := chainWithStore(t, 1024)
		v146Shape(t, db, kv)
		r := check(t, db)
		require.Equal(t, 1, r.Missing)
		require.Len(t, r.Unbound, 3)
		require.ErrorContains(t, appendOne(db), "expected 0 hashes since the last mark point, got 256")
	})

	t.Run("repaired", func(t *testing.T) {
		db, kv := chainWithStore(t, 1024)
		want := hashOf(t, db)
		v146Shape(t, db, kv)
		r, err := RepairMarks(db)
		require.NoError(t, err)
		require.Len(t, r.Repaired, 1, "%v", r)
		require.Empty(t, r.Refused)
		require.Equal(t, 1, r.Normalized)
		b := db.Begin(false)
		ch := b.Account(protocol.AccountUrl("foo.acme")).MainChain().Inner()
		require.True(t, r.Keys[ch.States(1023).Key().String()])
		require.True(t, r.Keys[ch.Head().Key().String()])
		head, err := ch.Head().Get()
		require.NoError(t, err)
		require.Empty(t, head.HashList)
		open, err := ch.OpenSet(head)
		require.NoError(t, err, "the closed set is readable as the DAG-BFT line reads it")
		require.Len(t, open, 256)
		b.Discard()

		// Back to the shape the DAG-BFT line writes: every mark bound, the
		// same account hash, and the chain takes the next entry
		c := check(t, db)
		require.Equal(t, 4, c.Bound, "%v", c)
		require.Zero(t, c.Missing)
		require.Empty(t, c.Unbound)
		require.Equal(t, want, hashOf(t, db))
		require.NoError(t, appendOne(db))
	})

	// The mark point is there, but the head still holds the set: given the
	// DAG-BFT shape, so the next append does not fail
	t.Run("normalized", func(t *testing.T) {
		db, _ := chainWithStore(t, 1024)
		b := db.Begin(true)
		c := b.Account(protocol.AccountUrl("foo.acme")).MainChain().Inner()
		mark, err := c.States(1023).Get()
		require.NoError(t, err)
		head, err := c.Head().Get()
		require.NoError(t, err)
		h := head.Copy()
		h.HashList = mark.HashList
		require.NoError(t, c.Head().Put(h))
		require.NoError(t, b.Commit())
		require.Error(t, appendOne(db))

		r, err := RepairMarks(db)
		require.NoError(t, err)
		require.Empty(t, r.Repaired)
		require.Equal(t, 1, r.Normalized)
		require.Equal(t, 4, check(t, db).Bound)
		require.NoError(t, appendOne(db))
	})

	// A head whose hash list does not replay from the mark before it is
	// left alone
	t.Run("refused", func(t *testing.T) {
		db, kv := chainWithStore(t, 1024)
		v146Shape(t, db, kv)
		b := db.Begin(true)
		c := b.Account(protocol.AccountUrl("foo.acme")).MainChain().Inner()
		head, err := c.Head().Get()
		require.NoError(t, err)
		h := head.Copy()
		h.HashList[7] = make([]byte, 32)
		require.NoError(t, c.Head().Put(h))
		require.NoError(t, b.Commit())

		r, err := RepairMarks(db)
		require.NoError(t, err)
		require.Empty(t, r.Repaired)
		require.Len(t, r.Refused, 1)
	})
}

func hashOf(t *testing.T, db *database.Database) [32]byte {
	b := db.Begin(false)
	defer b.Discard()
	h, err := b.Account(protocol.AccountUrl("foo.acme")).Hash()
	require.NoError(t, err)
	return h
}
