// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package e2e

import (
	"bytes"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/pkg/build"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	. "gitlab.com/accumulatenetwork/accumulate/protocol"
	. "gitlab.com/accumulatenetwork/accumulate/test/harness"
	. "gitlab.com/accumulatenetwork/accumulate/test/helpers"
	"gitlab.com/accumulatenetwork/accumulate/test/simulator"
	acctesting "gitlab.com/accumulatenetwork/accumulate/test/testing"
)

// The principal's authorities are alice's book and a second book whose page
// delegates to alice's book. A transaction held until a directory block is
// accepted by alice's key for alice's book and, while held, rejected by the
// same key for the second book. Alice's page then has signatures for two routes
// that have both decided. From V2Wallops the vote alice's book holds for the
// second book's route is decided by the signature for that route, a reject, on
// every node and every run (AIP-058 section 5). Before V2Wallops it is decided
// as before.
//
// The second book is chosen so that its route sorts after the direct route by
// path hash. Without the route, the vote would be taken from the first path
// by path hash, the direct route's accept, so the test fails if the route is
// not used.
func TestSigPolicyHeldVoteTwoRoutes(t *testing.T) {
	t.Run("Wallops", func(t *testing.T) {
		for i := 0; i < 3; i++ {
			require.Equal(t, VoteTypeReject, sigPolicyHeldVoteTwoRoutes(t, ExecutorVersionV2Wallops, 3))
		}
	})
	t.Run("Starbase", func(t *testing.T) {
		vote := sigPolicyHeldVoteTwoRoutes(t, ExecutorVersionV2Starbase, 1)
		require.Contains(t, []VoteType{VoteTypeAccept, VoteTypeReject}, vote)
	})
}

func sigPolicyHeldVoteTwoRoutes(t *testing.T, version ExecutorVersion, nodes int) VoteType {
	alice := AccountUrl("alice")
	dave := laterRouteIdentity(t)
	aliceKey := acctesting.GenerateKey(alice)
	daveKey := acctesting.GenerateKey(dave)

	sim := NewSim(t,
		simulator.SimpleNetwork(t.Name(), 1, nodes),
		simulator.Genesis(GenesisTime).WithVersion(version),
	)

	MakeIdentity(t, sim.DatabaseFor(alice), alice, aliceKey[32:])
	MakeIdentity(t, sim.DatabaseFor(dave), dave, daveKey[32:])
	CreditCredits(t, sim.DatabaseFor(alice), alice.JoinPath("book", "1"), 1e9)
	UpdateAccount(t, sim.DatabaseFor(dave), dave.JoinPath("book", "1"), func(p *KeyPage) {
		p.CreditBalance = 1e9
		p.AddKeySpec(&KeySpec{Delegate: alice.JoinPath("book")})
	})
	MakeAccount(t, sim.DatabaseFor(alice), &DataAccount{Url: alice.JoinPath("bump")})
	MakeAccount(t, sim.DatabaseFor(alice), &TokenAccount{
		Url: alice.JoinPath("tokens"), TokenUrl: AcmeUrl(), Balance: *big.NewInt(1e9),
		AccountAuth: AccountAuth{Authorities: []AuthorityEntry{{Url: alice.JoinPath("book")}, {Url: dave.JoinPath("book")}}},
	})

	sim.StepUntil(
		DnHeight(1).OnPartition("BVN0"))
	hold := sim.S.BlockIndex(Directory) + 30

	st := sim.BuildAndSubmitSuccessfully(
		build.Transaction().For(alice, "tokens").
			HoldUntil(HoldUntilOptions{MinorBlock: hold}).
			BurnTokens(1, 0).
			SignWith(alice, "book", "1").Version(1).Timestamp(1).PrivateKey(aliceKey))
	sim.StepUntil(
		Txn(st[0].TxID).IsPending(),
		Sig(st[1].TxID).Succeeds())

	rej := sim.SubmitSuccessfully(MustBuild(t,
		build.SignatureForTxID(st[0].TxID).Load(sim.Query()).
			Url(alice, "book", "1").Delegator(dave, "book", "1").
			Version(1).Timestamp(2).PrivateKey(aliceKey).Vote(VoteTypeReject)))
	sim.StepUntil(
		Sig(rej[1].TxID).Succeeds())

	// The vote alice's book holds for dave's route
	var vote VoteType = 99
	View(t, sim.DatabaseFor(alice), func(batch *database.Batch) {
		held, err := batch.Account(PartitionUrl("BVN0").JoinPath(Ledger)).Events().Minor().Votes(hold).Get()
		require.NoError(t, err)
		for _, h := range held {
			if len(h.Delegator) == 1 && h.Delegator[0].Equal(dave.JoinPath("book", "1")) {
				vote = h.Vote
			}
		}
	})
	require.NotEqual(t, VoteType(99), vote, "a vote is held for the second book's route")
	return vote
}

// laterRouteIdentity returns an identity whose page's route sorts after the
// direct route by path hash.
func laterRouteIdentity(t *testing.T) *url.URL {
	direct := (&database.SignatureSetEntry{}).PathHash()
	for _, name := range []string{"dave", "erin", "frank", "grace", "heidi", "ivan"} {
		id := AccountUrl(name)
		h := (&database.SignatureSetEntry{Path: []*url.URL{id.JoinPath("book", "1")}}).PathHash()
		if bytes.Compare(h[:], direct[:]) > 0 {
			return id
		}
	}
	t.Fatal("no candidate route sorts after the direct route")
	return nil
}
