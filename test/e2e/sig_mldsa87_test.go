// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package e2e

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"math/big"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core"
	chash "gitlab.com/accumulatenetwork/accumulate/internal/core/hash"
	"gitlab.com/accumulatenetwork/accumulate/pkg/build"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/address"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	. "gitlab.com/accumulatenetwork/accumulate/protocol"
	. "gitlab.com/accumulatenetwork/accumulate/test/harness"
	. "gitlab.com/accumulatenetwork/accumulate/test/helpers"
	"gitlab.com/accumulatenetwork/accumulate/test/simulator"
	acctesting "gitlab.com/accumulatenetwork/accumulate/test/testing"
)

// AIP-057 (#4659): ML-DSA-87 user signatures.

func mldsa87Key(t testing.TB, name string) *address.PrivateKey {
	seed := sha256.Sum256([]byte(name))
	key, err := address.FromMLDSA87Seed(seed[:])
	require.NoError(t, err)
	return key
}

// mldsa87Sim returns a simulator at the given executor version. Version 0 is
// the v1 executor.
func mldsa87Sim(t *testing.T, version ExecutorVersion, opts ...simulator.Option) *Sim {
	g := new(core.GlobalValues)
	g.ExecutorVersion = version
	g.Globals = new(NetworkGlobals)
	g.Globals.OperatorAcceptThreshold.Set(1, 100) // M = 1
	return NewSim(t, append([]simulator.Option{
		simulator.SimpleNetwork(t.Name(), 1, 1),
		simulator.GenesisWith(GenesisTime, g),
	}, opts...)...)
}

func versionName(v ExecutorVersion) string {
	if v == 0 {
		return "v1"
	}
	return v.String()
}

// requireSigRejected asserts that the signature statuses of a submission
// include one rejected as a bad request with the given message.
func requireSigRejected(t *testing.T, sts []*TransactionStatus, msg string) {
	t.Helper()
	for _, st := range sts {
		if st.Error == nil {
			continue
		}
		require.Equal(t, errors.BadRequest, st.Code, "%v", st.Error)
		require.Contains(t, st.Error.Message, msg)
		return
	}
	t.Fatalf("no signature was rejected, want %q", msg)
}

func TestMLDSA87Gate(t *testing.T) {
	cases := []struct {
		name      string
		version   ExecutorVersion
		delegated bool
		ok        bool
	}{
		{"Kourou direct", ExecutorVersionV2Kourou, false, false},
		{"Kourou delegated", ExecutorVersionV2Kourou, true, false},
		{"Canaveral direct", ExecutorVersionV2Canaveral, false, false},
		{"Canaveral delegated", ExecutorVersionV2Canaveral, true, false},
		{"Starbase direct", ExecutorVersionV2Starbase, false, true},
		{"Starbase delegated", ExecutorVersionV2Starbase, true, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			alice := AccountUrl("alice")
			bob := AccountUrl("bob")
			sim := mldsa87Sim(t, c.version)
			key := mldsa87Key(t, "bob")
			pk, _ := key.GetPublicKey()

			edKey := acctesting.GenerateKey(alice)
			MakeIdentity(t, sim.DatabaseFor(alice), alice, edKey[32:])
			MakeAccount(t, sim.DatabaseFor(alice), &TokenAccount{Url: alice.JoinPath("tokens"), TokenUrl: AcmeUrl(), Balance: *big.NewInt(1e15)})
			CreditCredits(t, sim.DatabaseFor(alice), alice.JoinPath("book", "1"), 1e9)

			var b build.SignatureBuilder
			if c.delegated {
				// Bob's page holds the MLDSA87 key and is a delegate of
				// Alice's page
				MakeIdentity(t, sim.DatabaseFor(bob), bob, pk)
				CreditCredits(t, sim.DatabaseFor(bob), bob.JoinPath("book", "1"), 1e9)
				UpdateAccount(t, sim.DatabaseFor(alice), alice.JoinPath("book", "1"), func(p *KeyPage) {
					p.AddKeySpec(&KeySpec{Delegate: bob.JoinPath("book")})
				})
				b = build.Transaction().For(alice, "tokens").
					BurnTokens(1, AcmePrecisionPower).
					SignWith(bob, "book", "1").Version(1).Timestamp(1).PrivateKey(key).
					Delegator(alice, "book", "1")
			} else {
				UpdateAccount(t, sim.DatabaseFor(alice), alice.JoinPath("book", "1"), func(p *KeyPage) {
					h := sha256.Sum256(pk)
					p.AddKeySpec(&KeySpec{PublicKeyHash: h[:]})
				})
				b = build.Transaction().For(alice, "tokens").
					BurnTokens(1, AcmePrecisionPower).
					SignWith(alice, "book", "1").Version(1).Timestamp(1).PrivateKey(key)
			}

			env := MustBuild(t, b)
			if c.delegated {
				require.IsType(t, (*DelegatedSignature)(nil), env.Signatures[0])
			}
			require.IsType(t, (*MLDSA87Signature)(nil), innerKeySig(env.Signatures[0]))

			if !c.ok {
				// The envelope is rejected as a whole
				_, err := sim.S.Submit(env)
				require.ErrorContains(t, err, "unsupported signature type mldsa87")
				return
			}

			st := sim.SubmitTxnSuccessfully(env)
			sim.StepUntil(
				Txn(st.TxID).Succeeds(),
				Txn(st.TxID).Produced().Succeeds())
		})
	}
}

