// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package e2e

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core"
	"gitlab.com/accumulatenetwork/accumulate/pkg/api/v3"
	"gitlab.com/accumulatenetwork/accumulate/pkg/build"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/network"
	. "gitlab.com/accumulatenetwork/accumulate/protocol"
	. "gitlab.com/accumulatenetwork/accumulate/test/helpers"
	simulator "gitlab.com/accumulatenetwork/accumulate/test/simulator/compat"
)

// A network running v2-kourou turns on KourouPatch1 with a write to the
// directory's globals. The directory and every BVN take the level from the
// following blocks, and none has it before.
func TestKourouPatchActivation(t *testing.T) {
	g := new(core.GlobalValues)
	g.Globals = new(NetworkGlobals)
	g.Globals.OperatorAcceptThreshold.Set(1, 100) // Use a small number so M = 1
	g.ExecutorVersion = ExecutorVersionV2Kourou
	sim := simulator.New(t, 3)
	sim.InitFromGenesisWith(g)
	dn := sim.Partition(Directory)

	// The globals a partition runs under, from that partition
	globalsOf := func(id string) *core.GlobalValues {
		ns, err := sim.S.Services().NetworkStatus(context.Background(), api.NetworkStatusOptions{Partition: id})
		require.NoError(t, err)
		return &core.GlobalValues{Globals: ns.Globals, ExecutorVersion: ns.ExecutorVersion}
	}
	parts := []string{Directory, "BVN0", "BVN1", "BVN2"}

	for _, id := range parts {
		require.False(t, globalsOf(id).KourouPatchEnabled(network.KourouPatch1), "%s has the patch before the write", id)
	}

	signer := simulator.GetAccount[*KeyPage](sim, dn.Executor.Describe.OperatorsPage())
	_, keyEntry, ok := signer.EntryByKey(dn.Executor.Key[32:])
	require.True(t, ok)
	timestamp := keyEntry.GetLastUsedOn()

	// Write the directory's globals and report whether the write succeeded
	writeGlobals := func(g *core.GlobalValues) bool {
		t.Helper()
		timestamp++
		ts := timestamp
		st, _ := sim.WaitForTransactions(delivered, sim.MustSubmitAndExecuteBlock(
			MustBuild(t, build.Transaction().
				For(dn.Executor.Describe.NodeUrl(Globals)).
				Body(&WriteData{
					Entry:        g.FormatGlobals(),
					WriteToState: true,
				}).
				SignWith(signer.Url).Version(signer.Version).Timestamp(&ts).PrivateKey(dn.Executor.Key)),
		)...)
		for _, st := range st {
			if st.Failed() {
				return false
			}
		}
		return true
	}

	// Before the level is on, a write that leaves it out is taken as before
	g = dn.Globals().Copy()
	g.Globals.KourouPatch = 0
	require.True(t, writeGlobals(g), "a write without the level was refused before the patch")

	g = dn.Globals().Copy()
	g.Globals.KourouPatch = network.KourouPatch1
	require.True(t, writeGlobals(g), "the write that turns the patch on failed")

	// Give it a few blocks for the DN to send its anchor
	sim.ExecuteBlocks(10)

	for _, id := range parts {
		g := globalsOf(id)
		require.Equal(t, ExecutorVersionV2Kourou, g.ExecutorVersion, "%s changed version", id)
		require.True(t, g.KourouPatchEnabled(network.KourouPatch1), "%s does not have the patch", id)

		// And the partition's own globals account records it
		account := GetAccount[*DataAccount](t, sim.S.Database(id), PartitionUrl(id).JoinPath(Globals))
		stored := new(core.GlobalValues)
		require.NoError(t, stored.ParseGlobals(account.Entry))
		require.Equal(t, uint64(network.KourouPatch1), stored.Globals.KourouPatch, "%s globals account", id)
	}
}

// Once KourouPatch1 is on, a write to the directory's globals cannot lower the
// level, either by naming a lower one or by leaving the field out as tooling
// that predates it does. Every partition keeps the level and the directory's
// globals account keeps the value it had.
func TestKourouPatchCannotBeLowered(t *testing.T) {
	g := new(core.GlobalValues)
	g.Globals = new(NetworkGlobals)
	g.Globals.OperatorAcceptThreshold.Set(1, 100) // Use a small number so M = 1
	g.Globals.KourouPatch = network.KourouPatch1
	g.ExecutorVersion = ExecutorVersionV2Kourou
	sim := simulator.New(t, 3)
	sim.InitFromGenesisWith(g)
	dn := sim.Partition(Directory)

	signer := simulator.GetAccount[*KeyPage](sim, dn.Executor.Describe.OperatorsPage())
	_, keyEntry, ok := signer.EntryByKey(dn.Executor.Key[32:])
	require.True(t, ok)
	timestamp := keyEntry.GetLastUsedOn()

	writeGlobals := func(level uint64) *TransactionStatus {
		t.Helper()
		g := dn.Globals().Copy()
		g.Globals.KourouPatch = level
		g.Globals.ValidatorAcceptThreshold.Set(1, 100) // A change an update might carry
		timestamp++
		ts := timestamp
		st, _ := sim.WaitForTransactions(delivered, sim.MustSubmitAndExecuteBlock(
			MustBuild(t, build.Transaction().
				For(dn.Executor.Describe.NodeUrl(Globals)).
				Body(&WriteData{
					Entry:        g.FormatGlobals(),
					WriteToState: true,
				}).
				SignWith(signer.Url).Version(signer.Version).Timestamp(&ts).PrivateKey(dn.Executor.Key)),
		)...)
		require.NotEmpty(t, st)
		sim.ExecuteBlocks(10)
		return st[0]
	}

	levelOf := func() uint64 {
		t.Helper()
		account := GetAccount[*DataAccount](t, sim.S.Database(Directory), DnUrl().JoinPath(Globals))
		stored := new(core.GlobalValues)
		require.NoError(t, stored.ParseGlobals(account.Entry))
		return stored.Globals.KourouPatch
	}
	parts := []string{Directory, "BVN0", "BVN1", "BVN2"}
	requireLevel := func(level uint64) {
		t.Helper()
		require.Equal(t, level, levelOf(), "directory globals account")
		for _, id := range parts {
			ns, err := sim.S.Services().NetworkStatus(context.Background(), api.NetworkStatusOptions{Partition: id})
			require.NoError(t, err)
			require.Equal(t, level, ns.Globals.KourouPatch, "%s level", id)
		}
	}

	// A write that leaves the level out, as older tooling does, is refused
	st := writeGlobals(0)
	require.True(t, st.Failed(), "a write without the level was accepted")
	require.ErrorContains(t, st.AsError(), "cannot lower the KourouPatch level")
	requireLevel(network.KourouPatch1)

	// A write that keeps the level is taken
	require.False(t, writeGlobals(network.KourouPatch1).Failed(), "a write that keeps the level was refused")
	requireLevel(network.KourouPatch1)

	// A write that names a lower level is refused
	require.False(t, writeGlobals(2).Failed(), "raising the level was refused")
	requireLevel(2)
	st = writeGlobals(network.KourouPatch1)
	require.True(t, st.Failed(), "a write that lowers the level was accepted")
	requireLevel(2)
}
