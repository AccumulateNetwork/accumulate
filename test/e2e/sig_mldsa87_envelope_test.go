// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package e2e

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/execute"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/pkg/build"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/address"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	. "gitlab.com/accumulatenetwork/accumulate/protocol"
	. "gitlab.com/accumulatenetwork/accumulate/test/harness"
	. "gitlab.com/accumulatenetwork/accumulate/test/helpers"
	"gitlab.com/accumulatenetwork/accumulate/test/simulator"
	acctesting "gitlab.com/accumulatenetwork/accumulate/test/testing"
)

// AIP-057 (#4659): envelope-level gate, votes, structural and depth checks.

// mldsa87Authority lets an MLDSA87 key sign for page through depth delegation
// layers. With depth 0 the key is an entry of page. Otherwise the key is on
// the page of deleg00, the page of deleg(i) delegates to deleg(i-1), and page
// delegates to the last. It returns the signer and the delegators.
func mldsa87Authority(t *testing.T, sim *Sim, key *address.PrivateKey, page *url.URL, depth int) (*url.URL, []*url.URL) {
	pk, _ := key.GetPublicKey()
	if depth == 0 {
		UpdateAccount(t, sim.DatabaseFor(page), page, func(p *KeyPage) {
			h := sha256.Sum256(pk)
			p.AddKeySpec(&KeySpec{PublicKeyHash: h[:]})
		})
		return page, nil
	}

	var delegators []*url.URL
	var prev *url.URL
	for i := 0; i < depth; i++ {
		id := AccountUrl(fmt.Sprintf("deleg%02d", i))
		if i == 0 {
			// Add the key hash directly: MakeIdentity refuses a 64-byte
			// public key (SLH-DSA-SHAKE-256s)
			MakeIdentity(t, sim.DatabaseFor(id), id)
			UpdateAccount(t, sim.DatabaseFor(id), id.JoinPath("book", "1"), func(p *KeyPage) {
				h := sha256.Sum256(pk)
				p.AddKeySpec(&KeySpec{PublicKeyHash: h[:]})
			})
			CreditCredits(t, sim.DatabaseFor(id), id.JoinPath("book", "1"), 1e9)
		} else {
			MakeIdentity(t, sim.DatabaseFor(id), id)
			UpdateAccount(t, sim.DatabaseFor(id), id.JoinPath("book", "1"), func(p *KeyPage) {
				p.AddKeySpec(&KeySpec{Delegate: prev.JoinPath("book")})
			})
			delegators = append(delegators, id.JoinPath("book", "1"))
		}
		prev = id
	}
	UpdateAccount(t, sim.DatabaseFor(page), page, func(p *KeyPage) {
		p.AddKeySpec(&KeySpec{Delegate: prev.JoinPath("book")})
	})
	delegators = append(delegators, page)
	return AccountUrl("deleg00").JoinPath("book", "1"), delegators
}

func mldsa87Alice(t *testing.T, sim *Sim) (alice *url.URL, edKey []byte) {
	alice = AccountUrl("alice")
	edKey = acctesting.GenerateKey(alice)
	MakeIdentity(t, sim.DatabaseFor(alice), alice, edKey[32:])
	MakeAccount(t, sim.DatabaseFor(alice), &TokenAccount{Url: alice.JoinPath("tokens"), TokenUrl: AcmeUrl(), Balance: *big.NewInt(1e15)})
	CreditCredits(t, sim.DatabaseFor(alice), alice.JoinPath("book", "1"), 1e9)
	return alice, edKey
}

// mldsa87Lite creates the lite identity of an MLDSA87 key, with credits, and
// its ACME lite token account, and returns the lite identity.
func mldsa87Lite(t *testing.T, sim *Sim, key *address.PrivateKey) *url.URL {
	pk, _ := key.GetPublicKey()
	lite := LiteAuthorityForKey(pk, SignatureTypeMLDSA87)
	MakeAccount(t, sim.DatabaseFor(lite), &LiteIdentity{Url: lite, CreditBalance: 1e9})
	MakeAccount(t, sim.DatabaseFor(lite), &LiteTokenAccount{Url: lite.JoinPath(AcmeUrl().ShortString()), TokenUrl: AcmeUrl(), Balance: *big.NewInt(1e15)})
	return lite
}

func txnStatus(t *testing.T, sim *Sim, account *url.URL, id *url.TxID) *TransactionStatus {
	var st *TransactionStatus
	View(t, sim.DatabaseFor(account), func(batch *database.Batch) {
		h := id.Hash()
		var err error
		st, err = batch.Transaction(h[:]).Status().Get()
		require.NoError(t, err)
	})
	return st
}

