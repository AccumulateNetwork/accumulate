// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package execute

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// testSLHDSASig returns an SLHDSAShake256s signature whose binary encoding can
// be found in an encoded envelope.
func testSLHDSASig() *protocol.SLHDSAShake256sSignature {
	return &protocol.SLHDSAShake256sSignature{PublicKey: []byte{0xC1, 0xC2, 0xC3}, Signature: []byte{0xD1, 0xD2, 0xD3}}
}

func slhdsaEnvelopes() map[string]*messaging.Envelope {
	deleg := func(sig protocol.Signature, depth int) protocol.Signature {
		for i := 0; i < depth; i++ {
			sig = &protocol.DelegatedSignature{Signature: sig, Delegator: protocol.AccountUrl("bob", "book", "1")}
		}
		return sig
	}
	fwd := func(sig protocol.Signature) *protocol.Transaction {
		return &protocol.Transaction{
			Header: protocol.TransactionHeader{Principal: protocol.AcmeUrl()},
			Body:   &protocol.SyntheticForwardTransaction{Signatures: []protocol.RemoteSignature{{Destination: protocol.AcmeUrl(), Signature: sig}}},
		}
	}
	return map[string]*messaging.Envelope{
		"direct":            {Signatures: []protocol.Signature{&protocol.ED25519Signature{}, testSLHDSASig()}},
		"delegated 1":       {Signatures: []protocol.Signature{deleg(testSLHDSASig(), 1)}},
		"delegated 20":      {Signatures: []protocol.Signature{deleg(testSLHDSASig(), 20)}},
		"signature message": {Messages: []messaging.Message{&messaging.SignatureMessage{Signature: deleg(testSLHDSASig(), 2)}}},
		"signature set":     {Signatures: []protocol.Signature{&protocol.SignatureSet{Signatures: []protocol.Signature{testSLHDSASig()}}}},
		"synthetic forward": {Transaction: []*protocol.Transaction{fwd(testSLHDSASig())}},
		"synthetic message": {Messages: []messaging.Message{&messaging.SyntheticMessage{Signature: testSLHDSASig()}}},
	}
}

// An envelope holding an SLHDSAShake256s signature anywhere is rejected as a
// whole before V2Wallops (AIP-061 section 10), and the bytes of the same
// envelope with the type replaced by an unassigned value fail to decode, as
// they did for a decoder that does not know type 19.
func TestCheckEnvelopeSignatureTypesSLHDSA(t *testing.T) {
	before := []protocol.ExecutorVersion{0, protocol.ExecutorVersionV1SignatureAnchoring, protocol.ExecutorVersionV2, protocol.ExecutorVersionV2Kourou, protocol.ExecutorVersionV2Starbase}
	after := []protocol.ExecutorVersion{protocol.ExecutorVersionV2Wallops, protocol.ExecutorVersionVNext}

	for name, env := range slhdsaEnvelopes() {
		t.Run(name, func(t *testing.T) {
			require.True(t, EnvelopeHasSignatureType(env, protocol.SignatureTypeSLHDSAShake256s))
			require.False(t, EnvelopeHasSignatureType(env, protocol.SignatureTypeMLDSA87))
			for _, v := range before {
				err := CheckEnvelopeSignatureTypes(v, env)
				require.ErrorIs(t, err, errors.BadRequest, "%v", v)
				require.ErrorContains(t, err, "unsupported signature type slhdsaShake256s", "%v", v)
			}
			for _, v := range after {
				require.NoError(t, CheckEnvelopeSignatureTypes(v, env), "%v", v)
			}

			raw, err := env.MarshalBinary()
			require.NoError(t, err)
			decoded := new(messaging.Envelope)
			require.NoError(t, decoded.UnmarshalBinary(raw))
			require.True(t, EnvelopeHasSignatureType(decoded, protocol.SignatureTypeSLHDSAShake256s), "not found after decoding")
			sig, err := testSLHDSASig().MarshalBinary()
			require.NoError(t, err)
			require.Equal(t, []byte{0x01, byte(protocol.SignatureTypeSLHDSAShake256s)}, sig[:2])
			i := bytes.Index(raw, sig)
			require.GreaterOrEqual(t, i, 0, "encoded signature not found")
			old := bytes.Clone(raw)
			old[i+1] = 0x7f
			require.Error(t, new(messaging.Envelope).UnmarshalBinary(old))
		})
	}

	t.Run("Both post-quantum types", func(t *testing.T) {
		env := &messaging.Envelope{Signatures: []protocol.Signature{testMLDSA87Sig(), testSLHDSASig()}}
		for _, v := range []protocol.ExecutorVersion{protocol.ExecutorVersionV2Kourou, protocol.ExecutorVersionV2Starbase} {
			require.ErrorIs(t, CheckEnvelopeSignatureTypes(v, env), errors.BadRequest, "%v", v)
		}
		require.ErrorContains(t, CheckEnvelopeSignatureTypes(protocol.ExecutorVersionV2Starbase, env), "slhdsaShake256s")
		require.NoError(t, CheckEnvelopeSignatureTypes(protocol.ExecutorVersionV2Wallops, env))

		// Before V2Starbase an envelope with only MLDSA87 gives the error
		// it gave before AIP-061
		ml := &messaging.Envelope{Signatures: []protocol.Signature{testMLDSA87Sig()}}
		require.ErrorContains(t, CheckEnvelopeSignatureTypes(protocol.ExecutorVersionV2Kourou, ml), "unsupported signature type mldsa87")
		require.NoError(t, CheckEnvelopeSignatureTypes(protocol.ExecutorVersionV2Starbase, ml))
	})

	t.Run("Classical", func(t *testing.T) {
		env := &messaging.Envelope{Signatures: []protocol.Signature{&protocol.ED25519Signature{}, &protocol.DelegatedSignature{Signature: &protocol.ETHSignature{}}}}
		for _, v := range append(before, after...) {
			require.NoError(t, CheckEnvelopeSignatureTypes(v, env), "%v", v)
		}
	})

	t.Run("Nil", func(t *testing.T) {
		require.NoError(t, CheckEnvelopeSignatureTypes(protocol.ExecutorVersionV2Starbase, nil))
		require.NotPanics(t, func() {
			env := &messaging.Envelope{Signatures: []protocol.Signature{(*protocol.SLHDSAShake256sSignature)(nil), &protocol.DelegatedSignature{}}}
			require.NoError(t, CheckEnvelopeSignatureTypes(protocol.ExecutorVersionV2Starbase, env))
		})
	})
}
