// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package e2e

import (
	"fmt"
	"math/big"
	"runtime/debug"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/execute"
	"gitlab.com/accumulatenetwork/accumulate/pkg/build"
	"gitlab.com/accumulatenetwork/accumulate/pkg/client/signing"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/merkle"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	. "gitlab.com/accumulatenetwork/accumulate/protocol"
	. "gitlab.com/accumulatenetwork/accumulate/test/harness"
	. "gitlab.com/accumulatenetwork/accumulate/test/helpers"
	"gitlab.com/accumulatenetwork/accumulate/test/simulator"
	acctesting "gitlab.com/accumulatenetwork/accumulate/test/testing"
)

// Messages with a field left out are refused (#4572): the named cases, then
// every message type with every field left out. Every case goes through validation and, past it, through a
// block, which is where a proposer can put what validation refused. A panic
// on a simulator goroutine fails the run outright; noPanic reports one on the
// test's own.

// signedAnchor is a block anchor the source partition's validator signed, so
// that validation gets past the signature to the body.
func signedAnchor(t *testing.T, sim *Sim, source string, dest *url.URL, body TransactionBody) *messaging.BlockAnchor {
	t.Helper()
	seq := &messaging.SequencedMessage{
		Message: &messaging.TransactionMessage{Transaction: &Transaction{
			Header: TransactionHeader{Principal: dest.JoinPath(AnchorPool)},
			Body:   body,
		}},
		Source:      PartitionUrl(source),
		Destination: dest,
		Number:      1,
	}
	h := seq.Hash()
	sig, err := new(signing.Builder).
		SetType(SignatureTypeED25519).
		SetPrivateKey(sim.S.SignWithNode(source, 0).Key()).
		SetUrl(PartitionUrl(source).JoinPath(Network)).
		SetVersion(1).
		SetTimestamp(1).
		Sign(h[:])
	require.NoError(t, err)
	return &messaging.BlockAnchor{Anchor: seq, Signature: sig.(KeySignature)}
}

func wrapSeq(msg messaging.Message) *messaging.SequencedMessage {
	return &messaging.SequencedMessage{Message: msg, Source: PartitionUrl("BVN0"), Destination: DnUrl(), Number: 1}
}

// requestWithoutAuthority is a signature request that names no authority.
func requestWithoutAuthority() *messaging.SignatureRequest {
	return &messaging.SignatureRequest{
		TxID:  AcmeUrl().WithTxID([32]byte{1}),
		Cause: DnUrl().WithTxID([32]byte{2}),
	}
}

func noPanic(t *testing.T, what string, fn func()) {
	t.Helper()
	var r any
	var stack []byte
	func() {
		defer func() {
			r = recover()
			if r != nil {
				stack = debug.Stack()
			}
		}()
		fn()
	}()
	require.Nil(t, r, "%s panicked: %v\n%s", what, r, stack)
}

