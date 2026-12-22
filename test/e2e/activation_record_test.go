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
	. "gitlab.com/accumulatenetwork/accumulate/test/harness"
	. "gitlab.com/accumulatenetwork/accumulate/test/helpers"
	"gitlab.com/accumulatenetwork/accumulate/test/simulator"
)

var activationParts = []string{Directory, "BVN0", "BVN1"}

func activationsOf(t *testing.T, sim *Sim, id string) (*SystemLedger, []*ExecutorActivation) {
	ledger := GetAccount[*SystemLedger](t, sim.Database(id), PartitionUrl(id).JoinPath(Ledger))
	return ledger, ledger.Activations
}

func activationSim(t *testing.T, patch uint64) *Sim {
	g := new(core.GlobalValues)
	g.ExecutorVersion = ExecutorVersionV2Kourou
	g.Globals = &NetworkGlobals{KourouPatch: patch}
	g.Globals.OperatorAcceptThreshold.Set(1, 100) // Use a small number so M = 1
	return NewSim(t,
		simulator.SimpleNetwork(t.Name(), 2, 1),
		simulator.GenesisWith(GenesisTime, g),
	)
}

func activateVNext(t *testing.T, sim *Sim) {
	st := sim.SubmitTxnSuccessfully(MustBuild(t,
		build.Transaction().For(DnUrl()).
			ActivateProtocolVersion(ExecutorVersionVNext).
			SignWith(DnUrl(), Operators, "1").Version(1).Timestamp(2).Signer(sim.SignWithNode(Directory, 0))))
	sim.StepUntil(
		Txn(st.TxID).Succeeds())
	sim.StepN(10)
}

// Once the network turns on KourouPatch1, each partition's system ledger lists
// every change of the executor version or the KourouPatch level, with the
// first block executed under it, starting with the switch that turns the patch
// on. Under v2-kourou without the patch nothing is recorded, not even a
// version activation, so blocks executed before the patch replay as they did.
func TestActivationsRecordedInLedger(t *testing.T) {
	t.Run("Patched", func(t *testing.T) {
		sim := activationSim(t, 0)

		// Turn the patch on with a write to the directory's globals
		ns, err := sim.S.Services().NetworkStatus(context.Background(), api.NetworkStatusOptions{Partition: Directory})
		require.NoError(t, err)
		g := &core.GlobalValues{ExecutorVersion: ExecutorVersionV2Kourou, Globals: ns.Globals.Copy()}
		g.Globals.KourouPatch = network.KourouPatch1
		st := sim.SubmitTxnSuccessfully(MustBuild(t,
			build.Transaction().For(DnUrl().JoinPath(Globals)).
				Body(&WriteData{Entry: g.FormatGlobals(), WriteToState: true}).
				SignWith(DnUrl(), Operators, "1").Version(1).Timestamp(1).Signer(sim.SignWithNode(Directory, 0))))
		sim.StepUntil(
			Txn(st.TxID).Succeeds())
		sim.StepN(10)

		first := map[string]uint64{}
		for _, id := range activationParts {
			ledger, acts := activationsOf(t, sim, id)
			require.Len(t, acts, 1, id)
			require.Equal(t, ExecutorVersionV2Kourou, acts[0].Version, id)
			require.Equal(t, uint64(network.KourouPatch1), acts[0].KourouPatch, id)
			require.NotZero(t, acts[0].BlockIndex, id)
			require.LessOrEqual(t, acts[0].BlockIndex, ledger.Index, id)
			first[id] = acts[0].BlockIndex
		}

		// Then a version activation is recorded after it
		activateVNext(t, sim)
		for _, id := range activationParts {
			ledger, acts := activationsOf(t, sim, id)
			require.Len(t, acts, 2, id)
			require.Equal(t, ExecutorVersionVNext, acts[1].Version, id)
			require.Equal(t, uint64(network.KourouPatch1), acts[1].KourouPatch, id)
			require.Greater(t, acts[1].BlockIndex, first[id], id)
			require.LessOrEqual(t, acts[1].BlockIndex, ledger.Index, id)
			require.Equal(t, ExecutorVersionVNext, ledger.ExecutorVersion, id)
		}
	})

	t.Run("Kourou", func(t *testing.T) {
		sim := activationSim(t, 0)
		activateVNext(t, sim)
		for _, id := range activationParts {
			ledger, acts := activationsOf(t, sim, id)
			require.Equal(t, ExecutorVersionVNext, ledger.ExecutorVersion, id)
			require.Empty(t, acts, id)
		}
	})
}
