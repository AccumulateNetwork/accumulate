// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package block

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/api/routing"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/execute"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/execute/internal"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/network"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// Once the network turns on KourouPatch1, an authority's vote is accepted only
// from the partition the authority routes to. Until then, including under
// v2-kourou as Kermit ran it, the sender is not checked.
func TestAuthoritySignatureSource(t *testing.T) {
	bob := protocol.AccountUrl("bob")
	table := &protocol.RoutingTable{
		Routes: []protocol.Route{
			{Length: 1, Value: 0, Partition: "BVN1"},
			{Length: 1, Value: 1, Partition: "BVN2"},
		},
		Overrides: []protocol.RouteOverride{
			{Account: protocol.AccountUrl("alice"), Partition: "BVN1"},
			{Account: bob, Partition: "BVN2"},
		},
	}

	run := func(patch uint64, self string, wrap func(messaging.Message) messaging.Message) error {
		globals := new(Globals)
		globals.Active.ExecutorVersion = protocol.ExecutorVersionV2Kourou
		globals.Active.Globals = &protocol.NetworkGlobals{KourouPatch: patch}
		x := &Executor{globals: globals}
		x.Describe = execute.DescribeShim{PartitionId: self}
		x.Router = routing.NewRouter(routing.RouterOptions{Initial: table})

		txn := &protocol.Transaction{
			Header: protocol.TransactionHeader{Principal: protocol.AccountUrl("alice", "data")},
			Body:   &protocol.WriteData{Entry: &protocol.DoubleHashDataEntry{Data: [][]byte{{1}}}},
		}
		sig := &protocol.AuthoritySignature{
			Origin:    bob.JoinPath("book", "1"),
			Authority: bob.JoinPath("book"),
			TxID:      txn.ID(),
		}
		msg := &messaging.SignatureMessage{Signature: sig, TxID: txn.ID()}

		root := &MessageContext{bundle: &bundle{Block: &Block{Executor: x}}, message: &messaging.SyntheticMessage{}}
		outer := wrap(msg)
		ctx := root.childWith(outer)
		if outer != msg {
			ctx = ctx.childWith(msg)
		}
		_, err := AuthoritySignature{}.check(nil, ctx.txnWith(txn).sigWith(sig))
		return err
	}
	from := func(source string) func(messaging.Message) messaging.Message {
		return func(m messaging.Message) messaging.Message {
			return &messaging.SequencedMessage{Message: m, Source: protocol.PartitionUrl(source), Destination: protocol.PartitionUrl("BVN1"), Number: 1}
		}
	}
	local := func(m messaging.Message) messaging.Message { return &internal.PseudoSynthetic{Message: m} }

	require.NoError(t, run(network.KourouPatch1, "BVN1", from("BVN2")), "from the authority's partition")
	require.NoError(t, run(network.KourouPatch1, "BVN1", from("bvn2")), "names compare without case")
	require.NoError(t, run(network.KourouPatch1, "BVN2", local), "produced on the authority's partition")
	require.ErrorIs(t, run(network.KourouPatch1, "BVN1", from("BVN1")), errors.Unauthorized, "from another partition")
	require.ErrorIs(t, run(network.KourouPatch1, "BVN1", local), errors.Unauthorized, "produced on another partition")

	require.NoError(t, run(0, "BVN1", from("BVN1")), "from another partition under v2-kourou without the patch")
	require.NoError(t, run(0, "BVN1", local), "produced on another partition under v2-kourou without the patch")
}