func innerKeySig(sig Signature) Signature {
	for {
		d, ok := sig.(*DelegatedSignature)
		if !ok {
			return sig
		}
		sig = d.Signature
	}
}

// From Starbase the structural check applies to every signer, including a
// partition signer, which pays no fee. Before Starbase the result is unchanged.
// The activated version is 11, the version after Starbase: VNext at
// d1b91dfc5, where this test was written, and V2Wallops since AIP-058, which
// moved VNext to 12 (a value d1b91dfc5 cannot decode).
func TestMLDSA87FeeExemptSignerSize(t *testing.T) {
	memo := strings.Repeat("m", 1100)

	t.Run("Before Starbase", func(t *testing.T) {
		sim := mldsa87Sim(t, ExecutorVersionV2Canaveral)
		st := sim.SubmitTxnSuccessfully(MustBuild(t,
			build.Transaction().For(DnUrl()).
				ActivateProtocolVersion(ExecutorVersionV2Starbase).
				SignWith(DnUrl(), Operators, "1").Version(1).Timestamp(1).Signer(sim.SignWithNode(Directory, 0)).Memo(memo)))
		sim.StepUntilN(1000,
			Txn(st.TxID).Succeeds(),
			VersionIs(ExecutorVersionV2Starbase))
	})

	t.Run("From Starbase", func(t *testing.T) {
		sim := mldsa87Sim(t, ExecutorVersionV2Starbase)
		env := MustBuild(t,
			build.Transaction().For(DnUrl()).
				ActivateProtocolVersion(ExecutorVersionV2Wallops).
				SignWith(DnUrl(), Operators, "1").Version(1).Timestamp(1).Signer(sim.SignWithNode(Directory, 0)).Memo(memo))
		requireSigRejected(t, sim.Submit(env), "signature size exceeds")
	})

	t.Run("From Starbase, within the limit", func(t *testing.T) {
		sim := mldsa87Sim(t, ExecutorVersionV2Starbase)
		st := sim.SubmitTxnSuccessfully(MustBuild(t,
			build.Transaction().For(DnUrl()).
				ActivateProtocolVersion(ExecutorVersionV2Wallops).
				SignWith(DnUrl(), Operators, "1").Version(1).Timestamp(1).Signer(sim.SignWithNode(Directory, 0)).Memo(memo[:500])))
		sim.StepUntilN(1000,
			Txn(st.TxID).Succeeds(),
			VersionIs(ExecutorVersionV2Wallops))
	})
}

