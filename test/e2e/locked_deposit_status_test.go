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
	"time"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core"
	"gitlab.com/accumulatenetwork/accumulate/pkg/api/v3"
	"gitlab.com/accumulatenetwork/accumulate/pkg/build"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/network"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	. "gitlab.com/accumulatenetwork/accumulate/protocol"
	. "gitlab.com/accumulatenetwork/accumulate/test/harness"
	. "gitlab.com/accumulatenetwork/accumulate/test/helpers"
	"gitlab.com/accumulatenetwork/accumulate/test/simulator"
	acctesting "gitlab.com/accumulatenetwork/accumulate/test/testing"
)

type lockedDepositCase struct {
	sim      *Sim
	alice    *url.URL
	aliceKey []byte
	bob      *url.URL
	bobKey   []byte
	preimage []byte
	locked   *url.TxID
}

// sendLocked sends 10 ACME from alice to bob/tokens, locked. If bobHasAccount
// is false, bob/tokens does not exist yet and the locked deposit fails. The
// simulator's clock starts now and the hash lock expires a day later, so the
// expiration is valid by the node's clock (when the send is admitted) and by
// the block time (when it is executed).
func sendLocked(t *testing.T, patch uint64, bobHasAccount bool, g *core.GlobalValues, opts ...simulator.Option) *lockedDepositCase {
	now := time.Now().UTC().Truncate(time.Second)
	return sendLockedAt(t, patch, bobHasAccount, g, now, now.Add(24*time.Hour), opts...)
}

// sendLockedAt is sendLocked with the given genesis time and hash-lock
// expiration. The simulator's clock starts at genesis and advances a second a
// block.
func sendLockedAt(t *testing.T, patch uint64, bobHasAccount bool, g *core.GlobalValues, genesis, expire time.Time, opts ...simulator.Option) *lockedDepositCase {
	c := newLockedDepositCase(t, patch, bobHasAccount, g, genesis, opts...)
	st := c.submitLockedSend(t, patch, expire)
	if bobHasAccount {
		c.sim.StepUntil(
			Txn(st.TxID).Succeeds(),
			Txn(st.TxID).Produced().Succeeds())
	} else {
		c.sim.StepUntil(
			Txn(st.TxID).Succeeds(),
			Txn(st.TxID).Produced().Fails())
	}
	c.locked = findLockedDeposit(t, c.sim, st.TxID)
	return c
}

// newLockedDepositCase sets up alice, with 100 ACME, and bob, with a token
// account if bobHasAccount, with the simulator's clock starting at genesis.
func newLockedDepositCase(t *testing.T, patch uint64, bobHasAccount bool, g *core.GlobalValues, genesis time.Time, opts ...simulator.Option) *lockedDepositCase {
	c := new(lockedDepositCase)
	c.alice = url.MustParse("alice")
	c.bob = url.MustParse("bob")
	c.aliceKey = acctesting.GenerateKey(c.alice)
	c.bobKey = acctesting.GenerateKey(c.bob)
	c.preimage = []byte("secret-preimage-32-bytes-long!!!")

	if g == nil {
		g = new(core.GlobalValues)
	}
	if g.ExecutorVersion == 0 {
		g.ExecutorVersion = ExecutorVersionV2Kourou
	}
	if g.Globals == nil {
		g.Globals = new(NetworkGlobals)
	}
	g.Globals.KourouPatch = patch
	c.sim = NewSim(t, append([]simulator.Option{
		simulator.SimpleNetwork(t.Name(), 1, 1),
		simulator.GenesisWith(genesis, g),
	}, opts...)...)
	sim := c.sim

	MakeIdentity(t, sim.DatabaseFor(c.alice), c.alice, c.aliceKey[32:])
	CreditCredits(t, sim.DatabaseFor(c.alice), c.alice.JoinPath("book", "1"), 1e9)
	MakeAccount(t, sim.DatabaseFor(c.alice), &TokenAccount{Url: c.alice.JoinPath("tokens"), TokenUrl: AcmeUrl()})
	CreditTokens(t, sim.DatabaseFor(c.alice), c.alice.JoinPath("tokens"), big.NewInt(100*AcmePrecision))
	MakeIdentity(t, sim.DatabaseFor(c.bob), c.bob, c.bobKey[32:])
	CreditCredits(t, sim.DatabaseFor(c.bob), c.bob.JoinPath("book", "1"), 1e9)
	if bobHasAccount {
		MakeAccount(t, sim.DatabaseFor(c.bob), &TokenAccount{Url: c.bob.JoinPath("tokens"), TokenUrl: AcmeUrl()})
	}

	return c
}

