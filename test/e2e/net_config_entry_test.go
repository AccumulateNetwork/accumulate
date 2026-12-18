// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package e2e

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core"
	"gitlab.com/accumulatenetwork/accumulate/pkg/build"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/network"
	. "gitlab.com/accumulatenetwork/accumulate/protocol"
	. "gitlab.com/accumulatenetwork/accumulate/test/helpers"
	simulator "gitlab.com/accumulatenetwork/accumulate/test/simulator/compat"
)

// Once the network turns on KourouPatch1, the directory accepts a routing table
// update only as a double-hash entry of one canonical record. Under v2-kourou
// without the patch it still accepts a Factom entry, so blocks executed before
// the patch replay as they did.
func TestConfigEntryCanonicalForm(t *testing.T) {
	run := func(t *testing.T, patch uint64, entry func(*core.GlobalValues) DataEntry) *TransactionStatus {
		g := new(core.GlobalValues)
		g.Globals = new(NetworkGlobals)
		g.Globals.OperatorAcceptThreshold.Set(1, 100) // Use a small number so M = 1
		g.Globals.KourouPatch = patch
		g.ExecutorVersion = ExecutorVersionV2Kourou
		sim := simulator.New(t, 3)
		sim.InitFromGenesisWith(g)
		dn := sim.Partition(Directory)

		signer := simulator.GetAccount[*KeyPage](sim, dn.Executor.Describe.OperatorsPage())
		_, keyEntry, ok := signer.EntryByKey(dn.Executor.Key[32:])
		require.True(t, ok)
		timestamp := keyEntry.GetLastUsedOn()

		g = dn.Globals().Copy()
		g.Routing.Overrides = append(g.Routing.Overrides, RouteOverride{
			Account:   AccountUrl("staking"),
			Partition: Directory,
		})
		st, _ := sim.WaitForTransactions(delivered, sim.MustSubmitAndExecuteBlock(
			MustBuild(t, build.Transaction().
				For(dn.Executor.Describe.NodeUrl(Routing)).
				Body(&WriteData{
					Entry:        entry(g),
					WriteToState: true,
				}).
				SignWith(signer.Url).Version(signer.Version).Timestamp(&timestamp).PrivateKey(dn.Executor.Key)),
		)...)
		return st[0]
	}

	canonical := func(g *core.GlobalValues) DataEntry { return g.FormatRouting() }
	factom := func(g *core.GlobalValues) DataEntry {
		b, err := g.Routing.MarshalBinary()
		require.NoError(t, err)
		return &FactomDataEntryWrapper{FactomDataEntry: FactomDataEntry{AccountId: [32]byte{1}, Data: b}}
	}

	t.Run("Patched", func(t *testing.T) {
		require.NoError(t, run(t, network.KourouPatch1, canonical).AsError(), "canonical")
		st := run(t, network.KourouPatch1, factom)
		require.Error(t, st.AsError(), "factom")
		require.ErrorContains(t, st.AsError(), "invalid")
	})
	t.Run("Kourou", func(t *testing.T) {
		require.NoError(t, run(t, 0, canonical).AsError(), "canonical")
		require.NoError(t, run(t, 0, factom).AsError(), "factom")
	})
}
