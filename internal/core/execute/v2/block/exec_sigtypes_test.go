// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package block

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// newSigTypesExecutor returns an executor with empty globals and no database.
func newSigTypesExecutor() *Executor {
	x := new(Executor)
	x.globalsPtr.Store(new(Globals))
	return x
}

// Before Starbase, Validate and Process reject an envelope that contains an
// MLDSA87 signature as a whole, before reading the database or executing any
// message (this executor has no database, so any further step would panic).
func TestEnvelopeWithMLDSA87RejectedBeforeStarbase(t *testing.T) {
	x := newSigTypesExecutor()
	x.globals().Active.ExecutorVersion = protocol.ExecutorVersionV2Canaveral

	env := &messaging.Envelope{
		Transaction: []*protocol.Transaction{{}},
		Signatures:  []protocol.Signature{&protocol.ED25519Signature{}, &protocol.DelegatedSignature{Signature: &protocol.MLDSA87Signature{}}},
	}

	st, err := x.Validate(env, false)
	require.Nil(t, st)
	require.ErrorIs(t, err, errors.BadRequest)
	require.ErrorContains(t, err, "unsupported signature type mldsa87")

	st, err = (&Block{Executor: x, executorVersion: x.globals().Active.ExecutorVersion}).Process(env)
	require.Nil(t, st)
	require.ErrorIs(t, err, errors.BadRequest)
	require.ErrorContains(t, err, "unsupported signature type mldsa87")

	// From Starbase the check passes the envelope on
	x.globals().Active.ExecutorVersion = protocol.ExecutorVersionV2Starbase
	require.NoError(t, x.checkEnvelopeWireElements(env))
}

// Before Wallops, Validate and Process reject an envelope that contains an
// SLHDSAShake256s signature as a whole (AIP-061 section 10).
func TestEnvelopeWithSLHDSARejectedBeforeWallops(t *testing.T) {
	x := newSigTypesExecutor()
	env := &messaging.Envelope{
		Transaction: []*protocol.Transaction{{}},
		Signatures:  []protocol.Signature{&protocol.MLDSA87Signature{}, &protocol.DelegatedSignature{Signature: &protocol.SLHDSAShake256sSignature{}}},
	}

	for _, v := range []protocol.ExecutorVersion{protocol.ExecutorVersionV2Kourou, protocol.ExecutorVersionV2Starbase} {
		x.globals().Active.ExecutorVersion = v
		st, err := x.Validate(env, false)
		require.Nil(t, st)
		require.ErrorIs(t, err, errors.BadRequest)
		require.ErrorContains(t, err, "unsupported signature type")

		st, err = (&Block{Executor: x, executorVersion: x.globals().Active.ExecutorVersion}).Process(env)
		require.Nil(t, st)
		require.ErrorIs(t, err, errors.BadRequest)
		require.ErrorContains(t, err, "unsupported signature type")
	}

	// From Wallops the check passes the envelope on
	x.globals().Active.ExecutorVersion = protocol.ExecutorVersionV2Wallops
	require.NoError(t, x.checkEnvelopeWireElements(env))
}

