// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package adapter

import (
	"testing"

	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// Before Wallops (at Starbase), CheckTx and block delivery give an envelope
// that contains an SLHDSAShake256s signature the result they give an envelope
// that fails to decode (AIP-061 section 10).
func TestSLHDSAEnvelopeResultMatchesUndecodable(t *testing.T) {
	slh := &protocol.SLHDSAShake256sSignature{PublicKey: []byte{1}, Signature: []byte{2}}
	ml := &protocol.MLDSA87Signature{PublicKey: []byte{4}, Signature: []byte{5}}
	burn := &protocol.Transaction{Header: protocol.TransactionHeader{Principal: protocol.AcmeUrl()}, Body: &protocol.BurnTokens{}}
	fwd := &protocol.Transaction{
		Header: protocol.TransactionHeader{Principal: protocol.AcmeUrl()},
		Body:   &protocol.SyntheticForwardTransaction{Signatures: []protocol.RemoteSignature{{Destination: protocol.AcmeUrl(), Signature: slh}}},
	}
	ed := &protocol.ED25519Signature{PublicKey: []byte{3}}
	cases := map[string]*messaging.Envelope{
		"direct signature": {
			Transaction: []*protocol.Transaction{burn},
			Signatures:  []protocol.Signature{ml, slh},
		},
		"delegated signature": {
			Transaction: []*protocol.Transaction{burn},
			Signatures:  []protocol.Signature{ed, &protocol.DelegatedSignature{Signature: slh, Delegator: protocol.AcmeUrl()}},
		},
		"forwarded signature in a transaction body": {
			Messages: []messaging.Message{
				&messaging.TransactionMessage{Transaction: fwd},
				&messaging.SignatureMessage{Signature: ed, TxID: fwd.ID()},
			},
		},
	}
	for name, env := range cases {
		t.Run(name, func(t *testing.T) { testGatedEnvelopeResult(t, env, slh, protocol.ExecutorVersionV2Starbase) })
	}
}
