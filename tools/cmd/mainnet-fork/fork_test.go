// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package main

import (
	"crypto/ed25519"
	"crypto/sha256"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
	"gitlab.com/accumulatenetwork/accumulate/test/harness"
	"gitlab.com/accumulatenetwork/accumulate/test/simulator"
)

func forkKeys(n int) [][]byte {
	var keys [][]byte
	for i := 0; i < n; i++ {
		seed := sha256.Sum256([]byte{'f', 'o', 'r', 'k', byte(i)})
		keys = append(keys, ed25519.NewKeyFromSeed(seed[:]).Public().(ed25519.PublicKey))
	}
	return keys
}

func loadGlobals(t *testing.T, batch *database.Batch, partition string) *core.GlobalValues {
	t.Helper()
	g := new(core.GlobalValues)
	require.NoError(t, g.Load(protocol.PartitionUrl(partition), func(u *url.URL, target interface{}) error {
		return batch.Account(u).Main().GetAs(target)
	}))
	return g
}

// Every partition's store, munged with the same fork, agrees on the new
// validator set, carries the new name and version, and keeps only the fork's
// keys on its operator page. Nothing of the old set is left.
func TestForkEveryPartition(t *testing.T) {
	sim := harness.NewSim(t,
		simulator.SimpleNetwork(t.Name(), 1, 1),
		simulator.Genesis(harness.GenesisTime),
	)
	sim.StepN(10)

	keys := forkKeys(2)
	f := &Fork{NetworkName: "MainNetFork1", Validators: keys}

	var parts []string
	{
		batch := sim.S.Database(protocol.Directory).Begin(false)
		g := loadGlobals(t, batch, protocol.Directory)
		batch.Discard()
		for _, p := range g.Network.Partitions {
			parts = append(parts, p.ID)
		}
	}
	require.Len(t, parts, 2)

	for _, part := range parts {
		db := sim.S.Database(part)
		batch := db.Begin(true)
		before := loadGlobals(t, batch, part)
		r, err := Apply(batch, part, f)
		require.NoError(t, err, part)
		require.NoError(t, batch.Commit())
		require.NotEqual(t, r.OldRoot, r.NewRoot, "%s: the BPT root did not change", part)
		require.Equal(t, before.Network.Version+1, r.NewVersion)

		batch = db.Begin(false)
		after := loadGlobals(t, batch, part)
		require.Equal(t, "MainNetFork1", after.Network.NetworkName)
		require.Len(t, after.Network.Validators, len(keys))
		for _, k := range keys {
			_, v, ok := after.Network.ValidatorByKey(k)
			require.True(t, ok, "%s: a fork validator is missing", part)
			require.Len(t, v.Partitions, len(parts))
			for _, p := range v.Partitions {
				require.True(t, p.Active)
			}
		}
		for _, v := range before.Network.Validators {
			_, _, ok := after.Network.ValidatorByKey(v.PublicKey)
			require.False(t, ok, "%s: an old validator survived", part)
		}

		var page *protocol.KeyPage
		require.NoError(t, batch.Account(protocol.FormatKeyPageUrl(protocol.PartitionUrl(part).JoinPath(protocol.Operators), 0)).Main().GetAs(&page))
		require.Len(t, page.Keys, len(keys))
		for _, k := range keys {
			h := sha256.Sum256(k)
			_, _, ok := page.EntryByKeyHash(h[:])
			require.True(t, ok, "%s: a fork key is missing from the operator page", part)
		}
		require.Equal(t, after.Globals.OperatorAcceptThreshold.Threshold(len(keys)), page.AcceptThreshold)

		// The root the tool reported is the one the store now holds.
		root, err := batch.GetBptRootHash()
		require.NoError(t, err)
		require.Equal(t, r.NewRoot, root)
		batch.Discard()
	}
}

func TestForkRefuses(t *testing.T) {
	sim := harness.NewSim(t,
		simulator.SimpleNetwork(t.Name(), 1, 1),
		simulator.Genesis(harness.GenesisTime),
	)
	sim.StepN(3)
	keys := forkKeys(1)

	cases := map[string]*Fork{
		"no name":        {Validators: keys},
		"well-known":     {NetworkName: "MainNet", Validators: keys},
		"no keys":        {NetworkName: "Fork"},
		"short key":      {NetworkName: "Fork", Validators: [][]byte{{1, 2, 3}}},
		"duplicate keys": {NetworkName: "Fork", Validators: [][]byte{keys[0], keys[0]}},
	}
	for name, f := range cases {
		t.Run(name, func(t *testing.T) {
			batch := sim.S.Database(protocol.Directory).Begin(true)
			defer batch.Discard()
			_, err := Apply(batch, protocol.Directory, f)
			require.Error(t, err)
		})
	}

	// The Directory's store does not hold BVN0's ledger.
	batch := sim.S.Database(protocol.Directory).Begin(true)
	defer batch.Discard()
	_, err := Apply(batch, "BVN0", &Fork{NetworkName: "Fork", Validators: keys})
	require.ErrorContains(t, err, "ledger")
}
