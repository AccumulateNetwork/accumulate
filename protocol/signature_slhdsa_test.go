// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package protocol_test

import (
	"bytes"
	"crypto"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"os"
	"sync"
	"testing"

	"github.com/cloudflare/circl/sign/slhdsa"
	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/hash"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	. "gitlab.com/accumulatenetwork/accumulate/protocol"
)

// slhdsaTestKey returns a fixed 128-byte SLH-DSA-SHAKE-256s private key
// derived from the name.
func slhdsaTestKey(t testing.TB, name string) []byte {
	var seeds []byte
	for _, part := range []string{"sk.seed", "sk.prf", "pk.seed"} {
		h := sha256.Sum256([]byte(name + "/" + part))
		seeds = append(seeds, h[:]...)
	}
	sk, err := SLHDSAShake256sKeyFromSeeds(seeds)
	require.NoError(t, err)
	return sk
}

func slhdsaPublicKey(t testing.TB, sk []byte) []byte {
	pk, err := SLHDSAShake256sPublicKey(sk)
	require.NoError(t, err)
	return pk
}

func circlSLHDSAKey(t testing.TB, sk []byte) *slhdsa.PrivateKey {
	k := &slhdsa.PrivateKey{ID: slhdsa.SHAKE_256s}
	require.NoError(t, k.UnmarshalBinary(sk))
	return k
}

func circlSLHDSAPublicKey(t testing.TB, pk []byte) *slhdsa.PublicKey {
	k := &slhdsa.PublicKey{ID: slhdsa.SHAKE_256s}
	require.NoError(t, k.UnmarshalBinary(pk))
	return k
}

// slhdsaSignedTxn returns an undelegated SLHDSAShake256s signature, signed by
// sk, that initiates a transaction.
func slhdsaSignedTxn(t testing.TB, sk []byte) (*SLHDSAShake256sSignature, *Transaction) {
	sig := &SLHDSAShake256sSignature{
		PublicKey:     slhdsaPublicKey(t, sk),
		Signer:        AccountUrl("alice", "book", "1"),
		SignerVersion: 1,
		Timestamp:     1,
	}
	txn := mldsa87TestTxn(sig)
	require.NoError(t, SignSLHDSAShake256s(sig, sk, nil, txn.GetHash()))
	sig.TransactionHash = txn.Hash()
	return sig, txn
}

// Signing takes about a second, so the tests share one signed transaction.
var slhdsaFixture struct {
	once sync.Once
	sk   []byte
	sig  *SLHDSAShake256sSignature
	txn  *Transaction
}

func slhdsaFixtureTxn(t testing.TB) ([]byte, *SLHDSAShake256sSignature, *Transaction) {
	slhdsaFixture.once.Do(func() {
		slhdsaFixture.sk = slhdsaTestKey(t, "fixture")
		slhdsaFixture.sig, slhdsaFixture.txn = slhdsaSignedTxn(t, slhdsaFixture.sk)
	})
	require.NotNil(t, slhdsaFixture.sig)
	return bytes.Clone(slhdsaFixture.sk), slhdsaClone(slhdsaFixture.sig), slhdsaFixture.txn.Copy()
}

// slhdsaClone returns a deep copy of the signature.
func slhdsaClone(s *SLHDSAShake256sSignature) *SLHDSAShake256sSignature {
	c := s.Copy()
	c.PublicKey = bytes.Clone(s.PublicKey)
	c.Signature = bytes.Clone(s.Signature)
	c.Data = bytes.Clone(s.Data)
	return c
}

