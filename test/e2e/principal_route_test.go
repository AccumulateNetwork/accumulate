// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package e2e

import (
	"context"
	"fmt"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core"
	"gitlab.com/accumulatenetwork/accumulate/pkg/api/v3"
	"gitlab.com/accumulatenetwork/accumulate/pkg/build"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/network"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	. "gitlab.com/accumulatenetwork/accumulate/protocol"
	. "gitlab.com/accumulatenetwork/accumulate/test/harness"
	. "gitlab.com/accumulatenetwork/accumulate/test/helpers"
	"gitlab.com/accumulatenetwork/accumulate/test/simulator"
	acctesting "gitlab.com/accumulatenetwork/accumulate/test/testing"
)

// Once the network turns on KourouPatch1, a partition executes a transaction
// only if its principal routes to that partition. Here a deposit to bob is
// sent while bob routes to one partition and arrives after the routing table
// sends bob to another: with the patch it is refused, and bob's balance is
// unchanged. Under v2-kourou without the patch it is executed, so blocks
// executed before the patch replay as they did.
func TestPrincipalRoutesToExecutingPartition(t *testing.T) {
	t.Run("Patched", func(t *testing.T) {
		require.Equal(t, int64(0), depositAcrossRouteChange(t, network.KourouPatch1))
	})
	t.Run("Kourou", func(t *testing.T) {
		require.Equal(t, int64(123), depositAcrossRouteChange(t, 0))
	})
}

// depositAcrossRouteChange returns bob's balance on the partition bob routed to
// when the deposit was sent.
func depositAcrossRouteChange(t *testing.T, patch uint64) int64 {
	var trap bool
	var seen bool
	var bobPart string
	isDeposit := func(msg messaging.Message) bool {
		syn, ok := msg.(*messaging.SyntheticMessage)
		if !ok {
			return false
		}
		seq, ok := syn.Message.(*messaging.SequencedMessage)
		if !ok || !PartitionUrl(bobPart).Equal(seq.Destination) {
			return false
		}
		txn, ok := seq.Message.(*messaging.TransactionMessage)
		return ok && txn.Transaction.Body.Type() == TransactionTypeSyntheticDepositTokens
	}
	capture := func(_ context.Context, env *messaging.Envelope) (bool, error) {
		if !trap {
			return true, nil
		}
		for _, msg := range env.Messages {
			if isDeposit(msg) {
				seen = true
				return false, nil
			}
		}
		return true, nil
	}

	g := new(core.GlobalValues)
	g.ExecutorVersion = ExecutorVersionV2Kourou
	g.Globals = &NetworkGlobals{KourouPatch: patch}
	g.Globals.OperatorAcceptThreshold.Set(1, 100) // Use a small number so M = 1
	sim := NewSim(t,
		simulator.SimpleNetwork(t.Name(), 2, 1),
		simulator.GenesisWith(GenesisTime, g),
		simulator.CaptureDispatchedMessages(capture),
	)

	// Two identities on different partitions
	route := func(u *url.URL) string {
		p, err := sim.S.Router().RouteAccount(u)
		require.NoError(t, err)
		return p
	}
	alice := url.MustParse("alice")
	var bob *url.URL
	for i := 0; bob == nil || route(bob) == route(alice); i++ {
		bob = url.MustParse(fmt.Sprintf("bob%d", i))
	}
	bobPart = route(bob)
	other := "BVN0"
	if bobPart == other {
		other = "BVN1"
	}

	aliceKey := acctesting.GenerateKey(alice)
	bobKey := acctesting.GenerateKey(bob)
	MakeIdentity(t, sim.DatabaseFor(alice), alice, aliceKey[32:])
	CreditCredits(t, sim.DatabaseFor(alice), alice.JoinPath("book", "1"), 1e9)
	MakeAccount(t, sim.DatabaseFor(alice), &TokenAccount{Url: alice.JoinPath("tokens"), TokenUrl: AcmeUrl(), Balance: *big.NewInt(1e9), AccountAuth: AccountAuth{Authorities: []AuthorityEntry{{Url: alice.JoinPath("book")}}}})
	MakeIdentity(t, sim.DatabaseFor(bob), bob, bobKey[32:])
	MakeAccount(t, sim.DatabaseFor(bob), &TokenAccount{Url: bob.JoinPath("tokens"), TokenUrl: AcmeUrl(), AccountAuth: AccountAuth{Authorities: []AuthorityEntry{{Url: bob.JoinPath("book")}}}})

	// Send, and hold the deposit
	trap = true
	sim.BuildAndSubmitTxnSuccessfully(
		build.Transaction().For(alice, "tokens").
			SendTokens(123, 0).To(bob, "tokens").
			SignWith(alice, "book", "1").Version(1).Timestamp(1).PrivateKey(aliceKey))
	sim.StepUntil(True(func(*Harness) bool { return seen }))

	// Route bob elsewhere
	ns, err := sim.S.Services().NetworkStatus(context.Background(), api.NetworkStatusOptions{Partition: Directory})
	require.NoError(t, err)
	update := &core.GlobalValues{ExecutorVersion: ExecutorVersionV2Kourou, Routing: ns.Routing.Copy()}
	update.Routing.AddOverride(bob, other)
	sim.SubmitTxnSuccessfully(MustBuild(t,
		build.Transaction().For(DnUrl().JoinPath(Routing)).
			Body(&WriteData{Entry: update.FormatRouting(), WriteToState: true}).
			SignWith(DnUrl().JoinPath(Operators, "1")).Version(1).Timestamp(1).Signer(sim.SignWithNode(Directory, 0))))
	sim.StepN(20)

	// Let the deposit through, and let it settle
	trap = false
	sim.StepN(50)

	account := GetAccount[*TokenAccount](t, sim.Database(bobPart), bob.JoinPath("tokens"))
	return account.Balance.Int64()
}