// lockedSend builds a send of 10 ACME from alice to bob/tokens, locked until
// expire.
func (c *lockedDepositCase) lockedSend(expire time.Time) build.SignatureBuilder {
	hash := sha256.Sum256(c.preimage)
	return build.Transaction().For(c.alice, "tokens").
		HashLockSHA256(hash, expire).
		SendTokens(10, AcmePrecisionPower).To(c.bob, "tokens").
		SignWith(c.alice, "book", "1").Version(1).Timestamp(1).PrivateKey(c.aliceKey)
}

// submitLockedSend submits lockedSend. Without KourouPatch1 it is not admitted
// (see TestHashLockSendAdmission), so put it in a block directly.
func (c *lockedDepositCase) submitLockedSend(t *testing.T, patch uint64, expire time.Time) *TransactionStatus {
	t.Helper()
	if patch >= network.KourouPatch1 {
		return c.sim.BuildAndSubmitTxnSuccessfully(c.lockedSend(expire))
	}
	return injectTxn(t, c.sim, c.alice, c.lockedSend(expire))
}

func (c *lockedDepositCase) balance(t *testing.T, u *url.URL) int64 {
	return GetAccount[*TokenAccount](t, c.sim.DatabaseFor(u), u.JoinPath("tokens")).Balance.Int64()
}

// A locked deposit that failed, because the recipient's account did not exist,
// is refunded to the sender. Once the network turns on KourouPatch1 it can no
// longer be released afterwards: the release fails when it executes. Under
// v2-kourou without the patch it still can, as before.
func TestFailedLockedDepositIsNotReleased(t *testing.T) {
	run := func(t *testing.T, patch uint64) (*lockedDepositCase, errors.Status, string) {
		c := sendLocked(t, patch, false, nil)
		require.NotEqual(t, errors.Delivered, c.sim.QueryTransaction(c.locked, nil).Status, "the locked deposit failed")
		c.sim.StepN(10)
		require.Equal(t, int64(100*AcmePrecision), c.balance(t, c.alice), "the sender was refunded")

		MakeAccount(t, c.sim.DatabaseFor(c.bob), &TokenAccount{Url: c.bob.JoinPath("tokens"), TokenUrl: AcmeUrl()})
		// Now the recipient creates the account and releases. Without the
		// patch the release is not admitted (see TestReleaseAdmission), so put
		// it in a block directly.
		var id *url.TxID
		if patch >= network.KourouPatch1 {
			id = c.sim.BuildAndSubmitTxnSuccessfully(c.release(2)).TxID
			c.sim.StepUntil(
				Txn(id).Fails())
		} else {
			id = injectTxn(t, c.sim, c.bob, c.release(2)).TxID
			c.sim.StepUntil(
				Txn(id).Succeeds())
		}
		r := c.sim.QueryTransaction(id, nil)
		var msg string
		if r.Error != nil {
			msg = r.Error.Message
		}
		return c, r.Status, msg
	}

	t.Run("Patched", func(t *testing.T) {
		c, code, msg := run(t, network.KourouPatch1)
		require.Equal(t, errors.BadRequest, code)
		require.Contains(t, msg, "locked deposit was not delivered")
		require.Zero(t, c.balance(t, c.bob))
	})
	t.Run("Kourou", func(t *testing.T) {
		c, code, _ := run(t, 0)
		require.Equal(t, errors.Delivered, code)
		require.Equal(t, int64(10*AcmePrecision), c.balance(t, c.bob))
	})
}