func TestMLDSA87LiteIdentity(t *testing.T) {
	for _, viaTokenAccount := range []bool{false, true} {
		name := "Lite identity"
		if viaTokenAccount {
			name = "Lite token account"
		}
		t.Run(name, func(t *testing.T) {
			sim := mldsa87Sim(t, ExecutorVersionV2Starbase)
			key := mldsa87Key(t, t.Name())
			pk, _ := key.GetPublicKey()
			lite := LiteAuthorityForKey(pk, SignatureTypeMLDSA87)
			liteAcme := lite.JoinPath(AcmeUrl().ShortString())
			MakeAccount(t, sim.DatabaseFor(lite), &LiteIdentity{Url: lite, CreditBalance: 1e9})
			MakeAccount(t, sim.DatabaseFor(lite), &LiteTokenAccount{Url: liteAcme, TokenUrl: AcmeUrl(), Balance: *big.NewInt(1e15)})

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

func TestMLDSA87KeyPageOperations(t *testing.T) {
	alice := AccountUrl("alice")
	setup := func(t *testing.T) (*Sim, []byte) {
		sim := mldsa87Sim(t, ExecutorVersionV2Starbase)
		edKey := acctesting.GenerateKey(alice)
		MakeIdentity(t, sim.DatabaseFor(alice), alice, edKey[32:])
		MakeAccount(t, sim.DatabaseFor(alice), &TokenAccount{Url: alice.JoinPath("tokens"), TokenUrl: AcmeUrl(), Balance: *big.NewInt(1e15)})
		CreditCredits(t, sim.DatabaseFor(alice), alice.JoinPath("book", "1"), 1e9)
		return sim, edKey
	}

	t.Run("CreateKeyPage", func(t *testing.T) {
		sim, edKey := setup(t)
		key := mldsa87Key(t, t.Name())

		st := sim.BuildAndSubmitTxnSuccessfully(
			build.Transaction().For(alice, "book").
				CreateKeyPage().WithEntry().Key(key, SignatureTypeMLDSA87).FinishEntry().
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
		key := mldsa87Key(t, t.Name())

		st := sim.BuildAndSubmitTxnSuccessfully(
			build.Transaction().For(alice, "book", "1").
				UpdateKeyPage().Add().Entry().Key(key, SignatureTypeMLDSA87).FinishEntry().FinishOperation().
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

// An MLDSA87 secondary signature is accepted on a transaction initiated by
// each other user signature type, with the plain or the Merkle initiator, and
// by a delegated signature.
func TestMLDSA87SecondarySignature(t *testing.T) {
	keyOf := func(typ SignatureType) func(t *testing.T) *address.PrivateKey {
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
			}
			// Keys of the types the genesis builder can generate
			k := build.Identity("keys").Book("book").Page(1).GenerateKey(typ, t.Name())
			require.NotNil(t, k)
			return k.(*address.PrivateKey)
		}
	}

	cases := []struct {
		name      string
		typ       SignatureType
		merkle    bool
		delegated bool
		key       func(t *testing.T) *address.PrivateKey
	}{
		{"ED25519", SignatureTypeED25519, false, false, keyOf(SignatureTypeED25519)},
		{"ED25519 Merkle initiator", SignatureTypeED25519, true, false, keyOf(SignatureTypeED25519)},
		{"LegacyED25519", SignatureTypeLegacyED25519, false, false, keyOf(SignatureTypeLegacyED25519)},
		{"RCD1", SignatureTypeRCD1, false, false, keyOf(SignatureTypeRCD1)},
		{"RCD1 Merkle initiator", SignatureTypeRCD1, true, false, keyOf(SignatureTypeRCD1)},
		{"BTC", SignatureTypeBTC, false, false, keyOf(SignatureTypeBTC)},
		{"BTCLegacy", SignatureTypeBTCLegacy, false, false, keyOf(SignatureTypeBTCLegacy)},
		{"ETH", SignatureTypeETH, false, false, keyOf(SignatureTypeETH)},
		{"RSA", SignatureTypeRsaSha256, false, false, keyOf(SignatureTypeRsaSha256)},
		{"ECDSA", SignatureTypeEcdsaSha256, false, false, keyOf(SignatureTypeEcdsaSha256)},
		{"TypedData", SignatureTypeTypedData, false, false, keyOf(SignatureTypeETH)},
		{"delegated ED25519", SignatureTypeED25519, false, true, keyOf(SignatureTypeED25519)},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			alice := AccountUrl("alice")
			bob := AccountUrl("bob")
			page := alice.JoinPath("book", "1")
			sim := mldsa87Sim(t, ExecutorVersionV2Starbase)
			key := mldsa87Key(t, t.Name())
			mlPub, _ := key.GetPublicKey()
			initKey := c.key(t)
			initPub, _ := initKey.GetPublicKey()

			MakeIdentity(t, sim.DatabaseFor(alice), alice)
			MakeAccount(t, sim.DatabaseFor(alice), &TokenAccount{Url: alice.JoinPath("tokens"), TokenUrl: AcmeUrl(), Balance: *big.NewInt(1e15)})
			mlHash := sha256.Sum256(mlPub)
			UpdateAccount(t, sim.DatabaseFor(alice), page, func(p *KeyPage) {
				p.CreditBalance = 1e9
				p.AcceptThreshold = 2
				p.AddKeySpec(&KeySpec{PublicKeyHash: mlHash[:]})
			})

			signer := page
			if c.delegated {
				// Bob's page holds the initiator key and is a delegate of
				// Alice's page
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
				b.InitMerkle = c.merkle //nolint:staticcheck // SA1019: deliberately testing the deprecated Merkle initiator with MLDSA87
				env = MustBuild(t, b)
			}
			initSig := innerKeySig(env.Signatures[0]).(KeySignature)
			require.Equal(t, c.typ, initSig.Type())
			if !c.delegated {
				// The page holds the key hash of the initiating signature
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

			// MLDSA87 signs second
			before := GetAccount[*KeyPage](t, sim.DatabaseFor(alice), page).CreditBalance
			sig := MustBuild(t, build.SignatureForTransaction(env.Transaction[0]).
				Url(page).Version(1).Timestamp(1).PrivateKey(key))
			require.IsType(t, (*MLDSA87Signature)(nil), sig.Signatures[0])
			sigID := (&messaging.SignatureMessage{Signature: sig.Signatures[0], TxID: st.TxID}).ID()
			sim.SubmitSuccessfully(sig)
			sim.StepUntil(
				Msg(sigID).Succeeds(),
				Txn(st.TxID).Succeeds())

			// The undelegated, memo-less MLDSA87 signature is 29 chunks of
			// 256 bytes on its full size (AIP-057 section 7.1)
			if !c.delegated {
				after := GetAccount[*KeyPage](t, sim.DatabaseFor(alice), page).CreditBalance
				require.Equal(t, 29*FeeSignature.AsUInt64(), before-after)
			}
		})
	}
}

// A transaction whose initiator field holds the Merkle initiator hash of an
// MLDSA87 signature is not initiated by that signature and does not execute;
// with the plain initiator hash the same signature initiates it.
func TestMLDSA87MerkleInitiatorHash(t *testing.T) {
	sim := mldsa87Sim(t, ExecutorVersionV2Starbase)
	alice, _ := mldsa87Alice(t, sim)
	page := alice.JoinPath("book", "1")
	seed := sha256.Sum256([]byte("signer"))
	key := mldsa87Key(t, "signer")
	mldsa87Authority(t, sim, key, page, 0)
	pk, _ := key.GetPublicKey()

	signed := func(merkle bool, ts uint64) *messaging.Envelope {
		txn, err := build.Transaction().For(alice, "tokens").BurnTokens(1, AcmePrecisionPower).Done()
		require.NoError(t, err)
		sig := &MLDSA87Signature{PublicKey: pk, Signer: page, SignerVersion: 1, Timestamp: ts}
		if merkle {
			// The hash an Ed25519 signature with the same fields would use
			h := make(chash.Hasher, 0, 4)
			h.AddBytes(sig.PublicKey)
			h.AddUrl(sig.Signer)
			h.AddUint(sig.SignerVersion)
			h.AddUint(sig.Timestamp)
			txn.Header.Initiator = *(*[32]byte)(h.MerkleHash())
		} else {
			txn.Header.Initiator = *(*[32]byte)(sig.Metadata().Hash())
		}
		require.NoError(t, SignMLDSA87(sig, seed[:], nil, txn.GetHash()))
		sig.TransactionHash = txn.Hash()
		require.True(t, VerifyUserSignature(sig, txn))
		ok, _ := SignatureDidInitiate(sig, txn.Header.Initiator[:], nil)
		require.Equal(t, !merkle, ok)
		return &messaging.Envelope{Signatures: []Signature{sig}, Transaction: []*Transaction{txn}}
	}
	balance := func() *big.Int {
		b := GetAccount[*TokenAccount](t, sim.DatabaseFor(alice), alice.JoinPath("tokens")).Balance
		return &b
	}
	start := balance()

	env := signed(true, 1)
	txid := env.Transaction[0].ID()
	sim.Submit(env)
	sim.StepN(20)
	require.NotEqual(t, errors.Delivered, txnStatus(t, sim, alice, txid).Code, "the transaction executed")
	require.Zero(t, start.Cmp(balance()), "tokens were burned")

	st := sim.SubmitTxnSuccessfully(signed(false, 2))
	sim.StepUntil(
		Txn(st.TxID).Succeeds())
	require.NotZero(t, start.Cmp(balance()))
}

// Malformed and truncated encodings of an envelope with an MLDSA87 signature
// are rejected through submission without a panic: every prefix of the
// encoding either fails to decode or is submitted and does not execute, and a
// signature carrying an unknown field is rejected.
func TestMLDSA87MalformedSubmission(t *testing.T) {
	sim := mldsa87Sim(t, ExecutorVersionV2Starbase, simulator.CertificateConsensus(nil))
	alice, _ := mldsa87Alice(t, sim)
	page := alice.JoinPath("book", "1")
	key := mldsa87Key(t, "signer")
	mldsa87Authority(t, sim, key, page, 0)
	start := GetAccount[*TokenAccount](t, sim.DatabaseFor(alice), alice.JoinPath("tokens")).Balance

	env := MustBuild(t, build.Transaction().For(alice, "tokens").
		BurnTokens(1, AcmePrecisionPower).
		SignWith(page).Version(1).Timestamp(1).PrivateKey(key))
	txid := env.Transaction[0].ID()
	raw, err := env.MarshalBinary()
	require.NoError(t, err)

	// Prefixes
	var decoded int
	for n := 0; n < len(raw); n++ {
		e := new(messaging.Envelope)
		if e.UnmarshalBinary(raw[:n]) != nil {
			continue
		}
		decoded++
		require.NotPanics(t, func() { _, _ = sim.S.Submit(e) }, "prefix of %d bytes", n)
	}
	t.Logf("%d of %d prefixes decode", decoded, len(raw))

	// An unknown field in the signature
	sigBytes, err := env.Signatures[0].MarshalBinary()
	require.NoError(t, err)
	extra, err := UnmarshalSignature(append(sigBytes, 11, 3, 'a', 'b', 'c'))
	require.NoError(t, err)
	bad := env.Copy()
	bad.Signatures = []Signature{extra}
	sts, err := sim.S.Submit(bad)
	if err == nil {
		var rejected bool
		for _, st := range sts {
			rejected = rejected || st.Error != nil
		}
		require.True(t, rejected, "a signature with an unknown field was accepted")
	}

	sim.StepN(10)
	require.NotEqual(t, errors.Delivered, txnStatus(t, sim, alice, txid).Code, "a malformed envelope executed the transaction")
	got := GetAccount[*TokenAccount](t, sim.DatabaseFor(alice), alice.JoinPath("tokens")).Balance
	require.Zero(t, start.Cmp(&got), "tokens were burned")
}

// From Starbase the structural check (AIP-057 section 6.2) applies to an
// EthereumData signature (AIP-054) too, before its embedded signature is
// verified: one over the size limit is refused as too large. Before Starbase
// the same signature reaches verification, as it did.
func TestMLDSA87EthereumDataStructure(t *testing.T) {
	for _, version := range []ExecutorVersion{ExecutorVersionV2Canaveral, ExecutorVersionV2Starbase} {
		t.Run(version.String(), func(t *testing.T) {
			sim := mldsa87Sim(t, version)
			alice := AccountUrl("alice")
			txn := &Transaction{
				Header: TransactionHeader{Principal: alice.JoinPath("data")},
				Body:   &WriteData{Entry: &EthereumDataEntry{RawTx: []byte{0xc0}}},
			}
			sig := &EthereumDataSignature{
				Signer:        alice.JoinPath(strings.Repeat("x", 1100)),
				SignerVersion: 1,
				Timestamp:     1,
			}
			initiator, err := sig.Initiator()
			require.NoError(t, err)
			txn.Header.Initiator = *(*[32]byte)(initiator.MerkleHash())
			sig.TransactionHash = *(*[32]byte)(txn.GetHash())
			sts, err := sim.S.Submit(&messaging.Envelope{Transaction: []*Transaction{txn}, Signatures: []Signature{sig}})
			require.NoError(t, err)
			if version.V2StarbaseEnabled() {
				requireSigRejected(t, sts, "signature size exceeds 1024 byte entry limit")
				return
			}
			var rejected bool
			for _, st := range sts {
				if st.Error != nil {
					rejected = true
					require.NotContains(t, st.Error.Message, "signature size exceeds", "the structural check ran before Starbase")
				}
			}
			require.True(t, rejected, "the signature was accepted")
		})
	}
}
