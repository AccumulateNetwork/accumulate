// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package block

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/execute/v2/chain"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/network"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// Once the network turns on KourouPatch1, a delivered message is not recorded
// as pending again. Under v2-kourou without the patch it is, so blocks executed
// before the patch replay as they did.
func TestRecordPendingKeepsDelivered(t *testing.T) {
	run := func(t *testing.T, patch uint64) (*protocol.TransactionStatus, int) {
		globals := new(Globals)
		globals.Active.ExecutorVersion = protocol.ExecutorVersionV2Kourou
		globals.Active.Globals = &protocol.NetworkGlobals{KourouPatch: patch}
		b := &bundle{Block: &Block{Executor: &Executor{globals: globals}}}
		b.state = orderedMap[[32]byte, *chain.ProcessTransactionState]{cmp: func(u, v [32]byte) int { return bytes.Compare(u[:], v[:]) }}

		msg := &messaging.TransactionMessage{Transaction: &protocol.Transaction{
			Header: protocol.TransactionHeader{Principal: protocol.AccountUrl("foo")},
			Body:   &protocol.SyntheticDepositTokens{},
		}}
		ctx := &MessageContext{bundle: b, message: msg}

		batch := database.OpenInMemory(nil).Begin(true)
		defer batch.Discard()
		h := msg.Hash()
		require.NoError(t, batch.Transaction(h[:]).Status().Put(&protocol.TransactionStatus{TxID: msg.ID(), Code: errors.Delivered}))

		_, err := ctx.recordPending(batch)
		require.NoError(t, err)

		status, err := batch.Transaction(h[:]).Status().Get()
		require.NoError(t, err)
		pending, err := batch.Account(protocol.AccountUrl("foo")).Pending().Get()
		require.NoError(t, err)
		return status, len(pending)
	}

	t.Run("Patched", func(t *testing.T) {
		status, pending := run(t, network.KourouPatch1)
		require.True(t, status.Delivered())
		require.Zero(t, pending)
	})
	t.Run("Kourou", func(t *testing.T) {
		status, pending := run(t, 0)
		require.Equal(t, errors.Pending, status.Code)
		require.Equal(t, 1, pending)
	})
}
