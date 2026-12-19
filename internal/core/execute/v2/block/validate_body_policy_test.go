// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package block

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/execute/internal"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/execute/v2/chain"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// The body of a transaction in a block is validated as internal only for a
// transaction that a network update replays, from the transaction's own
// context. A signature validates the transaction it signs as submitted, even
// when it arrives within a synthetic message, for which isWithin reports every
// message type: before V2Wallops a SetSignaturePolicy operation is refused
// there.
func TestValidateBodySetSignaturePolicyInternal(t *testing.T) {
	txn := &protocol.Transaction{
		Header: protocol.TransactionHeader{Principal: protocol.AccountUrl("alice", "book", "1")},
		Body: &protocol.UpdateKeyPage{Operation: []protocol.KeyPageOperation{
			&protocol.SetSignaturePolicyKeyPageOperation{Accepted: []protocol.SignatureFamily{protocol.SignatureFamilyMLDSA}},
		}},
	}
	root := func(version protocol.ExecutorVersion) *MessageContext {
		globals := new(Globals)
		globals.Active.ExecutorVersion = version
		x := &Executor{globals: globals, executors: map[protocol.TransactionType]chain.TransactionExecutor{
			protocol.TransactionTypeUpdateKeyPage: chain.UpdateKeyPage{},
		}}
		return &MessageContext{bundle: &bundle{Block: &Block{Executor: x}}, message: &messaging.BlockAnchor{}}
	}

	// A signature delivered within a synthetic message, as a cross-partition
	// authority signature is
	signatureCtx := func(version protocol.ExecutorVersion) *MessageContext {
		return root(version).
			childWith(&messaging.SyntheticMessage{}).
			childWith(&messaging.SequencedMessage{}).
			childWith(&messaging.SignatureMessage{Signature: &protocol.AuthoritySignature{}})
	}

	// The transaction a network update replays
	replayCtx := func(version protocol.ExecutorVersion) *MessageContext {
		return root(version).
			childWith(&internal.NetworkUpdate{}).
			childWith(&messaging.TransactionMessage{Transaction: txn})
	}

	t.Run("A signature in a synthetic message before V2Wallops", func(t *testing.T) {
		ctx := signatureCtx(protocol.ExecutorVersionV2Starbase)
		require.True(t, ctx.isWithin(internal.MessageTypeNetworkUpdate), "isWithin reports any type within a synthetic message")
		_, err := TransactionMessage{}.validateBodyInBlock(ctx, txn, false)
		require.ErrorIs(t, err, errors.BadRequest)
		require.ErrorContains(t, err, "invalid operation")
	})

	t.Run("A signature in a synthetic message at V2Wallops", func(t *testing.T) {
		_, err := TransactionMessage{}.validateBodyInBlock(signatureCtx(protocol.ExecutorVersionV2Wallops), txn, false)
		require.NoError(t, err)
	})

	t.Run("A network update replay before V2Wallops", func(t *testing.T) {
		ctx := replayCtx(protocol.ExecutorVersionV2Starbase)
		_, err := TransactionMessage{}.validateBodyInBlock(ctx, txn, ctx.isWithin(internal.MessageTypeNetworkUpdate))
		require.NoError(t, err)
	})

	t.Run("A submitted transaction before V2Wallops", func(t *testing.T) {
		_, err := TransactionMessage{}.validateBody(root(protocol.ExecutorVersionV2Starbase), txn, false)
		require.ErrorContains(t, err, "invalid operation")
	})
}