func TestMalformedMessagesAreRefused(t *testing.T) {
	inner := func() *messaging.SequencedMessage {
		return &messaging.SequencedMessage{
			Message: &messaging.TransactionMessage{Transaction: &Transaction{
				Header: TransactionHeader{Principal: AcmeUrl()},
				Body:   &SyntheticDepositTokens{Token: AcmeUrl(), Amount: *big.NewInt(1)},
			}},
			Source:      PartitionUrl("BVN0"),
			Destination: DnUrl(),
			Number:      1,
		}
	}

	cases := []struct {
		Name      string
		Partition string
		Message   func(*Sim) messaging.Message
	}{
		{"directory anchor without a source", "BVN0", func(sim *Sim) messaging.Message {
			return signedAnchor(t, sim, Directory, PartitionUrl("BVN0"), &DirectoryAnchor{})
		}},
		{"partition anchor without a source", Directory, func(sim *Sim) messaging.Message {
			return signedAnchor(t, sim, "BVN0", DnUrl(), &BlockValidatorAnchor{})
		}},
		{"deprecated synthetic message without a proof", Directory, func(*Sim) messaging.Message {
			return &messaging.BadSyntheticMessage{Message: inner()}
		}},
		{"deprecated synthetic message without a receipt", Directory, func(*Sim) messaging.Message {
			return &messaging.BadSyntheticMessage{Message: inner(), Proof: &AnnotatedReceipt{}}
		}},
		{"deprecated synthetic message with a short receipt anchor", Directory, func(*Sim) messaging.Message {
			return &messaging.BadSyntheticMessage{Message: inner(), Proof: &AnnotatedReceipt{
				Receipt: &merkle.Receipt{Anchor: []byte{1}},
			}}
		}},
		{"deprecated synthetic message without a message", Directory, func(*Sim) messaging.Message {
			return &messaging.BadSyntheticMessage{}
		}},
		{"synthetic message without a message", Directory, func(*Sim) messaging.Message {
			return &messaging.SyntheticMessage{}
		}},
		{"deprecated synthetic message with a receipt list and no receipt", Directory, func(*Sim) messaging.Message {
			return &messaging.BadSyntheticMessage{Message: inner(), Proof: &AnnotatedReceipt{
				ReceiptList: &merkle.ReceiptList{},
			}}
		}},
		{"anchor of a transaction without a body", "BVN0", func(sim *Sim) messaging.Message {
			return signedAnchor(t, sim, Directory, PartitionUrl("BVN0"), nil)
		}},
		{"anchor of an empty sequence", "BVN0", func(*Sim) messaging.Message {
			return &messaging.BlockAnchor{Anchor: &messaging.SequencedMessage{}}
		}},
		{"sequenced message without a message", Directory, func(*Sim) messaging.Message {
			return &messaging.SequencedMessage{Source: PartitionUrl("BVN0"), Destination: DnUrl(), Number: 1}
		}},
		{"sequenced transaction message without a transaction", Directory, func(*Sim) messaging.Message {
			return wrapSeq(&messaging.TransactionMessage{})
		}},
		{"sequenced transaction without a body", Directory, func(*Sim) messaging.Message {
			return wrapSeq(&messaging.TransactionMessage{Transaction: &Transaction{Header: TransactionHeader{Principal: AcmeUrl()}}})
		}},
		{"sequenced signature message without a signature", Directory, func(*Sim) messaging.Message {
			return wrapSeq(&messaging.SignatureMessage{})
		}},
		{"sequenced credit payment without a transaction ID", Directory, func(*Sim) messaging.Message {
			return wrapSeq(&messaging.CreditPayment{})
		}},
		{"synthetic message of an empty sequence", Directory, func(*Sim) messaging.Message {
			return &messaging.SyntheticMessage{Message: &messaging.SequencedMessage{}}
		}},
		{"synthetic message of an empty synthetic message", Directory, func(*Sim) messaging.Message {
			return &messaging.SyntheticMessage{Message: &messaging.SyntheticMessage{}}
		}},
		{"synthetic message of a transaction without a body", Directory, func(*Sim) messaging.Message {
			return &messaging.SyntheticMessage{Message: wrapSeq(&messaging.TransactionMessage{Transaction: &Transaction{Header: TransactionHeader{Principal: AcmeUrl()}}})}
		}},
		{"deprecated synthetic message of a transaction without a body", Directory, func(*Sim) messaging.Message {
			return &messaging.BadSyntheticMessage{Message: wrapSeq(&messaging.TransactionMessage{Transaction: &Transaction{Header: TransactionHeader{Principal: AcmeUrl()}}})}
		}},

		// #4667: a message carried by another names an account
		{"sequenced signature request without an authority", Directory, func(*Sim) messaging.Message {
			return wrapSeq(requestWithoutAuthority())
		}},
		{"synthetic signature request without an authority", Directory, func(*Sim) messaging.Message {
			return &messaging.SyntheticMessage{Message: wrapSeq(requestWithoutAuthority())}
		}},
		{"anchor of a signature request without an authority", Directory, func(*Sim) messaging.Message {
			return &messaging.BlockAnchor{Anchor: wrapSeq(requestWithoutAuthority())}
		}},
		{"anchor of a credit payment without a transaction ID", Directory, func(*Sim) messaging.Message {
			return &messaging.BlockAnchor{Anchor: wrapSeq(&messaging.CreditPayment{})}
		}},
	}

	// Every message type with every field left out
	for typ := messaging.MessageType(1); typ < 256; typ++ {
		if _, err := messaging.NewMessage(typ); err != nil {
			continue
		}
		for _, part := range []string{"BVN0", Directory} {
			typ, part := typ, part
			cases = append(cases, struct {
				Name      string
				Partition string
				Message   func(*Sim) messaging.Message
			}{fmt.Sprintf("empty %v on %s", typ, part), part, func(*Sim) messaging.Message {
				msg, _ := messaging.NewMessage(typ)
				return msg
			}})
		}
	}

	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			sim := NewSim(t,
				simulator.SimpleNetwork(t.Name(), 1, 1),
				simulator.Genesis(GenesisTime),
			)
			msg := c.Message(sim)

			// Validation refuses it
			noPanic(t, "validation", func() {
				statuses, err := sim.SubmitTo(c.Partition, &messaging.Envelope{Messages: []messaging.Message{msg}})
				if err != nil {
					return // Refused before validation
				}
				// Refused, or for a synthetic message without a proof,
				// pending one; never accepted
				require.Len(t, statuses, 1)
				require.NotEqual(t, errors.OK, statuses[0].Code)
			})

			// A block that carries it anyway executes
			injected := false
			sim.S.SetBlockHook(c.Partition, func(_ execute.BlockParams, env []*messaging.Envelope) ([]*messaging.Envelope, bool) {
				injected = true
				return append(env, &messaging.Envelope{Messages: []messaging.Message{c.Message(sim)}}), false
			})
			noPanic(t, "block", func() {
				for i := 0; i < 3; i++ {
					// An envelope refused whole fails the simulator's block;
					// the DAG-BFT bridge logs it and goes on. Either is a
					// refusal, not a panic.
					err := sim.S.Step()
					if err != nil {
						require.ErrorContains(t, err, "deliver envelope")
						return
					}
				}
			})
			require.True(t, injected, fmt.Sprintf("the %s block hook never ran", c.Partition))
		})
	}
}

