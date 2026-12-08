// Copyright 2025 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package database_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	. "gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/values"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// TestExistsMatchesGet checks that values.Exists on a nested batch answers as
// Get does and leaves the batches in the state Get leaves them in: the same
// result now, and the same result after a parent changes underneath.
func TestExistsMatchesGet(t *testing.T) {
	missing := [32]byte{1}
	inRoot := [32]byte{2}
	inMiddle := [32]byte{3}
	txn := &SigOrTxn{Transaction: &protocol.Transaction{Header: protocol.TransactionHeader{Principal: protocol.AccountUrl("foo")}}}

	// Build two identical trees (root, middle, leaf); probe one with Exists
	// and the other with Get
	type tree struct{ root, middle, leaf *Batch }
	build := func() tree {
		db := OpenInMemory(nil)
		b := db.Begin(true)
		require.NoError(t, b.Transaction2(inRoot).Main().Put(txn))
		require.NoError(t, b.Commit())

		var x tree
		x.root = db.Begin(true)
		x.middle = x.root.Begin(true)
		require.NoError(t, x.middle.Transaction2(inMiddle).Main().Put(txn))
		x.leaf = x.middle.Begin(true)
		return x
	}
	a, b := build(), build()
	defer func() {
		for _, x := range []tree{a, b} {
			x.leaf.Discard()
			x.middle.Discard()
			x.root.Discard()
		}
	}()

	getExists := func(v values.Value[*SigOrTxn]) bool {
		_, err := v.Get()
		if errors.Is(err, errors.NotFound) {
			return false
		}
		require.NoError(t, err)
		return true
	}

	for i, h := range [][32]byte{missing, inRoot, inMiddle} {
		ok, err := values.Exists(a.leaf.Transaction2(h).Main())
		require.NoError(t, err)
		require.Equal(t, getExists(b.leaf.Transaction2(h).Main()), ok, "case %d", i)

		// Status allows missing values
		ok, err = values.Exists(a.leaf.Transaction2(h).Status())
		require.NoError(t, err)
		require.True(t, ok)
		s1, err := a.leaf.Transaction2(h).Status().Get()
		require.NoError(t, err)
		s2, err := b.leaf.Transaction2(h).Status().Get()
		require.NoError(t, err)
		require.True(t, s1.Equal(s2))
	}

	// The probe of a missing value is remembered by every level, as Get's is:
	// a later write to the middle batch is not seen by the leaf
	for _, x := range []tree{a, b} {
		require.NoError(t, x.middle.Transaction2(missing).Main().Put(txn))
	}
	ok, err := values.Exists(a.leaf.Transaction2(missing).Main())
	require.NoError(t, err)
	require.False(t, ok)
	require.False(t, getExists(b.leaf.Transaction2(missing).Main()))
	_, err = a.leaf.Transaction2(missing).Main().Get()
	require.ErrorIs(t, err, errors.NotFound, "Get after Exists sees the remembered miss")

	// A fresh leaf sees the write either way
	for _, x := range []*tree{&a, &b} {
		x.leaf.Discard()
		x.leaf = x.middle.Begin(true)
	}
	ok, err = values.Exists(a.leaf.Transaction2(missing).Main())
	require.NoError(t, err)
	require.True(t, ok)
	require.True(t, getExists(b.leaf.Transaction2(missing).Main()))
}
