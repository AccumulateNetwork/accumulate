// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package main

import (
	"crypto/sha256"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/keyvalue/memory"
)

// The filter must never rule out a key the sidecar holds: with it, the
// sidecar answers exactly as without. It is refused once the sidecar changes.
func TestSidecarKeyFilter(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sidecar.db")
	db, err := leveldb.OpenFile(dir, nil)
	require.NoError(t, err)

	// Real record keys, as the sidecar holds them: by hash
	scratch := database.New(memory.New(nil), nil).Begin(false)
	defer scratch.Discard()
	var held, absent [][32]byte
	for i := 0; i < 1000; i++ {
		h := sha256.Sum256([]byte{byte(i), byte(i >> 8)})
		held = append(held, scratch.Message(h).Main().Key().Hash())
		a := sha256.Sum256([]byte{byte(i), byte(i >> 8), 1})
		absent = append(absent, scratch.Message(a).Main().Key().Hash())
	}
	for _, k := range held {
		require.NoError(t, db.Put(k[:], []byte("value"), nil))
	}
	require.NoError(t, db.Close())

	f, err := buildKeyFilter(dir, nil)
	require.NoError(t, err)
	require.EqualValues(t, len(held), f.n)

	path := filepath.Join(t.TempDir(), "sidecar.bloom")
	file, err := os.Create(path)
	require.NoError(t, err)
	require.NoError(t, f.write(file))
	require.NoError(t, file.Close())
	f, err = loadKeyFilter(path, dir)
	require.NoError(t, err)

	for _, k := range held {
		require.True(t, f.mayHold(k[:]), "the filter ruled out a key the sidecar holds")
	}
	var passed int
	for _, k := range absent {
		if f.mayHold(k[:]) {
			passed++
		}
	}
	require.Less(t, passed, 5, "the filter should rule out nearly every key the sidecar lacks")

	// Through the store: a held record is read, an absent one is ruled out
	side, err := openSidecar(dir)
	require.NoError(t, err)
	side.filter = f
	sdb := database.New(side, nil)
	b := sdb.Begin(false)
	h := sha256.Sum256([]byte{0, 0})
	_, err = b.Message(h).Main().Get()
	require.Error(t, err) // "value" does not decode as a message, but it was read
	require.EqualValues(t, 1, side.hits.Load())
	ruled := side.ruled.Load()
	a := sha256.Sum256([]byte{0, 0, 1})
	_, err = b.Message(a).Main().Get()
	require.Error(t, err)
	require.Greater(t, side.ruled.Load(), ruled, "an absent record is ruled out")
	require.EqualValues(t, 1, side.hits.Load(), "and not read")
	b.Discard()
	require.NoError(t, side.Close())

	// A changed sidecar refuses the filter
	db, err = leveldb.OpenFile(dir, nil)
	require.NoError(t, err)
	require.NoError(t, db.Put(absent[0][:], []byte("value"), nil))
	require.NoError(t, db.CompactRange(util.Range{}))
	require.NoError(t, db.Close())
	_, err = loadKeyFilter(path, dir)
	require.ErrorContains(t, err, "build the filter again")
}