// A message carried by another must name an account (#4667). Each is sent
// with the transaction it names, so that the bundle is otherwise complete;
// validation refuses it, and a block that carries it anyway refuses it
// instead of stopping the node at commit.
func TestMalformedNestedMessagesAreRefused(t *testing.T) {
	txn := &Transaction{
		Header: TransactionHeader{Principal: AcmeUrl()},
		Body:   &SyntheticDepositTokens{Token: AcmeUrl(), Amount: *big.NewInt(1)},
	}
	request := func() *messaging.SignatureRequest {
		return &messaging.SignatureRequest{TxID: txn.ID(), Cause: DnUrl().WithTxID([32]byte{2})}
	}

	cases := map[string]func() messaging.Message{
		"sequenced signature request without an authority": func() messaging.Message { return wrapSeq(request()) },
		"synthetic signature request without an authority": func() messaging.Message {
			return &messaging.SyntheticMessage{Message: wrapSeq(request())}
		},
		"deprecated synthetic signature request without an authority": func() messaging.Message {
			return &messaging.BadSyntheticMessage{Message: wrapSeq(request())}
		},
	}

	for name, msg := range cases {
		t.Run(name, func(t *testing.T) {
			sim := NewSim(t,
				simulator.SimpleNetwork(t.Name(), 1, 1),
				simulator.Genesis(GenesisTime),
			)
			env := func() *messaging.Envelope {
				return &messaging.Envelope{Messages: []messaging.Message{
					&messaging.TransactionMessage{Transaction: txn.Copy()},
					msg(),
				}}
			}

			// Validation refuses it
			noPanic(t, "validation", func() {
				_, err := sim.SubmitTo(Directory, env())
				require.Error(t, err)
			})

			// A block that carries it anyway refuses it
			injected := false
			sim.S.SetBlockHook(Directory, func(_ execute.BlockParams, envs []*messaging.Envelope) ([]*messaging.Envelope, bool) {
				if injected {
					return envs, true
				}
				injected = true
				return append(envs, env()), false
			})
			noPanic(t, "block", func() {
				err := sim.S.Step()
				require.Error(t, err)
				require.ErrorContains(t, err, "deliver envelope")
				for i := 0; i < 3; i++ {
					require.NoError(t, sim.S.Step())
				}
			})
			require.True(t, injected, "the block hook never ran")
		})
	}
}

