// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package e2e

import (
	"testing"
	"time"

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

func vandenberg() *core.GlobalValues {
	return &core.GlobalValues{ExecutorVersion: ExecutorVersionV2Vandenberg}
}

func (c *lockedDepositCase) release(ts uint64) build.SignatureBuilder {
	return build.Transaction().For(c.bob, "tokens").
		ReleaseLockedOperation(c.locked).WithPreimage(c.preimage).
		SignWith(c.bob, "book", "1").Version(1).Timestamp(ts).PrivateKey(c.bobKey)
}

// injectTxn puts a transaction in the next block of the principal's partition
// without admitting it first. Until the network turns on KourouPatch1,
// hash-locked sends are not admitted, but blocks that have one execute as
// before.
func injectTxn(t *testing.T, sim *Sim, principal *url.URL, b build.SignatureBuilder) *TransactionStatus {
	t.Helper()
	env, err := b.Done()
	require.NoError(t, err)
	require.Len(t, env.Transaction, 1)
	sim.SetBlockHookFor(principal, func(_ execute.BlockParams, envs []*messaging.Envelope) ([]*messaging.Envelope, bool) {
		return append(envs, env), false
	})
	return &TransactionStatus{TxID: env.Transaction[0].ID()}
}

// A release of a locked deposit that was not delivered is not admitted.
// Execution is unchanged, so earlier blocks replay as they did.
func TestReleaseAdmission(t *testing.T) {
	setup := func(t *testing.T) *lockedDepositCase {
		c := sendLocked(t, 0, false, vandenberg(), simulator.UseABCI())
		c.sim.StepN(10)
		require.Equal(t, int64(100*AcmePrecision), c.balance(t, c.alice))
		MakeAccount(t, c.sim.DatabaseFor(c.bob), &TokenAccount{Url: c.bob.JoinPath("tokens"), TokenUrl: AcmeUrl()})
		return c
	}

	t.Run("Refused", func(t *testing.T) {
		c := setup(t)
		c.requireRefused(t, "BVN0", c.release(2), "not available for release")
		c.sim.StepN(50)
		require.Zero(t, c.balance(t, c.bob))
	})

	t.Run("ExecutionUnchanged", func(t *testing.T) {
		c := setup(t)
		id := injectTxn(t, c.sim, c.bob, c.release(2)).TxID
		c.sim.StepUntil(Txn(id).Succeeds())
		require.Equal(t, int64(10*AcmePrecision), c.balance(t, c.bob))
	})

	t.Run("UnknownDeposit", func(t *testing.T) {
		c := setup(t)
		c.locked = c.bob.JoinPath("tokens").WithTxID([32]byte{1})
		c.requireRefused(t, "BVN0", c.release(2), "not available for release")
	})

	t.Run("Delivered", func(t *testing.T) {
		c := sendLocked(t, 0, true, vandenberg(), simulator.UseABCI())
		st := c.sim.BuildAndSubmitTxnSuccessfully(c.release(2))
		c.sim.StepUntil(Txn(st.TxID).Succeeds())
		require.Equal(t, int64(10*AcmePrecision), c.balance(t, c.bob))
	})
}

// A release whose signer is on another partition than its principal is not
// admitted there, since that partition does not know the locked deposit.
func TestReleaseAdmissionOtherPartition(t *testing.T) {
	c := sendLocked(t, 0, false, vandenberg(), simulator.UseABCI())
	c.sim.StepN(10)
	MakeAccount(t, c.sim.DatabaseFor(c.bob), &TokenAccount{Url: c.bob.JoinPath("tokens"), TokenUrl: AcmeUrl()})

	// Charlie is on the Directory and is a delegate of bob's page
	charlie := url.MustParse("charlie")
	key := acctesting.GenerateKey(charlie)
	c.sim.SetRoute(charlie, Directory)
	MakeIdentity(t, c.sim.DatabaseFor(charlie), charlie, key[32:])
	CreditCredits(t, c.sim.DatabaseFor(charlie), charlie.JoinPath("book", "1"), 1e9)
	UpdateAccount(t, c.sim.DatabaseFor(c.bob), c.bob.JoinPath("book", "1"), func(p *KeyPage) {
		p.AddKeySpec(&KeySpec{Delegate: charlie.JoinPath("book")})
	})

	c.requireRefused(t, Directory,
		build.Transaction().For(c.bob, "tokens").
			ReleaseLockedOperation(c.locked).WithPreimage(c.preimage).
			SignWith(charlie, "book", "1").Version(1).Timestamp(2).PrivateKey(key).
			Delegator(c.bob, "book", "1"),
		"partition of its principal")
	c.sim.StepN(50)
	require.Zero(t, c.balance(t, c.bob))
}

// A hash-locked send is not admitted until the network turns on KourouPatch1.
// Execution is unchanged, so earlier blocks replay as they did.
func TestHashLockSendAdmission(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	expire := now.Add(24 * time.Hour)

	t.Run("Refused", func(t *testing.T) {
		c := newLockedDepositCase(t, 0, true, vandenberg(), now, simulator.UseABCI())
		c.requireRefused(t, "BVN0", c.lockedSend(expire), "hash-locked sends are not enabled")
		c.sim.StepN(50)
		require.Equal(t, int64(100*AcmePrecision), c.balance(t, c.alice))
	})

	t.Run("ExecutionUnchanged", func(t *testing.T) {
		c := newLockedDepositCase(t, 0, true, vandenberg(), now, simulator.UseABCI())
		st := injectTxn(t, c.sim, c.alice, c.lockedSend(expire))
		c.sim.StepUntil(
			Txn(st.TxID).Succeeds(),
			Txn(st.TxID).Produced().Succeeds())
		require.Equal(t, int64(90*AcmePrecision), c.balance(t, c.alice))
	})

	t.Run("PlainSend", func(t *testing.T) {
		c := newLockedDepositCase(t, 0, true, vandenberg(), now, simulator.UseABCI())
		st := c.sim.BuildAndSubmitTxnSuccessfully(
			build.Transaction().For(c.alice, "tokens").
				SendTokens(10, AcmePrecisionPower).To(c.bob, "tokens").
				SignWith(c.alice, "book", "1").Version(1).Timestamp(1).PrivateKey(c.aliceKey))
		c.sim.StepUntil(
			Txn(st.TxID).Succeeds(),
			Txn(st.TxID).Produced().Succeeds())
		require.Equal(t, int64(10*AcmePrecision), c.balance(t, c.bob))
	})

	t.Run("Patched", func(t *testing.T) {
		g := vandenberg()
		g.ExecutorVersion = ExecutorVersionV2Kourou
		c := newLockedDepositCase(t, network.KourouPatch1, true, g, now, simulator.UseABCI())
		st := c.sim.BuildAndSubmitTxnSuccessfully(c.lockedSend(expire))
		c.sim.StepUntil(
			Txn(st.TxID).Succeeds(),
			Txn(st.TxID).Produced().Succeeds())
		require.Equal(t, int64(90*AcmePrecision), c.balance(t, c.alice))
	})
}

// requireRefused submits the envelope to the partition's CheckTx and requires
// that it is refused.
func (c *lockedDepositCase) requireRefused(t *testing.T, partition string, b build.SignatureBuilder, msg string) {
	t.Helper()
	env, err := b.Done()
	require.NoError(t, err)
	_, err = c.sim.SubmitTo(partition, env)
	require.ErrorContains(t, err, msg)
}