func TestSLHDSAShake256sSignature(t *testing.T) {
	t.Run("Round trip", func(t *testing.T) {
		_, sig, txn := slhdsaFixtureTxn(t)
		require.Len(t, sig.PublicKey, SLHDSAShake256sPublicKeySize)
		require.Len(t, sig.Signature, SLHDSAShake256sSignatureSize)
		require.True(t, sig.Verify(nil, txn))
		require.True(t, VerifyUserSignature(sig, txn))
		require.NoError(t, CheckUserSignatureStructure(sig))

		// The signature initiates the transaction with the plain initiator
		ok, merkle := SignatureDidInitiate(sig, txn.Header.Initiator[:], nil)
		require.True(t, ok)
		require.False(t, merkle)
	})

	t.Run("Hedged", func(t *testing.T) {
		sk, a, txn := slhdsaFixtureTxn(t)
		b := a.Copy()
		require.NoError(t, SignSLHDSAShake256s(b, sk, nil, txn.GetHash()))
		require.NotEqual(t, a.Signature, b.Signature, "hedged signatures over the same input must differ")
		require.True(t, b.Verify(nil, txn))
	})

	t.Run("Signed message", func(t *testing.T) {
		sk, sig, txn := slhdsaFixtureTxn(t)
		mdHash := sig.Metadata().Hash()
		txHash := txn.GetHash()
		M := sha256.Sum256(append(append([]byte{}, mdHash...), txHash...))
		pk := circlSLHDSAPublicKey(t, sig.PublicKey)
		require.True(t, slhdsa.Verify(pk, slhdsa.NewMessage(M[:]), sig.Signature, []byte("accumulate/sig/slhdsa/v1")))
		require.Equal(t, []byte("accumulate/sig/slhdsa/v1"), SLHDSAContext())
		require.Equal(t, "616363756d756c6174652f7369672f736c686473612f7631", hex.EncodeToString(SLHDSAContext()))
		require.Len(t, SLHDSAContext(), 0x18)

		// Signatures that must not verify as an SLHDSAShake256s signature of M
		key := circlSLHDSAKey(t, sk)
		ph, err := slhdsa.NewPreHashWithHash(crypto.SHA256)
		require.NoError(t, err)
		_, _ = ph.Write(M[:])
		phMsg, err := ph.BuildMessage()
		require.NoError(t, err)
		prefixed := append(append([]byte{0x00, 0x18}, SLHDSAContext()...), M[:]...)
		cases := map[string]struct {
			msg *slhdsa.Message
			ctx []byte
		}{
			"Empty context":       {slhdsa.NewMessage(M[:]), nil},
			"AIP-057 context":     {slhdsa.NewMessage(M[:]), []byte("accumulate/sig/v1")},
			"Context v2":          {slhdsa.NewMessage(M[:]), []byte("accumulate/sig/slhdsa/v2")},
			"No outer SHA-256":    {slhdsa.NewMessage(append(append([]byte{}, mdHash...), txHash...)), SLHDSAContext()},
			"Prefixed message M'": {slhdsa.NewMessage(prefixed), SLHDSAContext()},
			"HashSLH-DSA":         {phMsg, SLHDSAContext()},
		}
		for name, c := range cases {
			t.Run(name, func(t *testing.T) {
				bad := sig.Copy()
				bad.Signature, err = slhdsa.SignDeterministic(key, c.msg, c.ctx)
				require.NoError(t, err)
				require.Len(t, bad.Signature, SLHDSAShake256sSignatureSize)
				require.NoError(t, CheckUserSignatureStructure(bad))
				require.False(t, bad.Verify(nil, txn))
			})
		}
	})

	t.Run("Outer vs inner metadata", func(t *testing.T) {
		sk, _, _ := slhdsaFixtureTxn(t)
		inner := &SLHDSAShake256sSignature{PublicKey: slhdsaPublicKey(t, sk), Signer: AccountUrl("alice", "book", "1"), SignerVersion: 1, Timestamp: 1}
		outer := &DelegatedSignature{Signature: inner, Delegator: AccountUrl("bob", "book", "1")}
		txn := mldsa87TestTxn(outer)

		// Signed over the inner metadata: invalid
		require.NoError(t, SignSLHDSAShake256s(inner, sk, nil, txn.GetHash()))
		require.False(t, outer.Verify(outer, txn))
		require.False(t, VerifyUserSignature(outer, txn))

		// Signed over the outer metadata: valid
		require.NoError(t, SignSLHDSAShake256s(inner, sk, outer.Metadata().Hash(), txn.GetHash()))
		require.True(t, VerifyUserSignature(outer, txn))
		require.NoError(t, CheckUserSignatureStructure(outer))

		// Changing a delegator invalidates it
		outer2 := outer.Copy()
		outer2.Delegator = AccountUrl("carol", "book", "1")
		require.False(t, VerifyUserSignature(outer2, txn))
	})

	t.Run("Mutations", func(t *testing.T) {
		_, sig, txn := slhdsaFixtureTxn(t)
		mutate := map[string]func(s *SLHDSAShake256sSignature, txn *Transaction){
			"Signer":    func(s *SLHDSAShake256sSignature, _ *Transaction) { s.Signer = AccountUrl("alice", "book", "2") },
			"Version":   func(s *SLHDSAShake256sSignature, _ *Transaction) { s.SignerVersion = 2 },
			"Timestamp": func(s *SLHDSAShake256sSignature, _ *Transaction) { s.Timestamp = 2 },
			"Vote":      func(s *SLHDSAShake256sSignature, _ *Transaction) { s.Vote = VoteTypeReject },
			"Memo":      func(s *SLHDSAShake256sSignature, _ *Transaction) { s.Memo = "x" },
			"Data":      func(s *SLHDSAShake256sSignature, _ *Transaction) { s.Data = []byte{1} },
			"PublicKey": func(s *SLHDSAShake256sSignature, _ *Transaction) { s.PublicKey[0] ^= 1 },
			"PK.root":   func(s *SLHDSAShake256sSignature, _ *Transaction) { s.PublicKey[63] ^= 1 },
			"R":         func(s *SLHDSAShake256sSignature, _ *Transaction) { s.Signature[0] ^= 1 },
			"SIG_FORS":  func(s *SLHDSAShake256sSignature, _ *Transaction) { s.Signature[100] ^= 1 },
			"SIG_HT":    func(s *SLHDSAShake256sSignature, _ *Transaction) { s.Signature[SLHDSAShake256sSignatureSize-1] ^= 1 },
			"Transaction": func(_ *SLHDSAShake256sSignature, txn *Transaction) {
				txn.Body.(*SendTokens).To[0].Amount = *big.NewInt(2)
			},
		}
		for name, fn := range mutate {
			t.Run(name, func(t *testing.T) {
				s := slhdsaClone(sig)
				x := txn.Copy()
				fn(s, x)
				require.False(t, s.Verify(nil, x))
				require.False(t, VerifyUserSignature(s, x))
			})
		}
	})

	t.Run("Lengths", func(t *testing.T) {
		_, sig, txn := slhdsaFixtureTxn(t)
		for _, n := range []int{0, 32, 63, 65, 2592} {
			s := slhdsaClone(sig)
			s.PublicKey = resize(s.PublicKey, n)
			require.False(t, s.Verify(nil, txn), "public key of %d bytes", n)
			require.ErrorIs(t, CheckUserSignatureStructure(s), errors.BadRequest, "public key of %d bytes", n)
		}
		for _, n := range []int{0, 4627, 29791, 29793} {
			s := slhdsaClone(sig)
			s.Signature = resize(s.Signature, n)
			require.False(t, s.Verify(nil, txn), "signature of %d bytes", n)
			require.ErrorIs(t, CheckUserSignatureStructure(s), errors.BadRequest, "signature of %d bytes", n)
		}
		require.NoError(t, CheckUserSignatureStructure(sig))
	})

	t.Run("SLH-DSA-SHA2-256s", func(t *testing.T) {
		// A valid SLH-DSA-SHA2-256s key and signature of M under the context
		// have the lengths of the type: the structural check passes and
		// verification fails
		_, sig, txn := slhdsaFixtureTxn(t)
		seeds := bytes.Repeat([]byte{7}, 96)
		pub, priv, err := slhdsa.GenerateKey(bytes.NewReader(seeds), slhdsa.SHA2_256s)
		require.NoError(t, err)
		pkb, err := pub.MarshalBinary()
		require.NoError(t, err)
		s := sig.Copy()
		s.PublicKey = pkb
		M := sha256.Sum256(append(s.Metadata().Hash(), txn.GetHash()...))
		s.Signature, err = slhdsa.SignDeterministic(&priv, slhdsa.NewMessage(M[:]), SLHDSAContext())
		require.NoError(t, err)
		require.True(t, slhdsa.Verify(&pub, slhdsa.NewMessage(M[:]), s.Signature, SLHDSAContext()))
		require.Len(t, s.PublicKey, SLHDSAShake256sPublicKeySize)
		require.Len(t, s.Signature, SLHDSAShake256sSignatureSize)
		require.NoError(t, CheckUserSignatureStructure(s))
		require.False(t, s.Verify(nil, txn))
		require.False(t, VerifyUserSignature(s, txn))
	})

	t.Run("Initiator", func(t *testing.T) {
		_, sig, _ := slhdsaFixtureTxn(t)
		_, err := sig.Initiator()
		require.ErrorIs(t, err, ErrCannotInitiate)

		_, err = (&DelegatedSignature{Signature: sig, Delegator: AccountUrl("bob", "book", "1")}).Initiator()
		require.Error(t, err)
	})

	t.Run("Merkle initiator hash does not initiate", func(t *testing.T) {
		// The Merkle hash that an Ed25519 signature with the same fields
		// would produce
		_, sig, txn := slhdsaFixtureTxn(t)
		h := make(hash.Hasher, 0, 4)
		h.AddBytes(sig.PublicKey)
		h.AddUrl(sig.Signer)
		h.AddUint(sig.SignerVersion)
		h.AddUint(sig.Timestamp)
		txn.Header.Initiator = *(*[32]byte)(h.MerkleHash())

		ok, _ := SignatureDidInitiate(sig, txn.Header.Initiator[:], nil)
		require.False(t, ok)
		ok, _ = SignatureDidInitiate(&DelegatedSignature{Signature: sig, Delegator: AccountUrl("bob", "book", "1")}, txn.Header.Initiator[:], nil)
		require.False(t, ok)

		// The plain initiator does initiate
		txn.Header.Initiator = *(*[32]byte)(sig.Metadata().Hash())
		ok, merkle := SignatureDidInitiate(sig, txn.Header.Initiator[:], nil)
		require.True(t, ok)
		require.False(t, merkle)
	})

	t.Run("Key hash", func(t *testing.T) {
		_, sig, _ := slhdsaFixtureTxn(t)
		h := sha256.Sum256(sig.PublicKey)
		require.Equal(t, h[:], sig.GetPublicKeyHash())
		kh, err := PublicKeyHash(sig.PublicKey, SignatureTypeSLHDSAShake256s)
		require.NoError(t, err)
		require.Equal(t, h[:], kh)
		require.Equal(t, LiteAuthorityForHash(h[:]).String(), LiteAuthorityForKey(sig.PublicKey, SignatureTypeSLHDSAShake256s).String())
	})

	t.Run("Family", func(t *testing.T) {
		f, ok := Family(SignatureTypeSLHDSAShake256s)
		require.True(t, ok)
		require.Equal(t, SignatureFamilySLHDSA, f)
		require.Equal(t, SignatureFamily(6), f)
		require.Equal(t, "slhdsa", f.String())
		g, ok := SignatureFamilyByName("slhdsa")
		require.True(t, ok)
		require.Equal(t, f, g)

		_, sig, _ := slhdsaFixtureTxn(t)
		f, ok = SignatureFamilyOf(&DelegatedSignature{Signature: sig, Delegator: AccountUrl("bob", "book", "1")})
		require.True(t, ok)
		require.Equal(t, SignatureFamilySLHDSA, f)

		require.False(t, SignatureFamilyEnabledAt(SignatureFamilySLHDSA, ExecutorVersionV2Starbase))
		require.True(t, SignatureFamilyEnabledAt(SignatureFamilySLHDSA, ExecutorVersionV2Wallops))
		require.NoError(t, CheckSignatureFamilySet([]SignatureFamily{SignatureFamilyMLDSA, SignatureFamilySLHDSA}))
	})

	t.Run("Encoding", func(t *testing.T) {
		_, sig, _ := slhdsaFixtureTxn(t)
		require.Equal(t, "slhdsaShake256s", SignatureTypeSLHDSAShake256s.String())
		require.Equal(t, SignatureType(19), SignatureTypeSLHDSAShake256s)
		for _, name := range []string{"slhdsaShake256s", "SLHDSAShake256s", "slhdsashake256s"} {
			typ, ok := SignatureTypeByName(name)
			require.True(t, ok, name)
			require.Equal(t, SignatureTypeSLHDSAShake256s, typ)
		}

		b, err := sig.MarshalBinary()
		require.NoError(t, err)
		s2, err := UnmarshalSignature(b)
		require.NoError(t, err)
		require.True(t, EqualSignature(sig, s2))

		j, err := json.Marshal(sig)
		require.NoError(t, err)
		require.Contains(t, string(j), `"type":"slhdsaShake256s"`)
		s3, err := UnmarshalSignatureJSON(j)
		require.NoError(t, err)
		require.True(t, EqualSignature(sig, s3))

		// The fields have the binary field numbers of ED25519Signature
		ed := &ED25519Signature{PublicKey: sig.PublicKey, Signature: sig.Signature, Signer: sig.Signer, SignerVersion: sig.SignerVersion, Timestamp: sig.Timestamp, Vote: VoteTypeReject, TransactionHash: sig.TransactionHash, Memo: "m", Data: []byte{1}}
		sl := sig.Copy()
		sl.Vote, sl.Memo, sl.Data = VoteTypeReject, "m", []byte{1}
		eb, err := ed.MarshalBinary()
		require.NoError(t, err)
		sb, err := sl.MarshalBinary()
		require.NoError(t, err)
		require.Equal(t, eb[2:], sb[2:], "only the type differs")
		require.Equal(t, []byte{1, 19}, sb[:2])
	})

	t.Run("Unrecognized field", func(t *testing.T) {
		sk, _, _ := slhdsaFixtureTxn(t)
		base := &SLHDSAShake256sSignature{PublicKey: slhdsaPublicKey(t, sk), Signer: AccountUrl("alice", "book", "1"), SignerVersion: 1, Timestamp: 1}
		b, err := base.MarshalBinary()
		require.NoError(t, err)

		// Append field 11 (bytes) and decode
		b = append(b, 11, 3, 'a', 'b', 'c')
		s, err := UnmarshalSignature(b)
		require.NoError(t, err)
		sig := s.(*SLHDSAShake256sSignature)
		require.NotEqual(t, base.Metadata().Hash(), sig.Metadata().Hash(), "the unrecognized field is part of the metadata")

		txn := mldsa87TestTxn(sig)
		require.NoError(t, SignSLHDSAShake256s(sig, sk, nil, txn.GetHash()))
		require.True(t, sig.Verify(nil, txn))

		// Without the field, the signature does not verify
		stripped := base.Copy()
		stripped.Signature = sig.Signature
		require.False(t, stripped.Verify(nil, txn))
	})

	t.Run("Bad key", func(t *testing.T) {
		sk, _, _ := slhdsaFixtureTxn(t)
		for _, n := range []int{0, 32, 64, 96, 127, 129} {
			_, err := SLHDSAShake256sPublicKey(make([]byte, n))
			require.Error(t, err, "%d bytes", n)
			require.Error(t, SignSLHDSAShake256s(new(SLHDSAShake256sSignature), make([]byte, n), nil, make([]byte, 32)), "%d bytes", n)
		}

		// A key whose PK.root does not match its seeds is rejected on
		// import and for signing
		bad := append([]byte{}, sk...)
		bad[127] ^= 1
		_, err := SLHDSAShake256sPublicKey(bad)
		require.ErrorIs(t, err, errors.BadRequest)
		sig := new(SLHDSAShake256sSignature)
		require.Error(t, SignSLHDSAShake256s(sig, bad, nil, make([]byte, 32)))
		require.Nil(t, sig.Signature)

		// So is one whose PK.seed was changed
		bad = append([]byte{}, sk...)
		bad[64] ^= 1
		_, err = SLHDSAShake256sPublicKey(bad)
		require.ErrorIs(t, err, errors.BadRequest)

		_, err = SLHDSAShake256sKeyFromSeeds(make([]byte, 95))
		require.Error(t, err)
	})

	t.Run("Key generation", func(t *testing.T) {
		a, err := GenerateSLHDSAShake256sKey()
		require.NoError(t, err)
		b, err := GenerateSLHDSAShake256sKey()
		require.NoError(t, err)
		require.Len(t, a, SLHDSAShake256sPrivateKeySize)
		require.NotEqual(t, a, b)
		pk, err := SLHDSAShake256sPublicKey(a)
		require.NoError(t, err)
		require.Equal(t, a[64:], pk, "the public key is the last 64 bytes of the private key")
	})
}

