// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package abci

import (
	"bytes"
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

// gatedExecutor applies the executors' envelope check at V2Kourou and
// otherwise accepts the envelope with one status per transaction, so an
// envelope the check misses gets a different result than one that fails to
// decode. TestMLDSA87EnvelopeGatePositions (test/e2e) runs the same positions
// through the real executors and this layer.
type gatedExecutor struct {
	execute.Executor
	calls int
}

func (x *gatedExecutor) Validate(env *messaging.Envelope, _ bool) ([]*protocol.TransactionStatus, error) {
	x.calls++
	err := execute.CheckEnvelopeSignatureTypes(protocol.ExecutorVersionV2Kourou, env)
	if err != nil {
		return nil, errors.UnknownError.Wrap(err)
	}
	return []*protocol.TransactionStatus{{TxID: protocol.AcmeUrl().WithTxID([32]byte{1})}}, nil
}

type gatedBlock struct {
	execute.Block
	x *gatedExecutor
}

func (b gatedBlock) Params() execute.BlockParams {
	return execute.BlockParams{Context: context.Background()}
}

func (b gatedBlock) Process(env *messaging.Envelope) ([]*protocol.TransactionStatus, error) {
	return b.x.Validate(env, false)
}

// Before Starbase, CheckTx and block delivery give an envelope that contains
// an MLDSA87 signature the result they give an envelope that fails to decode:
// the same code and data, the fields CometBFT keeps in the results hash
// (Info and Log, which carry the error text, are not kept). This test covers
// the mapping from the executors' rejection to the ABCI result.
func TestMLDSA87EnvelopeResultMatchesUndecodable(t *testing.T) {
	ml := &protocol.MLDSA87Signature{PublicKey: []byte{1}, Signature: []byte{2}}
	burn := &protocol.Transaction{Header: protocol.TransactionHeader{Principal: protocol.AcmeUrl()}, Body: &protocol.BurnTokens{}}
	fwd := &protocol.Transaction{
		Header: protocol.TransactionHeader{Principal: protocol.AcmeUrl()},
		Body:   &protocol.SyntheticForwardTransaction{Signatures: []protocol.RemoteSignature{{Destination: protocol.AcmeUrl(), Signature: ml}}},
	}
	ed := &protocol.ED25519Signature{PublicKey: []byte{3}}
	cases := map[string]*messaging.Envelope{
		"delegated signature": {
			Transaction: []*protocol.Transaction{burn},
			Signatures:  []protocol.Signature{ed, &protocol.DelegatedSignature{Signature: ml, Delegator: protocol.AcmeUrl()}},
		},
		"forwarded signature in a transaction body": {
			Messages: []messaging.Message{
				&messaging.TransactionMessage{Transaction: fwd},
				&messaging.SignatureMessage{Signature: ed, TxID: fwd.ID()},
			},
		},
		"network update body": {
			Transaction: []*protocol.Transaction{burn},
			Signatures:  []protocol.Signature{ed},
			Messages:    []messaging.Message{&messaging.NetworkUpdate{Accounts: []*protocol.NetworkAccountUpdate{{Name: "x", Body: fwd.Body}}}},
		},
	}
	for name, env := range cases {
		t.Run(name, func(t *testing.T) { testMLDSA87EnvelopeResult(t, env, ml) })
	}
}

func testMLDSA87EnvelopeResult(t *testing.T, env *messaging.Envelope, ml *protocol.MLDSA87Signature) {
	good, err := env.MarshalBinary()
	require.NoError(t, err)

	// The same bytes with the MLDSA87 type (18) replaced by a type no
	// release knows: this binary fails to decode them exactly where a
	// release without MLDSA87 fails to decode the original
	mlBytes, err := ml.MarshalBinary()
	require.NoError(t, err)
	require.Equal(t, []byte{0x01, 0x12}, mlBytes[:2])
	i := bytes.Index(good, mlBytes)
	require.Positive(t, i)
	undecodable := bytes.Clone(good)
	undecodable[i+1] = 0x7f
	require.Error(t, new(messaging.Envelope).UnmarshalBinary(undecodable))

	x := new(gatedExecutor)
	app := &Accumulator{logger: log.NewNopLogger(), ready: true}
	app.Executor = x
	app.Tracer = otel.Tracer("test")
	app.block = gatedBlock{x: x}

	// CheckTx
	for _, typ := range []abci.CheckTxType{abci.CheckTxType_New, abci.CheckTxType_Recheck} {
		x.calls = 0
		want, err := app.CheckTx(context.Background(), &abci.RequestCheckTx{Tx: undecodable, Type: typ})
		require.NoError(t, err)
		require.Zero(t, x.calls, "the executor saw an undecodable envelope")
		got, err := app.CheckTx(context.Background(), &abci.RequestCheckTx{Tx: good, Type: typ})
		require.NoError(t, err)
		require.Equal(t, 1, x.calls)

		require.Equal(t, uint32(protocol.ErrorCodeFailed), want.Code)
		require.Equal(t, want.Code, got.Code)
		require.Equal(t, want.Data, got.Data)
		require.Nil(t, got.Data)
		require.Equal(t, want.GasWanted, got.GasWanted)
		require.Equal(t, want.GasUsed, got.GasUsed)
	}

	// Block delivery
	x.calls = 0
	want := app.deliverTx(undecodable)
	require.Zero(t, x.calls, "the executor saw an undecodable envelope")
	got := app.deliverTx(good)
	require.Equal(t, 1, x.calls)

	require.Equal(t, uint32(protocol.ErrorCodeFailed), want.Code)
	require.Equal(t, want.Code, got.Code)
	require.Equal(t, want.Data, got.Data)
	require.Nil(t, got.Data)
	require.Equal(t, want.GasWanted, got.GasWanted)
	require.Equal(t, want.GasUsed, got.GasUsed)
	require.Zero(t, app.txct, "no message of either envelope was counted as delivered")
}