// A delegated signature must name its delegator (#4667). A key signature
// delegated by no one, otherwise valid, is refused by validation, and a block
// that carries it anyway refuses it instead of stopping the node on the
// authority signature it would produce.
func TestDelegatedSignatureWithoutDelegatorIsRefused(t *testing.T) {
	alice := AccountUrl("alice")
	bob := AccountUrl("bob")
	aliceKey := acctesting.GenerateKey(alice)
	bobKey := acctesting.GenerateKey(bob)

	sim := NewSim(t,
		simulator.SimpleNetwork(t.Name(), 1, 1),
		simulator.Genesis(GenesisTime),
	)
	MakeIdentity(t, sim.DatabaseFor(alice), alice, aliceKey[32:])
	MakeIdentity(t, sim.DatabaseFor(bob), bob, bobKey[32:])
	MakeAccount(t, sim.DatabaseFor(alice), &TokenAccount{Url: alice.JoinPath("tokens"), TokenUrl: AcmeUrl(), Balance: *big.NewInt(1e15)})
	UpdateAccount(t, sim.DatabaseFor(alice), alice.JoinPath("book", "1"), func(p *KeyPage) {
		p.AddKeySpec(&KeySpec{Delegate: bob.JoinPath("book")})
		p.CreditBalance = 1e9
	})
	UpdateAccount(t, sim.DatabaseFor(bob), bob.JoinPath("book", "1"), func(p *KeyPage) {
		p.CreditBalance = 1e9
	})

	env := MustBuild(t, build.Transaction().For(alice, "tokens").
		BurnTokens(1, AcmePrecisionPower).
		SignWith(bob, "book", "1").Version(1).Timestamp(1).PrivateKey(bobKey).
		Delegators(nil))
	sig, ok := env.Signatures[0].(*DelegatedSignature)
	require.True(t, ok)
	require.Nil(t, sig.Delegator)

	// Validation refuses it
	noPanic(t, "validation", func() {
		_, err := sim.SubmitTo("BVN0", env.Copy())
		require.Error(t, err)
	})

	// A block that carries it anyway refuses it
	injected := false
	sim.S.SetBlockHook("BVN0", func(_ execute.BlockParams, envs []*messaging.Envelope) ([]*messaging.Envelope, bool) {
		if injected {
			return envs, true
		}
		injected = true
		return append(envs, env.Copy()), false
	})
	noPanic(t, "block", func() {
		err := sim.S.Step()
		require.Error(t, err)
		require.ErrorContains(t, err, "deliver envelope")
		for i := 0; i < 3; i++ {
			require.NoError(t, sim.S.Step())
		}
	})
	require.True(t, injected, "the block hook never ran")
}

// Under the v1 executor, an envelope naming an already-delivered transaction
// returned Delivered before its signatures were processed, so a key signature
// with no signer beside it executed. A block executed under v1 must execute
// it the same way to replay history, while validation refuses it under every
// executor (#4667).
func TestV1ExecutesSignatureWithoutSignerForDeliveredTransaction(t *testing.T) {
	alice := url.MustParse("alice")
	bob := url.MustParse("bob")
	aliceKey := acctesting.GenerateKey(alice)
	bobKey := acctesting.GenerateKey(bob)

	g := new(core.GlobalValues)
	g.ExecutorVersion = ExecutorVersionV1
	sim := NewSim(t,
		simulator.SimpleNetwork(t.Name(), 1, 1),
		simulator.GenesisWith(GenesisTime, g),
	)
	MakeIdentity(t, sim.DatabaseFor(alice), alice, aliceKey[32:])
	CreditCredits(t, sim.DatabaseFor(alice), alice.JoinPath("book", "1"), 1e9)
	MakeAccount(t, sim.DatabaseFor(alice), &TokenAccount{Url: alice.JoinPath("tokens"), TokenUrl: AcmeUrl()})
	CreditTokens(t, sim.DatabaseFor(alice), alice.JoinPath("tokens"), big.NewInt(1e12))
	MakeIdentity(t, sim.DatabaseFor(bob), bob, bobKey[32:])
	MakeAccount(t, sim.DatabaseFor(bob), &TokenAccount{Url: bob.JoinPath("tokens"), TokenUrl: AcmeUrl()})

	st := sim.BuildAndSubmitTxnSuccessfully(
		build.Transaction().For(alice, "tokens").
			SendTokens(123, 0).To(bob, "tokens").
			SignWith(alice, "book", "1").Version(1).Timestamp(1).PrivateKey(aliceKey))
	sim.StepUntil(
		Txn(st.TxID).Succeeds(),
		Txn(st.TxID).Produced().Succeeds())

	// A key signature naming the delivered transaction, with no signer
	env := func() *messaging.Envelope {
		return &messaging.Envelope{Signatures: []Signature{&ED25519Signature{
			PublicKey:       aliceKey[32:],
			Signature:       make([]byte, 64),
			TransactionHash: st.TxID.Hash(),
		}}}
	}

	// Validation refuses it
	noPanic(t, "validation", func() {
		_, err := sim.SubmitTo("BVN0", env())
		require.Error(t, err)
	})

	// A v1 block that carries it executes it, as v1 did
	injected := false
	sim.S.SetBlockHook("BVN0", func(_ execute.BlockParams, envs []*messaging.Envelope) ([]*messaging.Envelope, bool) {
		injected = true
		return append(envs, env()), false
	})
	noPanic(t, "block", func() {
		for i := 0; i < 3; i++ {
			require.NoError(t, sim.S.Step())
		}
	})
	require.True(t, injected, "the block hook never ran")

	// Nothing changed
	account := GetAccount[*TokenAccount](t, sim.DatabaseFor(bob), bob.JoinPath("tokens"))
	require.Equal(t, 123, int(account.Balance.Int64()))
}
