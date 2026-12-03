// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package main

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/keyvalue/memory"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/record"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// TestSidecarSupplies pins the key shapes the sidecar may answer for against
// the keys the model really uses: a record key is built by the model, so a
// shape test written by hand could pass while the model's keys differ.
func TestSidecarSupplies(t *testing.T) {
	seen := map[string]bool{}
	kv := memory.New(nil)
	db := database.New(kv, nil)
	b := db.Begin(true)
	defer b.Discard()

	u := protocol.AccountUrl("foo.acme")
	h := [32]byte{1}
	keys := map[string]struct {
		key  *record.Key
		want bool
	}{
		"message":      {b.Message(h).Main().Key(), true},
		"txn status":   {b.Transaction(h[:]).Status().Key(), true},
		"mark point":   {b.Account(u).MainChain().Inner().States(255).Key(), true},
		"chain head":   {b.Account(u).MainChain().Inner().Head().Key(), false},
		"main state":   {b.Account(u).Main().Key(), false},
		"block ledger": {b.Account(protocol.DnUrl().JoinPath(protocol.Ledger, "42")).Main().Key(), false},
	}
	for name, c := range keys {
		require.Equal(t, c.want, sidecarSupplies(c.key), "%s: %v", name, c.key)
		seen[name] = true
	}
	require.Len(t, seen, len(keys))
}