// TestSLHDSAShake256sACVP runs NIST ACVP SLH-DSA-SHAKE-256s vectors through
// the library's external interface. See testdata/acvp-slhdsa-shake256s.json
// for the source. The internal-interface groups are run in
// tools/slhdsa-xtest, since CIRCL does not export slh_sign_internal.
func TestSLHDSAShake256sACVP(t *testing.T) {
	type test struct {
		TcID                 int    `json:"tcId"`
		SkSeed               string `json:"skSeed"`
		SkPrf                string `json:"skPrf"`
		PkSeed               string `json:"pkSeed"`
		Pk                   string `json:"pk"`
		Sk                   string `json:"sk"`
		Message              string `json:"message"`
		Context              string `json:"context"`
		HashAlg              string `json:"hashAlg"`
		AdditionalRandomness string `json:"additionalRandomness"`
		Signature            string `json:"signature"`
		TestPassed           *bool  `json:"testPassed"`
		Reason               string `json:"reason"`
	}
	type group struct {
		TgID          int    `json:"tgId"`
		ParameterSet  string `json:"parameterSet"`
		Deterministic bool   `json:"deterministic"`
		Interface     string `json:"signatureInterface"`
		PreHash       string `json:"preHash"`
		Tests         []test `json:"tests"`
	}
	type vectorSet struct {
		TestGroups []group `json:"testGroups"`
	}
	var file struct {
		Commit string    `json:"commit"`
		KeyGen vectorSet `json:"keyGen"`
		SigGen vectorSet `json:"sigGen"`
		SigVer vectorSet `json:"sigVer"`
	}
	b, err := os.ReadFile("testdata/acvp-slhdsa-shake256s.json")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(b, &file))
	require.Equal(t, "c719d09ba78c58c8a2083f0967c23fafb2e088bc", file.Commit)

	unhex := func(t testing.TB, s string) []byte {
		b, err := hex.DecodeString(s)
		require.NoError(t, err)
		return b
	}

	var keyGen, sigGen, sigVer int
	t.Run("keyGen", func(t *testing.T) {
		for _, g := range file.KeyGen.TestGroups {
			require.Equal(t, "SLH-DSA-SHAKE-256s", g.ParameterSet)
			for _, c := range g.Tests {
				keyGen++
				seeds := append(append(unhex(t, c.SkSeed), unhex(t, c.SkPrf)...), unhex(t, c.PkSeed)...)
				sk, err := SLHDSAShake256sKeyFromSeeds(seeds)
				require.NoError(t, err)
				require.Equal(t, unhex(t, c.Sk), sk, "tc %d", c.TcID)
				pk, err := SLHDSAShake256sPublicKey(sk)
				require.NoError(t, err)
				require.Equal(t, unhex(t, c.Pk), pk, "tc %d", c.TcID)
			}
		}
	})

	t.Run("sigGen", func(t *testing.T) {
		for _, g := range file.SigGen.TestGroups {
			require.Equal(t, "SLH-DSA-SHAKE-256s", g.ParameterSet)
			if g.Interface == "internal" {
				continue // tools/slhdsa-xtest
			}
			require.Equal(t, "external", g.Interface)
			for _, c := range g.Tests {
				sigGen++
				sk := circlSLHDSAKey(t, unhex(t, c.Sk))
				pk := circlSLHDSAPublicKey(t, unhex(t, c.Pk))
				msg, ctx, want := unhex(t, c.Message), unhex(t, c.Context), unhex(t, c.Signature)

				switch g.PreHash {
				case "pure":
					require.NotEmpty(t, ctx, "tc %d", c.TcID)
					var got []byte
					var err error
					if g.Deterministic {
						got, err = slhdsa.SignDeterministic(sk, slhdsa.NewMessage(msg), ctx)
					} else {
						rnd := unhex(t, c.AdditionalRandomness)
						require.Len(t, rnd, 32)
						got, err = slhdsa.SignRandomized(sk, bytes.NewReader(rnd), slhdsa.NewMessage(msg), ctx)
					}
					require.NoError(t, err)
					require.Equal(t, want, got, "tc %d", c.TcID)
					require.True(t, slhdsa.Verify(pk, slhdsa.NewMessage(msg), want, ctx), "tc %d", c.TcID)

				case "preHash":
					// A HashSLH-DSA signature does not verify as pure SLH-DSA
					// over the same message and context
					require.False(t, slhdsa.Verify(pk, slhdsa.NewMessage(msg), want, ctx), "tc %d (%s)", c.TcID, c.HashAlg)

				default:
					t.Fatalf("unexpected preHash %q", g.PreHash)
				}
			}
		}
	})

	t.Run("sigVer", func(t *testing.T) {
		var pass, fail int
		reasons := map[string]bool{}
		for _, g := range file.SigVer.TestGroups {
			require.Equal(t, "SLH-DSA-SHAKE-256s", g.ParameterSet)
			if g.Interface == "internal" {
				continue // tools/slhdsa-xtest
			}
			require.Equal(t, "external", g.Interface)
			require.Equal(t, "pure", g.PreHash)
			for _, c := range g.Tests {
				sigVer++
				require.NotNil(t, c.TestPassed)
				pk := circlSLHDSAPublicKey(t, unhex(t, c.Pk))
				msg, ctx, raw := unhex(t, c.Message), unhex(t, c.Context), unhex(t, c.Signature)
				ok := slhdsa.Verify(pk, slhdsa.NewMessage(msg), raw, ctx)
				require.Equal(t, *c.TestPassed, ok, "tc %d: %s", c.TcID, c.Reason)
				reasons[c.Reason] = true

				// The protocol's check agrees whenever the message is a
				// 32-byte M under the protocol context; here it rejects every
				// vector, whose context differs
				require.Equal(t, ok && bytes.Equal(ctx, SLHDSAContext()) && len(msg) == 32, VerifySLHDSAShake256sHash(unhex(t, c.Pk), msg, raw))
				if ok {
					pass++
				} else {
					fail++
				}
			}
		}
		require.NotZero(t, pass)
		require.NotZero(t, fail)
		require.Len(t, reasons, 7, "one test per reason")
	})

	t.Logf("ACVP SLH-DSA-SHAKE-256s (external interface): %d keyGen, %d sigGen, %d sigVer", keyGen, sigGen, sigVer)
	require.Equal(t, 3, keyGen)
	require.Equal(t, 5, sigGen)
	require.Equal(t, 7, sigVer)
}

