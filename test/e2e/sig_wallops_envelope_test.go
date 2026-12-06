// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package e2e

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/execute"
	"gitlab.com/accumulatenetwork/accumulate/pkg/build"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	. "gitlab.com/accumulatenetwork/accumulate/protocol"
	. "gitlab.com/accumulatenetwork/accumulate/test/helpers"
	"gitlab.com/accumulatenetwork/accumulate/test/simulator"
)

// At V2Starbase, a SetSignaturePolicy operation or an executor version above
// V2Wallops anywhere in an envelope, including inside a transaction body or a
// network update from the Directory Network, rejects the whole envelope in
// validation and in block execution, as the release before V2Wallops rejects
// an envelope it cannot decode. This holds for the executor called directly
// in the sharded mode and through the consensus bridge, which logs and drops it. The
// envelope also holds a valid Ed25519-signed transaction, which does not
// execute.
func TestWallopsEnvelopeGatePositions(t *testing.T) {
	policy := func() *UpdateKeyPage {
		return &UpdateKeyPage{Operation: []KeyPageOperation{
			&SetSignaturePolicyKeyPageOperation{Accepted: fams(famE, famM)},
		}}
	}

	type position struct {
		name string
		text string
		add  func(env *messaging.Envelope, edSign func(*Transaction) Signature, alice *url.URL)
	}
	signed := func(env *messaging.Envelope, edSign func(*Transaction) Signature, txn *Transaction) {
		env.Messages = append(env.Messages,
			&messaging.TransactionMessage{Transaction: txn},
			&messaging.SignatureMessage{Signature: edSign(txn), TxID: txn.ID()})
	}
	positions := []position{
		{"key page update", "unsupported key page operation setSignaturePolicy", func(env *messaging.Envelope, edSign func(*Transaction) Signature, alice *url.URL) {
			signed(env, edSign, &Transaction{Header: TransactionHeader{Principal: alice.JoinPath("book", "1")}, Body: policy()})
		}},
		{"key page update in the envelope transaction list", "unsupported key page operation setSignaturePolicy", func(env *messaging.Envelope, edSign func(*Transaction) Signature, alice *url.URL) {
			txn := &Transaction{Header: TransactionHeader{Principal: alice.JoinPath("book", "1")}, Body: policy()}
			env.Transaction = append(env.Transaction, txn)
			env.Signatures = append(env.Signatures, edSign(txn))
		}},
		{"forwarded key page update", "unsupported key page operation setSignaturePolicy", func(env *messaging.Envelope, edSign func(*Transaction) Signature, alice *url.URL) {
			inner := &Transaction{Header: TransactionHeader{Principal: alice.JoinPath("book", "1")}, Body: policy()}
			signed(env, edSign, &Transaction{
				Header: TransactionHeader{Principal: alice.JoinPath("tokens")},
				Body:   &SyntheticForwardTransaction{Transaction: inner},
			})
		}},
		{"network update", "unsupported key page operation setSignaturePolicy", func(env *messaging.Envelope, _ func(*Transaction) Signature, _ *url.URL) {
			env.Messages = append(env.Messages, &messaging.NetworkUpdate{Accounts: []*NetworkAccountUpdate{{Name: Operators, Body: policy()}}})
		}},
		{"network update from the DN", "unsupported key page operation setSignaturePolicy", func(env *messaging.Envelope, _ func(*Transaction) Signature, _ *url.URL) {
			env.Messages = append(env.Messages, &messaging.SyntheticMessage{
				Message: &messaging.SequencedMessage{
					Source:      DnUrl(),
					Destination: PartitionUrl("BVN0"),
					Number:      1,
					Message:     &messaging.NetworkUpdate{Accounts: []*NetworkAccountUpdate{{Name: Operators, Body: policy()}}},
				},
				Signature: &ED25519Signature{},
				Proof:     &AnnotatedReceipt{},
			})
		}},
		{"directory anchor update", "unsupported key page operation setSignaturePolicy", func(env *messaging.Envelope, edSign func(*Transaction) Signature, alice *url.URL) {
			signed(env, edSign, &Transaction{
				Header: TransactionHeader{Principal: alice.JoinPath("tokens")},
				Body:   &DirectoryAnchor{Updates: []NetworkAccountUpdate{{Name: Operators, Body: policy()}}},
			})
		}},
		{"executor version", "unsupported executor version vnext", func(env *messaging.Envelope, edSign func(*Transaction) Signature, alice *url.URL) {
			signed(env, edSign, &Transaction{
				Header: TransactionHeader{Principal: alice},
				Body:   &ActivateProtocolVersion{Version: ExecutorVersionVNext},
			})
		}},
	}

	modes := []struct {
		name   string
		bridge bool
		opts   []simulator.Option
	}{
		{"", false, nil},
		{" bridge", true, []simulator.Option{simulator.CertificateConsensus(nil)}},
		{" sharded", false, []simulator.Option{simulator.ExecutionShards(4)}},
	}
	for _, mode := range modes {
		for _, p := range positions {
			name := p.name + mode.name
			t.Run(name, func(t *testing.T) {
				sim := mldsa87Sim(t, ExecutorVersionV2Starbase, mode.opts...)
				alice, edKey := mldsa87Alice(t, sim)
				page := alice.JoinPath("book", "1")

				env := MustBuild(t, build.Transaction().For(alice, "tokens").
					BurnTokens(1, AcmePrecisionPower).
					SignWith(page).Version(1).Timestamp(1).PrivateKey(edKey))
				txid := env.Transaction[0].ID()
				ts := uint64(10)
				edSign := func(txn *Transaction) Signature {
					ts++
					return MustBuild(t, build.SignatureForTransaction(txn).
						Url(page).Version(1).Timestamp(ts).PrivateKey(edKey)).Signatures[0]
				}
				p.add(env, edSign, alice)

				credits := GetAccount[*KeyPage](t, sim.DatabaseFor(page), page).CreditBalance
				balance := GetAccount[*TokenAccount](t, sim.DatabaseFor(alice), alice.JoinPath("tokens")).Balance
				requireNothingExecuted := func() {
					t.Helper()
					st := txnStatus(t, sim, alice, txid)
					require.Zero(t, st.Code, "a status was recorded for the Ed25519-signed transaction")
					require.Equal(t, credits, GetAccount[*KeyPage](t, sim.DatabaseFor(page), page).CreditBalance, "a fee was charged")
					got := GetAccount[*TokenAccount](t, sim.DatabaseFor(alice), alice.JoinPath("tokens")).Balance
					require.Zero(t, balance.Cmp(&got), "tokens were burned")
				}

				// Validation (CheckTx) rejects the envelope as a whole
				_, err := sim.S.Submit(env.Copy())
				require.ErrorContains(t, err, p.text)
				sim.StepN(3)
				requireNothingExecuted()

				// Block execution rejects it as a whole if a block carries it
				injected := false
				sim.SetBlockHookFor(alice, func(_ execute.BlockParams, envs []*messaging.Envelope) ([]*messaging.Envelope, bool) {
					injected = true
					return append(envs, env.Copy()), false
				})
				err = sim.S.Step()
				require.True(t, injected)
				if mode.bridge {
					// The bridge logs and drops the envelope, as for an
					// envelope that fails to decode
					require.NoError(t, err)
				} else {
					require.ErrorContains(t, err, p.text)
				}
				sim.StepN(5)
				requireNothingExecuted()
			})
		}
	}
}
