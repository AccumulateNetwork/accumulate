// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package adapter

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/execute"
	"gitlab.com/accumulatenetwork/accumulate/pkg/consensus/types"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// gatedExec applies the executors' envelope check at V2Canaveral and
// otherwise behaves as fakeExec, so an envelope the check misses is processed
// and one it catches is not. TestMLDSA87EnvelopeGatePositions (test/e2e) runs
// the same positions through the real executors and this layer.
type gatedExec struct {
	fakeExec
	calls   int
	version protocol.ExecutorVersion // V2Canaveral if zero
}

func (x *gatedExec) gate(env *messaging.Envelope) error {
	x.calls++
	v := x.version
	if v == 0 {
		v = protocol.ExecutorVersionV2Canaveral
	}
	err := execute.CheckEnvelopeWireElements(v, v, env)
	if err != nil {
		return errors.UnknownError.Wrap(err)
	}
	return nil
}

func (x *gatedExec) Validate(env *messaging.Envelope, _ bool) ([]*protocol.TransactionStatus, error) {
	if err := x.gate(env); err != nil {
		return nil, err
	}
	return []*protocol.TransactionStatus{{TxID: protocol.AcmeUrl().WithTxID([32]byte{1})}}, nil
}

func (x *gatedExec) Begin(params execute.BlockParams) (execute.Block, error) {
	b, err := x.fakeExec.Begin(params)
	if err != nil {
		return nil, err
	}
	return gatedBlock{Block: b, x: x}, nil
}

type gatedBlock struct {
	execute.Block
	x *gatedExec
}

func (b gatedBlock) Process(env *messaging.Envelope) ([]*protocol.TransactionStatus, error) {
	if err := b.x.gate(env); err != nil {
		return nil, err
	}
	return b.Block.Process(env)
}

// Before Starbase, transaction validation and block production give an
// envelope that contains an MLDSA87 signature the outcome they give an
// envelope that fails to decode: validation refuses it, and a block that
// carries it executes nothing of it and has the same hash. This is the
// DAG-BFT counterpart of the ABCI mapping test on main.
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
		t.Run(name, func(t *testing.T) { testGatedEnvelopeResult(t, env, ml, protocol.ExecutorVersionV2Canaveral) })
	}
}

// testGatedEnvelopeResult checks that, at the given executor version, the
// envelope that holds the gated element (a signature or a key page operation)
// gets the result of the same envelope with the element's type replaced by
// one no release knows.
func testGatedEnvelopeResult(t *testing.T, env *messaging.Envelope, elem interface{ MarshalBinary() ([]byte, error) }, version protocol.ExecutorVersion) {
	good, err := env.MarshalBinary()
	require.NoError(t, err)

	// The same bytes with the gated type (signature type 18 or 19, key page
	// operation type 9) replaced by a type no release knows: this binary
	// fails to decode them exactly where a release without the type fails to
	// decode the original
	elemBytes, err := elem.MarshalBinary()
	require.NoError(t, err)
	require.Equal(t, byte(0x01), elemBytes[0])
	i := bytes.Index(good, elemBytes)
	require.Positive(t, i)
	undecodable := bytes.Clone(good)
	undecodable[i+1] = 0x7f

	// The gate names the element it refuses
	var want string
	switch elem := elem.(type) {
	case protocol.Signature:
		want = fmt.Sprintf("unsupported signature type %v", elem.Type())
	case protocol.KeyPageOperation:
		want = fmt.Sprintf("unsupported key page operation %v", elem.Type())
	default:
		t.Fatalf("unexpected gated element %T", elem)
	}
	testGatedEnvelopeBytes(t, good, undecodable, version, want)
}

// testGatedEnvelopeBytes checks that, at the given executor version,
// validation and block production give the good envelope the result they give
// the undecodable bytes. Validation refuses the good envelope with the given
// error.
func testGatedEnvelopeBytes(t *testing.T, good, undecodable []byte, version protocol.ExecutorVersion, want string) {
	logs := captureWarnings(t)
	require.NoError(t, new(messaging.Envelope).UnmarshalBinary(good))
	require.Error(t, new(messaging.Envelope).UnmarshalBinary(undecodable))

	// Validation
	x := &gatedExec{version: version}
	bridge, err := NewExecutorBridge(ExecutorBridgeConfig{Executor: x, PartitionID: "bvn1"})
	require.NoError(t, err)
	require.Error(t, bridge.ValidateTransaction(undecodable))
	require.Zero(t, x.calls, "the executor saw an undecodable envelope")
	err = bridge.ValidateTransaction(good)
	require.ErrorIs(t, err, errors.BadRequest)
	require.ErrorContains(t, err, want)
	require.Equal(t, 1, x.calls)

	// Block production
	produce := func(tx []byte) ([32]byte, *gatedExec) {
		x := &gatedExec{version: version}
		bridge, err := NewExecutorBridge(ExecutorBridgeConfig{Executor: x, PartitionID: "bvn1"})
		require.NoError(t, err)
		hash, err := bridge.ProduceBlock(context.Background(), BlockParams{
			Index:   9,
			Time:    time.Unix(100, 0),
			Batches: []*types.Batch{types.NewBatch([][]byte{tx})},
		})
		require.NoError(t, err, "one refused envelope must not fail the block")
		return hash, x
	}
	wantHash, xu := produce(undecodable)
	require.Zero(t, xu.calls, "the executor saw an undecodable envelope")
	got, xg := produce(good)
	require.Equal(t, 1, xg.calls)
	require.Empty(t, xu.processed)
	require.Empty(t, xg.processed, "a message of the envelope was executed")
	require.Equal(t, wantHash, got, "the block hash differs from that of a block with an undecodable envelope")

	recs := logs.matching("Block execution accounting")
	require.Len(t, recs, 2)
	for _, r := range recs {
		require.Equal(t, "0", attrsOf(r)["executed"], "the envelope was counted as executed")
	}
}
