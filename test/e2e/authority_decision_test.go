// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package e2e

import (
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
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

// Once the network turns on KourouPatch1, an authority's vote records the
// state of the page that decided it: version, key count, thresholds and the
// signatures counted. The vote stays on the principal's signature chain after
// delivery. Under v2-kourou without the patch the vote is unchanged, so blocks
// executed before the patch replay as they did.
func TestAuthorityVoteRecordsDecision(t *testing.T) {
	t.Run("Patched", func(t *testing.T) {
		d, sigs := authorityDecisionAfterDelivery(t, network.KourouPatch1)
		require.NotNil(t, d)
		require.Equal(t, uint64(1), d.SignerVersion)
		require.Equal(t, uint64(3), d.KeyCount)
		require.Equal(t, uint64(2), d.AcceptThreshold)
		require.Zero(t, d.RejectThreshold)
		require.Zero(t, d.ResponseThreshold)
		require.ElementsMatch(t, sigs, d.Signatures)
	})
	t.Run("Kourou", func(t *testing.T) {
		d, _ := authorityDecisionAfterDelivery(t, 0)
		require.Nil(t, d)
	})
}

// authorityDecisionAfterDelivery delivers a transaction signed by two of three
// keys and returns the Decision of the authority signature recorded on the
// principal's signature chain, and the hashes of the two key signatures.
func authorityDecisionAfterDelivery(t *testing.T, patch uint64) (*AuthorityDecision, [][32]byte) {
	alice := url.MustParse("alice")
	k1 := acctesting.GenerateKey(alice, 1)
	k2 := acctesting.GenerateKey(alice, 2)
	k3 := acctesting.GenerateKey(alice, 3)

	sim := NewSim(t,
		simulator.SimpleNetwork(t.Name(), 1, 1),
		simulator.GenesisWith(GenesisTime, &core.GlobalValues{
			ExecutorVersion: ExecutorVersionV2Kourou,
			Globals:         &NetworkGlobals{KourouPatch: patch},
		}),
	)
	MakeIdentity(t, sim.DatabaseFor(alice), alice, k1[32:], k2[32:], k3[32:])
	UpdateAccount(t, sim.DatabaseFor(alice), alice.JoinPath("book", "1"), func(p *KeyPage) {
		p.CreditBalance = 1e9
		p.AcceptThreshold = 2
	})
	MakeAccount(t, sim.DatabaseFor(alice), &TokenAccount{Url: alice.JoinPath("tokens"), TokenUrl: AcmeUrl(), Balance: *big.NewInt(1e9)})

	st := sim.BuildAndSubmitSuccessfully(
		build.Transaction().For(alice, "tokens").
			BurnTokens(1, 0).
			SignWith(alice, "book", "1").Version(1).Timestamp(1).PrivateKey(k1).
			SignWith(alice, "book", "1").Version(1).Timestamp(1).PrivateKey(k2))
	sim.StepUntil(
		Txn(st[0].TxID).Succeeds())

	var sigs [][32]byte
	for _, s := range st[1:] {
		sigs = append(sigs, s.TxID.Hash())
	}

	var decision *AuthorityDecision
	var found bool
	View(t, sim.DatabaseFor(alice), func(batch *database.Batch) {
		history, err := batch.AccountTransaction(st[0].TxID).History().Get()
		require.NoError(t, err)
		chain := batch.Account(st[0].TxID.Account()).SignatureChain()
		for _, index := range history {
			hash, err := chain.Entry(int64(index))
			require.NoError(t, err)
			msg, err := batch.Message2(hash).Main().Get()
			require.NoError(t, err)
			sig, ok := msg.(*messaging.SignatureMessage)
			if !ok {
				continue
			}
			if auth, ok := sig.Signature.(*AuthoritySignature); ok {
				require.False(t, found, "one authority signature")
				found = true
				decision = auth.Decision
			}
		}
	})
	require.True(t, found, "the authority signature is on the principal's signature chain")
	return decision, sigs
}