// Before Starbase, an envelope that holds an Ed25519-signed transaction and
// an MLDSA87 signature, direct or delegated, is rejected as a whole in
// validation (CheckTx) and in block execution, by the v1 and the v2
// executor: nothing in it executes, as for an envelope that fails to decode.
// From Starbase the same envelope executes.
func TestMLDSA87EnvelopeGate(t *testing.T) {
	for _, depth := range []int{0, 1, 20} {
		for _, version := range []ExecutorVersion{0, ExecutorVersionV2Kourou, ExecutorVersionV2Canaveral, ExecutorVersionV2Starbase} {
			t.Run(fmt.Sprintf("%s depth %d", versionName(version), depth), func(t *testing.T) {
				sim := mldsa87Sim(t, version)
				alice, edKey := mldsa87Alice(t, sim)
				page := alice.JoinPath("book", "1")
				key := mldsa87Key(t, "signer")
				signer, delegators := mldsa87Authority(t, sim, key, page, depth)

				// Both the Ed25519 key and the MLDSA87 key must sign
				UpdateAccount(t, sim.DatabaseFor(page), page, func(p *KeyPage) { p.AcceptThreshold = 2 })

				env := MustBuild(t, build.Transaction().For(alice, "tokens").
					BurnTokens(1, AcmePrecisionPower).
					SignWith(page).Version(1).Timestamp(1).PrivateKey(edKey))
				sig := MustBuild(t, build.SignatureForTransaction(env.Transaction[0]).
					Url(signer).Delegators(delegators...).Version(1).Timestamp(1).PrivateKey(key))
				require.Len(t, sig.Signatures, 1)
				require.IsType(t, (*MLDSA87Signature)(nil), innerKeySig(sig.Signatures[0]))
				env.Signatures = append(env.Signatures, sig.Signatures...)
				txid := env.Transaction[0].ID()

				if version.V2StarbaseEnabled() {
					// Each delegation layer takes a few blocks
					sim.SubmitSuccessfully(env)
					sim.StepUntilN(400,
						Txn(txid).Succeeds())
					return
				}

				credits := GetAccount[*KeyPage](t, sim.DatabaseFor(page), page).CreditBalance
				requireNothingExecuted := func() {
					t.Helper()
					st := txnStatus(t, sim, alice, txid)
					require.NotEqual(t, errors.Pending, st.Code, "the transaction is pending")
					require.NotEqual(t, errors.Delivered, st.Code, "the transaction was delivered")
					require.Zero(t, st.Code, "a status was recorded")
					require.Equal(t, credits, GetAccount[*KeyPage](t, sim.DatabaseFor(page), page).CreditBalance, "a fee was charged")
				}

				// Validation (CheckTx) rejects the envelope as a whole
				_, err := sim.S.Submit(env.Copy())
				require.ErrorContains(t, err, "unsupported signature type mldsa87")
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
				require.ErrorContains(t, err, "deliver envelope")
				require.ErrorContains(t, err, "unsupported signature type mldsa87")
				requireNothingExecuted()
			})
		}
	}
}