// A locked deposit that was delivered and not released is refunded to the
// sender when it expires, once the network turns on KourouPatch1. Under
// v2-kourou without the patch it is not, as before. A released deposit is not
// refunded either way.
func TestUnreleasedLockedDepositIsRefundedAtExpiry(t *testing.T) {
	run := func(t *testing.T, patch uint64, release bool) *lockedDepositCase {
		g := new(core.GlobalValues)
		g.Globals = new(NetworkGlobals)
		g.Globals.MajorBlockSchedule = "* * * * *" // Once a minute
		g.Globals.Limits = new(NetworkLimits)
		*g.Globals.Limits = *core.NewGlobals(nil).Globals.Limits
		g.Globals.Limits.PendingMajorBlocks = 1 // Expire at the next major block

		// Start the simulator's clock 11 minutes before the expiration (the
		// least a hash lock allows is 10), so it passes it within the steps
		// below
		expire := time.Now().Add(24 * time.Hour)
		c := sendLockedAt(t, patch, true, g, expire.Add(-11*time.Minute), expire)
		require.Equal(t, errors.Delivered, c.sim.QueryTransaction(c.locked, nil).Status)
		require.Equal(t, int64(90*AcmePrecision), c.balance(t, c.alice))

		if release {
			st := c.sim.BuildAndSubmitTxnSuccessfully(
				build.Transaction().For(c.bob, "tokens").
					ReleaseLockedOperation(c.locked).WithPreimage(c.preimage).
					SignWith(c.bob, "book", "1").Version(1).Timestamp(2).PrivateKey(c.bobKey))
			c.sim.StepUntil(
				Txn(st.TxID).Succeeds())
		}

		// Past the expiration (a block a second, a major block a minute)
		c.sim.StepN(800)
		return c
	}

	t.Run("Patched", func(t *testing.T) {
		c := run(t, network.KourouPatch1, false)
		require.Equal(t, int64(100*AcmePrecision), c.balance(t, c.alice), "the sender was refunded")
		require.Equal(t, errors.Expired, c.sim.QueryTransaction(c.locked, nil).Status)
	})
	t.Run("PatchedReleased", func(t *testing.T) {
		c := run(t, network.KourouPatch1, true)
		require.Equal(t, int64(90*AcmePrecision), c.balance(t, c.alice))
		require.Equal(t, int64(10*AcmePrecision), c.balance(t, c.bob))
	})
	t.Run("Kourou", func(t *testing.T) {
		c := run(t, 0, false)
		require.Equal(t, int64(90*AcmePrecision), c.balance(t, c.alice), "not refunded without the patch")
		require.Equal(t, errors.Delivered, c.sim.QueryTransaction(c.locked, nil).Status)
	})
}

// A locked deposit whose expiration is further out than the expiry event can
// be scheduled (PendingMajorBlocks major blocks) is not refunded at that event,
// once the network turns on KourouPatch1. It can still be released until it
// expires, and it is refunded once the block time passes its expiration.
func TestLockedDepositBeyondExpiryCapIsNotRefundedEarly(t *testing.T) {
	setup := func(t *testing.T) *lockedDepositCase {
		g := new(core.GlobalValues)
		g.Globals = new(NetworkGlobals)
		g.Globals.MajorBlockSchedule = "* * * * *" // Once a minute
		g.Globals.Limits = new(NetworkLimits)
		*g.Globals.Limits = *core.NewGlobals(nil).Globals.Limits
		g.Globals.Limits.PendingMajorBlocks = 1 // Cap the expiry event at the next major block

		// The expiration is 20 days out (more than the 14-major-block default
		// cap, within the 30 day limit). Start the simulator's clock 15
		// minutes before it, so the capped expiry event (a minute later) comes
		// several major blocks before the expiration.
		expire := time.Now().Add(20 * 24 * time.Hour)
		c := sendLockedAt(t, network.KourouPatch1, true, g, expire.Add(-15*time.Minute), expire)
		require.Equal(t, errors.Delivered, c.sim.QueryTransaction(c.locked, nil).Status)
		require.Equal(t, int64(90*AcmePrecision), c.balance(t, c.alice))

		// Step past the capped expiry event, but not the expiration
		c.sim.StepN(150)
		require.Equal(t, errors.Delivered, c.sim.QueryTransaction(c.locked, nil).Status, "not expired at the capped event")
		require.Equal(t, int64(90*AcmePrecision), c.balance(t, c.alice), "not refunded at the capped event")
		return c
	}

	t.Run("Release", func(t *testing.T) {
		c := setup(t)
		st := c.sim.BuildAndSubmitTxnSuccessfully(
			build.Transaction().For(c.bob, "tokens").
				ReleaseLockedOperation(c.locked).WithPreimage(c.preimage).
				SignWith(c.bob, "book", "1").Version(1).Timestamp(2).PrivateKey(c.bobKey))
		c.sim.StepUntil(
			Txn(st.TxID).Succeeds())
		require.Equal(t, int64(10*AcmePrecision), c.balance(t, c.bob))

		// Past the expiration, the released deposit is not refunded
		c.sim.StepN(1000)
		require.Equal(t, int64(90*AcmePrecision), c.balance(t, c.alice))
		require.Equal(t, int64(10*AcmePrecision), c.balance(t, c.bob))
	})

	t.Run("Refund", func(t *testing.T) {
		c := setup(t)

		// Past the expiration, the unreleased deposit is refunded
		c.sim.StepN(1000)
		require.Equal(t, int64(100*AcmePrecision), c.balance(t, c.alice), "refunded after the expiration")
		require.Equal(t, errors.Expired, c.sim.QueryTransaction(c.locked, nil).Status)
		require.Zero(t, c.balance(t, c.bob))
	})
}

