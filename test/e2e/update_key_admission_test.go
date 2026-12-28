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
	"gitlab.com/accumulatenetwork/accumulate/internal/core/execute"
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

// injectEnvelope puts an envelope in a block of the signer's partition without
// admission. It returns the ID of each message, transactions first.
func injectEnvelope(t *testing.T, sim *Sim, signer *url.URL, b interface {
	Done() (*messaging.Envelope, error)
}) []*TransactionStatus {
	t.Helper()
	env, err := b.Done()
	require.NoError(t, err)
	msgs, err := env.Normalize()
	require.NoError(t, err)
	var txns, others []*TransactionStatus
	for _, msg := range msgs {
		if msg.Type() == messaging.MessageTypeTransaction {
			txns = append(txns, &TransactionStatus{TxID: msg.ID()})
		} else {
			others = append(others, &TransactionStatus{TxID: msg.ID()})
		}
	}
	sim.SetBlockHookFor(signer, func(_ execute.BlockParams, envs []*messaging.Envelope) ([]*messaging.Envelope, bool) {
		return append(envs, env), false
	})
	return append(txns, others...)
}

// injectEnvelopeTxn is injectEnvelope for the envelope's transaction.
func injectEnvelopeTxn(t *testing.T, sim *Sim, signer *url.URL, b interface {
	Done() (*messaging.Envelope, error)
}) *TransactionStatus {
	t.Helper()
	return injectEnvelope(t, sim, signer, b)[0]
}

// Until KourouPatch1, UpdateKey is not admitted for a page that requires more
// than one signature. Execution is unchanged.
func TestUpdateKeyAdmission(t *testing.T) {
	alice := url.MustParse("alice")
	bob := url.MustParse("bob")
	aliceKey := acctesting.GenerateKey(alice)
	otherKey := acctesting.GenerateKey(alice, "other")
	newKey := acctesting.GenerateKey(alice, "new")
	bobKey := acctesting.GenerateKey(bob)

	setup := func(t *testing.T, values *core.GlobalValues, threshold uint64, bobAt string) *Sim {
		sim := NewSim(t,
			simulator.SimpleNetwork(t.Name(), 2, 1),
			simulator.GenesisWith(GenesisTime, values),
			simulator.UseABCI())
		sim.SetRoute(alice, "BVN0")
		sim.SetRoute(bob, bobAt)
		MakeIdentity(t, sim.DatabaseFor(alice), alice, aliceKey[32:], otherKey[32:])
		UpdateAccount(t, sim.DatabaseFor(alice), alice.JoinPath("book", "1"), func(p *KeyPage) {
			p.AddKeySpec(&KeySpec{Delegate: bob.JoinPath("book")})
			p.AcceptThreshold = threshold
			p.CreditBalance = 1e9
		})
		MakeIdentity(t, sim.DatabaseFor(bob), bob, bobKey[32:])
		CreditCredits(t, sim.DatabaseFor(bob), bob.JoinPath("book", "1"), 1e9)
		return sim
	}
	old := &core.GlobalValues{ExecutorVersion: ExecutorVersionV2Vandenberg}
	patched := &core.GlobalValues{
		ExecutorVersion: ExecutorVersionV2Kourou,
		Globals:         &NetworkGlobals{KourouPatch: network.KourouPatch1},
	}

	byKey := func() build.SignatureBuilder {
		return build.Transaction().For(alice, "book", "1").
			UpdateKey(newKey, SignatureTypeED25519).
			SignWith(alice, "book", "1").Version(1).Timestamp(1).PrivateKey(aliceKey)
	}
	byDelegate := func() build.SignatureBuilder {
		return build.Transaction().For(alice, "book", "1").
			UpdateKey(newKey, SignatureTypeED25519).
			SignWith(bob, "book", "1").Version(1).Timestamp(1).PrivateKey(bobKey)
	}
	changed := func(t *testing.T, sim *Sim) bool {
		_, _, ok := GetAccount[*KeyPage](t, sim.DatabaseFor(alice), alice.JoinPath("book", "1")).EntryByKey(newKey[32:])
		return ok
	}
	refused := func(t *testing.T, sim *Sim, partition string, b build.SignatureBuilder, msg string) {
		t.Helper()
		env, err := b.Done()
		require.NoError(t, err)
		_, err = sim.SubmitTo(partition, env)
		require.ErrorContains(t, err, msg)
		sim.StepN(20)
		require.False(t, changed(t, sim))
	}
	admitted := func(t *testing.T, sim *Sim, b build.SignatureBuilder) {
		t.Helper()
		st := sim.BuildAndSubmitTxnSuccessfully(b)
		sim.StepUntil(Txn(st.TxID).Succeeds())
		require.True(t, changed(t, sim))
	}

	t.Run("Key", func(t *testing.T) {
		refused(t, setup(t, old, 2, "BVN0"), "BVN0", byKey(), "requires multiple signatures")
	})
	t.Run("Delegate", func(t *testing.T) {
		refused(t, setup(t, old, 2, "BVN0"), "BVN0", byDelegate(), "requires multiple signatures")
	})
	t.Run("RemoteDelegate", func(t *testing.T) {
		refused(t, setup(t, old, 2, "BVN1"), "BVN1", byDelegate(), "on the partition of its page")
	})
	t.Run("Held", func(t *testing.T) {
		b := build.Transaction().For(alice, "book", "1").
			HoldUntil(HoldUntilOptions{MinorBlock: 50}).
			UpdateKey(newKey, SignatureTypeED25519).
			SignWith(alice, "book", "1").Version(1).Timestamp(1).PrivateKey(aliceKey)
		refused(t, setup(t, old, 1, "BVN0"), "BVN0", b, "cannot be held")
	})
	t.Run("SingleSignaturePage", func(t *testing.T) {
		admitted(t, setup(t, old, 1, "BVN0"), byKey())
	})
	t.Run("SingleSignaturePageDelegate", func(t *testing.T) {
		admitted(t, setup(t, old, 1, "BVN0"), byDelegate())
	})
	t.Run("Patched", func(t *testing.T) {
		admitted(t, setup(t, patched, 2, "BVN0"), byKey())
	})
	t.Run("PatchedRemoteDelegate", func(t *testing.T) {
		admitted(t, setup(t, patched, 2, "BVN1"), byDelegate())
	})
	t.Run("ExecutionUnchanged", func(t *testing.T) {
		sim := setup(t, old, 2, "BVN0")
		st := injectEnvelope(t, sim, alice, byKey())
		sim.StepUntil(Txn(st[0].TxID).Succeeds())
		require.True(t, changed(t, sim))
	})
	t.Run("UpdateKeyPage", func(t *testing.T) {
		sim := setup(t, old, 2, "BVN0")
		st := sim.BuildAndSubmitTxnSuccessfully(
			build.Transaction().For(alice, "book", "1").
				UpdateKeyPage().Update().Entry().Key(aliceKey, SignatureTypeED25519).FinishEntry().To().Key(newKey, SignatureTypeED25519).FinishEntry().FinishOperation().
				SignWith(alice, "book", "1").Version(1).Timestamp(1).PrivateKey(aliceKey).
				SignWith(alice, "book", "1").Version(1).Timestamp(1).PrivateKey(otherKey))
		sim.StepUntil(Txn(st.TxID).Succeeds())
		require.True(t, changed(t, sim))
	})
}
