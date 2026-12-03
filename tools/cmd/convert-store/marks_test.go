// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package main

import (
	"crypto/sha256"
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/keyvalue/memory"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// chainWith writes n entries to a chain the way the executor does and
// returns the database and the chain's name for the check.
func chainWith(t *testing.T, n int) *database.Database {
	db, _ := chainWithStore(t, n)
	return db
}

func chainWithStore(t *testing.T, n int) (*database.Database, *memory.Database) {
	kv := memory.New(nil)
	db := database.New(kv, nil)
	b := db.Begin(true)
	a := b.Account(protocol.AccountUrl("foo.acme"))
	require.NoError(t, a.Main().Put(&protocol.LiteIdentity{Url: protocol.AccountUrl("foo.acme")}))
	c := a.MainChain()
	_, err := c.Get() // Registers the chain with the account
	require.NoError(t, err)
	for i := 0; i < n; i++ {
		var x [8]byte
		binary.BigEndian.PutUint64(x[:], uint64(i))
		h := sha256.Sum256(x[:])
		require.NoError(t, c.Inner().AddEntry(h[:], false))
	}
	require.NoError(t, b.UpdateBPT())
	require.NoError(t, b.Commit())
	return db, kv
}

func check(t *testing.T, db *database.Database) *MarkCheck {
	b := db.Begin(false)
	defer b.Discard()
	r := new(MarkCheck)
	c := b.Account(protocol.AccountUrl("foo.acme")).MainChain().Inner()
	require.NoError(t, checkChainMarks(c, "main", r))
	return r
}

func TestCheckMarks(t *testing.T) {
	// 1000 entries at 256 a set: three mark points and an open set of 232
	t.Run("intact", func(t *testing.T) {
		r := check(t, chainWith(t, 1000))
		require.Equal(t, 3, r.Marks)
		require.Equal(t, 3, r.Bound)
		require.Empty(t, r.Broken)
		require.Empty(t, r.Unbound)
	})

	// A chain that ends on a boundary: its last mark point is its head
	t.Run("boundary", func(t *testing.T) {
		r := check(t, chainWith(t, 1024))
		require.Equal(t, 4, r.Marks)
		require.Equal(t, 4, r.Bound, "%v", r)
		require.Empty(t, r.Broken)
	})

	// A mark point whose pending list was altered (a wrong record folded in)
	t.Run("tampered", func(t *testing.T) {
		db := chainWith(t, 1000)
		b := db.Begin(true)
		c := b.Account(protocol.AccountUrl("foo.acme")).MainChain().Inner()
		st, err := c.States(511).Get()
		require.NoError(t, err)
		st = st.Copy()
		st.Pending[len(st.Pending)-1] = make([]byte, 32)
		require.NoError(t, c.States(511).Put(st))
		require.NoError(t, b.Commit())

		r := check(t, db)
		require.NotEmpty(t, r.Broken, "%v", r)
		require.Less(t, r.Bound, 3)
	})

	// A missing mark point leaves the ones before it unbound
	t.Run("gap", func(t *testing.T) {
		db, kv := chainWithStore(t, 1000)
		b := db.Begin(false)
		key := b.Account(protocol.AccountUrl("foo.acme")).MainChain().Inner().States(511).Key()
		b.Discard()
		cs := kv.Begin(nil, true)
		require.NoError(t, cs.Delete(key))
		require.NoError(t, cs.Commit())

		r := check(t, db)
		require.Empty(t, r.Broken, "%v", r)
		require.Equal(t, 1, r.Missing)
		require.Equal(t, []string{"main mark 255"}, r.Unbound)
		require.Equal(t, 1, r.Bound)
	})
}