// Two valid signatures from the same MLDSA87 key count as one vote: the second
// executes and replaces the first in the signer's active set, and the
// transaction stays pending until another key signs.
func TestMLDSA87SameKeyOneVote(t *testing.T) {
	sim := mldsa87Sim(t, ExecutorVersionV2Starbase)
	alice, edKey := mldsa87Alice(t, sim)
	page := alice.JoinPath("book", "1")
	key := mldsa87Key(t, t.Name())
	mldsa87Authority(t, sim, key, page, 0)
	UpdateAccount(t, sim.DatabaseFor(page), page, func(p *KeyPage) { p.AcceptThreshold = 2 })

	env := MustBuild(t, build.Transaction().For(alice, "tokens").
		BurnTokens(1, AcmePrecisionPower).
		SignWith(page).Version(1).Timestamp(1).PrivateKey(key))
	st := sim.SubmitTxnSuccessfully(env)
	txid := st.TxID
	firstID := (&messaging.SignatureMessage{Signature: env.Signatures[0], TxID: txid}).ID()
	sim.StepUntil(
		Txn(txid).IsPending(),
		Msg(firstID).Succeeds())

	activeSet := func() []*database.SignatureSetEntry {
		var set []*database.SignatureSetEntry
		View(t, sim.DatabaseFor(page), func(batch *database.Batch) {
			var err error
			set, err = batch.Account(page).Transaction(txid.Hash()).Signatures().Get()
			require.NoError(t, err)
		})
		return set
	}
	set := activeSet()
	require.Len(t, set, 1)
	require.Equal(t, firstID.Hash(), set[0].Hash)

	// A second signature from the same key, signed twice over the same
	// metadata and transaction: hedged signing gives different signatures
	b := build.SignatureForTransaction(env.Transaction[0]).
		Url(page).Version(1).Timestamp(2).PrivateKey(key)
	second := MustBuild(t, b).Signatures[0].(*MLDSA87Signature)
	again := MustBuild(t, b).Signatures[0].(*MLDSA87Signature)
	require.Equal(t, second.Metadata().Hash(), again.Metadata().Hash())
	require.Equal(t, second.TransactionHash, again.TransactionHash)
	require.False(t, bytes.Equal(second.Signature, again.Signature), "signing is not hedged")
	require.True(t, bytes.Equal(env.Signatures[0].(*MLDSA87Signature).PublicKey, second.PublicKey))

	// The second signature executes and takes the key's one place in the set
	secondID := (&messaging.SignatureMessage{Signature: second, TxID: txid}).ID()
	sim.SubmitSuccessfully(&messaging.Envelope{Messages: []messaging.Message{
		&messaging.SignatureMessage{Signature: second, TxID: txid},
	}})
	sim.StepUntil(
		Msg(secondID).Succeeds())
	sim.StepN(5)
	set = activeSet()
	require.Len(t, set, 1, "the second signature from the same key added a vote")
	require.Equal(t, secondID.Hash(), set[0].Hash, "the second signature was not recorded")
	require.Equal(t, errors.Pending, txnStatus(t, sim, alice, txid).Code, "the transaction executed with one key")

	// The second key completes the threshold
	sim.SubmitSuccessfully(MustBuild(t, build.SignatureForTransaction(env.Transaction[0]).
		Url(page).Version(1).Timestamp(1).PrivateKey(edKey)))
	sim.StepUntil(
		Txn(txid).Succeeds())
}

// From Starbase, a public key or signature of the wrong length is rejected
// by the structural check (BadRequest, not charged), and a mutated signature
// of the correct length by verification, for each signer class.
func TestMLDSA87ExecutorLengths(t *testing.T) {
	type class struct {
		name    string
		charged bool // Whether the signer would pay a fee
		setup   func(*Sim, *address.PrivateKey, *url.URL) (*url.URL, []*url.URL)
	}
	classes := []class{
		{"key page", true, func(sim *Sim, key *address.PrivateKey, page *url.URL) (*url.URL, []*url.URL) {
			return mldsa87Authority(t, sim, key, page, 0)
		}},
		{"operator page", false, func(sim *Sim, key *address.PrivateKey, _ *url.URL) (*url.URL, []*url.URL) {
			op := DnUrl().JoinPath(Operators, "1")
			return mldsa87Authority(t, sim, key, op, 0)
		}},
		{"partition signer", false, func(*Sim, *address.PrivateKey, *url.URL) (*url.URL, []*url.URL) {
			return PartitionUrl("BVN0"), nil
		}},
		{"delegated", true, func(sim *Sim, key *address.PrivateKey, page *url.URL) (*url.URL, []*url.URL) {
			return mldsa87Authority(t, sim, key, page, 1)
		}},
		{"lite identity", true, func(sim *Sim, key *address.PrivateKey, _ *url.URL) (*url.URL, []*url.URL) {
			return mldsa87Lite(t, sim, key), nil
		}},
		{"lite token account", true, func(sim *Sim, key *address.PrivateKey, _ *url.URL) (*url.URL, []*url.URL) {
			return mldsa87Lite(t, sim, key).JoinPath(AcmeUrl().ShortString()), nil
		}},
	}
	mutations := []struct {
		name   string
		code   errors.Status
		msg    string
		mutate func(*MLDSA87Signature)
	}{
		{"public key 2591", errors.BadRequest, "public key is 2591 bytes", func(s *MLDSA87Signature) { s.PublicKey = s.PublicKey[:2591] }},
		{"public key 2593", errors.BadRequest, "public key is 2593 bytes", func(s *MLDSA87Signature) { s.PublicKey = append(s.PublicKey, 0) }},
		{"signature 4626", errors.BadRequest, "signature is 4626 bytes", func(s *MLDSA87Signature) { s.Signature = s.Signature[:4626] }},
		{"signature 4628", errors.BadRequest, "signature is 4628 bytes", func(s *MLDSA87Signature) { s.Signature = append(s.Signature, 0) }},
		{"mutated signature", errors.Unauthenticated, "invalid signature", func(s *MLDSA87Signature) { s.Signature[100] ^= 1 }},
	}

	for _, c := range classes {
		for _, m := range mutations {
			t.Run(c.name+" "+m.name, func(t *testing.T) {
				sim := mldsa87Sim(t, ExecutorVersionV2Starbase)
				alice, _ := mldsa87Alice(t, sim)
				key := mldsa87Key(t, "signer")
				signer, delegators := c.setup(sim, key, alice.JoinPath("book", "1"))

				env := MustBuild(t, build.Transaction().For(alice, "tokens").
					BurnTokens(1, AcmePrecisionPower).
					SignWith(signer).Delegators(delegators...).Version(1).Timestamp(1).PrivateKey(key))
				inner := innerKeySig(env.Signatures[0]).(*MLDSA87Signature)
				inner.PublicKey = bytes.Clone(inner.PublicKey)
				inner.Signature = bytes.Clone(inner.Signature)
				m.mutate(inner)

				// Submission
				sts := sim.Submit(env.Copy())
				var found bool
				for _, st := range sts {
					if st.Error == nil {
						continue
					}
					found = true
					require.Equal(t, m.code, st.Code, "%v", st.Error)
					require.Contains(t, st.Error.Message, m.msg)
				}
				require.True(t, found, "the signature was not rejected")

				// Execution, if a block carries it anyway
				payer := signer
				if len(delegators) > 0 {
					payer = AccountUrl("deleg00").JoinPath("book", "1")
				}
				if c.name == "lite token account" {
					payer = signer.RootIdentity()
				}
				var before uint64
				if c.charged {
					before = GetAccount[AccountWithCredits](t, sim.DatabaseFor(payer), payer).GetCreditBalance()
				}
				sigID := (&messaging.SignatureMessage{Signature: env.Signatures[0], TxID: env.Transaction[0].ID()}).ID()
				sim.SetBlockHookFor(signer, func(_ execute.BlockParams, envs []*messaging.Envelope) ([]*messaging.Envelope, bool) {
					return append(envs, env.Copy()), false
				})
				sim.StepUntil(
					Msg(sigID).Fails().WithError(m.code))
				if c.charged {
					require.Equal(t, before, GetAccount[AccountWithCredits](t, sim.DatabaseFor(payer), payer).GetCreditBalance(), "a fee was charged")
				}
			})
		}
	}
}

