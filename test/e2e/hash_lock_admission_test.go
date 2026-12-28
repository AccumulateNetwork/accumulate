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

// inject puts an envelope in a block without admitting it first.
func (c *lockedDepositCase) inject(t *testing.T, u *url.URL, b build.SignatureBuilder) *url.TxID {
	env, err := b.Done()
	require.NoError(t, err)
	c.sim.SetBlockHookFor(u, func(_ execute.BlockParams, envs []*messaging.Envelope) ([]*messaging.Envelope, bool) {
		return append(envs, env), false
	})
	return env.Transaction[0].ID()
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
		id := c.inject(t, c.bob, c.release(2))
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

// A hash-locked send is admitted only if its expiration is well inside the
// bounds that execution applies.
func TestHashLockSendAdmission(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	c := newLockedDepositCase(t, 0, true, vandenberg(), now, simulator.UseABCI())
	for _, d := range []time.Duration{15 * time.Minute, 65 * time.Minute, 30*24*time.Hour - 30*time.Minute} {
		c.requireRefused(t, "BVN0", c.lockedSend(now.Add(d)), "hashlock expiration must be between")
	}

	env, err := c.lockedSend(now.Add(24 * time.Hour)).Done()
	require.NoError(t, err)
	st := c.sim.SubmitSuccessfully(env)
	c.sim.StepUntil(Txn(st[0].TxID).Succeeds())
	require.Equal(t, int64(90*AcmePrecision), c.balance(t, c.alice))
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
