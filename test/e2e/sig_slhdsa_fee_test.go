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
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/pkg/build"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	. "gitlab.com/accumulatenetwork/accumulate/protocol"
	. "gitlab.com/accumulatenetwork/accumulate/test/harness"
	. "gitlab.com/accumulatenetwork/accumulate/test/helpers"
	acctesting "gitlab.com/accumulatenetwork/accumulate/test/testing"
)

// From V2 Wallops, validation checks the full post-quantum signature fee: a
// signer holding less than the fee (117 units or more) is refused for an
// SLH-DSA-SHAKE-256s signature, and a signer holding exactly the fee is
// admitted and charged it.
func TestSLHDSAValidationChecksFullFee(t *testing.T) {
	alice := AccountUrl("alice")
	page := alice.JoinPath("book", "1")

	refused := func(sts []*TransactionStatus) bool {
		for _, st := range sts {
			if st.Error != nil && st.Code == errors.InsufficientCredits {
				return true
			}
		}
		return false
	}

	// setup creates alice with the key on page 1 and returns a BurnTokens
	// envelope signed by it, with the initiator's fee
	setup := func(t *testing.T, version ExecutorVersion, key any, pk []byte) (*Sim, *messaging.Envelope, uint64) {
		t.Helper()
		sim := mldsa87Sim(t, version)
		MakeIdentity(t, sim.DatabaseFor(alice), alice)
		MakeAccount(t, sim.DatabaseFor(alice), &TokenAccount{Url: alice.JoinPath("tokens"), TokenUrl: AcmeUrl(), Balance: *big.NewInt(1e15)})
		UpdateAccount(t, sim.DatabaseFor(alice), page, func(p *KeyPage) {
			h := sha256.Sum256(pk)
			p.AddKeySpec(&KeySpec{PublicKeyHash: h[:]})
		})
		env := MustBuild(t, build.Transaction().For(alice, "tokens").
			BurnTokens(1, AcmePrecisionPower).
			SignWith(page).Version(1).Timestamp(1).PrivateKey(key))
		sigFee, err := new(FeeSchedule).ComputeSignatureFeeForVersion(env.Signatures[0], ExecutorVersionV2Wallops)
		require.NoError(t, err)
		txnFee, err := new(FeeSchedule).ComputeTransactionFee(env.Transaction[0])
		require.NoError(t, err)
		return sim, env, (sigFee + txnFee - FeeSignature).AsUInt64()
	}

	key := slhdsaKey(t, "alice")
	pk, _ := key.GetPublicKey()
	_, _, fee := setup(t, ExecutorVersionV2Wallops, key, pk)
	require.GreaterOrEqual(t, fee, uint64(117))

	for _, credits := range []uint64{1, 5, fee - 1} {
		t.Run(fmt.Sprintf("SLH-DSA credits=%d refused", credits), func(t *testing.T) {
			sim, env, fee := setup(t, ExecutorVersionV2Wallops, key, pk)
			require.Less(t, credits, fee)
			CreditCredits(t, sim.DatabaseFor(alice), page, credits)
			sts, _ := sim.S.Submit(env)
			require.True(t, refused(sts), "credits=%d: %v", credits, sts)
		})
	}

	t.Run(fmt.Sprintf("SLH-DSA credits=%d admitted", fee), func(t *testing.T) {
		sim, env, fee := setup(t, ExecutorVersionV2Wallops, key, pk)
		CreditCredits(t, sim.DatabaseFor(alice), page, fee)
		st := sim.SubmitTxnSuccessfully(env)
		sim.StepUntil(
			Txn(st.TxID).Succeeds())
		require.Zero(t, GetAccount[*KeyPage](t, sim.DatabaseFor(alice), page).CreditBalance, "the full fee is charged")
	})

	t.Run("Classical unchanged", func(t *testing.T) {
		edKey := acctesting.GenerateKey(alice)
		sim, env, _ := setup(t, ExecutorVersionV2Wallops, edKey, edKey[32:])
		CreditCredits(t, sim.DatabaseFor(alice), page, 5)
		sts, _ := sim.S.Submit(env)
		require.False(t, refused(sts), "%v", sts)
	})

	// Before Wallops an SLH-DSA signature is refused as an unsupported type,
	// not by the fee rule
	t.Run("Before Wallops", func(t *testing.T) {
		sim, env, _ := setup(t, ExecutorVersionV2Starbase, key, pk)
		CreditCredits(t, sim.DatabaseFor(alice), page, 5)
		sts, err := sim.S.Submit(env)
		require.ErrorContains(t, err, "unsupported signature type slhdsaShake256s")
		require.False(t, refused(sts), "%v", sts)
	})
}

// From V2 Wallops, a direct, local AddCredits or BurnCredits signed with
// SLH-DSA-SHAKE-256s is refused at validation unless the signer holds the
// full fee.
func TestSLHDSACreditPathsCheckFullFee(t *testing.T) {
	testPQCreditPathsFee(t, ExecutorVersionV2Wallops, slhdsaKey, slhdsaCreditFee)
}

// slhdsaCreditFee is the credits an SLH-DSA signature costs on these
// transactions, in credit units (the signature fee less the base signature
// fee).
const slhdsaCreditFee = 116