// A hash lock's expiration must be at least 10 minutes and at most 30 days
// after the send executes. Once the network turns on KourouPatch1 that is
// measured from the block time, so every node gets the same answer; before,
// each node used its own clock. The simulator's clock starts in 2022, so the
// two disagree.
func TestHashLockExpirationIsCheckedAgainstBlockTime(t *testing.T) {
	sendError := func(c *lockedDepositCase, id *url.TxID) string {
		r := c.sim.QueryTransaction(id, nil)
		if r.Error == nil {
			require.Equal(t, errors.Delivered, r.Status)
			return ""
		}
		return r.Error.Message
	}

	// Valid by the block time, already past by the node's clock. Validation
	// (which may use the node's clock) refuses it, so put it in a block
	// directly.
	blockTimeValid := func(t *testing.T, patch uint64) (*lockedDepositCase, string) {
		c := newLockedDepositCase(t, patch, true, nil, GenesisTime)
		id := injectTxn(t, c.sim, c.alice, c.lockedSend(GenesisTime.Add(24*time.Hour))).TxID
		c.sim.StepUntil(
			Txn(id).IsDelivered())
		return c, sendError(c, id)
	}

	// Valid by the node's clock, more than 30 days out by the block time
	wallClockValid := func(t *testing.T, patch uint64) (*lockedDepositCase, string) {
		c := newLockedDepositCase(t, patch, true, nil, GenesisTime)
		st := c.submitLockedSend(t, patch, time.Now().Add(24*time.Hour))
		c.sim.StepUntil(
			Txn(st.TxID).IsDelivered())
		return c, sendError(c, st.TxID)
	}

	t.Run("Patched", func(t *testing.T) {
		c, st := blockTimeValid(t, network.KourouPatch1)
		require.Empty(t, st)
		require.Equal(t, int64(90*AcmePrecision), c.balance(t, c.alice))

		c, st = wallClockValid(t, network.KourouPatch1)
		require.Contains(t, st, "cannot exceed 30 days")
		require.Equal(t, int64(100*AcmePrecision), c.balance(t, c.alice))
	})

	t.Run("Kourou", func(t *testing.T) {
		c, st := blockTimeValid(t, 0)
		require.Contains(t, st, "at least 10 minutes in the future")
		require.Equal(t, int64(100*AcmePrecision), c.balance(t, c.alice))

		c, st = wallClockValid(t, 0)
		require.Empty(t, st)
		require.Equal(t, int64(90*AcmePrecision), c.balance(t, c.alice))
	})
}

