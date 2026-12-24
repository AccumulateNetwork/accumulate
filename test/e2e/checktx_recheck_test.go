// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package e2e

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/execute"
	"gitlab.com/accumulatenetwork/accumulate/pkg/build"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
	. "gitlab.com/accumulatenetwork/accumulate/test/harness"
	. "gitlab.com/accumulatenetwork/accumulate/test/helpers"
	"gitlab.com/accumulatenetwork/accumulate/test/simulator"
	acctesting "gitlab.com/accumulatenetwork/accumulate/test/testing"
)

// recheckFixture sets up a single-node-per-partition simulator and returns the
// executor of alice's partition.
func recheckFixture(t *testing.T) (*Sim, execute.Executor, *messaging.Envelope) {
	alice := protocol.AccountUrl("alice")
	aliceKey := acctesting.GenerateKey(alice)

	var mu sync.Mutex
	execs := map[string]execute.Executor{}
	sim := NewSim(t,
		simulator.SimpleNetwork(t.Name(), 3, 1),
		simulator.Genesis(GenesisTime),
		simulator.ObserveExecutors(func(part string, exec execute.Executor) {
			mu.Lock()
			defer mu.Unlock()
			execs[part] = exec
		}),
	)

	MakeIdentity(t, sim.DatabaseFor(alice), alice, aliceKey[32:])
	CreditCredits(t, sim.DatabaseFor(alice), alice.JoinPath("book", "1"), 1e12)

	env, err := build.Transaction().For(alice, "book", "1").
		BurnCredits(1).
		SignWith(alice, "book", "1").
		Version(1).Timestamp(1).
		PrivateKey(aliceKey).
		Done()
	require.NoError(t, err)

	part, err := sim.Router().RouteAccount(alice)
	require.NoError(t, err)
	mu.Lock()
	defer mu.Unlock()
	exec := execs[part]
	require.NotNil(t, exec)
	return sim, exec, env
}

func validateCode(t *testing.T, exec execute.Executor, env *messaging.Envelope, recheck bool) (code errors.Status, msg string) {
	t.Helper()
	// Copy so one call cannot influence the next
	sts, err := exec.Validate(env.Copy(), recheck)
	require.NoError(t, err)
	for _, st := range sts {
		if st.Code != errors.OK {
			return st.Code, st.Error.Error()
		}
	}
	return errors.OK, ""
}

// corrupt returns a copy of the envelope with the key signature bytes damaged,
// so that cryptographic verification fails.
func corrupt(t *testing.T, env *messaging.Envelope) *messaging.Envelope {
	env = env.Copy()
	var n int
	for _, sig := range env.Signatures {
		sig.(*protocol.ED25519Signature).Signature[0] ^= 0xFF
		n++
	}
	for _, m := range env.Messages {
		sm, ok := m.(*messaging.SignatureMessage)
		if !ok {
			continue
		}
		sm.Signature.(*protocol.ED25519Signature).Signature[0] ^= 0xFF
		n++
	}
	require.NotZero(t, n)
	return env
}

// TestCheckTxRecheckSkipsSignatureVerification proves that a recheck does not
// verify the signature cryptographically, and that the first check does.
func TestCheckTxRecheckSkipsSignatureVerification(t *testing.T) {
	_, exec, env := recheckFixture(t)

	// A valid envelope passes both ways
	code, msg := validateCode(t, exec, env, false)
	require.Equal(t, errors.OK, code, msg)
	code, msg = validateCode(t, exec, env, true)
	require.Equal(t, errors.OK, code, msg)

	// A damaged signature is rejected by the first check (verification runs)
	bad := corrupt(t, env)
	code, msg = validateCode(t, exec, bad, false)
	require.Equal(t, errors.Unauthenticated, code)
	require.Contains(t, msg, "invalid signature")

	// The same bytes pass a recheck (verification is skipped)
	code, msg = validateCode(t, exec, bad, true)
	require.Equal(t, errors.OK, code, msg)
}

// TestCheckTxRecheckStillChecksState proves that a recheck still rejects an
// envelope whose signer state changed after a block.
func TestCheckTxRecheckStillChecksState(t *testing.T) {
	alice := protocol.AccountUrl("alice")
	page := alice.JoinPath("book", "1")

	t.Run("insufficient credits", func(t *testing.T) {
		sim, exec, env := recheckFixture(t)
		code, msg := validateCode(t, exec, env, true)
		require.Equal(t, errors.OK, code, msg)

		UpdateAccount(t, sim.DatabaseFor(alice), page, func(p *protocol.KeyPage) { p.CreditBalance = 0 })

		code, msg = validateCode(t, exec, env, true)
		require.NotEqual(t, errors.OK, code)
		require.Contains(t, msg, "insufficient credits")
	})

	t.Run("stale signer version", func(t *testing.T) {
		sim, exec, env := recheckFixture(t)
		code, msg := validateCode(t, exec, env, true)
		require.Equal(t, errors.OK, code, msg)

		UpdateAccount(t, sim.DatabaseFor(alice), page, func(p *protocol.KeyPage) { p.Version++ })

		code, msg = validateCode(t, exec, env, true)
		require.Equal(t, errors.BadSignerVersion, code, msg)
	})
}
