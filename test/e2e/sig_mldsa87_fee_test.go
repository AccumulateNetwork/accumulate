// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package e2e

import (
	"crypto/sha256"
	"fmt"
	"math/big"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/pkg/build"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/address"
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
	testPQCreditPathsFee(t, ExecutorVersionV2Starbase, mldsa87Key, mldsa87CreditFee)
}

// mldsa87CreditFee is the credits an ML-DSA-87 signature costs on the
// transactions below, in credit units (the signature fee less the base
// signature fee).
const mldsa87CreditFee = 28

// mldsa87DelegatedFee is the same for a delegated signature, which adds one
// unit for the delegation wrapper.
const mldsa87DelegatedFee = 29

// testPQCreditPathsFee checks the full-fee rule for AddCredits and
// BurnCredits signed with a post-quantum key, and that an Ed25519 signer is
// unchanged.
func testPQCreditPathsFee(t *testing.T, version ExecutorVersion, pqKey func(testing.TB, string) *address.PrivateKey, fee uint64) {
	alice := AccountUrl("alice")
	page1 := alice.JoinPath("book", "1")
	page2 := alice.JoinPath("book", "2")
	burn := uint64(CreditPrecision) // BurnCredits(1) burns 1.00 credits

	type txnFn func(build.TransactionBuilder) build.SignatureBuilder
	addCredits := func(b build.TransactionBuilder) build.SignatureBuilder {
		return b.For(alice, "tokens").
			AddCredits().Spend(1).To(page1).WithOracle(InitialAcmeOracle).
			SignWith(page1)
	}
	burnSelf := func(b build.TransactionBuilder) build.SignatureBuilder {
		return b.For(page1).BurnCredits(1).SignWith(page1)
	}
	// The principal is the signer's own page written with a query or a
	// fragment: still the signer's own account
	burnSelfQuery := func(b build.TransactionBuilder) build.SignatureBuilder {
		return b.For(page1.WithQuery("x")).BurnCredits(1).SignWith(page1)
	}
	burnSelfFragment := func(b build.TransactionBuilder) build.SignatureBuilder {
		return b.For(page1.WithFragment("x")).BurnCredits(1).SignWith(page1)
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
		{"BurnCredits self with query amount plus fee less one refused", false, burnSelfQuery, func(f uint64) uint64 { return burn + f - 1 }, false},
		{"BurnCredits self with query amount plus fee admitted", false, burnSelfQuery, func(f uint64) uint64 { return burn + f }, true},
		{"BurnCredits self with fragment amount plus fee less one refused", false, burnSelfFragment, func(f uint64) uint64 { return burn + f - 1 }, false},
		{"BurnCredits self with fragment amount plus fee admitted", false, burnSelfFragment, func(f uint64) uint64 { return burn + f }, true},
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

// A burn amount near the top of the range, plus the fee, overflows: refused
// for its own reason, not through a wrapped sum.
func TestMLDSA87BurnAmountOverflowRefused(t *testing.T) {
	alice := AccountUrl("alice")
	page1 := alice.JoinPath("book", "1")

	sim := mldsa87Sim(t, ExecutorVersionV2Starbase)
	db := sim.DatabaseFor(alice)
	key := mldsa87Key(t, "alice")
	pk, _ := key.GetPublicKey()
	MakeIdentity(t, db, alice)
	UpdateAccount(t, db, page1, func(p *KeyPage) {
		h := sha256.Sum256(pk)
		p.AddKeySpec(&KeySpec{PublicKeyHash: h[:]})
	})
	CreditCredits(t, db, page1, mldsa87CreditFee)

	env := MustBuild(t, build.Transaction().For(page1).
		BurnCredits("184467440737095516.15"). // math.MaxUint64 units
		SignWith(page1).Version(1).Timestamp(1).PrivateKey(key))
	sts, _ := sim.S.Submit(env)
	requireInsufficientCredits(t, sts, "overflows")
}

// requireInsufficientCredits asserts a status was refused for insufficient
// credits, with the message containing msg.
func requireInsufficientCredits(t *testing.T, sts []*TransactionStatus, msg string) {
	t.Helper()
	for _, st := range sts {
		if st.Error != nil && st.Code == errors.InsufficientCredits && strings.Contains(st.Error.Message, msg) {
			return
		}
	}
	require.Fail(t, "expected insufficient credits", "want %q: %v", msg, sts)
}

// A delegated signature, whose signer is not local to the principal, is not a
// direct local credit transaction: it reaches the general full-fee check.
func TestMLDSA87DelegatedCreditPathsCheckFullFee(t *testing.T) {
	alice := AccountUrl("alice")
	bob := AccountUrl("bob")
	alicePage := alice.JoinPath("book", "1")
	bobPage := bob.JoinPath("book", "1")

	txns := map[string]func(build.TransactionBuilder) build.SignatureBuilder{
		"AddCredits": func(b build.TransactionBuilder) build.SignatureBuilder {
			return b.For(bob, "tokens").
				AddCredits().Spend(1).To(bobPage).WithOracle(InitialAcmeOracle).
				SignWith(alicePage).Delegator(bobPage)
		},
		"BurnCredits": func(b build.TransactionBuilder) build.SignatureBuilder {
			return b.For(bobPage).BurnCredits(1).SignWith(alicePage).Delegator(bobPage)
		},
	}

	for name, txn := range txns {
		for _, credits := range []uint64{mldsa87DelegatedFee - 1, mldsa87DelegatedFee} {
			t.Run(fmt.Sprintf("%s with %d", name, credits), func(t *testing.T) {
				sim := mldsa87Sim(t, ExecutorVersionV2Starbase)
				key := mldsa87Key(t, "alice")
				pk, _ := key.GetPublicKey()

				edKey := acctesting.GenerateKey(bob)
				MakeIdentity(t, sim.DatabaseFor(alice), alice)
				UpdateAccount(t, sim.DatabaseFor(alice), alicePage, func(p *KeyPage) {
					h := sha256.Sum256(pk)
					p.AddKeySpec(&KeySpec{PublicKeyHash: h[:]})
				})
				MakeIdentity(t, sim.DatabaseFor(bob), bob, edKey[32:])
				MakeAccount(t, sim.DatabaseFor(bob), &TokenAccount{Url: bob.JoinPath("tokens"), TokenUrl: AcmeUrl(), Balance: *big.NewInt(1e15)})
				UpdateAccount(t, sim.DatabaseFor(bob), bobPage, func(p *KeyPage) {
					p.CreditBalance = 1e9
					p.AddKeySpec(&KeySpec{Delegate: alice.JoinPath("book")})
				})
				CreditCredits(t, sim.DatabaseFor(alice), alicePage, credits)

				env := MustBuild(t, txn(build.Transaction()).Version(1).Timestamp(1).PrivateKey(key))
				sts, _ := sim.S.Submit(env)
				if credits < mldsa87DelegatedFee {
					requireInsufficientCredits(t, sts, "insufficient credits")
					return
				}
				for _, st := range sts {
					require.NotEqual(t, errors.InsufficientCredits, st.Code, "%v", st)
				}
			})
		}
	}
}

// From Kourou an AddCredits is not
// charged the signature fee, but an ML-DSA-87 signer must still hold it. The
// page ends with its credits plus the purchase.
func TestMLDSA87AddCreditsFeeHeldNotCharged(t *testing.T) {
	alice := AccountUrl("alice")
	page1 := alice.JoinPath("book", "1")

	sim := mldsa87Sim(t, ExecutorVersionV2Starbase)
	db := sim.DatabaseFor(alice)
	key := mldsa87Key(t, "alice")
	pk, _ := key.GetPublicKey()
	MakeIdentity(t, db, alice)
	UpdateAccount(t, db, page1, func(p *KeyPage) {
		h := sha256.Sum256(pk)
		p.AddKeySpec(&KeySpec{PublicKeyHash: h[:]})
	})
	MakeAccount(t, db, &TokenAccount{Url: alice.JoinPath("tokens"), TokenUrl: AcmeUrl(), Balance: *big.NewInt(1e15)})
	CreditCredits(t, db, page1, mldsa87DelegatedFee)

	env := MustBuild(t, build.Transaction().For(alice, "tokens").
		AddCredits().Spend(1).To(page1).WithOracle(InitialAcmeOracle).
		SignWith(page1).Version(1).Timestamp(1).PrivateKey(key))
	st := sim.SubmitTxnSuccessfully(env)
	sim.StepUntil(Txn(st.TxID).Succeeds())

	// Nothing was charged: the balance is the fee held plus the credits bought
	var res *AddCreditsResult
	View(t, sim.DatabaseFor(alice), func(batch *database.Batch) {
		status, err := batch.Transaction2(st.TxID.Hash()).Status().Get()
		require.NoError(t, err)
		res = status.Result.(*AddCreditsResult)
	})
	require.NotZero(t, res.Credits)
	page := GetAccount[*KeyPage](t, sim.DatabaseFor(alice), page1)
	require.Equal(t, mldsa87DelegatedFee+res.Credits, page.CreditBalance)
}