// activateKourouPatch1 turns on KourouPatch1 by updating the network's
// globals, as the operators would.
func (c *lockedDepositCase) activateKourouPatch1(t *testing.T) {
	ns := c.sim.NetworkStatus(api.NetworkStatusOptions{Partition: Directory})
	g := new(core.GlobalValues)
	g.ExecutorVersion = ns.ExecutorVersion
	g.Globals = ns.Globals.Copy()
	g.Globals.KourouPatch = network.KourouPatch1
	st := c.sim.SubmitTxnSuccessfully(MustBuild(t,
		build.Transaction().For(DnUrl().JoinPath(Globals)).
			Body(&WriteData{Entry: g.FormatGlobals(), WriteToState: true}).
			SignWith(DnUrl(), Operators, "1").Version(1).Timestamp(1).Signer(c.sim.SignWithNode(Directory, 0))))
	c.sim.StepUntil(
		Txn(st.TxID).Succeeds())

	// Give it a few blocks to reach the BVN
	c.sim.StepN(20)
	require.Equal(t, uint64(network.KourouPatch1), c.sim.NetworkStatus(api.NetworkStatusOptions{Partition: "BVN0"}).Globals.KourouPatch)
}

// requestRefund asks for the locked deposit to be refunded, by a release with
// no preimage, signed by the sender (anyone may), and returns its error
// message, or "" if it succeeded.
func (c *lockedDepositCase) requestRefund(t *testing.T, timestamp uint64) string {
	st := c.sim.BuildAndSubmitTxnSuccessfully(
		build.Transaction().For(c.bob, "tokens").
			ReleaseLockedOperation(c.locked).
			SignWith(c.alice, "book", "1").Version(1).Timestamp(timestamp).PrivateKey(c.aliceKey))
	// Signing for an account one is not an authority of takes a few rounds
	c.sim.StepN(50)
	r := c.sim.QueryTransaction(st.TxID, nil)
	if r.Error != nil {
		return r.Error.Message
	}
	require.Equal(t, errors.Delivered, r.Status)

	// Wait for the refund to arrive
	c.sim.StepN(50)
	return ""
}

// Before KourouPatch1, a locked deposit that expired without being released
// was not refunded: the expiry event skipped it, leaving it delivered and
// unreleased. Once the network turns on the patch, anyone may ask for it to be
// refunded, once.
func TestStuckLockedDepositCanBeRefundedOnce(t *testing.T) {
	setup := func(t *testing.T, release bool) *lockedDepositCase {
		g := new(core.GlobalValues)
		g.Globals = new(NetworkGlobals)
		g.Globals.OperatorAcceptThreshold.Set(1, 100) // Use a small number so M = 1
		g.Globals.MajorBlockSchedule = "* * * * *"    // Once a minute
		g.Globals.Limits = new(NetworkLimits)
		*g.Globals.Limits = *core.NewGlobals(nil).Globals.Limits
		g.Globals.Limits.PendingMajorBlocks = 1 // Expire at the next major block

		// Without the patch
		expire := time.Now().Add(24 * time.Hour)
		c := sendLockedAt(t, 0, true, g, expire.Add(-11*time.Minute), expire)
		require.Equal(t, errors.Delivered, c.sim.QueryTransaction(c.locked, nil).Status)
		if release {
			st := c.sim.BuildAndSubmitTxnSuccessfully(
				build.Transaction().For(c.bob, "tokens").
					ReleaseLockedOperation(c.locked).WithPreimage(c.preimage).
					SignWith(c.bob, "book", "1").Version(1).Timestamp(2).PrivateKey(c.bobKey))
			c.sim.StepUntil(
				Txn(st.TxID).Succeeds())
		}

		// Past the expiration and its expiry events
		c.sim.StepN(800)
		require.Equal(t, errors.Delivered, c.sim.QueryTransaction(c.locked, nil).Status)
		require.Equal(t, int64(90*AcmePrecision), c.balance(t, c.alice), "not refunded without the patch")

		// Without the patch, a release with no preimage is refused, and the
		// sender cannot complete it (it is left pending until it expires)
		st := c.sim.BuildAndSubmitTxn(
			build.Transaction().For(c.bob, "tokens").
				ReleaseLockedOperation(c.locked).
				SignWith(c.alice, "book", "1").Version(1).Timestamp(2).PrivateKey(c.aliceKey))
		require.ErrorContains(t, st.AsError(), "preimage is required")
		c.sim.StepN(100)
		require.Equal(t, errors.Expired, c.sim.QueryTransaction(st.TxID, nil).Status)
		require.Equal(t, int64(90*AcmePrecision), c.balance(t, c.alice), "not refunded without the patch")

		c.activateKourouPatch1(t)
		return c
	}

	t.Run("Stuck", func(t *testing.T) {
		c := setup(t, false)

		// Turning on the patch does not refund it by itself
		c.sim.StepN(200)
		require.Equal(t, int64(90*AcmePrecision), c.balance(t, c.alice))

		// It can be refunded
		require.Empty(t, c.requestRefund(t, 3))
		require.Equal(t, int64(100*AcmePrecision), c.balance(t, c.alice), "refunded")
		require.Equal(t, errors.Expired, c.sim.QueryTransaction(c.locked, nil).Status)
		require.Zero(t, c.balance(t, c.bob))

		// Only once
		require.Contains(t, c.requestRefund(t, 4), "cannot be refunded")
		require.Equal(t, int64(100*AcmePrecision), c.balance(t, c.alice))

		// And it cannot be released
		st := c.sim.BuildAndSubmitTxnSuccessfully(
			build.Transaction().For(c.bob, "tokens").
				ReleaseLockedOperation(c.locked).WithPreimage(c.preimage).
				SignWith(c.bob, "book", "1").Version(1).Timestamp(3).PrivateKey(c.bobKey))
		c.sim.StepUntil(
			Txn(st.TxID).Fails())
		require.Zero(t, c.balance(t, c.bob))
	})

	t.Run("Released", func(t *testing.T) {
		c := setup(t, true)

		// A deposit released before the patch cannot be refunded
		require.Contains(t, c.requestRefund(t, 3), "already been released")
		require.Equal(t, int64(90*AcmePrecision), c.balance(t, c.alice))
		require.Equal(t, int64(10*AcmePrecision), c.balance(t, c.bob))
	})
}