// Before Wallops, Validate and Process reject an envelope that contains a
// SetSignaturePolicy operation as a whole, as the release before Wallops
// rejects an envelope it cannot decode. The one exception is a network account
// update sequenced from the Directory Network while Wallops is pending
// (AIP-058 sections 3.3 and 8).
func TestEnvelopeWithSetSignaturePolicyRejectedBeforeWallops(t *testing.T) {
	op := &protocol.SetSignaturePolicyKeyPageOperation{Accepted: []protocol.SignatureFamily{protocol.SignatureFamilyMLDSA}}
	user := &messaging.Envelope{
		Transaction: []*protocol.Transaction{{
			Header: protocol.TransactionHeader{Principal: protocol.AccountUrl("alice", "book", "1")},
			Body:   &protocol.UpdateKeyPage{Operation: []protocol.KeyPageOperation{op}},
		}},
		Signatures: []protocol.Signature{&protocol.ED25519Signature{}},
	}
	update := &messaging.Envelope{Messages: []messaging.Message{&messaging.SyntheticMessage{
		Message: &messaging.SequencedMessage{
			Source:      protocol.DnUrl(),
			Destination: protocol.PartitionUrl("BVN0"),
			Number:      1,
			Message: &messaging.NetworkUpdate{Accounts: []*protocol.NetworkAccountUpdate{{
				Name: protocol.Operators,
				Body: &protocol.UpdateKeyPage{Operation: []protocol.KeyPageOperation{op}},
			}}},
		},
		Signature: &protocol.ED25519Signature{},
	}}}
	version := &messaging.Envelope{
		Transaction: []*protocol.Transaction{{
			Header: protocol.TransactionHeader{Principal: protocol.DnUrl()},
			Body:   &protocol.ActivateProtocolVersion{Version: protocol.ExecutorVersionVNext},
		}},
		Signatures: []protocol.Signature{&protocol.ED25519Signature{}},
	}

	x := newSigTypesExecutor()
	for _, v := range []protocol.ExecutorVersion{protocol.ExecutorVersionV2Kourou, protocol.ExecutorVersionV2Starbase} {
		x.globals().Active.ExecutorVersion = v
		x.globals().Pending.ExecutorVersion = v
		for env, text := range map[*messaging.Envelope]string{
			user:    "unsupported key page operation setSignaturePolicy",
			update:  "unsupported key page operation setSignaturePolicy",
			version: "unsupported executor version vnext",
		} {
			st, err := x.Validate(env, false)
			require.Nil(t, st)
			require.ErrorIs(t, err, errors.BadRequest)
			require.ErrorContains(t, err, text)

			st, err = (&Block{Executor: x, executorVersion: x.globals().Active.ExecutorVersion}).Process(env)
			require.Nil(t, st)
			require.ErrorIs(t, err, errors.BadRequest)
			require.ErrorContains(t, err, text)
		}

		// While Wallops is pending, the network update passes, the others do
		// not
		x.globals().Pending.ExecutorVersion = protocol.ExecutorVersionV2Wallops
		require.NoError(t, x.checkEnvelopeWireElements(update))
		require.ErrorContains(t, x.checkEnvelopeWireElements(user), "unsupported key page operation")
		require.ErrorContains(t, x.checkEnvelopeWireElements(version), "unsupported executor version")
	}

	// From Wallops the check passes every envelope on
	x.globals().Active.ExecutorVersion = protocol.ExecutorVersionV2Wallops
	x.globals().Pending.ExecutorVersion = protocol.ExecutorVersionV2Wallops
	for _, env := range []*messaging.Envelope{user, update, version} {
		require.NoError(t, x.checkEnvelopeWireElements(env))
	}
}

// Staging classifies the envelopes of a block before any of them runs, and a
// staged run executes an envelope without Process. Before Starbase an
// envelope that contains an MLDSA87 signature is not staged, as one that
// cannot be normalized is not; ProcessAll then reaches it through Process (or
// the sharded loop), which refuses it as a whole.
func TestClassifySkipsMLDSA87BeforeStarbase(t *testing.T) {
	b := stageTestBlock(t)
	alice := protocol.AccountUrl("alice", "tokens")
	withML := func(env *messaging.Envelope) *messaging.Envelope {
		ml := &protocol.MLDSA87Signature{Signer: alice, SignerVersion: 1, Timestamp: 1}
		env.Messages = append(env.Messages, &messaging.SignatureMessage{Signature: ml, TxID: alice.WithTxID([32]byte{1})})
		return env
	}

	b.executorVersion = protocol.ExecutorVersionV2Canaveral
	c := b.classify([]*messaging.Envelope{withML(synthEnv(1, alice)), withML(userEnv(alice)), userEnv(alice)})
	require.Empty(t, c.streams, "a synthetic envelope with an MLDSA87 signature was staged")
	require.Equal(t, []int{2}, c.user)

	// The block's version decides, not the executor's own globals: a node
	// collecting a block may hold globals older than the block (#4659 review).
	b.executorVersion = protocol.ExecutorVersionV2Starbase
	b.Executor.globals().Active.ExecutorVersion = protocol.ExecutorVersionV2Canaveral
	c = b.classify([]*messaging.Envelope{withML(synthEnv(1, alice)), withML(userEnv(alice)), userEnv(alice)})
	require.Len(t, c.streams, 1)
	require.Equal(t, []int{1, 2}, c.user)
}
