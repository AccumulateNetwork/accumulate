// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package e2e

import (
	"crypto/sha256"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/execute"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/pkg/build"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/network"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	. "gitlab.com/accumulatenetwork/accumulate/protocol"
	. "gitlab.com/accumulatenetwork/accumulate/test/harness"
	. "gitlab.com/accumulatenetwork/accumulate/test/helpers"
	"gitlab.com/accumulatenetwork/accumulate/test/simulator"
	acctesting "gitlab.com/accumulatenetwork/accumulate/test/testing"
)

// Once the network turns on KourouPatch1, a transaction whose body fails
// validation is refused in a block as it is when submitted, and is not recorded
// as pending. Under v2-kourou without the patch it still is, so blocks executed
// before the patch replay as they did.
func TestInvalidBodyNotRecordedAsPending(t *testing.T) {
	t.Run("Patched", func(t *testing.T) {
		st, pending := invalidBodyInBlock(t, network.KourouPatch1, false)
		require.Empty(t, pending)
		require.ErrorIs(t, st.AsError(), errors.BadRequest)
		require.ErrorContains(t, st.AsError(), "invalid transaction")
	})
	t.Run("Kourou", func(t *testing.T) {
		_, pending := invalidBodyInBlock(t, 0, false)
		require.Len(t, pending, 1)
	})

	// A valid body signed below the threshold is still pending with the patch
	t.Run("Honest", func(t *testing.T) {
		st, pending := invalidBodyInBlock(t, network.KourouPatch1, true)
		require.Len(t, pending, 1)
		require.Equal(t, errors.Pending, st.Code)
	})
}

// invalidBodyInBlock signs a WriteData with a legacy data entry, which
// validation refuses, below its page's threshold, and puts it in a block past
// validation. With valid, the entry is a double-hash entry, which validation
// accepts. It returns the transaction's status and the pending list of the
// signing book.
func invalidBodyInBlock(t *testing.T, patch uint64, valid bool) (*TransactionStatus, []*url.TxID) {
	alice := url.MustParse("alice")
	aliceKey := acctesting.GenerateKey(alice)
	otherKey := acctesting.GenerateKey(alice, "other")

	sim := NewSim(t,
		simulator.SimpleNetwork(t.Name(), 1, 1),
		simulator.GenesisWith(GenesisTime, &core.GlobalValues{
			ExecutorVersion: ExecutorVersionV2Kourou,
			Globals:         &NetworkGlobals{KourouPatch: patch},
		}),
	)
	MakeIdentity(t, sim.DatabaseFor(alice), alice, aliceKey[32:])
	UpdateAccount(t, sim.DatabaseFor(alice), alice.JoinPath("book", "1"), func(p *KeyPage) {
		p.CreditBalance = 1e9
		h := sha256.Sum256(otherKey[32:])
		p.AddKeySpec(&KeySpec{PublicKeyHash: h[:]})
		p.AcceptThreshold = 2
	})
	MakeAccount(t, sim.DatabaseFor(alice), &DataAccount{Url: alice.JoinPath("data"), AccountAuth: AccountAuth{Authorities: []AuthorityEntry{{Url: alice.JoinPath("book")}}}})

	var entry DataEntry = &AccumulateDataEntry{Data: [][]byte{{1}, {2}, {3}, {4}}}
	if valid {
		entry = &DoubleHashDataEntry{Data: [][]byte{{1}, {2}, {3}, {4}}}
	}
	env := MustBuild(t,
		build.Transaction().For(alice, "data").
			Body(&WriteData{Entry: entry}).
			SignWith(alice, "book", "1").Version(1).Timestamp(1).PrivateKey(aliceKey))

	// Submitted, it is refused
	if !valid {
		st := sim.SubmitTxn(env)
		require.Error(t, st.AsError(), "submitted")
	}

	// In a proposed block, past validation
	sim.S.SetNodeBlockHook("BVN0", func(_ int, _ execute.BlockParams, envs []*messaging.Envelope) ([]*messaging.Envelope, bool) {
		return append(envs, env), false
	})
	sim.StepN(5)

	var pending []*url.TxID
	var st *TransactionStatus
	View(t, sim.DatabaseFor(alice), func(batch *database.Batch) {
		var err error
		pending, err = batch.Account(alice.JoinPath("book")).Pending().Get()
		require.NoError(t, err)
		st, err = batch.Transaction2(env.Transaction[0].ID().Hash()).Status().Get()
		require.NoError(t, err)
	})
	return st, pending
}
