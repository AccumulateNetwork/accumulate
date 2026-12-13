// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package e2e

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"fmt"
	"math/big"
	"strings"
	"testing"

	"github.com/cloudflare/circl/sign/slhdsa"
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

// AIP-061 (#4662): SLH-DSA-SHAKE-256s user signatures. Signing takes about a
// second, so each test signs as few times as it can.

func slhdsaKey(t testing.TB, name string) *address.PrivateKey {
	var seeds []byte
	for _, part := range []string{"sk.seed", "sk.prf", "pk.seed"} {
		h := sha256.Sum256([]byte(name + "/" + part))
		seeds = append(seeds, h[:]...)
	}
	key, err := address.FromSLHDSAShake256sSeeds(seeds)
	require.NoError(t, err)
	return key
}

// slhdsaLite creates the lite identity of a key, with credits, and its ACME
// lite token account, and returns the lite identity.
func slhdsaLite(t *testing.T, sim *Sim, key *address.PrivateKey) *url.URL {
	pk, _ := key.GetPublicKey()
	lite := LiteAuthorityForKey(pk, key.GetType())
	MakeAccount(t, sim.DatabaseFor(lite), &LiteIdentity{Url: lite, CreditBalance: 1e9})
	MakeAccount(t, sim.DatabaseFor(lite), &LiteTokenAccount{Url: lite.JoinPath(AcmeUrl().ShortString()), TokenUrl: AcmeUrl(), Balance: *big.NewInt(1e15)})
	return lite
}

// cloneSLHDSA returns a deep copy of the envelope and the innermost
// SLHDSAShake256s signature of the copy's first signature.
func cloneSLHDSA(t *testing.T, env *messaging.Envelope) (*messaging.Envelope, *SLHDSAShake256sSignature) {
	raw, err := env.MarshalBinary()
	require.NoError(t, err)
	c := new(messaging.Envelope)
	require.NoError(t, c.UnmarshalBinary(raw))
	inner := innerKeySig(c.Signatures[0]).(*SLHDSAShake256sSignature)
	inner.PublicKey = bytes.Clone(inner.PublicKey)
	inner.Signature = bytes.Clone(inner.Signature)
	return c, inner
}