// slhdsaFeeKey returns an SLHDSAShake256s signature with the fields of the
// worked examples of AIP-061 section 8.2.
func slhdsaFeeKey(memo int) *SLHDSAShake256sSignature {
	return &SLHDSAShake256sSignature{
		PublicKey:       make([]byte, SLHDSAShake256sPublicKeySize),
		Signature:       make([]byte, SLHDSAShake256sSignatureSize),
		Signer:          url.MustParse("acc://alice.acme/book/1"),
		SignerVersion:   1,
		Timestamp:       1733356800000, // A millisecond timestamp (6-byte varint)
		TransactionHash: [32]byte{1},
		Memo:            string(bytes.Repeat([]byte{'m'}, memo)),
	}
}

// The worked examples of AIP-061 section 8.2.
func TestSLHDSAShake256sFeeExamples(t *testing.T) {
	s := new(FeeSchedule)
	delegate := func(sig Signature, n int) Signature {
		for _, d := range []string{"acc://bob.acme/book/1", "acc://carol.acme/book/1"}[:n] {
			sig = &DelegatedSignature{Signature: sig, Delegator: url.MustParse(d)}
		}
		return sig
	}

	cases := []struct {
		name          string
		memo, layers  int
		size, v, fees int
	}{
		{"no memo", 0, 0, 29931, 75, 117},
		{"300-byte memo", 300, 0, 30234, 378, 119},
		{"one delegation", 0, 1, 29960, 104, 119},
		{"two delegations", 0, 2, 29991, 135, 120},
		{"946-byte memo", 946, 0, 30880, 1024, 121},
		{"178-byte memo", 178, 0, 29931 + 3 + 178, 256, 118},
		{"179-byte memo", 179, 0, 29931 + 3 + 179, 257, 118},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sig := delegate(slhdsaFeeKey(c.memo), c.layers)
			sz, err := MeasureUserSignature(sig)
			require.NoError(t, err)
			require.Equal(t, c.size, sz.Size)
			require.Equal(t, c.v, sz.Variable)
			require.Equal(t, c.layers, sz.Layers)
			require.Equal(t, 29856, sz.Fixed)

			for _, v := range []ExecutorVersion{ExecutorVersionV2Wallops, ExecutorVersionVNext} {
				fee, err := s.ComputeSignatureFeeForVersion(sig, v)
				require.NoError(t, err)
				require.Equal(t, Fee(c.fees), fee)
			}
		})
	}

	t.Run("947-byte memo", func(t *testing.T) {
		sig := slhdsaFeeKey(947)
		_, err := MeasureUserSignature(sig)
		require.ErrorIs(t, err, errors.BadRequest)
		_, err = s.ComputeSignatureFeeForVersion(sig, ExecutorVersionV2Wallops)
		require.ErrorIs(t, err, errors.BadRequest)
	})

	t.Run("Same V as MLDSA87", func(t *testing.T) {
		ml := &MLDSA87Signature{PublicKey: make([]byte, MLDSA87PublicKeySize), Signature: make([]byte, MLDSA87SignatureSize), Signer: url.MustParse("acc://alice.acme/book/1"), SignerVersion: 1, Timestamp: 1733356800000, TransactionHash: [32]byte{1}}
		a, err := MeasureUserSignature(ml)
		require.NoError(t, err)
		b, err := MeasureUserSignature(slhdsaFeeKey(0))
		require.NoError(t, err)
		require.Equal(t, a.Variable, b.Variable)
		require.Equal(t, 7294, a.Size)
	})

	t.Run("Chunks by full size", func(t *testing.T) {
		// S = 29,952 and 29,953 give 117 and 118 chunks
		const f = SLHDSAShake256sPublicKeySize + SLHDSAShake256sSignatureSize
		for _, c := range []struct{ s, chunks int }{{29952, 117}, {29953, 118}} {
			sig := sizedSignature(t, SignatureTypeSLHDSAShake256s, 0, c.s-f)
			require.NotNil(t, sig)
			fee, err := s.ComputeSignatureFeeForVersion(sig, ExecutorVersionV2Wallops)
			require.NoError(t, err)
			require.Equal(t, Fee(c.chunks), fee, "S=%d", c.s)
		}
	})

	t.Run("Initiator", func(t *testing.T) {
		sig := slhdsaFeeKey(0)
		txn := mldsa87TestTxn(sig)
		b, err := txn.MarshalBinary()
		require.NoError(t, err)
		require.LessOrEqual(t, len(b), 256)

		sigFee, err := s.ComputeSignatureFeeForVersion(sig, ExecutorVersionV2Wallops)
		require.NoError(t, err)
		txnFee, err := s.ComputeTransactionFee(txn)
		require.NoError(t, err)
		require.Equal(t, Fee(416), sigFee+txnFee-FeeSignature)

		// An MLDSA87 initiator and an SLHDSAShake256s second signature
		ml := &MLDSA87Signature{PublicKey: make([]byte, MLDSA87PublicKeySize), Signature: make([]byte, MLDSA87SignatureSize), Signer: url.MustParse("acc://alice.acme/book/1"), SignerVersion: 1, Timestamp: 1733356800000, TransactionHash: [32]byte{1}}
		mlFee, err := s.ComputeSignatureFeeForVersion(ml, ExecutorVersionV2Wallops)
		require.NoError(t, err)
		require.Equal(t, Fee(445), mlFee+txnFee-FeeSignature+sigFee)
	})
}

