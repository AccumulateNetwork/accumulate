// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package api_test

import (
	"context"
	"fmt"
	"math/big"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	dut "gitlab.com/accumulatenetwork/accumulate/internal/api/v3"
	"gitlab.com/accumulatenetwork/accumulate/pkg/api/v3"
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

// faucetTest is a simulated network with a faucet whose key, as on a devnet,
// can also be used by other signers. The faucet's clock is fixed at clock
// (milliseconds) so each test takes a known path.
type faucetTest struct {
	t      *testing.T
	sim    *Sim
	faucet *dut.Faucet
	clock  atomic.Uint64
	key    []byte
	page   *url.URL
	tokens *url.URL
	next   int
}

const faucetClock = 1_000_000

func newFaucetTest(t *testing.T) *faucetTest {
	return newFaucetTestWith(t, nil)
}

// newFaucetTestWith builds the faucet with the given submitter, or the
// simulator's if it is nil.
func newFaucetTestWith(t *testing.T, submitter func(api.Submitter) api.Submitter) *faucetTest {
	s := &faucetTest{t: t}
	s.sim = NewSim(t,
		simulator.SimpleNetwork(t.Name(), 1, 1),
		simulator.Genesis(GenesisTime),
	)

	adi := AccountUrl("faucet")
	s.key = acctesting.GenerateKey(adi)
	s.page = adi.JoinPath("book", "1")
	s.tokens = adi.JoinPath("tokens")
	MakeIdentity(t, s.sim.DatabaseFor(adi), adi, s.key[32:])
	UpdateAccount(t, s.sim.DatabaseFor(adi), s.page, func(p *KeyPage) { p.CreditBalance = 1e12 })
	MakeAccount(t, s.sim.DatabaseFor(adi), &TokenAccount{Url: s.tokens, TokenUrl: AcmeUrl(), Balance: *big.NewInt(1e15)})

	var sub api.Submitter = s.sim.S.Services()
	if submitter != nil {
		sub = submitter(sub)
	}

	var err error
	s.faucet, err = dut.NewFaucet(context.Background(), dut.FaucetParams{
		Logger:    acctesting.NewTestLogger(t),
		Account:   s.tokens,
		Key:       build.ED25519PrivateKey(s.key),
		Submitter: sub,
		Querier:   s.sim.S.Services(),
		Events:    s.sim.S.Services(),
	})
	require.NoError(t, err)
	t.Cleanup(s.faucet.Stop)

	s.clock.Store(faucetClock)
	dut.SetFaucetClock(s.faucet, s.clock.Load)
	return s
}

func (s *faucetTest) recipient() *url.URL {
	s.next++
	return acctesting.AcmeLiteAddressStdPriv(acctesting.GenerateKey(s.t.Name(), s.next))
}

// request calls the faucet without waiting for execution.
func (s *faucetTest) request() *api.Submission {
	s.t.Helper()
	sub, err := s.faucet.Faucet(context.Background(), s.recipient(), api.FaucetOptions{})
	require.NoError(s.t, err)
	return sub
}

// drip calls the faucet and requires the transaction to succeed.
func (s *faucetTest) drip() {
	s.t.Helper()
	s.sim.StepUntil(Txn(s.request().Status.TxID).Succeeds())
}

func (s *faucetTest) keyPage() *KeyPage {
	return GetAccount[*KeyPage](s.t, s.sim.Database("BVN0"), s.page)
}

func (s *faucetTest) lastUsedOn() uint64 {
	return s.keyPage().Keys[0].LastUsedOn
}

// signOutside signs and executes a transaction with the faucet key, from
// outside the faucet, using the given timestamp.
func (s *faucetTest) signOutside(timestamp uint64) {
	s.t.Helper()
	st := s.sim.SubmitTxnSuccessfully(MustBuild(s.t,
		build.Transaction().For(s.tokens).
			SendTokens(1, 0).To(s.recipient()).
			SignWith(s.page).Version(s.keyPage().Version).Timestamp(timestamp).PrivateKey(s.key)))
	s.sim.StepUntil(Txn(st.TxID).Succeeds())
	require.Equal(s.t, timestamp, s.lastUsedOn())
}

// TestFaucetOutsideMillisecondSignature is the Kermit outage (#4653): another
// client signs with the faucet key using a wall-clock millisecond timestamp,
// after the faucet has started. Before the fix every later request failed with
// badTimestamp until the faucet restarted. The outside timestamp is just
// behind the faucet's clock, so the time floor alone recovers, with no retry.
func TestFaucetOutsideMillisecondSignature(t *testing.T) {
	s := newFaucetTest(t)
	s.drip()
	s.signOutside(faucetClock + 500)
	s.clock.Store(faucetClock + 1000)
	s.drip()
	require.Equal(t, uint64(faucetClock+1000), s.lastUsedOn(), "the faucet should sign at its clock")
	s.drip()
}

// TestFaucetOutsideSignatureAheadOfClock covers a signer whose timestamps are
// ahead of the faucet's clock (here microseconds). On the mainnet line the
// faucet must read the signer again and retry. Here the replay window (#4132)
// accepts the faucet's lower, unused timestamps, so LastUsedOn stays at the
// outside signer's.
func TestFaucetOutsideSignatureAheadOfClock(t *testing.T) {
	s := newFaucetTest(t)
	s.drip()
	s.signOutside(faucetClock * 1000)
	s.drip()
	require.Equal(t, uint64(faucetClock*1000), s.lastUsedOn())
	s.drip()
}

// TestFaucetSignerVersionChange covers a key page update after the faucet
// started: its next signature has the wrong signer version.
func TestFaucetSignerVersionChange(t *testing.T) {
	s := newFaucetTest(t)
	s.drip()
	UpdateAccount(t, s.sim.Database("BVN0"), s.page, func(p *KeyPage) { p.Version++ })
	s.drip()
	s.drip()
}

// TestFaucetReloadDoesNotMoveBack reloads the signer while a faucet
// transaction is still pending. The network's LastUsedOn is then behind the
// faucet's; reloading must not move the faucet's timestamp back, or the next
// request reuses the pending one's timestamp. (The version bump that forces
// the reload also fails the pending transaction, which was signed at the old
// version, so it never executes; what matters is the timestamp the retry
// signs with.)
func TestFaucetReloadDoesNotMoveBack(t *testing.T) {
	s := newFaucetTest(t)
	s.drip()
	require.Equal(t, uint64(faucetClock), s.lastUsedOn())

	pending := s.request() // faucetClock+1, not executed yet
	UpdateAccount(t, s.sim.Database("BVN0"), s.page, func(p *KeyPage) { p.Version++ })
	next := s.request() // rejected for its version, reloaded, retried

	_ = pending // its signature is rejected at execution; it never executes
	s.sim.StepUntil(Txn(next.Status.TxID).Succeeds())
	require.Equal(t, uint64(faucetClock+3), s.lastUsedOn(),
		"the retry must sign above the pending request's timestamp, not at LastUsedOn+1")
}

// TestFaucetConcurrentRequests calls the faucet from many goroutines at once.
// Every request must succeed and no two may share a timestamp. (The simulator
// keeps submission order, so this does not show ordering across nodes.)
func TestFaucetConcurrentRequests(t *testing.T) {
	s := newFaucetTest(t)
	s.drip()

	const N = 20
	recipients := make([]*url.URL, N)
	for i := range recipients {
		recipients[i] = s.recipient()
	}

	subs := make([]*api.Submission, N)
	errs := make([]error, N)
	var wg sync.WaitGroup
	for i := range recipients {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			subs[i], errs[i] = s.faucet.Faucet(context.Background(), recipients[i], api.FaucetOptions{})
		}(i)
	}
	wg.Wait()

	var conds []Condition
	for i := range subs {
		require.NoError(t, errs[i], fmt.Sprintf("request %d", i))
		conds = append(conds, Txn(subs[i].Status.TxID).Succeeds())
	}
	s.sim.StepUntil(conds...)
	require.Equal(t, uint64(faucetClock+N), s.lastUsedOn())
}