// Before Wallops, an envelope that holds an Ed25519-signed transaction and an
// SLHDSAShake256s signature, direct or delegated at depth 1 or 20, is rejected
// as a whole in validation (CheckTx) and in block execution, by the v1 and the
// v2 executor, at Starbase as before it: nothing in it executes, as for an
// envelope that fails to decode. From Wallops the same envelope executes in
// every mode (direct, bridge and sharded), each signer is charged its fee, and
// at depth 0 a SetSignaturePolicy transaction executes as well.
func TestSLHDSAEnvelopeGate(t *testing.T) {
	key := slhdsaKey(t, "signer")
	modes := []struct {
		name   string
		bridge bool
		opts   []simulator.Option
	}{
		{"", false, nil},
		{" bridge", true, []simulator.Option{simulator.CertificateConsensus(nil)}},
		{" sharded", false, []simulator.Option{simulator.ExecutionShards(4)}},
	}
	for _, depth := range []int{0, 1, 20} {
		for _, version := range []ExecutorVersion{0, ExecutorVersionV2Kourou, ExecutorVersionV2Starbase, ExecutorVersionV2Wallops} {
			for _, mode := range modes {
				if version == 0 && mode.name == " sharded" {
					continue // the v1 executor has no sharded execution
				}
				t.Run(fmt.Sprintf("%s depth %d%s", versionName(version), depth, mode.name), func(t *testing.T) {
					sim := mldsa87Sim(t, version, mode.opts...)
					alice, edKey := mldsa87Alice(t, sim)
					page := alice.JoinPath("book", "1")
					signer, delegators := mldsa87Authority(t, sim, key, page, depth)

					// Both the Ed25519 key and the SLH-DSA key must sign
					UpdateAccount(t, sim.DatabaseFor(page), page, func(p *KeyPage) { p.AcceptThreshold = 2 })

					env := MustBuild(t, build.Transaction().For(alice, "tokens").
						BurnTokens(1, AcmePrecisionPower).
						SignWith(page).Version(1).Timestamp(1).PrivateKey(edKey))
					sig := MustBuild(t, build.SignatureForTransaction(env.Transaction[0]).
						Url(signer).Delegators(delegators...).Version(1).Timestamp(1).PrivateKey(key))
					require.Len(t, sig.Signatures, 1)
					require.IsType(t, (*SLHDSAShake256sSignature)(nil), innerKeySig(sig.Signatures[0]))
					env.Signatures = append(env.Signatures, sig.Signatures...)
					txid := env.Transaction[0].ID()

					if version.V2WallopsEnabled() {
						// Each signer pays its own fee: the initiator its
						// signature and the transaction, the SLH-DSA signer
						// its signature and each delegation layer
						edFee, err := new(FeeSchedule).ComputeSignatureFeeForVersion(env.Signatures[0], version)
						require.NoError(t, err)
						txnFee, err := new(FeeSchedule).ComputeTransactionFee(env.Transaction[0])
						require.NoError(t, err)
						slhFee, err := new(FeeSchedule).ComputeSignatureFeeForVersion(sig.Signatures[0], version)
						require.NoError(t, err)
						accounts := map[string]*url.URL{}
						for _, u := range append([]*url.URL{page, signer}, delegators...) {
							accounts[u.String()] = u
						}
						total := func() (n uint64) {
							for _, u := range accounts {
								n += GetAccount[*KeyPage](t, sim.DatabaseFor(u), u).CreditBalance
							}
							return n
						}
						before := total()

						// Each delegation layer takes a few blocks
						sim.SubmitSuccessfully(env)
						sim.StepUntilN(400,
							Txn(txid).Succeeds())
						require.Equal(t, (edFee + txnFee - FeeSignature + slhFee).AsUInt64(), before-total(), "credits charged")
						if depth == 0 {
							slhdsaSetPolicyAccepted(t, sim, page, edKey, key)
						}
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
					require.ErrorContains(t, err, "unsupported signature type slhdsaShake256s")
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
						require.ErrorContains(t, err, "deliver envelope")
						require.ErrorContains(t, err, "unsupported signature type slhdsaShake256s")
					}
					sim.StepN(5)
					requireNothingExecuted()
				})
			}
		}
	}
}

// slhdsaSetPolicyAccepted sets the signature policy of the page's book with a
// transaction signed by the page's Ed25519 and SLH-DSA keys, and checks the
// policy is set.
func slhdsaSetPolicyAccepted(t *testing.T, sim *Sim, page *url.URL, edKey []byte, key *address.PrivateKey) {
	t.Helper()
	env := MustBuild(t, setPolicy(page, fams(famE, famS), nil).
		SignWith(page).Version(1).Timestamp(10).PrivateKey(edKey))
	sig := MustBuild(t, build.SignatureForTransaction(env.Transaction[0]).
		Url(page).Version(1).Timestamp(11).PrivateKey(key))
	env.Signatures = append(env.Signatures, sig.Signatures...)
	sim.SubmitSuccessfully(env)
	sim.StepUntil(
		Txn(env.Transaction[0].ID()).Succeeds())
	book := GetAccount[*KeyBook](t, sim.DatabaseFor(page), page.Identity())
	require.Equal(t, fams(famE, famS), book.AcceptedFamilies)
}

// Delegation depth 21 is rejected for SLHDSAShake256s (depth 20 is accepted
// by TestSLHDSAEnvelopeGate).
func TestSLHDSADelegationDepth21(t *testing.T) {
	sim := mldsa87Sim(t, ExecutorVersionV2Wallops)
	alice, _ := mldsa87Alice(t, sim)
	key := slhdsaKey(t, "signer")
	signer, delegators := mldsa87Authority(t, sim, key, alice.JoinPath("book", "1"), 21)
	require.Len(t, delegators, 21)

	// The structural check runs before verification, so the signature need
	// not be valid
	env, err := build.Transaction().For(alice, "tokens").BurnTokens(1, AcmePrecisionPower).Done()
	require.NoError(t, err)
	pk, _ := key.GetPublicKey()
	var sig Signature = &SLHDSAShake256sSignature{PublicKey: pk, Signature: make([]byte, SLHDSAShake256sSignatureSize), Signer: signer, SignerVersion: 1, Timestamp: 1}
	for _, d := range delegators {
		sig = &DelegatedSignature{Signature: sig, Delegator: d}
	}
	env.Header.Initiator = [32]byte(sig.Metadata().Hash())
	requireSigRejected(t, sim.Submit(&messaging.Envelope{Transaction: []*Transaction{env}, Signatures: []Signature{sig}}), "depth limit")
}