func TestSLHDSAShake256sStructureAndFee(t *testing.T) {
	s := new(FeeSchedule)

	t.Run("Boundaries", func(t *testing.T) {
		for _, layers := range []int{0, 1, 2} {
			for _, c := range []struct{ v, chunks int }{
				{255, 1}, {256, 1}, {257, 2}, {511, 2}, {512, 2}, {513, 3}, {1024, 4}, {1025, 0},
			} {
				sig := sizedSignature(t, SignatureTypeSLHDSAShake256s, layers, c.v)
				require.NotNil(t, sig, "L=%d V=%d", layers, c.v)
				sz, err := MeasureUserSignature(sig)
				if c.chunks == 0 {
					require.ErrorIs(t, err, errors.BadRequest, "L=%d V=%d", layers, c.v)
					_, err = s.ComputeSignatureFeeForVersion(sig, ExecutorVersionV2Wallops)
					require.ErrorIs(t, err, errors.BadRequest, "L=%d V=%d", layers, c.v)
					continue
				}
				require.NoError(t, err, "L=%d V=%d", layers, c.v)
				require.Equal(t, c.v, sz.Variable)
				fee, err := s.ComputeSignatureFeeForVersion(sig, ExecutorVersionV2Wallops)
				require.NoError(t, err)
				require.Equal(t, Fee((c.v+SLHDSAShake256sPublicKeySize+SLHDSAShake256sSignatureSize+255)/256+layers), fee, "L=%d V=%d", layers, c.v)
			}
		}
	})

	// AIP-061 Fees and limits: the fees of MLDSA87 and of every classical
	// type are unchanged at every 256-byte boundary and delegation depth, by
	// V2Wallops, and for the classical types also from before V2Starbase
	t.Run("Other fees unchanged by V2Wallops", func(t *testing.T) {
		types := []SignatureType{
			SignatureTypeMLDSA87,
			SignatureTypeED25519, SignatureTypeLegacyED25519, SignatureTypeRCD1,
			SignatureTypeBTC, SignatureTypeBTCLegacy, SignatureTypeETH,
			SignatureTypeRsaSha256, SignatureTypeEcdsaSha256, SignatureTypeTypedData,
		}
		for _, typ := range types {
			versions := []ExecutorVersion{ExecutorVersionV2Starbase}
			if typ != SignatureTypeMLDSA87 {
				versions = append(versions, ExecutorVersionV2Kourou)
			}
			var checked int
			for _, layers := range []int{0, 1, 2, 3, DelegationDepthLimit} {
				for _, v := range []int{0, 1, 255, 256, 257, 511, 512, 513, 767, 768, 769, 1023, 1024, 1025} {
					sig := sizedSignature(t, typ, layers, v)
					if sig == nil {
						continue
					}
					checked++
					got, err := s.ComputeSignatureFeeForVersion(sig, ExecutorVersionV2Wallops)
					for _, before := range versions {
						want, wantErr := s.ComputeSignatureFeeForVersion(sig, before)
						if wantErr != nil {
							require.Error(t, err, "%v %v L=%d V=%d", typ, before, layers, v)
							continue
						}
						require.NoError(t, err, "%v %v L=%d V=%d", typ, before, layers, v)
						require.Equal(t, want, got, "%v %v L=%d V=%d", typ, before, layers, v)
					}
				}
			}
			require.NotZero(t, checked, "%v", typ)
		}
	})

	t.Run("Delegation depth", func(t *testing.T) {
		sig := sizedSignature(t, SignatureTypeSLHDSAShake256s, DelegationDepthLimit, 1000)
		require.NotNil(t, sig)
		require.NoError(t, CheckUserSignatureStructure(sig))
		sig = &DelegatedSignature{Signature: sig, Delegator: url.MustParse("acc://bob.acme/book/1")}
		require.ErrorIs(t, CheckUserSignatureStructure(sig), errors.BadRequest)
	})

	t.Run("Invalid terminals", func(t *testing.T) {
		for name, sig := range map[string]Signature{
			"Nil fields":    &SLHDSAShake256sSignature{},
			"Short fields":  &SLHDSAShake256sSignature{PublicKey: []byte{1}, Signature: []byte{1}},
			"MLDSA lengths": &SLHDSAShake256sSignature{PublicKey: make([]byte, MLDSA87PublicKeySize), Signature: make([]byte, MLDSA87SignatureSize)},
			"Nil":           (*SLHDSAShake256sSignature)(nil),
			"Delegated nil": &DelegatedSignature{Signature: (*SLHDSAShake256sSignature)(nil)},
		} {
			t.Run(name, func(t *testing.T) {
				require.NotPanics(t, func() {
					require.ErrorIs(t, CheckUserSignatureStructure(sig), errors.BadRequest)
				})
			})
		}

		// An MLDSA87 signature with SLH-DSA lengths is malformed
		require.ErrorIs(t, CheckUserSignatureStructure(&MLDSA87Signature{PublicKey: make([]byte, 64), Signature: make([]byte, 29792)}), errors.BadRequest)
	})

	t.Run("Truncated encodings", func(t *testing.T) {
		// Every prefix of an encoded signature either fails to decode, or
		// decodes to a signature that the structural check or verification
		// rejects, or is the whole signature without trailing fields that
		// are not signed (TransactionHash). Prefixes inside the signature
		// bytes are sampled.
		sk, sig, txn := slhdsaFixtureTxn(t)
		outer := &DelegatedSignature{Signature: slhdsaClone(sig), Delegator: url.MustParse("acc://bob.acme/book/1")}
		inner := outer.Signature.(*SLHDSAShake256sSignature)
		require.NoError(t, SignSLHDSAShake256s(inner, sk, outer.Metadata().Hash(), txn.GetHash()))
		require.True(t, VerifyUserSignature(outer, txn))
		require.True(t, VerifyUserSignature(sig, txn))

		for _, full := range []UserSignature{sig, outer} {
			b, err := full.MarshalBinary()
			require.NoError(t, err)
			var decoded, rejected, accepted int
			for n := 0; n < len(b); n++ {
				if n > 200 && n < len(b)-200 && n%97 != 0 {
					continue
				}
				require.NotPanics(t, func() {
					s, err := UnmarshalSignature(b[:n])
					if err != nil {
						return
					}
					decoded++
					us, ok := s.(UserSignature)
					require.True(t, ok, "truncated at %d: %T", n, s)
					err = CheckUserSignatureStructure(us)
					if err != nil {
						require.ErrorIs(t, err, errors.BadRequest, "truncated at %d", n)
						rejected++
						return
					}
					k, ok := innerKeySig(us).(*SLHDSAShake256sSignature)
					require.True(t, ok)
					require.Len(t, k.PublicKey, SLHDSAShake256sPublicKeySize)
					require.Len(t, k.Signature, SLHDSAShake256sSignatureSize)
					if VerifyUserSignature(us, txn) {
						require.Equal(t, full.Metadata().Hash(), us.Metadata().Hash(), "truncated at %d is accepted", n)
						accepted++
					}
				}, "truncated at %d", n)
			}
			t.Logf("%v: %d prefixes decode, %d of them fail the structural check, %d verify", full.Type(), decoded, rejected, accepted)
		}
	})
}
