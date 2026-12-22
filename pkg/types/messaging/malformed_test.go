// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package messaging

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/hash"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/merkle"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

func malformedSeq(inner Message) *SequencedMessage {
	return &SequencedMessage{
		Message:     inner,
		Source:      protocol.PartitionUrl("BVN1"),
		Destination: protocol.PartitionUrl("BVN0"),
		Number:      1,
	}
}

func malformedTxn() *TransactionMessage {
	return &TransactionMessage{Transaction: &protocol.Transaction{
		Header: protocol.TransactionHeader{Principal: protocol.AccountUrl("foo")},
		Body:   &protocol.SyntheticDepositTokens{},
	}}
}

// malformedRequest is a signature request that names no authority.
func malformedRequest() *SignatureRequest {
	return &SignatureRequest{
		TxID:  protocol.AccountUrl("foo").WithTxID([32]byte{1}),
		Cause: protocol.AccountUrl("bar").WithTxID([32]byte{2}),
	}
}

// malformedDelegated is a delegated signature of a key signature that names
// its signer and transaction, delegated by the given delegator.
func malformedDelegated(delegator *url.URL) *SignatureMessage {
	return &SignatureMessage{Signature: &protocol.DelegatedSignature{
		Delegator: delegator,
		Signature: &protocol.ED25519Signature{
			Signer:          protocol.AccountUrl("foo", "book", "1"),
			TransactionHash: [32]byte{1},
		},
	}}
}

// A message missing a field that naming it, routing it or executing it reads
// is refused by Normalize, before anything reads the field (#4572), whether it
// is submitted or carried in a block.
func TestNormalize_RefusesMalformedMessages(t *testing.T) {
	cases := map[string]Message{
		"nil message":                        nil,
		"transaction without transaction":    &TransactionMessage{},
		"signature without signature":        &SignatureMessage{},
		"credit payment without txid":        &CreditPayment{},
		"signature request without txid":     &SignatureRequest{},
		"anchor without anchor":              &BlockAnchor{},
		"anchor of a bare transaction":       &BlockAnchor{Anchor: &TransactionMessage{}},
		"anchor of an empty sequence":        &BlockAnchor{Anchor: malformedSeq(nil)},
		"anchor without body":                &BlockAnchor{Anchor: malformedSeq(&TransactionMessage{Transaction: &protocol.Transaction{}})},
		"sequenced without message":          malformedSeq(nil),
		"sequenced transaction without one":  malformedSeq(&TransactionMessage{}),
		"sequenced transaction no body":      malformedSeq(&TransactionMessage{Transaction: &protocol.Transaction{}}),
		"sequenced signature without one":    malformedSeq(&SignatureMessage{}),
		"sequenced signature without txid":   malformedSeq(&SignatureMessage{Signature: &protocol.ReceiptSignature{}}),
		"synthetic without message":          &SyntheticMessage{},
		"synthetic of an empty sequence":     &SyntheticMessage{Message: malformedSeq(nil)},
		"synthetic of an empty synthetic":    &SyntheticMessage{Message: malformedSeq(&SyntheticMessage{})},
		"synthetic credit payment no txid":   &SyntheticMessage{Message: malformedSeq(&CreditPayment{})},
		"bad synthetic without message":      &BadSyntheticMessage{},
		"bad synthetic of an empty sequence": &BadSyntheticMessage{Message: malformedSeq(nil)},

		// #4660: a delegated or remote wrapper must hold an inner signature,
		// including a remote one in a message that names its transaction
		"delegated without inner":           &SignatureMessage{Signature: &protocol.DelegatedSignature{}},
		"remote without inner":              &SignatureMessage{Signature: &protocol.RemoteSignature{}},
		"remote without inner, with txid":   &SignatureMessage{Signature: &protocol.RemoteSignature{Destination: protocol.AccountUrl("foo")}, TxID: protocol.AccountUrl("foo").WithTxID([32]byte{1})},
		"remote of delegated without inner": &SignatureMessage{Signature: &protocol.RemoteSignature{Destination: protocol.AccountUrl("foo"), Signature: &protocol.DelegatedSignature{}}, TxID: protocol.AccountUrl("foo").WithTxID([32]byte{1})},

		// #4667: a message carried by another must name an account, as a
		// top-level one must
		"sequenced request without authority":    malformedSeq(malformedRequest()),
		"synthetic request without authority":    &SyntheticMessage{Message: malformedSeq(malformedRequest())},
		"bad synthetic request no authority":     &BadSyntheticMessage{Message: malformedSeq(malformedRequest())},
		"anchor of request without authority":    &BlockAnchor{Anchor: malformedSeq(malformedRequest())},
		"sequenced key signature without signer": malformedSeq(&SignatureMessage{Signature: &protocol.ED25519Signature{TransactionHash: [32]byte{1}}, TxID: protocol.AccountUrl("foo").WithTxID([32]byte{1})}),
		"anchor of credit payment without txid":  &BlockAnchor{Anchor: malformedSeq(&CreditPayment{})},
		"anchor of bare credit payment no txid":  &BlockAnchor{Anchor: &CreditPayment{}},
		"anchor of sequence without destination": &BlockAnchor{Anchor: &SequencedMessage{Message: malformedTxn(), Source: protocol.PartitionUrl("BVN1"), Number: 1}},

		// #4667: a delegated signature must name its delegator
		"delegated without delegator":            malformedDelegated(nil),
		"delegated without delegator, with txid": &SignatureMessage{Signature: malformedDelegated(nil).Signature, TxID: protocol.AccountUrl("foo").WithTxID([32]byte{1})},
		"nested delegated without delegator":     &SignatureMessage{Signature: &protocol.DelegatedSignature{Delegator: protocol.AccountUrl("bar", "book", "1"), Signature: malformedDelegated(nil).Signature}},
		"remote of delegated without delegator":  &SignatureMessage{Signature: &protocol.RemoteSignature{Destination: protocol.AccountUrl("foo"), Signature: malformedDelegated(nil).Signature}, TxID: protocol.AccountUrl("foo").WithTxID([32]byte{1})},
		"sequenced delegated without delegator":  malformedSeq(&SignatureMessage{Signature: malformedDelegated(nil).Signature, TxID: protocol.AccountUrl("foo").WithTxID([32]byte{1})}),
	}
	for name, msg := range cases {
		t.Run(name, func(t *testing.T) {
			env := &Envelope{Messages: []Message{msg}}
			require.NotPanics(t, func() {
				_, err := env.Normalize()
				require.Error(t, err)
			})
		})
	}

	t.Run("nil transaction", func(t *testing.T) {
		env := &Envelope{Transaction: []*protocol.Transaction{nil}}
		require.NotPanics(t, func() {
			_, err := env.Normalize()
			require.Error(t, err)
		})
	})
	t.Run("nil signature", func(t *testing.T) {
		env := &Envelope{Signatures: []protocol.Signature{nil}}
		require.NotPanics(t, func() {
			_, err := env.Normalize()
			require.Error(t, err)
		})
	})
}

