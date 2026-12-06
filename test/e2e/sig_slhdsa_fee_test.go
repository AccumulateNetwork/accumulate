// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package e2e

import (
	"crypto/sha256"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/pkg/build"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	. "gitlab.com/accumulatenetwork/accumulate/protocol"
	. "gitlab.com/accumulatenetwork/accumulate/test/harness"
	. "gitlab.com/accumulatenetwork/accumulate/test/helpers"
	acctesting "gitlab.com/accumulatenetwork/accumulate/test/testing"
)

// From V2 Wallops, validation checks the full post-quantum signature fee: a
// signer with credits between 1 and 116 units is refused for an
// SLH-DSA-SHAKE-256s signature (fee 117 units or more).
func TestSLHDSAValidationChecksFullFee(t *testing.T) {
	alice := AccountUrl("alice")

	refused := func(sts []*TransactionStatus) bool {
		for _, st := range sts {
			if st.Error != nil && st.Code == errors.InsufficientCredits {
				return true
			}
		}
		return false
	}

	for _, credits := range []uint64{1, 5, 116} {
		t.Run("SLH-DSA refused", func(t *testing.T) {
			sim := mldsa87Sim(t, ExecutorVersionV2Wallops)
			key := slhdsaKey(t, "alice")
			pk, _ := key.GetPublicKey()
			MakeIdentity(t, sim.DatabaseFor(alice), alice)
			MakeAccount(t, sim.DatabaseFor(alice), &TokenAccount{Url: alice.JoinPath("tokens"), TokenUrl: AcmeUrl(), Balance: *big.NewInt(1e15)})
			UpdateAccount(t, sim.DatabaseFor(alice), alice.JoinPath("book", "1"), func(p *KeyPage) {
				h := sha256.Sum256(pk)
				p.AddKeySpec(&KeySpec{PublicKeyHash: h[:]})
			})
			CreditCredits(t, sim.DatabaseFor(alice), alice.JoinPath("book", "1"), credits)

			env := MustBuild(t, build.Transaction().For(alice, "tokens").
				BurnTokens(1, AcmePrecisionPower).
				SignWith(alice, "book", "1").Version(1).Timestamp(1).PrivateKey(key))
			sts, _ := sim.S.Submit(env)
			require.True(t, refused(sts), "credits=%d: %v", credits, sts)
		})
	}

	t.Run("Classical unchanged", func(t *testing.T) {
		sim := mldsa87Sim(t, ExecutorVersionV2Wallops)
		edKey := acctesting.GenerateKey(alice)
		MakeIdentity(t, sim.DatabaseFor(alice), alice, edKey[32:])
		MakeAccount(t, sim.DatabaseFor(alice), &TokenAccount{Url: alice.JoinPath("tokens"), TokenUrl: AcmeUrl(), Balance: *big.NewInt(1e15)})
		CreditCredits(t, sim.DatabaseFor(alice), alice.JoinPath("book", "1"), 5)

		env := MustBuild(t, build.Transaction().For(alice, "tokens").
			BurnTokens(1, AcmePrecisionPower).
			SignWith(alice, "book", "1").Version(1).Timestamp(1).PrivateKey(edKey))
		sts, _ := sim.S.Submit(env)
		require.False(t, refused(sts), "%v", sts)
	})

	t.Run("Before Wallops", func(t *testing.T) {
		sim := mldsa87Sim(t, ExecutorVersionV2Starbase)
		edKey := acctesting.GenerateKey(alice)
		MakeIdentity(t, sim.DatabaseFor(alice), alice, edKey[32:])
		MakeAccount(t, sim.DatabaseFor(alice), &TokenAccount{Url: alice.JoinPath("tokens"), TokenUrl: AcmeUrl(), Balance: *big.NewInt(1e15)})
		CreditCredits(t, sim.DatabaseFor(alice), alice.JoinPath("book", "1"), 5)

		env := MustBuild(t, build.Transaction().For(alice, "tokens").
			BurnTokens(1, AcmePrecisionPower).
			SignWith(alice, "book", "1").Version(1).Timestamp(1).PrivateKey(edKey))
		sts, _ := sim.S.Submit(env)
		require.False(t, refused(sts), "%v", sts)
	})
}
