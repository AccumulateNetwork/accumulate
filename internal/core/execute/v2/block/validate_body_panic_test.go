// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package block

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/execute/v2/chain"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/network"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// panicValidator is an executor whose Validate panics with the given value.
type panicValidator struct {
	chain.TransactionExecutor
	value any
}

func (panicValidator) Type() protocol.TransactionType { return protocol.TransactionTypeWriteData }

func (x panicValidator) Validate(*chain.StateManager, *chain.Delivery) (protocol.TransactionResult, error) {
	panic(x.value)
}

// Once KourouPatch1 is on, the body of a transaction in a block is validated
// during DeliverTx, where a panic halts the node. A body whose Validate panics
// is refused instead, with the same error on every node whatever the panic.
func TestValidateBodyInBlockRecoversPanic(t *testing.T) {
	run := func(value any) error {
		globals := new(Globals)
		globals.Active.ExecutorVersion = protocol.ExecutorVersionV2Kourou
		globals.Active.Globals = &protocol.NetworkGlobals{KourouPatch: network.KourouPatch1}
		x := &Executor{globals: globals, executors: map[protocol.TransactionType]chain.TransactionExecutor{
			protocol.TransactionTypeWriteData: panicValidator{value: value},
		}}
		ctx := &MessageContext{bundle: &bundle{Block: &Block{Executor: x}}}
		txn := &protocol.Transaction{
			Header: protocol.TransactionHeader{Principal: protocol.AccountUrl("foo")},
			Body:   &protocol.WriteData{},
		}

		var err error
		require.NotPanics(t, func() {
			_, err = TransactionMessage{}.validateBodyInBlock(ctx, txn, false)
		})
		return err
	}

	var p *protocol.WriteData
	err1 := run("boom")
	err2 := run(errors.InternalError.With("other"))
	err3 := func() (err error) {
		defer func() { err = run(recover()) }()
		_ = p.Entry // nil pointer dereference
		return nil
	}()

	require.ErrorIs(t, err1, errors.BadRequest)
	require.Equal(t, "validating writeData panicked", err1.Error())
	require.Equal(t, err1.Error(), err2.Error())
	require.Equal(t, err1.Error(), err3.Error())

	// The recorded error is the same whatever the panic
	b1, err := err1.(*errors.Error).MarshalBinary()
	require.NoError(t, err)
	b2, err := err2.(*errors.Error).MarshalBinary()
	require.NoError(t, err)
	require.Equal(t, b1, b2)
}
