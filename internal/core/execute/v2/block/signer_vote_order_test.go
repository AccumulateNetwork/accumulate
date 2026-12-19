// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package block

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/execute"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/network"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// A page's active signature set can hold signatures for two delegation routes
// that have both decided, here an accept for the page's own book and a reject
// for dave's book, which delegates to it (when the transaction is held, the
// set is kept after the page votes). Once the network turns on KourouPatch1,
// the page's vote for a route is decided by the signatures for that route
// only, the same on every node. Under v2-kourou without the patch it is
// decided as before: by whichever route the loop reaches first.
func TestSignerVoteByRoute(t *testing.T) {
	page := protocol.AccountUrl("alice", "book", "1")
	daveRoute := []*url.URL{protocol.AccountUrl("dave", "book", "1")}
	txn := &protocol.Transaction{
		Header: protocol.TransactionHeader{Principal: protocol.AccountUrl("alice", "data")},
		Body:   &protocol.WriteData{Entry: &protocol.DoubleHashDataEntry{Data: [][]byte{{1}}}},
	}
	key := func(ts uint64, vote protocol.VoteType) *messaging.SignatureMessage {
		return &messaging.SignatureMessage{TxID: txn.ID(), Signature: &protocol.ED25519Signature{
			PublicKey: make([]byte, 32), Signer: page, SignerVersion: 1, Timestamp: ts, Vote: vote}}
	}
	accept := key(1, protocol.VoteTypeAccept)
	reject := key(2, protocol.VoteTypeReject)

	vote := func(patch uint64, delegators []*url.URL) protocol.VoteType {
		db := database.OpenInMemory(nil)
		batch := db.Begin(true)
		defer batch.Discard()
		require.NoError(t, batch.Account(page.Identity()).Main().Put(&protocol.KeyBook{
			Url: page.Identity(), PageCount: 1,
			AccountAuth: protocol.AccountAuth{Authorities: []protocol.AuthorityEntry{{Url: page.Identity()}}},
		}))
		require.NoError(t, batch.Account(page).Main().Put(&protocol.KeyPage{
			Url: page, Version: 1, AcceptThreshold: 1,
			Keys: []*protocol.KeySpec{{PublicKeyHash: make([]byte, 32)}},
		}))
		require.NoError(t, batch.Account(page).Transaction(txn.ID().Hash()).Signatures().Put([]*database.SignatureSetEntry{
			{KeyIndex: 0, Version: 1, Hash: accept.Hash()},
			{KeyIndex: 0, Version: 1, Hash: reject.Hash(), Path: daveRoute},
		}))

		globals := new(Globals)
		globals.Active.ExecutorVersion = protocol.ExecutorVersionV2Kourou
		globals.Active.Globals = &protocol.NetworkGlobals{KourouPatch: patch}
		x := &Executor{globals: globals}
		x.Describe = execute.DescribeShim{PartitionId: "BVN1"}
		root := &MessageContext{bundle: &bundle{Block: &Block{Executor: x}, messages: []messaging.Message{accept, reject}}}
		ctx := root.txnWith(txn).sigWith(reject.Signature)

		v, err := ctx.authorityWillVote(batch, page.Identity(), delegators)
		require.NoError(t, err)
		require.NotNil(t, v)
		return v.Vote
	}

	for i := 0; i < 50; i++ {
		require.Equal(t, protocol.VoteTypeAccept, vote(network.KourouPatch1, nil), "with the patch, alice's own route")
		require.Equal(t, protocol.VoteTypeReject, vote(network.KourouPatch1, daveRoute), "with the patch, dave's route")
	}

	seen := map[protocol.VoteType]bool{}
	for i := 0; i < 100; i++ {
		seen[vote(0, daveRoute)] = true
	}
	for v := range seen {
		require.Contains(t, []protocol.VoteType{protocol.VoteTypeAccept, protocol.VoteTypeReject}, v)
	}
	t.Logf("without the patch, dave's route over 100 runs: %v", seen)
}