// Once the network turns on KourouPatch1, a locked deposit cannot be refunded
// on request before it expires (it can still be released), and one that the
// expiry event refunded cannot be refunded again.
func TestLockedDepositRefundRequest(t *testing.T) {
	t.Run("NotExpired", func(t *testing.T) {
		c := sendLocked(t, network.KourouPatch1, true, nil)
		require.Contains(t, c.requestRefund(t, 2), "has not expired")
		require.Equal(t, int64(90*AcmePrecision), c.balance(t, c.alice))
		require.Equal(t, errors.Delivered, c.sim.QueryTransaction(c.locked, nil).Status)
	})

	t.Run("Failed", func(t *testing.T) {
		// A deposit that failed was refunded when it failed
		c := sendLocked(t, network.KourouPatch1, false, nil)
		c.sim.StepN(10)
		require.Equal(t, int64(100*AcmePrecision), c.balance(t, c.alice))
		MakeAccount(t, c.sim.DatabaseFor(c.bob), &TokenAccount{Url: c.bob.JoinPath("tokens"), TokenUrl: AcmeUrl()})
		require.Contains(t, c.requestRefund(t, 2), "cannot be refunded")
		require.Equal(t, int64(100*AcmePrecision), c.balance(t, c.alice))
	})

	t.Run("RefundedAtExpiry", func(t *testing.T) {
		g := new(core.GlobalValues)
		g.Globals = new(NetworkGlobals)
		g.Globals.MajorBlockSchedule = "* * * * *" // Once a minute
		g.Globals.Limits = new(NetworkLimits)
		*g.Globals.Limits = *core.NewGlobals(nil).Globals.Limits
		g.Globals.Limits.PendingMajorBlocks = 1 // Expire at the next major block
		expire := time.Now().Add(24 * time.Hour)
		c := sendLockedAt(t, network.KourouPatch1, true, g, expire.Add(-11*time.Minute), expire)
		c.sim.StepN(800)
		require.Equal(t, int64(100*AcmePrecision), c.balance(t, c.alice), "refunded at expiry")
		require.Contains(t, c.requestRefund(t, 2), "cannot be refunded")
		require.Equal(t, int64(100*AcmePrecision), c.balance(t, c.alice))
	})
}
