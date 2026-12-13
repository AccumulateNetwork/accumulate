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

// A collected block never admits the network update that only a pending
// Wallops would admit: it is held in staging and released without the
// envelope check, so admitting what an executing peer refuses (pending below
// Wallops) would leave the joining node holding what its peers do not. At
// pending Wallops the executing block admits it and the collected block does
// not, which only means it is executed by Process instead of staged. Staging
// judges both with the block version, so neither stages it.
func TestCollectedBlockDoesNotAdmitTheWallopsNetworkUpdate(t *testing.T) {
	op := &protocol.SetSignaturePolicyKeyPageOperation{Accepted: []protocol.SignatureFamily{protocol.SignatureFamilyMLDSA}}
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

	for _, pending := range []protocol.ExecutorVersion{protocol.ExecutorVersionV2Starbase, protocol.ExecutorVersionV2Wallops} {
		x := newSigTypesExecutor()
		x.globals().Active.ExecutorVersion = protocol.ExecutorVersionV2Starbase
		x.globals().Pending.ExecutorVersion = pending

		// Executing: judged with the live pending version
		exec := &Block{Executor: x, executorVersion: protocol.ExecutorVersionV2Starbase}
		if pending.V2WallopsEnabled() {
			require.NoError(t, exec.checkEnvelopeWireElements(update), "pending %v", pending)
		} else {
			require.ErrorIs(t, exec.checkEnvelopeWireElements(update), errors.BadRequest, "pending %v", pending)
		}

		// Collected: refused whatever the executing peers' pending version is
		coll := &Block{Executor: x, executorVersion: protocol.ExecutorVersionV2Starbase, collected: true}
		require.ErrorIs(t, coll.checkEnvelopeWireElements(update), errors.BadRequest, "pending %v", pending)

		// Staging: an executing and a collected block both judge with the
		// block version, so neither stages it whatever the pending version
		// is; an executing block leaves it to Process
		for _, collected := range []bool{false, true} {
			b := stageTestBlock(t)
			b.collected = collected
			b.executorVersion = protocol.ExecutorVersionV2Starbase
			b.Executor.globals().Active.ExecutorVersion = protocol.ExecutorVersionV2Starbase
			b.Executor.globals().Pending.ExecutorVersion = pending
			require.ErrorIs(t, b.checkStagedEnvelopeWireElements(update), errors.BadRequest, "pending %v collected=%v", pending, collected)
			require.Empty(t, b.classify([]*messaging.Envelope{update}).streams, "pending %v collected=%v", pending, collected)
		}
	}
}

// Staging classifies a block's envelopes before any of them runs, so before
// Wallops an envelope that contains an SLHDSAShake256s signature or a
// SetSignaturePolicy operation is not staged, as one that cannot be
// normalized is not (AIP-061 section 10, AIP-058 sections 3.3 and 8). From
// Wallops it is.
func TestClassifySkipsWallopsElementsBeforeWallops(t *testing.T) {
	alice := protocol.AccountUrl("alice", "tokens")
	withSLH := func(env *messaging.Envelope) *messaging.Envelope {
		slh := &protocol.SLHDSAShake256sSignature{Signer: alice, SignerVersion: 1, Timestamp: 1}
		env.Messages = append(env.Messages, &messaging.SignatureMessage{Signature: slh, TxID: alice.WithTxID([32]byte{1})})
		return env
	}
	withPolicy := func(env *messaging.Envelope) *messaging.Envelope {
		txn := &protocol.Transaction{
			Header: protocol.TransactionHeader{Principal: protocol.AccountUrl("alice", "book", "1")},
			Body: &protocol.UpdateKeyPage{Operation: []protocol.KeyPageOperation{
				&protocol.SetSignaturePolicyKeyPageOperation{Accepted: []protocol.SignatureFamily{protocol.SignatureFamilyMLDSA}},
			}},
		}
		// The transaction is signed: an envelope with an unsigned
		// transaction cannot be normalized and is skipped at any version
		sig := &protocol.ED25519Signature{PublicKey: []byte{1, 2, 3}, Signer: alice, SignerVersion: 1, Timestamp: 1, TransactionHash: txn.ID().Hash()}
		env.Messages = append(env.Messages,
			&messaging.TransactionMessage{Transaction: txn},
			&messaging.SignatureMessage{Signature: sig, TxID: txn.ID()})
		return env
	}

	for name, with := range map[string]func(*messaging.Envelope) *messaging.Envelope{"SLHDSAShake256s": withSLH, "SetSignaturePolicy": withPolicy} {
		for _, collected := range []bool{false, true} {
			b := stageTestBlock(t)
			b.collected = collected
			b.executorVersion = protocol.ExecutorVersionV2Starbase
			c := b.classify([]*messaging.Envelope{with(synthEnv(1, alice)), with(userEnv(alice)), userEnv(alice)})
			require.Empty(t, c.streams, "%s collected=%v: a synthetic envelope was staged before Wallops", name, collected)
			require.Equal(t, []int{2}, c.user, "%s collected=%v", name, collected)

			// The block's version decides, not the executor's own globals
			b.executorVersion = protocol.ExecutorVersionV2Wallops
			b.Executor.globals().Active.ExecutorVersion = protocol.ExecutorVersionV2Starbase
			c = b.classify([]*messaging.Envelope{with(synthEnv(1, alice)), with(userEnv(alice)), userEnv(alice)})
			require.Len(t, c.streams, 1, "%s collected=%v", name, collected)
			require.Equal(t, []int{1, 2}, c.user, "%s collected=%v", name, collected)
		}
	}
}
