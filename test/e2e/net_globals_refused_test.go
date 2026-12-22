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
	. "gitlab.com/accumulatenetwork/accumulate/test/harness"
	. "gitlab.com/accumulatenetwork/accumulate/test/helpers"
	"gitlab.com/accumulatenetwork/accumulate/test/simulator"
)

// A refused ActivateProtocolVersion does not change the version a BVN runs,
// once the network turns on KourouPatch1. A BVN refuses the transaction when it
// is submitted to it directly, but it had already written the version to the
// pending globals, so the BVN switched at the end of the block anyway and
// reported the switch to the directory. Under v2-kourou without the patch it
// still does, so blocks executed before the patch replay as they did.
func TestRefusedVersionActivationLeavesVersion(t *testing.T) {
	run := func(t *testing.T, patch uint64) bool {
		values := new(core.GlobalValues)
		values.ExecutorVersion = ExecutorVersionV2Kourou
		values.Globals = &NetworkGlobals{KourouPatch: patch}

		sim := NewSim(t,
			simulator.SimpleNetwork(t.Name(), 1, 1),
			simulator.GenesisWith(GenesisTime, values),
		)

		CreditCredits(t, sim.Database("BVN0"), PartitionUrl("BVN0").JoinPath(Operators, "1"), 1e9)

		// VNext is above V2Wallops, which admission refuses before V2Wallops
		// (AIP-061 wire elements), so the activation would not reach the
		// block. V2Starbase does, and is refused there as VNext is on main.
		st := sim.SubmitTxnSuccessfully(MustBuild(t,
			build.Transaction().For(PartitionUrl("BVN0")).
				ActivateProtocolVersion(ExecutorVersionV2Starbase).
				SignWith(PartitionUrl("BVN0"), Operators, "1").Version(1).Timestamp(1).Signer(sim.SignWithNode("BVN0", 0))))

		sim.StepUntil(
			Txn(st.TxID).Fails())
		sim.StepN(10)

		dn := GetAccount[*SystemLedger](t, sim.Database(Directory), DnUrl().JoinPath(Ledger))
		for _, v := range dn.BvnExecutorVersions {
			if v.Version == ExecutorVersionV2Starbase {
				return true
			}
		}
		return false
	}

	t.Run("Patched", func(t *testing.T) {
		require.False(t, run(t, network.KourouPatch1), "the directory recorded a BVN as switched")
	})
	t.Run("Kourou", func(t *testing.T) {
		require.True(t, run(t, 0), "the BVN no longer switches under v2-kourou without the patch")
	})
}
