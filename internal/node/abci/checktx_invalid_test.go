// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package abci

import (
	"context"
	"testing"

	abci "github.com/cometbft/cometbft/abci/types"
	"github.com/cometbft/cometbft/libs/log"
	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/execute"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
	"go.opentelemetry.io/otel"
)

// statusExecutor returns, for each message, the status produced by fn.
type statusExecutor struct {
	execute.Executor
	fn func(messaging.Message) *protocol.TransactionStatus
}

func (x *statusExecutor) Validate(env *messaging.Envelope, _ bool) ([]*protocol.TransactionStatus, error) {
	st := make([]*protocol.TransactionStatus, len(env.Messages))
	for i, msg := range env.Messages {
		st[i] = x.fn(msg)
		st[i].TxID = msg.ID()
	}
	return st, nil
}

func checkTxWith(t *testing.T, fn func(messaging.Message) *protocol.TransactionStatus, msgs ...messaging.Message) *abci.ResponseCheckTx {
	t.Helper()
	app := &Accumulator{
		AccumulatorOptions: AccumulatorOptions{
			Executor: &statusExecutor{fn: fn},
			Tracer:   otel.Tracer("test"),
			Logger:   log.NewNopLogger(),
		},
		logger: log.NewNopLogger(),
		ready:  true,
	}
	raw, err := (&messaging.Envelope{Messages: msgs}).MarshalBinary()
	require.NoError(t, err)

	var res *abci.ResponseCheckTx
	for _, typ := range []abci.CheckTxType{abci.CheckTxType_New, abci.CheckTxType_Recheck} {
		r, err := app.CheckTx(context.Background(), &abci.RequestCheckTx{Tx: raw, Type: typ})
		require.NoError(t, err)
		if res != nil {
			require.Equal(t, res.Code, r.Code, "new and recheck disagree")
		}
		res = r
	}
	return res
}

func failWith(err *errors.Error) *protocol.TransactionStatus {
	st := new(protocol.TransactionStatus)
	st.Set(err)
	return st
}

func okStatus() *protocol.TransactionStatus { return &protocol.TransactionStatus{Code: errors.OK} }

// An envelope is refused when any of its messages fails, even if none of them is
// a user message (#4673).
func TestCheckTx_RefusesInvalidEnvelope(t *testing.T) {
	summary := &messaging.BlockSummary{Partition: protocol.Directory, Index: 10}
	anchor := &messaging.BlockAnchor{Anchor: &messaging.SequencedMessage{
		Message:     &messaging.TransactionMessage{Transaction: &protocol.Transaction{Header: protocol.TransactionHeader{Principal: protocol.DnUrl().JoinPath(protocol.AnchorPool)}, Body: &protocol.DirectoryAnchor{}}},
		Source:      protocol.DnUrl(),
		Destination: protocol.PartitionUrl("BVN0"),
		Number:      1,
	}}
	anchor2 := anchor.Copy()
	anchor2.Anchor.(*messaging.SequencedMessage).Number = 2
	unsupported := errors.BadRequest.WithFormat("unsupported message type %v", summary.Type())
	invalid := errors.BadRequest.With("missing signature")

	t.Run("Only unsupported", func(t *testing.T) {
		res := checkTxWith(t, func(messaging.Message) *protocol.TransactionStatus { return failWith(unsupported) }, summary)
		require.NotZero(t, res.Code)
		require.Contains(t, res.Log, "unsupported message type")
	})

	t.Run("Unsupported beside a valid message", func(t *testing.T) {
		res := checkTxWith(t, func(m messaging.Message) *protocol.TransactionStatus {
			if m.Type() == messaging.MessageTypeBlockSummary {
				// Wrapped, as a nested validator would return it
				return failWith(errors.UnknownError.Wrap(unsupported).(*errors.Error))
			}
			return okStatus()
		}, anchor, summary)
		require.NotZero(t, res.Code)
		require.Contains(t, res.Log, "unsupported message type")
	})

	t.Run("All system messages fail", func(t *testing.T) {
		res := checkTxWith(t, func(messaging.Message) *protocol.TransactionStatus { return failWith(invalid) }, anchor)
		require.NotZero(t, res.Code)
		require.Contains(t, res.Log, "missing signature")
	})

	t.Run("Valid anchor", func(t *testing.T) {
		res := checkTxWith(t, func(messaging.Message) *protocol.TransactionStatus { return okStatus() }, anchor)
		require.Zero(t, res.Code, res.Log)
	})

	t.Run("Already delivered", func(t *testing.T) {
		res := checkTxWith(t, func(messaging.Message) *protocol.TransactionStatus {
			return &protocol.TransactionStatus{Code: errors.Delivered}
		}, anchor)
		require.Zero(t, res.Code, res.Log)
	})

	t.Run("One of two system messages fails", func(t *testing.T) {
		var n int
		res := checkTxWith(t, func(messaging.Message) *protocol.TransactionStatus {
			n++
			if n%2 == 0 {
				return failWith(invalid)
			}
			return okStatus()
		}, anchor, anchor2)
		require.NotZero(t, res.Code)
		require.Contains(t, res.Log, "missing signature")
	})

	t.Run("No messages", func(t *testing.T) {
		res := checkTxWith(t, func(messaging.Message) *protocol.TransactionStatus { return okStatus() })
		require.NotZero(t, res.Code)
	})
}
