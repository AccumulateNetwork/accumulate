// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package database

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/values"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// TestExistsAllowMissingMatchesGet checks values.Exists on a raw value that
// allows missing (a transaction's status), in a nested batch: it always
// exists, and leaves every level in the state Get leaves it in, including
// after a parent changes underneath. Exists sends such values to Get.
func TestExistsAllowMissingMatchesGet(t *testing.T) {
	missing := [32]byte{1}
	inRoot := [32]byte{2}
	inMiddle := [32]byte{3}
	status := &protocol.TransactionStatus{Code: errors.Pending}

	// Build two identical trees (root, middle, leaf); probe one with Exists
	// and the other with Get
	type tree struct{ root, middle, leaf *Batch }
	build := func() tree {
		db := OpenInMemory(nil)
		b := db.Begin(true)
		require.NoError(t, b.Transaction2(inRoot).getStatus().Put(status))
		require.NoError(t, b.Commit())

		var x tree
		x.root = db.Begin(true)
		x.middle = x.root.Begin(true)
		require.NoError(t, x.middle.Transaction2(inMiddle).getStatus().Put(status))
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

	same := func(i int, h [32]byte) {
		s1, err := a.leaf.Transaction2(h).getStatus().Get()
		require.NoError(t, err)
		s2, err := b.leaf.Transaction2(h).getStatus().Get()
		require.NoError(t, err)
		require.True(t, s1.Equal(s2), "case %d", i)
	}

	for i, h := range [][32]byte{missing, inRoot, inMiddle} {
		ok, err := values.Exists(a.leaf.Transaction2(h).getStatus())
		require.NoError(t, err)
		require.True(t, ok, "case %d", i)
		_, err = b.leaf.Transaction2(h).getStatus().Get()
		require.NoError(t, err)
		same(i, h)
	}

	// The leaf initialized the missing status to empty, as Get does, so a
	// later write to the middle batch is not seen by the leaf
	for _, x := range []tree{a, b} {
		require.NoError(t, x.middle.Transaction2(missing).getStatus().Put(status))
	}
	same(3, missing)
	s, err := a.leaf.Transaction2(missing).getStatus().Get()
	require.NoError(t, err)
	require.Equal(t, errors.Status(0), s.Code)

	// A fresh leaf sees the write either way
	for _, x := range []*tree{&a, &b} {
		x.leaf.Discard()
		x.leaf = x.middle.Begin(true)
	}
	ok, err := values.Exists(a.leaf.Transaction2(missing).getStatus())
	require.NoError(t, err)
	require.True(t, ok)
	same(4, missing)
	s, err = a.leaf.Transaction2(missing).getStatus().Get()
	require.NoError(t, err)
	require.Equal(t, errors.Pending, s.Code)
}
