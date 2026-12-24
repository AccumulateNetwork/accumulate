// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package e2e

import (
	"math/big"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/execute"
	"gitlab.com/accumulatenetwork/accumulate/pkg/build"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	. "gitlab.com/accumulatenetwork/accumulate/protocol"
	. "gitlab.com/accumulatenetwork/accumulate/test/harness"
	. "gitlab.com/accumulatenetwork/accumulate/test/helpers"
	"gitlab.com/accumulatenetwork/accumulate/test/simulator"
	acctesting "gitlab.com/accumulatenetwork/accumulate/test/testing"
)

func admissionSim(t *testing.T) *Sim {
	g := new(core.GlobalValues)
	g.ExecutorVersion = ExecutorVersionV2Kourou
	g.Globals = new(NetworkGlobals)
	g.Globals.OperatorAcceptThreshold.Set(1, 100) // M = 1
	return NewSim(t,
		simulator.SimpleNetwork(t.Name(), 1, 1),
		simulator.GenesisWith(GenesisTime, g),
	)
}

// Validation (CheckTx) requires the full signature fee of every user
// signature, not the 0.01 minimum. Execution is unchanged.
func TestValidationChecksFullSignatureFee(t *testing.T) {
	alice := AccountUrl("alice")
	bob := AccountUrl("bob")
	alicePage := alice.JoinPath("book", "1")
	bobPage := bob.JoinPath("book", "1")

	type testCase struct {
		name  string
		payer *url.URL
		build func(aliceKey, bobKey []byte, ts uint64) build.SignatureBuilder
	}
	cases := []testCase{
		{"initiator", alicePage, func(aliceKey, _ []byte, ts uint64) build.SignatureBuilder {
			return build.Transaction().For(alice, "tokens").BurnTokens(1, AcmePrecisionPower).
				SignWith(alicePage).Version(1).Timestamp(ts).PrivateKey(aliceKey)
		}},
		{"oversize", alicePage, func(aliceKey, _ []byte, ts uint64) build.SignatureBuilder {
			return build.Transaction().For(alice, "tokens").BurnTokens(1, AcmePrecisionPower).
				SignWith(alicePage).Version(1).Timestamp(ts).PrivateKey(aliceKey).Memo(strings.Repeat("m", 700))
		}},
		{"delegated", bobPage, func(_, bobKey []byte, ts uint64) build.SignatureBuilder {
			return build.Transaction().For(alice, "tokens").BurnTokens(1, AcmePrecisionPower).
				SignWith(bobPage).Delegator(alicePage).Version(1).Timestamp(ts).PrivateKey(bobKey)
		}},
	}

	// run submits the case with the payer holding the given credits and
	// returns the submission statuses and the credits the payer spent
	run := func(t *testing.T, c testCase, credits uint64) (refused bool, spent uint64) {
		sim := admissionSim(t)
		aliceKey := acctesting.GenerateKey(alice)
		bobKey := acctesting.GenerateKey(bob)
		MakeIdentity(t, sim.DatabaseFor(alice), alice, aliceKey[32:])
		MakeIdentity(t, sim.DatabaseFor(bob), bob, bobKey[32:])
		MakeAccount(t, sim.DatabaseFor(alice), &TokenAccount{Url: alice.JoinPath("tokens"), TokenUrl: AcmeUrl(), Balance: *big.NewInt(1e15)})
		UpdateAccount(t, sim.DatabaseFor(alice), alicePage, func(p *KeyPage) {
			p.AddKeySpec(&KeySpec{Delegate: bob.JoinPath("book")})
		})
		// The non-payer is always funded so it never decides the outcome
		CreditCredits(t, sim.DatabaseFor(alice), alicePage, 1e9)
		CreditCredits(t, sim.DatabaseFor(bob), bobPage, 1e9)
		UpdateAccount(t, sim.DatabaseFor(c.payer), c.payer, func(p *KeyPage) { p.CreditBalance = credits })

		env := MustBuild(t, c.build(aliceKey, bobKey, 1))
		sts, err := sim.S.Submit(env)
		require.NoError(t, err)
		for _, st := range sts {
			if st.Error != nil && st.Code == errors.InsufficientCredits {
				refused = true
			}
		}
		if !refused {
			sim.StepN(20)
		}
		after := GetAccount[*KeyPage](t, sim.DatabaseFor(c.payer), c.payer).CreditBalance
		return refused, credits - after
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// Measure the full fee the signature is charged
			refused, fee := run(t, c, 1e9)
			require.False(t, refused)
			require.Greater(t, fee, uint64(1), "the case must cost more than the 0.01 minimum")

			t.Run("one short", func(t *testing.T) {
				refused, _ := run(t, c, fee-1)
				require.True(t, refused, "fee %d, credits %d", fee, fee-1)
			})
			t.Run("exact", func(t *testing.T) {
				refused, spent := run(t, c, fee)
				require.False(t, refused)
				require.Equal(t, fee, spent)
			})
		})
	}
}

