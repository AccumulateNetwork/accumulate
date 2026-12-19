// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

//go:build !debug

// Not built with -tags debug: the debug observer collapses an account's state
// components into one hash, so no body is served beside a historical receipt,
// and these tests are about the body.

package api_test

import (
	"context"
	"crypto/sha256"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/pkg/api/v3"
	. "gitlab.com/accumulatenetwork/accumulate/protocol"
)

// TestForHeight_SystemLedger asks the querier for the partition's own system
// ledger at a past block. The ledger is the account a client reads to learn the
// executor version a block ran under, and its body dates itself, so the answer
// for block B must be the ledger whose Index is B.
//
// This used to fail with "cannot generate a receipt when there are uncommitted
// changes" for every height: resolving the request registered a main-index
// chain on the ledger, which has none, and the ledger was then too dirty to
// bind the historical root.
func TestForHeight_SystemLedger(t *testing.T) {
	f := newHistoricalFixture(t, 10_000)

	// Where alice lives, and so which partition the querier serves
	part, err := f.sim.Router().RouteAccount(f.alice)
	require.NoError(t, err)
	ledgerUrl := PartitionUrl(part).JoinPath(Ledger)

	query := func(forHeight uint64) (*api.AccountRecord, error) {
		q := new(api.DefaultQuery)
		q.IncludeReceipt = &api.ReceiptOptions{ForAny: true, ForHeight: forHeight}
		return f.querier.QueryAccount(context.Background(), ledgerUrl, q)
	}

	current, err := query(0)
	require.NoError(t, err)
	require.NotNil(t, current.Receipt)

	// The control: an ordinary account on the same node is answered
	ordinary := 0
	for h := uint64(1); h <= current.Receipt.LocalBlock; h++ {
		if _, err := f.query(t, h); err == nil {
			ordinary++
		}
	}
	require.Greater(t, ordinary, 3, "the fixture does not answer historical queries at all")

	answered, exact := 0, 0
	for h := uint64(1); h <= current.Receipt.LocalBlock; h++ {
		r, err := query(h)
		if err != nil {
			// The only acceptable refusals are the documented ones: the newest
			// block's root is not recorded yet, or the height is outside what
			// the node retained
			require.NotContainsf(t, err.Error(), "uncommitted changes", "height %d", h)
			continue
		}
		require.NotNilf(t, r.Receipt, "height %d", h)
		require.Truef(t, r.Receipt.Validate(nil), "height %d does not validate", h)
		require.Equalf(t, current.Receipt.Anchor, r.Receipt.Anchor, "height %d", h)
		require.LessOrEqualf(t, r.Receipt.ForHeight, h, "height %d resolved forward", h)

		// The body is served, it is the ledger of the resolved block, and the
		// receipt starts at its hash
		require.Truef(t, r.Receipt.StartsAtMainState, "height %d: no body served", h)
		ledger, ok := r.Account.(*SystemLedger)
		require.Truef(t, ok, "height %d: body is %T", h, r.Account)
		require.Equalf(t, r.Receipt.ForHeight, ledger.Index, "height %d", h)

		encoded, err := ledger.MarshalBinary()
		require.NoError(t, err)
		start := sha256.Sum256(encoded)
		require.Equalf(t, start[:], r.Receipt.Start, "height %d", h)

		answered++
		if ledger.Index == h {
			exact++
		}
	}
	require.Greaterf(t, answered, 5, "only %d heights were answered for the ledger", answered)
	require.Greaterf(t, exact, 5, "only %d heights returned the ledger of exactly that block", exact)
	require.GreaterOrEqual(t, answered, ordinary, "the ledger was answered at fewer heights than an ordinary account")
	t.Logf("ledger answered at %d heights (%d with Index equal to the height asked); ordinary account at %d", answered, exact, ordinary)
}
