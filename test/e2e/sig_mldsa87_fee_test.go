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
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/address"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	. "gitlab.com/accumulatenetwork/accumulate/protocol"
	. "gitlab.com/accumulatenetwork/accumulate/test/harness"
	. "gitlab.com/accumulatenetwork/accumulate/test/helpers"
	acctesting "gitlab.com/accumulatenetwork/accumulate/test/testing"
)

// From V2 Starbase, validation checks the full post-quantum signature fee: a
// signer with credits between 1 and 28 units is refused for an ML-DSA-87
// signature.
func TestMLDSA87ValidationChecksFullFee(t *testing.T) {
	alice := AccountUrl("alice")

	refused := func(sts []*TransactionStatus) bool {
		for _, st := range sts {
			if st.Error != nil && st.Code == errors.InsufficientCredits {
				return true
			}
		}
		return false
	}

	for _, credits := range []uint64{1, 5, 28} {
		t.Run("ML-DSA-87 refused", func(t *testing.T) {
			sim := mldsa87Sim(t, ExecutorVersionV2Starbase)
			key := mldsa87Key(t, "alice")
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

	t.Run("Before Starbase", func(t *testing.T) {
		sim := mldsa87Sim(t, ExecutorVersionV2Kourou)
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

// From V2 Starbase, a direct, local AddCredits or BurnCredits signed with
// ML-DSA-87 is refused at validation unless the signer holds the full fee.
func TestMLDSA87CreditPathsCheckFullFee(t *testing.T) {
	testPQCreditPathsFee(t, ExecutorVersionV2Starbase, mldsa87Key)
}

// testPQCreditPathsFee checks the full-fee rule for AddCredits and
// BurnCredits signed with a post-quantum key, and that an Ed25519 signer is
// unchanged.
func testPQCreditPathsFee(t *testing.T, version ExecutorVersion, pqKey func(testing.TB, string) *address.PrivateKey) {
	alice := AccountUrl("alice")
	page1 := alice.JoinPath("book", "1")
	page2 := alice.JoinPath("book", "2")
	burn := uint64(CreditPrecision) // BurnCredits(1) burns 1.00 credits

	// The fee of the initial signature: the signature fee plus the
	// transaction fee (0 for these transactions) less the base signature fee
	initiatorFee := func(t *testing.T, env *messaging.Envelope) uint64 {
		t.Helper()
		require.Len(t, env.Signatures, 1)
		sigFee, err := new(FeeSchedule).ComputeSignatureFeeForVersion(env.Signatures[0], version)
		require.NoError(t, err)
		txnFee, err := new(FeeSchedule).ComputeTransactionFee(env.Transaction[0])
		require.NoError(t, err)
		require.Zero(t, txnFee)
		return (sigFee + txnFee - FeeSignature).AsUInt64()
	}

	type txnFn func(build.TransactionBuilder) build.SignatureBuilder
	addCredits := func(b build.TransactionBuilder) build.SignatureBuilder {
		return b.For(alice, "tokens").
			AddCredits().Spend(1).To(page1).WithOracle(InitialAcmeOracle).
			SignWith(page1)
	}
	burnSelf := func(b build.TransactionBuilder) build.SignatureBuilder {
		return b.For(page1).BurnCredits(1).SignWith(page1)
	}
	burnOther := func(b build.TransactionBuilder) build.SignatureBuilder {
		return b.For(page2).BurnCredits(1).SignWith(page1)
	}

	cases := []struct {
		name      string
		classical bool
		txn       txnFn
		credits   func(fee uint64) uint64 // credits page 1 holds
		admitted  bool
	}{
		{"AddCredits zero credits refused", false, addCredits, func(uint64) uint64 { return 0 }, false},
		{"AddCredits fee less one refused", false, addCredits, func(f uint64) uint64 { return f - 1 }, false},
		{"AddCredits exactly the fee admitted", false, addCredits, func(f uint64) uint64 { return f }, true},
		{"BurnCredits self amount only refused", false, burnSelf, func(uint64) uint64 { return burn }, false},
		{"BurnCredits self amount plus fee less one refused", false, burnSelf, func(f uint64) uint64 { return burn + f - 1 }, false},
		{"BurnCredits self amount plus fee admitted", false, burnSelf, func(f uint64) uint64 { return burn + f }, true},
		{"BurnCredits other zero credits refused", false, burnOther, func(uint64) uint64 { return 0 }, false},
		{"BurnCredits other fee less one refused", false, burnOther, func(f uint64) uint64 { return f - 1 }, false},
		{"BurnCredits other exactly the fee admitted", false, burnOther, func(f uint64) uint64 { return f }, true},
		{"Classical AddCredits zero credits admitted", true, addCredits, func(uint64) uint64 { return 0 }, true},
		{"Classical BurnCredits self amount only admitted", true, burnSelf, func(uint64) uint64 { return burn }, true},
		{"Classical BurnCredits other zero credits admitted", true, burnOther, func(uint64) uint64 { return 0 }, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sim := mldsa87Sim(t, version)
			db := sim.DatabaseFor(alice)
			var key any
			if c.classical {
				edKey := acctesting.GenerateKey(alice)
				MakeIdentity(t, db, alice, edKey[32:])
				key = edKey
			} else {
				pq := pqKey(t, "alice")
				key = pq
				pk, _ := pq.GetPublicKey()
				MakeIdentity(t, db, alice)
				UpdateAccount(t, db, page1, func(p *KeyPage) {
					h := sha256.Sum256(pk)
					p.AddKeySpec(&KeySpec{PublicKeyHash: h[:]})
				})
			}
			MakeAccount(t, db, &TokenAccount{Url: alice.JoinPath("tokens"), TokenUrl: AcmeUrl(), Balance: *big.NewInt(1e15)})
			MakeKeyPage(t, db, alice.JoinPath("book"))
			CreditCredits(t, db, page2, burn)

			env := MustBuild(t, c.txn(build.Transaction()).
				Version(1).Timestamp(1).PrivateKey(key))
			fee := initiatorFee(t, env)
			if !c.classical {
				require.Greater(t, fee, uint64(1), "a post-quantum fee is over one unit")
			}
			CreditCredits(t, db, page1, c.credits(fee))

			if !c.admitted {
				sts, _ := sim.S.Submit(env)
				var refused bool
				for _, st := range sts {
					if st.Error != nil && st.Code == errors.InsufficientCredits {
						refused = true
					}
				}
				require.True(t, refused, "fee=%d: %v", fee, sts)
				return
			}

			st := sim.SubmitTxnSuccessfully(env)
			sim.StepUntil(
				Txn(st.TxID).Succeeds())
		})
	}
}