// AddCredits is exempt: an identity with a single unit of credits can still
// buy credits.
func TestValidationAddCreditsExempt(t *testing.T) {
	alice := AccountUrl("alice")
	alicePage := alice.JoinPath("book", "1")
	sim := admissionSim(t)
	aliceKey := acctesting.GenerateKey(alice)
	MakeIdentity(t, sim.DatabaseFor(alice), alice, aliceKey[32:])
	MakeAccount(t, sim.DatabaseFor(alice), &TokenAccount{Url: alice.JoinPath("tokens"), TokenUrl: AcmeUrl(), Balance: *big.NewInt(1e15)})
	UpdateAccount(t, sim.DatabaseFor(alice), alicePage, func(p *KeyPage) { p.CreditBalance = 1 })

	env := MustBuild(t, build.Transaction().For(alice, "tokens").
		AddCredits().Spend(10).To(alicePage).WithOracle(InitialAcmeOracle).
		SignWith(alicePage).Version(1).Timestamp(1).PrivateKey(aliceKey))
	sts, err := sim.S.Submit(env)
	require.NoError(t, err)
	require.NotEmpty(t, sts)
	for _, st := range sts {
		require.NoError(t, st.AsError())
	}
}

// A BurnCredits signature is refused at validation when the signer cannot pay
// its signature fee, or, when the signer is the principal, the burn amount plus
// the fee.
func TestValidationBurnCreditsChecksFee(t *testing.T) {
	alice := AccountUrl("alice")
	page1 := alice.JoinPath("book", "1")
	page2 := alice.JoinPath("book", "2")
	amount := uint64(FeeMinimumCreditPurchase)

	// self: the signer is the principal. Otherwise the principal is page 2 and
	// every signature has an oversize memo so the fee is more than the minimum.
	run := func(t *testing.T, self bool, credits uint64) (refused bool, spent uint64) {
		sim := admissionSim(t)
		key := acctesting.GenerateKey(alice)
		MakeIdentity(t, sim.DatabaseFor(alice), alice, key[32:])
		MakeKeyPage(t, sim.DatabaseFor(alice), alice.JoinPath("book"), key[32:])
		UpdateAccount(t, sim.DatabaseFor(alice), page1, func(p *KeyPage) { p.CreditBalance = credits })
		UpdateAccount(t, sim.DatabaseFor(alice), page2, func(p *KeyPage) { p.CreditBalance = 1e9 })

		principal := page2
		b := build.Transaction().For(principal).BurnCredits(amount)
		if self {
			principal = page1
			b = build.Transaction().For(principal).BurnCredits(amount)
		}
		sb := b.SignWith(page1).Version(1).Timestamp(1).PrivateKey(key)
		// The oversize memo makes the fee more than the minimum (BurnCredits
		// has no transaction fee, so an initiator would otherwise pay none)
		sb = sb.Memo(strings.Repeat("m", 700))
		sts, err := sim.S.Submit(MustBuild(t, sb))
		require.NoError(t, err)
		for _, st := range sts {
			if st.Error != nil && (st.Code == errors.InsufficientCredits || st.Code == errors.InsufficientBalance) {
				refused = true
			}
		}
		if !refused {
			sim.StepN(20)
		}
		after := GetAccount[*KeyPage](t, sim.DatabaseFor(page1), page1).CreditBalance
		return refused, credits - after
	}

	for _, self := range []bool{false, true} {
		name := "signer pays fee"
		if self {
			name = "signer is principal"
		}
		t.Run(name, func(t *testing.T) {
			refused, need := run(t, self, 1e9)
			require.False(t, refused)
			require.Greater(t, need, uint64(1))
			if self {
				require.Greater(t, need, amount*CreditPrecision, "amount plus fee")
			}

			t.Run("one short", func(t *testing.T) {
				refused, _ := run(t, self, need-1)
				require.True(t, refused, "need %d", need)
			})
			t.Run("exact", func(t *testing.T) {
				refused, spent := run(t, self, need)
				require.False(t, refused)
				require.Equal(t, need, spent)
			})
		})
	}
}

