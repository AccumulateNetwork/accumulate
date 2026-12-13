// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package adapter

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// Before Wallops (at Starbase), CheckTx and block delivery give an envelope
// that contains a SetSignaturePolicy operation, or an executor version above
// V2Wallops, the result they give an envelope that fails to decode, as the
// release before Wallops cannot decode either (AIP-058 sections 3.3 and 8).
func TestWallopsWireElementResultMatchesUndecodable(t *testing.T) {
	op := &protocol.SetSignaturePolicyKeyPageOperation{
		Accepted: []protocol.SignatureFamily{protocol.SignatureFamilyEd25519, protocol.SignatureFamilyMLDSA},
	}
	ed := &protocol.ED25519Signature{PublicKey: []byte{3}}
	update := &protocol.Transaction{
		Header: protocol.TransactionHeader{Principal: protocol.AccountUrl("alice", "book", "1")},
		Body:   &protocol.UpdateKeyPage{Operation: []protocol.KeyPageOperation{&protocol.SetThresholdKeyPageOperation{Threshold: 1}, op}},
	}
	fwd := &protocol.Transaction{
		Header: protocol.TransactionHeader{Principal: protocol.AcmeUrl()},
		Body:   &protocol.SyntheticForwardTransaction{Transaction: update},
	}
	cases := map[string]*messaging.Envelope{
		"key page update": {
			Transaction: []*protocol.Transaction{update},
			Signatures:  []protocol.Signature{ed},
		},
		"forwarded key page update": {
			Messages: []messaging.Message{
				&messaging.TransactionMessage{Transaction: fwd},
				&messaging.SignatureMessage{Signature: ed, TxID: fwd.ID()},
			},
		},
		"network update from the DN": {
			Messages: []messaging.Message{&messaging.SyntheticMessage{
				Message: &messaging.SequencedMessage{
					Source:      protocol.DnUrl(),
					Destination: protocol.PartitionUrl("BVN0"),
					Number:      1,
					Message:     &messaging.NetworkUpdate{Accounts: []*protocol.NetworkAccountUpdate{{Name: protocol.Operators, Body: update.Body}}},
				},
				Signature: ed,
			}},
		},
	}
	for name, env := range cases {
		t.Run(name, func(t *testing.T) { testGatedEnvelopeResult(t, env, op, protocol.ExecutorVersionV2Starbase) })
	}

	t.Run("executor version", func(t *testing.T) {
		activate := func(v protocol.ExecutorVersion) []byte {
			env := &messaging.Envelope{
				Transaction: []*protocol.Transaction{{
					Header: protocol.TransactionHeader{Principal: protocol.DnUrl()},
					Body:   &protocol.ActivateProtocolVersion{Version: v},
				}},
				Signatures: []protocol.Signature{ed},
			}
			b, err := env.MarshalBinary()
			require.NoError(t, err)
			return b
		}
		testGatedEnvelopeBytes(t, activate(protocol.ExecutorVersionVNext), activate(0x7f), protocol.ExecutorVersionV2Starbase,
			fmt.Sprintf("unsupported executor version %v", protocol.ExecutorVersionVNext))
	})
}