// From Wallops, a public key or signature of the wrong length is rejected by
// the structural check (BadRequest, not charged), and a mutated signature of
// the correct length or an SLH-DSA-SHA2-256s signature by verification, for
// each signer class.
func TestSLHDSAExecutorLengths(t *testing.T) {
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
			return slhdsaLite(t, sim, key), nil
		}},
	}

	// A valid SLH-DSA-SHA2-256s key and signature have the same lengths
	sha2Pub, sha2Priv, err := slhdsa.GenerateKey(bytes.NewReader(bytes.Repeat([]byte{9}, 96)), slhdsa.SHA2_256s)
	require.NoError(t, err)
	sha2PK, err := sha2Pub.MarshalBinary()
	require.NoError(t, err)

	mutations := []struct {
		name   string
		code   errors.Status
		msg    string
		mutate func(*SLHDSAShake256sSignature, *messaging.Envelope)
	}{
		{"public key 63", errors.BadRequest, "public key is 63 bytes", func(s *SLHDSAShake256sSignature, _ *messaging.Envelope) { s.PublicKey = s.PublicKey[:63] }},
		{"public key 65", errors.BadRequest, "public key is 65 bytes", func(s *SLHDSAShake256sSignature, _ *messaging.Envelope) { s.PublicKey = append(s.PublicKey, 0) }},
		{"signature 29791", errors.BadRequest, "signature is 29791 bytes", func(s *SLHDSAShake256sSignature, _ *messaging.Envelope) {
			s.Signature = s.Signature[:29791]
		}},
		{"signature 29793", errors.BadRequest, "signature is 29793 bytes", func(s *SLHDSAShake256sSignature, _ *messaging.Envelope) {
			s.Signature = append(s.Signature, 0)
		}},
		{"mutated signature", errors.Unauthenticated, "invalid signature", func(s *SLHDSAShake256sSignature, _ *messaging.Envelope) { s.Signature[100] ^= 1 }},
		{"SLH-DSA-SHA2-256s", errors.Unauthenticated, "invalid signature", func(s *SLHDSAShake256sSignature, env *messaging.Envelope) {
			// Valid under SHA2-256s for the same M, with that key
			s.PublicKey = sha2PK
			md := env.Signatures[0].Metadata().Hash()
			m := sha256.Sum256(append(md, env.Transaction[0].GetHash()...))
			sig, err := slhdsa.SignDeterministic(&sha2Priv, slhdsa.NewMessage(m[:]), SLHDSAContext())
			require.NoError(t, err)
			require.True(t, slhdsa.Verify(&sha2Pub, slhdsa.NewMessage(m[:]), sig, SLHDSAContext()))
			s.Signature = sig
		}},
	}

	key := slhdsaKey(t, "signer")
	for _, c := range classes {
		// One signature per class: every simulator below builds the same
		// signer and transaction
		var signed *messaging.Envelope
		for _, m := range mutations {
			if c.name != "key page" && m.name == "SLH-DSA-SHA2-256s" {
				continue
			}
			t.Run(c.name+" "+m.name, func(t *testing.T) {
				sim := mldsa87Sim(t, ExecutorVersionV2Wallops)
				alice, _ := mldsa87Alice(t, sim)
				signer, delegators := c.setup(sim, key, alice.JoinPath("book", "1"))

				if signed == nil {
					signed = MustBuild(t, build.Transaction().For(alice, "tokens").
						BurnTokens(1, AcmePrecisionPower).
						SignWith(signer).Delegators(delegators...).Version(1).Timestamp(1).PrivateKey(key))
				}
				env, inner := cloneSLHDSA(t, signed)
				m.mutate(inner, env)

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

// slhdsaMemoFor returns the memo length that gives an undelegated
// SLHDSAShake256s signature with the given fields the variable size v.
func slhdsaMemoFor(t *testing.T, signer *url.URL, version, timestamp uint64, v int) int {
	for n := 0; n < 1100; n++ {
		sig := &SLHDSAShake256sSignature{
			PublicKey:       make([]byte, SLHDSAShake256sPublicKeySize),
			Signature:       make([]byte, SLHDSAShake256sSignatureSize),
			Signer:          signer,
			SignerVersion:   version,
			Timestamp:       timestamp,
			TransactionHash: [32]byte{1},
			Memo:            strings.Repeat("m", n),
		}
		b, err := sig.MarshalBinary()
		require.NoError(t, err)
		if len(b)-SignatureFixedSize(SignatureTypeSLHDSAShake256s) == v {
			return n
		}
	}
	t.Fatalf("no memo gives V = %d", v)
	return 0
}

// From Wallops, a secondary SLHDSAShake256s signature pays one fee unit per
// started 256 bytes of its full size S = V + 29,856: V = 96 (S = 29,952) pays
// 117 units, V = 97 (S = 29,953) pays 118, V = 1024 pays 121, and V = 1025 is rejected without a fee, also for a signer
// exempt from fees (an operator page).
func TestSLHDSAFeeBoundaries(t *testing.T) {
	key := slhdsaKey(t, "signer")
	for _, c := range []struct {
		v    int
		fees uint64
	}{{96, 117}, {97, 118}, {1024, 121}} {
		t.Run(fmt.Sprintf("V=%d", c.v), func(t *testing.T) {
			sim := mldsa87Sim(t, ExecutorVersionV2Wallops)
			alice, edKey := mldsa87Alice(t, sim)
			page := alice.JoinPath("book", "1")
			mldsa87Authority(t, sim, key, page, 0)
			UpdateAccount(t, sim.DatabaseFor(page), page, func(p *KeyPage) { p.AcceptThreshold = 2 })

			env := MustBuild(t, build.Transaction().For(alice, "tokens").
				BurnTokens(1, AcmePrecisionPower).
				SignWith(page).Version(1).Timestamp(1).PrivateKey(edKey))
			txn := env.Transaction[0]
			st := sim.SubmitTxnSuccessfully(env)
			sim.StepUntil(
				Txn(st.TxID).IsPending())

			memo := strings.Repeat("m", slhdsaMemoFor(t, page, 1, 2, c.v))
			sig := MustBuild(t, build.SignatureForTransaction(txn).
				Url(page).Version(1).Timestamp(2).Memo(memo).PrivateKey(key))
			sz, err := MeasureUserSignature(sig.Signatures[0])
			require.NoError(t, err)
			require.Equal(t, c.v, sz.Variable)

			before := GetAccount[*KeyPage](t, sim.DatabaseFor(alice), page).CreditBalance
			sigID := (&messaging.SignatureMessage{Signature: sig.Signatures[0], TxID: st.TxID}).ID()
			sim.SubmitSuccessfully(sig)
			sim.StepUntil(
				Msg(sigID).Succeeds(),
				Txn(st.TxID).Succeeds())
			after := GetAccount[*KeyPage](t, sim.DatabaseFor(alice), page).CreditBalance
			require.Equal(t, c.fees*FeeSignature.AsUInt64(), before-after)
		})
	}

	// V = 1025: rejected by the structural check, before verification, so
	// the signature bytes need not be valid
	for _, operator := range []bool{false, true} {
		name := "V=1025 key page"
		if operator {
			name = "V=1025 operator page"
		}
		t.Run(name, func(t *testing.T) {
			sim := mldsa87Sim(t, ExecutorVersionV2Wallops)
			alice, _ := mldsa87Alice(t, sim)
			page := alice.JoinPath("book", "1")
			principal := alice.JoinPath("tokens")
			if operator {
				page = DnUrl().JoinPath(Operators, "1")
				principal = DnUrl()
			}
			mldsa87Authority(t, sim, key, page, 0)
			pk, _ := key.GetPublicKey()
			sig := &SLHDSAShake256sSignature{
				PublicKey:     pk,
				Signature:     make([]byte, SLHDSAShake256sSignatureSize),
				Signer:        page,
				SignerVersion: 1,
				Timestamp:     1,
				Memo:          strings.Repeat("m", slhdsaMemoFor(t, page, 1, 1, 1025)),
			}
			txn := &Transaction{Body: &BurnTokens{Amount: *big.NewInt(1)}}
			if operator {
				txn.Body = &ActivateProtocolVersion{Version: ExecutorVersionVNext}
			}
			txn.Header.Principal = principal
			txn.Header.Initiator = [32]byte(sig.Metadata().Hash())
			sig.TransactionHash = txn.Hash()
			sz, err := MeasureUserSignature(sig)
			require.ErrorIs(t, err, errors.BadRequest)
			require.Equal(t, 1025, sz.Variable)
			requireSigRejected(t, sim.Submit(&messaging.Envelope{Transaction: []*Transaction{txn}, Signatures: []Signature{sig}}), "signature size exceeds")
		})
	}
}

func TestSLHDSALiteIdentity(t *testing.T) {
	for _, viaTokenAccount := range []bool{false, true} {
		name := "Lite identity"
		if viaTokenAccount {
			name = "Lite token account"
		}
		t.Run(name, func(t *testing.T) {
			sim := mldsa87Sim(t, ExecutorVersionV2Wallops)
			key := slhdsaKey(t, t.Name())
			lite := slhdsaLite(t, sim, key)
			liteAcme := lite.JoinPath(AcmeUrl().ShortString())
			pk, _ := key.GetPublicKey()
			h := sha256.Sum256(pk)
			require.Equal(t, LiteAuthorityForHash(h[:]).String(), lite.String())

			bob := AccountUrl("bob")
			bobKey := acctesting.GenerateKey(bob)
			MakeIdentity(t, sim.DatabaseFor(bob), bob, bobKey[32:])
			MakeAccount(t, sim.DatabaseFor(bob), &TokenAccount{Url: bob.JoinPath("tokens"), TokenUrl: AcmeUrl()})

			signer := lite
			if viaTokenAccount {
				signer = liteAcme
			}
			st := sim.BuildAndSubmitTxnSuccessfully(
				build.Transaction().For(liteAcme).
					SendTokens(123, 0).To(bob, "tokens").
					SignWith(signer).Version(1).Timestamp(1).PrivateKey(key))
			sim.StepUntil(
				Txn(st.TxID).Succeeds(),
				Txn(st.TxID).Produced().Succeeds())

			require.Equal(t, int64(123), GetAccount[*TokenAccount](t, sim.DatabaseFor(bob), bob.JoinPath("tokens")).Balance.Int64())
		})
	}
}

func TestSLHDSAKeyPageOperations(t *testing.T) {
	alice := AccountUrl("alice")
	setup := func(t *testing.T) (*Sim, []byte) {
		sim := mldsa87Sim(t, ExecutorVersionV2Wallops)
		edKey := acctesting.GenerateKey(alice)
		MakeIdentity(t, sim.DatabaseFor(alice), alice, edKey[32:])
		MakeAccount(t, sim.DatabaseFor(alice), &TokenAccount{Url: alice.JoinPath("tokens"), TokenUrl: AcmeUrl(), Balance: *big.NewInt(1e15)})
		CreditCredits(t, sim.DatabaseFor(alice), alice.JoinPath("book", "1"), 1e9)
		return sim, edKey
	}

	t.Run("CreateKeyPage", func(t *testing.T) {
		sim, edKey := setup(t)
		key := slhdsaKey(t, t.Name())

		st := sim.BuildAndSubmitTxnSuccessfully(
			build.Transaction().For(alice, "book").
				CreateKeyPage().WithEntry().Key(key, SignatureTypeSLHDSAShake256s).FinishEntry().
				SignWith(alice, "book", "1").Version(1).Timestamp(1).PrivateKey(edKey))
		sim.StepUntil(
			Txn(st.TxID).Succeeds())

		page := GetAccount[*KeyPage](t, sim.DatabaseFor(alice), alice.JoinPath("book", "2"))
		kh, _ := key.GetPublicKeyHash()
		_, _, ok := page.EntryByKeyHash(kh)
		require.True(t, ok, "the page holds the key hash")
		CreditCredits(t, sim.DatabaseFor(alice), alice.JoinPath("book", "2"), 1e9)

		st = sim.BuildAndSubmitTxnSuccessfully(
			build.Transaction().For(alice, "tokens").
				BurnTokens(1, AcmePrecisionPower).
				SignWith(alice, "book", "2").Version(1).Timestamp(1).PrivateKey(key))
		sim.StepUntil(
			Txn(st.TxID).Succeeds())
	})

	t.Run("UpdateKeyPage", func(t *testing.T) {
		sim, edKey := setup(t)
		key := slhdsaKey(t, t.Name())

		st := sim.BuildAndSubmitTxnSuccessfully(
			build.Transaction().For(alice, "book", "1").
				UpdateKeyPage().Add().Entry().Key(key, SignatureTypeSLHDSAShake256s).FinishEntry().FinishOperation().
				SignWith(alice, "book", "1").Version(1).Timestamp(1).PrivateKey(edKey))
		sim.StepUntil(
			Txn(st.TxID).Succeeds())

		page := GetAccount[*KeyPage](t, sim.DatabaseFor(alice), alice.JoinPath("book", "1"))
		kh, _ := key.GetPublicKeyHash()
		_, _, ok := page.EntryByKeyHash(kh)
		require.True(t, ok, "the page holds the key hash")

		st = sim.BuildAndSubmitTxnSuccessfully(
			build.Transaction().For(alice, "tokens").
				BurnTokens(1, AcmePrecisionPower).
				SignWith(alice, "book", "1").Version(page.Version).Timestamp(1).PrivateKey(key))
		sim.StepUntil(
			Txn(st.TxID).Succeeds())
	})
}

// initiatorKey returns a key of the given user signature type.
func initiatorKey(typ SignatureType) func(t *testing.T) *address.PrivateKey {
	return func(t *testing.T) *address.PrivateKey {
		switch typ {
		case SignatureTypeRsaSha256:
			sk, err := rsa.GenerateKey(rand.Reader, 2048)
			require.NoError(t, err)
			return address.FromRSAPrivateKey(sk)
		case SignatureTypeEcdsaSha256:
			sk, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			require.NoError(t, err)
			return address.FromEcdsaPrivateKey(sk)
		case SignatureTypeMLDSA87:
			return mldsa87Key(t, t.Name())
		}
		// Keys of the types the genesis builder can generate
		k := build.Identity("keys").Book("book").Page(1).GenerateKey(typ, t.Name())
		require.NotNil(t, k)
		return k.(*address.PrivateKey)
	}
}

// An SLHDSAShake256s secondary signature is accepted on a transaction
// initiated by each other user signature type, MLDSA87 included, with the
// plain or the Merkle initiator, and by a delegated signature, and costs one
// fee unit undelegated.
func TestSLHDSASecondarySignature(t *testing.T) {
	cases := []struct {
		name      string
		typ       SignatureType
		merkle    bool
		delegated bool
		key       func(t *testing.T) *address.PrivateKey
	}{
		{"ED25519", SignatureTypeED25519, false, false, initiatorKey(SignatureTypeED25519)},
		{"ED25519 Merkle initiator", SignatureTypeED25519, true, false, initiatorKey(SignatureTypeED25519)},
		{"LegacyED25519", SignatureTypeLegacyED25519, false, false, initiatorKey(SignatureTypeLegacyED25519)},
		{"RCD1", SignatureTypeRCD1, false, false, initiatorKey(SignatureTypeRCD1)},
		{"RCD1 Merkle initiator", SignatureTypeRCD1, true, false, initiatorKey(SignatureTypeRCD1)},
		{"BTC", SignatureTypeBTC, false, false, initiatorKey(SignatureTypeBTC)},
		{"BTCLegacy", SignatureTypeBTCLegacy, false, false, initiatorKey(SignatureTypeBTCLegacy)},
		{"ETH", SignatureTypeETH, false, false, initiatorKey(SignatureTypeETH)},
		{"RSA", SignatureTypeRsaSha256, false, false, initiatorKey(SignatureTypeRsaSha256)},
		{"ECDSA", SignatureTypeEcdsaSha256, false, false, initiatorKey(SignatureTypeEcdsaSha256)},
		{"TypedData", SignatureTypeTypedData, false, false, initiatorKey(SignatureTypeETH)},
		{"MLDSA87", SignatureTypeMLDSA87, false, false, initiatorKey(SignatureTypeMLDSA87)},
		{"delegated ED25519", SignatureTypeED25519, false, true, initiatorKey(SignatureTypeED25519)},
	}

	key := slhdsaKey(t, "secondary")
	slhPub, _ := key.GetPublicKey()
	slhHash := sha256.Sum256(slhPub)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			alice := AccountUrl("alice")
			bob := AccountUrl("bob")
			page := alice.JoinPath("book", "1")
			sim := mldsa87Sim(t, ExecutorVersionV2Wallops)
			initKey := c.key(t)
			initPub, _ := initKey.GetPublicKey()

			MakeIdentity(t, sim.DatabaseFor(alice), alice)
			MakeAccount(t, sim.DatabaseFor(alice), &TokenAccount{Url: alice.JoinPath("tokens"), TokenUrl: AcmeUrl(), Balance: *big.NewInt(1e15)})
			UpdateAccount(t, sim.DatabaseFor(alice), page, func(p *KeyPage) {
				p.CreditBalance = 1e9
				p.AcceptThreshold = 2
				p.AddKeySpec(&KeySpec{PublicKeyHash: slhHash[:]})
			})

			signer := page
			if c.delegated {
				MakeIdentity(t, sim.DatabaseFor(bob), bob, initPub)
				CreditCredits(t, sim.DatabaseFor(bob), bob.JoinPath("book", "1"), 1e9)
				UpdateAccount(t, sim.DatabaseFor(alice), page, func(p *KeyPage) {
					p.AddKeySpec(&KeySpec{Delegate: bob.JoinPath("book")})
				})
				signer = bob.JoinPath("book", "1")
			}

			// The other type initiates
			var env *messaging.Envelope
			if c.typ == SignatureTypeTypedData {
				txn, err := build.Transaction().For(alice, "tokens").BurnTokens(1, AcmePrecisionPower).Done()
				require.NoError(t, err)
				sig := &TypedDataSignature{
					ChainID:       EthChainID(t.Name()),
					Signer:        page,
					PublicKey:     initPub,
					SignerVersion: 1,
					Timestamp:     1,
				}
				txn.Header.Initiator = [32]byte(sig.Metadata().Hash())
				sk, _ := initKey.GetPrivateKey()
				require.NoError(t, SignEip712TypedData(sig, sk, nil, txn))
				env = &messaging.Envelope{Signatures: []Signature{sig}, Transaction: []*Transaction{txn}}
			} else {
				b := build.Transaction().For(alice, "tokens").
					BurnTokens(1, AcmePrecisionPower).
					SignWith(signer).Version(1).Timestamp(1).PrivateKey(initKey).Type(c.typ)
				if c.delegated {
					b = b.Delegator(page)
				}
				b.InitMerkle = c.merkle //nolint:staticcheck // SA1019: deliberately tests that the Merkle initiator is refused
				env = MustBuild(t, b)
			}
			initSig := innerKeySig(env.Signatures[0]).(KeySignature)
			require.Equal(t, c.typ, initSig.Type())
			if !c.delegated {
				UpdateAccount(t, sim.DatabaseFor(alice), page, func(p *KeyPage) {
					p.AddKeySpec(&KeySpec{PublicKeyHash: initSig.GetPublicKeyHash()})
				})
			}
			ok, merkle := SignatureDidInitiate(env.Signatures[0], env.Transaction[0].Header.Initiator[:], nil)
			require.True(t, ok)
			require.Equal(t, c.merkle, merkle)

			st := sim.SubmitTxnSuccessfully(env)
			sim.StepUntil(
				Txn(st.TxID).IsPending())

			// SLHDSAShake256s signs second
			before := GetAccount[*KeyPage](t, sim.DatabaseFor(alice), page).CreditBalance
			sig := MustBuild(t, build.SignatureForTransaction(env.Transaction[0]).
				Url(page).Version(1).Timestamp(1).PrivateKey(key))
			require.IsType(t, (*SLHDSAShake256sSignature)(nil), sig.Signatures[0])
			sigID := (&messaging.SignatureMessage{Signature: sig.Signatures[0], TxID: st.TxID}).ID()
			sim.SubmitSuccessfully(sig)
			sim.StepUntil(
				Msg(sigID).Succeeds(),
				Txn(st.TxID).Succeeds())

			if !c.delegated {
				after := GetAccount[*KeyPage](t, sim.DatabaseFor(alice), page).CreditBalance
				require.Equal(t, 117*FeeSignature.AsUInt64(), before-after)
			}
		})
	}
}

// Two valid hedged signatures from the same SLHDSAShake256s key count as one
// vote: the second, built as the MLDSA87 same-key test builds it (a new
// timestamp), executes and replaces the first in the signer's active set, and
// the transaction stays pending until another key signs.
func TestSLHDSASameKeyOneVote(t *testing.T) {
	sim := mldsa87Sim(t, ExecutorVersionV2Wallops)
	alice, edKey := mldsa87Alice(t, sim)
	page := alice.JoinPath("book", "1")
	key := slhdsaKey(t, t.Name())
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
	second := MustBuild(t, b).Signatures[0].(*SLHDSAShake256sSignature)
	again := MustBuild(t, b).Signatures[0].(*SLHDSAShake256sSignature)
	require.Equal(t, second.Metadata().Hash(), again.Metadata().Hash())
	require.Equal(t, second.TransactionHash, again.TransactionHash)
	require.False(t, bytes.Equal(second.Signature, again.Signature), "signing is not hedged")
	require.True(t, bytes.Equal(env.Signatures[0].(*SLHDSAShake256sSignature).PublicKey, second.PublicKey))
	require.True(t, VerifyUserSignature(second, env.Transaction[0]))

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

	// A wallet retry: another hedged signature over the same metadata as the
	// second is refused at submission, without a fee and without a vote
	credits := GetAccount[*KeyPage](t, sim.DatabaseFor(page), page).CreditBalance
	sts := sim.Submit(&messaging.Envelope{Messages: []messaging.Message{
		&messaging.SignatureMessage{Signature: again, TxID: txid},
	}})
	var refused bool
	for _, st := range sts {
		if st.Error != nil {
			// This line words a used timestamp differently (#4132)
			require.Regexp(t, "invalid timestamp|has already been used", st.AsError().Error())
			refused = true
		}
	}
	require.True(t, refused, "the retry was not refused")
	sim.StepN(5)
	set = activeSet()
	require.Len(t, set, 1)
	require.Equal(t, secondID.Hash(), set[0].Hash)
	require.Equal(t, credits, GetAccount[*KeyPage](t, sim.DatabaseFor(page), page).CreditBalance, "the retry was charged")

	// The second key completes the threshold
	sim.SubmitSuccessfully(MustBuild(t, build.SignatureForTransaction(env.Transaction[0]).
		Url(page).Version(1).Timestamp(1).PrivateKey(edKey)))
	sim.StepUntil(
		Txn(txid).Succeeds())
}

// AIP-061 test list: a page holding two MLDSA87 keys and one SLHDSAShake256s
// key with threshold 2, on a book with RequiredFamilies = {mldsa, slhdsa},
// does not vote with the two MLDSA87 signatures, and votes with one MLDSA87
// and the SLHDSAShake256s signature, carrying Families = {mldsa, slhdsa}.
func TestSLHDSATwoFamilyVote(t *testing.T) {
	p := newPolicySim(t, ExecutorVersionV2Wallops, 1)
	m1, m2, s := p.mlKey("m1"), p.mlKey("m2"), p.slhKey("s")
	f, ok := Family(SignatureTypeSLHDSAShake256s)
	require.True(t, ok)
	require.Equal(t, famS, f)

	alice := p.identity("alice", m1, m2, s)
	book := alice.JoinPath("book")
	page := book.JoinPath("1")
	p.threshold(page, 2)
	p.policy(book, nil, fams(famM, famS))

	// Two MLDSA87 signatures: no vote
	txn := p.submitOK(p.signAs(burn(alice), page, m1))
	p.submitOK(p.sign(txn, page, m2))
	p.requirePending(txn)
	require.Nil(t, p.vote(txn, book))

	// The SLHDSAShake256s signature: the book votes with both families
	p.submitOK(p.sign(txn, page, s))
	p.requireExecuted(txn)
	p.requireVote(txn, book, VoteTypeAccept, fams(famM, famS))
}