// The operator page and partition signers pay no fee, so validation must not
// refuse them for lack of credits.
func TestValidationFeeExemptSigners(t *testing.T) {
	// The operator page holds nothing. A partition signer still needs the
	// 0.01 minimum that check requires, but its fee is zero, so nothing more.
	cases := map[string]struct {
		page    *url.URL
		credits uint64
	}{
		"operator":  {DnUrl().JoinPath(Operators, "1"), 0},
		"partition": {PartitionUrl("BVN0").JoinPath(Operators, "1"), 1},
	}
	for name, c := range cases {
		page := c.page
		t.Run(name, func(t *testing.T) {
			sim := admissionSim(t)
			UpdateAccount(t, sim.DatabaseFor(page), page, func(p *KeyPage) { p.CreditBalance = c.credits })

			// Sign with the node key, so the signature is valid
			dest := PartitionUrl("BVN0")
			env := MustBuild(t, build.Transaction().For(dest).
				Body(&NetworkMaintenance{Operations: []NetworkMaintenanceOperation{
					&PendingTransactionGCOperation{Account: AccountUrl("nobody")},
				}}).
				SignWith(page).Version(1).Timestamp(1).Signer(sim.SignWithNode(partitionOf(page), 0)))

			sts, err := sim.S.Submit(env)
			require.NoError(t, err)
			require.NotEmpty(t, sts)
			for _, st := range sts {
				require.NoError(t, st.AsError())
			}
		})
	}
}

func partitionOf(page *url.URL) string {
	if p, ok := ParsePartitionUrl(page); ok {
		return p
	}
	return Directory
}

// Execution is unchanged: a proposer can put a signature that validation would
// refuse into a block, and execution then handles it exactly as before. The
// signer holds less than the full fee, so the signature fails, the transaction
// does not execute, and nothing is charged.
func TestExecutionOfUnderfundedSignatureIsUnchanged(t *testing.T) {
	alice := AccountUrl("alice")
	alicePage := alice.JoinPath("book", "1")

	sim := admissionSim(t)
	aliceKey := acctesting.GenerateKey(alice)
	MakeIdentity(t, sim.DatabaseFor(alice), alice, aliceKey[32:])
	MakeAccount(t, sim.DatabaseFor(alice), &TokenAccount{Url: alice.JoinPath("tokens"), TokenUrl: AcmeUrl(), Balance: *big.NewInt(1e15)})

	env := MustBuild(t, build.Transaction().For(alice, "tokens").BurnTokens(1, AcmePrecisionPower).
		SignWith(alicePage).Version(1).Timestamp(1).PrivateKey(aliceKey).Memo(strings.Repeat("m", 700)))

	// Measure the full fee, then fund the signer with one unit less
	UpdateAccount(t, sim.DatabaseFor(alice), alicePage, func(p *KeyPage) { p.CreditBalance = 1e9 })
	sts, err := sim.S.Submit(env)
	require.NoError(t, err)
	for _, st := range sts {
		require.NoError(t, st.AsError())
	}
	sim.StepN(20)
	fee := 1e9 - GetAccount[*KeyPage](t, sim.DatabaseFor(alice), alicePage).CreditBalance
	require.Greater(t, fee, uint64(1))

	// Fresh network, signer one short, bypass validation with a block hook
	sim = admissionSim(t)
	MakeIdentity(t, sim.DatabaseFor(alice), alice, aliceKey[32:])
	MakeAccount(t, sim.DatabaseFor(alice), &TokenAccount{Url: alice.JoinPath("tokens"), TokenUrl: AcmeUrl(), Balance: *big.NewInt(1e15)})
	UpdateAccount(t, sim.DatabaseFor(alice), alicePage, func(p *KeyPage) { p.CreditBalance = fee - 1 })

	// A proposer includes it anyway
	var injected bool
	sim.S.SetNodeBlockHook("BVN0", func(_ int, _ execute.BlockParams, envs []*messaging.Envelope) ([]*messaging.Envelope, bool) {
		if injected {
			return envs, false
		}
		injected = true
		return append(envs, env.Copy()), false
	})
	sim.StepN(20)
	require.True(t, injected)

	// Execution outcome
	page := GetAccount[*KeyPage](t, sim.DatabaseFor(alice), alicePage)
	tokens := GetAccount[*TokenAccount](t, sim.DatabaseFor(alice), alice.JoinPath("tokens"))
	st := sim.QueryTransaction(env.Transaction[0].ID(), nil)
	// Identical to unmodified main: nothing charged, nothing executed
	require.Equal(t, fee-1, page.CreditBalance)
	require.Equal(t, int64(1e15), tokens.Balance.Int64())
	require.False(t, st.Status.Delivered())
	require.Equal(t, errors.Status(0), st.Status)

	// The injected signature reached execution and failed there for credits
	sig := &messaging.SignatureMessage{Signature: env.Signatures[0], TxID: env.Transaction[0].ID()}
	sigSt := sim.QuerySignature(sig.ID(), nil)
	require.Equal(t, errors.InsufficientCredits, sigSt.Status, "%v", sigSt.AsError())
}
