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
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
	"go.opentelemetry.io/otel"
)

// panickingExecutor panics in Validate while panic is set, and otherwise
// accepts every message.
type panickingExecutor struct {
	execute.Executor
	panic    bool
	validate int
}

func (x *panickingExecutor) Validate(env *messaging.Envelope, _ bool) ([]*protocol.TransactionStatus, error) {
	x.validate++
	if x.panic {
		var txn *protocol.Transaction
		_ = txn.Body.Type() // panics: nil pointer dereference, like the malformed messages of #4572
	}
	st := make([]*protocol.TransactionStatus, len(env.Messages))
	for i, msg := range env.Messages {
		st[i] = &protocol.TransactionStatus{TxID: msg.ID()}
	}
	return st, nil
}

// A panic while checking a transaction refuses that transaction and leaves the
// node running (#4671). Mainnet has a single validator, so a panic that stopped
// the node halted the network.
func TestCheckTx_RecoversFromPanic(t *testing.T) {
	x := new(panickingExecutor)
	var fatal error
	app := &Accumulator{
		AccumulatorOptions: AccumulatorOptions{
			Executor: x,
			Tracer:   otel.Tracer("test"),
			Logger:   log.NewNopLogger(),
		},
		logger: log.NewNopLogger(),
		ready:  true,
	}
	app.OnFatal(func(err error) { fatal = err })

	txn := &protocol.Transaction{
		Header: protocol.TransactionHeader{Principal: protocol.AcmeUrl()},
		Body:   &protocol.WriteData{Entry: &protocol.DoubleHashDataEntry{Data: [][]byte{{1}}}},
	}
	raw, err := (&messaging.Envelope{Messages: []messaging.Message{
		&messaging.TransactionMessage{Transaction: txn},
		&messaging.SignatureMessage{
			Signature: &protocol.ED25519Signature{Signer: protocol.AcmeUrl(), TransactionHash: txn.Hash()},
			TxID:      txn.ID(),
		},
	}}).MarshalBinary()
	require.NoError(t, err)

	for _, typ := range []abci.CheckTxType{abci.CheckTxType_New, abci.CheckTxType_Recheck} {
		t.Run(typ.String(), func(t *testing.T) {
			// A panic refuses the transaction
			x.panic = true
			var res *abci.ResponseCheckTx
			require.NotPanics(t, func() {
				res, err = app.CheckTx(context.Background(), &abci.RequestCheckTx{Tx: raw, Type: typ})
			})
			require.NoError(t, err)
			require.NotNil(t, res)
			require.NotZero(t, res.Code, "a transaction that panicked was accepted")
			require.Contains(t, res.Log, "panicked")
			require.False(t, app.didPanic, "the node was marked as failed")
			require.NoError(t, fatal, "the panic was treated as fatal")

			// The node keeps serving CheckTx
			x.panic = false
			before := x.validate
			res, err = app.CheckTx(context.Background(), &abci.RequestCheckTx{Tx: raw, Type: typ})
			require.NoError(t, err)
			require.Zero(t, res.Code, res.Log)
			require.Equal(t, before+1, x.validate, "the executor was not called")
		})
	}
}

// A message whose type cannot be described is logged as unknown rather than
// panicking a second time while the first panic is being handled.
func TestMessageType_NeverPanics(t *testing.T) {
	require.Equal(t, "nil", messageType(nil))
	require.NotPanics(t, func() { messageType(badMessage{}) })
	require.Contains(t, messageType(badMessage{}), "unknown")
}

type badMessage struct{ messaging.Message }
