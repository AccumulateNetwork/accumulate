// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package e2e

import (
	"math/big"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/bootstrap/nodestate"
	"gitlab.com/accumulatenetwork/accumulate/pkg/build"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	. "gitlab.com/accumulatenetwork/accumulate/protocol"
	. "gitlab.com/accumulatenetwork/accumulate/test/harness"
	. "gitlab.com/accumulatenetwork/accumulate/test/helpers"
	"gitlab.com/accumulatenetwork/accumulate/test/simulator"
	acctesting "gitlab.com/accumulatenetwork/accumulate/test/testing"
)

// TestASoleValidatorRestartedResumes: a BVN with one validator restarts
// gracefully, from its own store, and runs the production join. It
// has no peer: nobody can serve it a state or sign an anchor it does not sign
// itself. It holds every signature its partition needs, so it resumes from
// its own committed block, and the partition produces blocks again.
//
// Without the sole-validator exit the join looks for peers for ever ("No peer
// could say which block the partition is at"), and the node stays collecting.
func TestASoleValidatorRestartedResumes(t *testing.T) {
	alice := url.MustParse("alice")
	bob := url.MustParse("bob")
	aliceKey := acctesting.GenerateKey(alice)

	sim := NewSim(t,
		simulator.SimpleNetwork(t.Name(), 1, 1),
		simulator.Genesis(GenesisTime),
		simulator.IgnoreDeliverResults(),
		simulator.IgnoreCommitResults(),
	)
	sim.SetRoute(alice, "BVN0")
	sim.SetRoute(bob, "BVN0")
	MakeIdentity(t, sim.DatabaseFor(alice), alice, aliceKey[32:])
	CreditCredits(t, sim.DatabaseFor(alice), alice.JoinPath("book", "1"), 1e9)
	MakeAccount(t, sim.DatabaseFor(alice), &TokenAccount{Url: alice.JoinPath("tokens"), TokenUrl: AcmeUrl()})
	CreditTokens(t, sim.DatabaseFor(alice), alice.JoinPath("tokens"), big.NewInt(100000))
	MakeIdentity(t, sim.DatabaseFor(bob), bob, acctesting.GenerateKey(bob)[32:])
	MakeAccount(t, sim.DatabaseFor(bob), &TokenAccount{Url: bob.JoinPath("tokens"), TokenUrl: AcmeUrl()})

	var ts uint64
	send := func() {
		t.Helper()
		ts++
		st := sim.BuildAndSubmitTxnSuccessfully(
			build.Transaction().For(alice, "tokens").
				SendTokens(1, 0).To(bob, "tokens").
				SignWith(alice, "book", "1").Version(1).Timestamp(ts).PrivateKey(aliceKey))
		sim.StepUntil(Txn(st.TxID).Succeeds(), Txn(st.TxID).Produced().Succeeds())
	}
	for i := 0; i < 3; i++ {
		send()
	}
	sim.StepN(10)

	bvn0 := sim.S.Partition("BVN0")
	part := PartitionUrl("BVN0")
	before := partitionBlock(t, bvn0.NodeDatabase(0), part)
	require.Greater(t, before, uint64(GenesisBlock), "precondition: the validator executed a block of its own")

	// The sole validator restarts and joins. It must take the exit that
	// resumes from its own block: there is no peer to join from.
	sole := []restartTarget{{"BVN0", bvn0, 0}}
	bvn0.RestartNode(0)
	require.True(t, bvn0.Joining(0))
	exits := joinRestarted(t, sim, sole, 20*time.Second, nil)
	require.True(t, exits[0], "the sole validator did not resume from its own block")
	require.Equal(t, nodestate.StateActive, bvn0.NodeJoinState(0).Machine().State(), "the sole validator is not ACTIVE")

	// It produces blocks again.
	for i := 0; i < 3; i++ {
		send()
	}
	sim.StepN(10)
	require.Greater(t, partitionBlock(t, bvn0.NodeDatabase(0), part), before, "the sole validator produced no block after the restart")
}
