// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package main

import (
	"path/filepath"
	"testing"

	"github.com/FactomProject/factomd/common/entryBlock"
	"github.com/FactomProject/factomd/common/primitives"
	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/internal/logging"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/keyvalue/leveldb"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
	"gitlab.com/accumulatenetwork/accumulate/tools/internal/factom"
)

// A rebuilt Factom transaction, written as factom-db writes it and read back
// through the store conversion folds in, is the same message under the same
// hash, with its delivered status.
func TestFactomDB(t *testing.T) {
	e := entryBlock.NewEntry()
	e.ChainID = primitives.NewHash(make([]byte, 32))
	e.ChainID.(*primitives.Hash)[0] = 0xdf
	e.ExtIDs = []primitives.ByteSlice{{Bytes: []byte("ext")}}
	e.Content = primitives.ByteSlice{Bytes: []byte("content")}
	md := &factom.EntryMetadata{DBlockHeight: 42, DBlockKeyMR: [32]byte{1}, EBlockSequenceNumber: 3, EBlockKeyMR: [32]byte{2}, EntryIndex: 4}

	ft, err := rebuildFactomEntry(e, md)
	require.NoError(t, err)
	h := ft.Transaction.ID().Hash()
	require.Equal(t, h, [32]byte(ft.Transaction.GetHash()))

	dir := filepath.Join(t.TempDir(), "factom.db")
	store, err := leveldb.Open(dir)
	require.NoError(t, err)
	db := database.New(store, logging.Nop{})
	b := db.Begin(true)
	require.NoError(t, ft.put(b))
	require.NoError(t, b.Commit())
	require.NoError(t, db.Close())

	side, err := openSidecar(dir)
	require.NoError(t, err)
	defer func() { _ = side.Close() }()
	b = database.New(side, nil).Begin(false)
	defer b.Discard()

	msg, err := b.Message(h).Main().Get()
	require.NoError(t, err)
	require.Equal(t, h, msg.Hash(), "the message read back hashes to the hash its chain names")

	st, err := b.Transaction2(h).Status().Get()
	require.NoError(t, err)
	require.Equal(t, errors.Delivered, st.Code)
	res, ok := st.Result.(*protocol.WriteDataResult)
	require.True(t, ok)
	want, err := protocol.ComputeFactomEntryHashForAccount(e.ChainID.Bytes(), factom.ConvertEntry(e).Wrap().GetData())
	require.NoError(t, err)
	require.Equal(t, want, res.EntryHash[:])
	lda, err := protocol.LiteDataAddress(e.ChainID.Bytes())
	require.NoError(t, err)
	require.True(t, res.AccountUrl.Equal(lda))
}