// What the checks of #4667 refuse is still well-formed when the field is
// there.
func TestNormalize_AcceptsNamedNestedAndDelegated(t *testing.T) {
	req := malformedRequest()
	req.Authority = protocol.AccountUrl("foo", "book")
	for name, msg := range map[string]Message{
		"sequenced request":   malformedSeq(req),
		"synthetic request":   &SyntheticMessage{Message: malformedSeq(req)},
		"anchor of a request": &BlockAnchor{Anchor: malformedSeq(req)},
		"delegated":           malformedDelegated(protocol.AccountUrl("bar", "book", "1")),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := (&Envelope{Messages: []Message{msg}}).Normalize()
			require.NoError(t, err)
		})
	}
}

// The v1 executor executed envelopes the checks of 1.4.6.12 and later refuse:
// one naming an already-delivered transaction returned Delivered before its
// signatures were processed. Executing a block under v1 normalizes as v1 did,
// so history replays the same; validation still refuses them (#4667).
func TestNormalizeV1_KeepsV1Outcome(t *testing.T) {
	for name, sig := range map[string]protocol.Signature{
		"key signature without signer": &protocol.ED25519Signature{TransactionHash: [32]byte{1}},
		"delegated without delegator":  malformedDelegated(nil).Signature,
	} {
		t.Run(name, func(t *testing.T) {
			env := func() *Envelope { return &Envelope{Signatures: []protocol.Signature{sig}} }

			_, err := env().Normalize()
			require.Error(t, err)

			msgs, err := env().NormalizeV1()
			require.NoError(t, err)
			require.Len(t, msgs, 2) // The signature and a placeholder
		})
	}

	// What v1 refused is still refused
	_, err := (&Envelope{Signatures: []protocol.Signature{nil}}).NormalizeV1()
	require.Error(t, err)
	_, err = (&Envelope{Transaction: []*protocol.Transaction{{}}}).NormalizeV1()
	require.Error(t, err)
}

// A well-formed synthetic message still normalizes: the check refuses only
// what is missing.
func TestNormalize_AcceptsWellFormedSynthetic(t *testing.T) {
	env := &Envelope{Messages: []Message{
		&SyntheticMessage{Message: malformedSeq(malformedTxn())},
		&BadSyntheticMessage{Message: malformedSeq(malformedTxn())},
	}}
	msgs, err := env.Normalize()
	require.NoError(t, err)
	require.Len(t, msgs, 2)
}

// A BadSyntheticMessage is named by its proof's anchor. Its hash and ID do
// not read through a proof that is missing or carries a receipt list and no
// receipt (#4572); such a message is still named, and refused.
func TestBadSyntheticMessage_HashWithoutProof(t *testing.T) {
	for name, proof := range map[string]*protocol.AnnotatedReceipt{
		"no proof":     nil,
		"no receipt":   {ReceiptList: &merkle.ReceiptList{}},
		"short anchor": {Receipt: &merkle.Receipt{Anchor: []byte{1, 2, 3}}},
	} {
		t.Run(name, func(t *testing.T) {
			msg := &BadSyntheticMessage{Message: malformedSeq(malformedTxn()), Proof: proof}
			require.NotPanics(t, func() {
				id := msg.ID()
				require.Equal(t, msg.Hash(), id.Hash())
			})
		})
	}

	// The hash of a message with a proof is what it was.
	anchor := [32]byte{9, 8, 7}
	msg := &BadSyntheticMessage{
		Message: malformedSeq(malformedTxn()),
		Proof:   &protocol.AnnotatedReceipt{Receipt: &merkle.Receipt{Anchor: anchor[:]}},
	}
	var h hash.Hasher
	h.AddHash2(msg.Message.Hash())
	h.AddHash(&anchor)
	require.Equal(t, *(*[32]byte)(h.MerkleHash()), msg.Hash())
}