// For MLDSA87, delegation depth 20 is accepted and 21 is rejected.
func TestMLDSA87DelegationDepth(t *testing.T) {
	for _, depth := range []int{20, 21} {
		t.Run(fmt.Sprint(depth), func(t *testing.T) {
			sim := mldsa87Sim(t, ExecutorVersionV2Starbase)
			alice, _ := mldsa87Alice(t, sim)
			key := mldsa87Key(t, "signer")
			signer, delegators := mldsa87Authority(t, sim, key, alice.JoinPath("book", "1"), depth)
			require.Len(t, delegators, depth)

			env := MustBuild(t, build.Transaction().For(alice, "tokens").
				BurnTokens(1, AcmePrecisionPower).
				SignWith(signer).Delegators(delegators...).Version(1).Timestamp(1).PrivateKey(key))
			require.IsType(t, (*MLDSA87Signature)(nil), innerKeySig(env.Signatures[0]))

			if depth <= DelegationDepthLimit {
				st := sim.SubmitTxnSuccessfully(env)
				sim.StepUntilN(400,
					Txn(st.TxID).Succeeds())
				return
			}
			requireSigRejected(t, sim.Submit(env), "depth limit")
		})
	}
}

// Before Starbase, an MLDSA87 signature anywhere in an envelope, including
// inside a transaction body, rejects the whole envelope in validation and in
// block execution. This holds for the v1 and the v2 executor, called directly,
// through the DAG-BFT executor bridge (which encodes and decodes each
// envelope), and through the sharded and staged block execution of the v2
// executor. The envelope also holds a valid Ed25519-signed transaction, which
// does not execute.
func TestMLDSA87EnvelopeGatePositions(t *testing.T) {
	forward := func(principal, dest *url.URL, sig Signature) *Transaction {
		return &Transaction{
			Header: TransactionHeader{Principal: principal},
			Body:   &SyntheticForwardTransaction{Signatures: []RemoteSignature{{Destination: dest, Signature: sig}}},
		}
	}

	type position struct {
		name string
		add  func(env *messaging.Envelope, ml *MLDSA87Signature, edSign func(*Transaction) Signature, alice *url.URL)
	}
	positions := []position{
		{"signature message", func(env *messaging.Envelope, ml *MLDSA87Signature, _ func(*Transaction) Signature, _ *url.URL) {
			env.Messages = append(env.Messages, &messaging.SignatureMessage{Signature: ml, TxID: env.Transaction[0].ID()})
		}},
		{"forwarded signature in a transaction message", func(env *messaging.Envelope, ml *MLDSA87Signature, edSign func(*Transaction) Signature, alice *url.URL) {
			fwd := forward(alice.JoinPath("tokens"), alice.JoinPath("book", "1"), ml)
			env.Messages = append(env.Messages,
				&messaging.TransactionMessage{Transaction: fwd},
				&messaging.SignatureMessage{Signature: edSign(fwd), TxID: fwd.ID()})
		}},
		{"forwarded signature in the envelope transaction list", func(env *messaging.Envelope, ml *MLDSA87Signature, edSign func(*Transaction) Signature, alice *url.URL) {
			fwd := forward(alice.JoinPath("tokens"), alice.JoinPath("book", "1"), ml)
			env.Transaction = append(env.Transaction, fwd)
			env.Signatures = append(env.Signatures, edSign(fwd))
		}},
		{"nested forwarded transaction", func(env *messaging.Envelope, ml *MLDSA87Signature, edSign func(*Transaction) Signature, alice *url.URL) {
			fwd := &Transaction{
				Header: TransactionHeader{Principal: alice.JoinPath("tokens")},
				Body:   &SyntheticForwardTransaction{Transaction: forward(alice.JoinPath("tokens"), alice.JoinPath("book", "1"), ml)},
			}
			env.Messages = append(env.Messages,
				&messaging.TransactionMessage{Transaction: fwd},
				&messaging.SignatureMessage{Signature: edSign(fwd), TxID: fwd.ID()})
		}},
		{"network update", func(env *messaging.Envelope, ml *MLDSA87Signature, _ func(*Transaction) Signature, alice *url.URL) {
			body := forward(alice.JoinPath("tokens"), alice.JoinPath("book", "1"), ml).Body
			env.Messages = append(env.Messages, &messaging.NetworkUpdate{Accounts: []*NetworkAccountUpdate{{Name: "x", Body: body}}})
		}},
		{"directory anchor update", func(env *messaging.Envelope, ml *MLDSA87Signature, edSign func(*Transaction) Signature, alice *url.URL) {
			body := forward(alice.JoinPath("tokens"), alice.JoinPath("book", "1"), ml).Body
			anchor := &Transaction{
				Header: TransactionHeader{Principal: alice.JoinPath("tokens")},
				Body:   &DirectoryAnchor{Updates: []NetworkAccountUpdate{{Name: "x", Body: body}}},
			}
			env.Messages = append(env.Messages,
				&messaging.TransactionMessage{Transaction: anchor},
				&messaging.SignatureMessage{Signature: edSign(anchor), TxID: anchor.ID()})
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
	for _, version := range []ExecutorVersion{0, ExecutorVersionV2Kourou, ExecutorVersionV2Canaveral} {
		for _, mode := range modes {
			if version == 0 && mode.name == " sharded" {
				continue // the v1 executor has no sharded execution
			}
			for _, p := range positions {
				name := versionName(version) + " " + p.name + mode.name
				t.Run(name, func(t *testing.T) {
					opts := mode.opts
					sim := mldsa87Sim(t, version, opts...)
					alice, edKey := mldsa87Alice(t, sim)
					page := alice.JoinPath("book", "1")
					key := mldsa87Key(t, "signer")

					env := MustBuild(t, build.Transaction().For(alice, "tokens").
						BurnTokens(1, AcmePrecisionPower).
						SignWith(page).Version(1).Timestamp(1).PrivateKey(edKey))
					txid := env.Transaction[0].ID()
					ml := MustBuild(t, build.SignatureForTransaction(env.Transaction[0]).
						Url(page).Version(1).Timestamp(2).PrivateKey(key)).Signatures[0].(*MLDSA87Signature)
					ts := uint64(10)
					edSign := func(txn *Transaction) Signature {
						ts++
						return MustBuild(t, build.SignatureForTransaction(txn).
							Url(page).Version(1).Timestamp(ts).PrivateKey(edKey)).Signatures[0]
					}
					p.add(env, ml, edSign, alice)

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
					require.ErrorContains(t, err, "unsupported signature type mldsa87")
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
						require.ErrorContains(t, err, "unsupported signature type mldsa87")
					}
					sim.StepN(5)
					requireNothingExecuted()
				})
			}
		}
	}
}