// TestFaucetReportsRejection checks that a refused submission is an error to
// the caller, not a success with the error hidden in the signature's status.
func TestFaucetReportsRejection(t *testing.T) {
	s := newFaucetTest(t)
	UpdateAccount(t, s.sim.Database("BVN0"), s.page, func(p *KeyPage) { p.CreditBalance = 0 })
	_, err := s.faucet.Faucet(context.Background(), s.recipient(), api.FaucetOptions{})
	require.ErrorIs(t, err, errors.InsufficientCredits)
}

// refusingSubmitter refuses every envelope the way the CometBFT submitter
// does when CheckTx fails without a result set: Success false, no status.
type refusingSubmitter struct{ calls atomic.Int32 }

func (r *refusingSubmitter) Submit(context.Context, *messaging.Envelope, api.SubmitOptions) ([]*api.Submission, error) {
	r.calls.Add(1)
	return []*api.Submission{{Success: false, Message: "refused by CheckTx"}}, nil
}

func TestFaucetReportsRefusalWithoutStatus(t *testing.T) {
	refuse := new(refusingSubmitter)
	s := newFaucetTestWith(t, func(api.Submitter) api.Submitter { return refuse })
	_, err := s.faucet.Faucet(context.Background(), s.recipient(), api.FaucetOptions{})
	require.ErrorContains(t, err, "refused by CheckTx")
	require.Equal(t, int32(1), refuse.calls.Load(), "a refusal with no status code is not retried")
}

// TestFaucetCanceledContext checks that a caller whose context has ended,
// while it waits for the faucet, does not get a transaction submitted.
func TestFaucetCanceledContext(t *testing.T) {
	// Hold the faucet with a request blocked in Submit
	refuse := new(refusingSubmitter)
	block := make(chan struct{})
	entered := make(chan struct{})
	blocking := submitterFunc(func(ctx context.Context, env *messaging.Envelope, opts api.SubmitOptions) ([]*api.Submission, error) {
		close(entered)
		<-block
		return refuse.Submit(ctx, env, opts)
	})
	s := newFaucetTestWith(t, func(api.Submitter) api.Submitter { return blocking })
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = s.faucet.Faucet(context.Background(), s.recipient(), api.FaucetOptions{})
	}()
	<-entered

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := s.faucet.Faucet(ctx, s.recipient(), api.FaucetOptions{})
	require.ErrorContains(t, err, context.Canceled.Error())

	close(block)
	<-done
	require.Equal(t, int32(1), refuse.calls.Load(), "the canceled request must not be submitted")
}

type submitterFunc func(context.Context, *messaging.Envelope, api.SubmitOptions) ([]*api.Submission, error)

func (f submitterFunc) Submit(ctx context.Context, env *messaging.Envelope, opts api.SubmitOptions) ([]*api.Submission, error) {
	return f(ctx, env, opts)
}
