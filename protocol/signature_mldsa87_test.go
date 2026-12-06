// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package protocol_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/asn1"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"os"
	"testing"

	"github.com/cloudflare/circl/sign/mldsa/mldsa87"
	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/hash"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	. "gitlab.com/accumulatenetwork/accumulate/protocol"
)

// mldsa87TestSeed returns a fixed 32-byte seed derived from the name.
func mldsa87TestSeed(name string) []byte {
	h := sha256.Sum256([]byte(name))
	return h[:]
}

func mldsa87TestTxn(sig Signature) *Transaction {
	txn := new(Transaction)
	txn.Header.Principal = AccountUrl("alice", "tokens")
	txn.Header.Initiator = *(*[32]byte)(sig.Metadata().Hash())
	txn.Body = &SendTokens{To: []*TokenRecipient{{Url: AccountUrl("bob", "tokens"), Amount: *big.NewInt(1)}}}
	return txn
}

// mldsa87SignedTxn returns an undelegated MLDSA87 signature, signed by the key
// derived from seed, that initiates a transaction.
func mldsa87SignedTxn(t testing.TB, seed []byte) (*MLDSA87Signature, *Transaction) {
	pk, err := MLDSA87KeyFromSeed(seed)
	require.NoError(t, err)
	sig := &MLDSA87Signature{
		PublicKey:     pk,
		Signer:        AccountUrl("alice", "book", "1"),
		SignerVersion: 1,
		Timestamp:     1,
	}
	txn := mldsa87TestTxn(sig)
	require.NoError(t, SignMLDSA87(sig, seed, nil, txn.GetHash()))
	sig.TransactionHash = txn.Hash()
	return sig, txn
}

func TestMLDSA87Signature(t *testing.T) {
	seed := mldsa87TestSeed(t.Name())
	_, sk := mldsa87.NewKeyFromSeed((*[32]byte)(seed))

	t.Run("Round trip", func(t *testing.T) {
		sig, txn := mldsa87SignedTxn(t, seed)
		require.Len(t, sig.PublicKey, MLDSA87PublicKeySize)
		require.Len(t, sig.Signature, MLDSA87SignatureSize)
		require.True(t, sig.Verify(nil, txn))
		require.True(t, VerifyUserSignature(sig, txn))

		// The signature initiates the transaction with the plain initiator
		ok, merkle := SignatureDidInitiate(sig, txn.Header.Initiator[:], nil)
		require.True(t, ok)
		require.False(t, merkle)
	})

	t.Run("Hedged", func(t *testing.T) {
		a, txn := mldsa87SignedTxn(t, seed)
		b := a.Copy()
		require.NoError(t, SignMLDSA87(b, seed, nil, txn.GetHash()))
		require.NotEqual(t, a.Signature, b.Signature, "hedged signatures over the same input must differ")
		require.True(t, b.Verify(nil, txn))
	})

	t.Run("Signed message", func(t *testing.T) {
		sig, txn := mldsa87SignedTxn(t, seed)
		mdHash := sig.Metadata().Hash()
		txHash := txn.GetHash()
		M := sha256.Sum256(append(append([]byte{}, mdHash...), txHash...))
		require.True(t, mldsa87.Verify(publicKey(t, sig.PublicKey), M[:], []byte("accumulate/sig/v1"), sig.Signature))
		require.Equal(t, []byte("accumulate/sig/v1"), MLDSA87Context())
		require.Equal(t, "616363756d756c6174652f7369672f7631", hex.EncodeToString(MLDSA87Context()))

		// Signatures that must not verify as an MLDSA87 signature of M
		cases := map[string]struct{ msg, ctx []byte }{
			"Empty context":       {M[:], nil},
			"Context v2":          {M[:], []byte("accumulate/sig/v2")},
			"No outer SHA-256":    {append(append([]byte{}, mdHash...), txHash...), MLDSA87Context()},
			"Prefixed message":    {append(append([]byte{0x00, 0x11}, MLDSA87Context()...), M[:]...), MLDSA87Context()},
			"HashML-DSA-style PH": {hashMLDSARepresentative(t, M[:]), MLDSA87Context()},
		}
		for name, c := range cases {
			t.Run(name, func(t *testing.T) {
				bad := sig.Copy()
				bad.Signature = make([]byte, MLDSA87SignatureSize)
				require.NoError(t, mldsa87.SignTo(sk, c.msg, c.ctx, true, bad.Signature))
				require.False(t, bad.Verify(nil, txn))
			})
		}
	})

	t.Run("Outer vs inner metadata", func(t *testing.T) {
		pk, err := MLDSA87KeyFromSeed(seed)
		require.NoError(t, err)
		inner := &MLDSA87Signature{PublicKey: pk, Signer: AccountUrl("alice", "book", "1"), SignerVersion: 1, Timestamp: 1}
		outer := &DelegatedSignature{Signature: inner, Delegator: AccountUrl("bob", "book", "1")}
		txn := mldsa87TestTxn(outer)

		// Signed over the inner metadata: invalid
		require.NoError(t, SignMLDSA87(inner, seed, nil, txn.GetHash()))
		require.False(t, outer.Verify(outer, txn))
		require.False(t, VerifyUserSignature(outer, txn))

		// Signed over the outer metadata: valid
		require.NoError(t, SignMLDSA87(inner, seed, outer.Metadata().Hash(), txn.GetHash()))
		require.True(t, VerifyUserSignature(outer, txn))

		// Changing a delegator invalidates it
		outer2 := outer.Copy()
		outer2.Delegator = AccountUrl("carol", "book", "1")
		require.False(t, VerifyUserSignature(outer2, txn))
	})

	t.Run("Mutations", func(t *testing.T) {
		sig, txn := mldsa87SignedTxn(t, seed)
		mutate := map[string]func(s *MLDSA87Signature, txn *Transaction){
			"Signer":    func(s *MLDSA87Signature, _ *Transaction) { s.Signer = AccountUrl("alice", "book", "2") },
			"Version":   func(s *MLDSA87Signature, _ *Transaction) { s.SignerVersion = 2 },
			"Timestamp": func(s *MLDSA87Signature, _ *Transaction) { s.Timestamp = 2 },
			"Vote":      func(s *MLDSA87Signature, _ *Transaction) { s.Vote = VoteTypeReject },
			"Memo":      func(s *MLDSA87Signature, _ *Transaction) { s.Memo = "x" },
			"Data":      func(s *MLDSA87Signature, _ *Transaction) { s.Data = []byte{1} },
			"PublicKey": func(s *MLDSA87Signature, _ *Transaction) { s.PublicKey[0] ^= 1 },
			"Signature": func(s *MLDSA87Signature, _ *Transaction) { s.Signature[100] ^= 1 },
			"Transaction": func(_ *MLDSA87Signature, txn *Transaction) {
				txn.Body.(*SendTokens).To[0].Amount = *big.NewInt(2)
			},
		}
		for name, fn := range mutate {
			t.Run(name, func(t *testing.T) {
				s := sig.Copy()
				x := txn.Copy()
				fn(s, x)
				require.False(t, s.Verify(nil, x))
			})
		}
	})

	t.Run("Lengths", func(t *testing.T) {
		sig, txn := mldsa87SignedTxn(t, seed)
		for _, n := range []int{0, 2591, 2593} {
			s := sig.Copy()
			s.PublicKey = resize(s.PublicKey, n)
			require.False(t, s.Verify(nil, txn), "public key of %d bytes", n)
			require.ErrorIs(t, CheckUserSignatureStructure(s), errors.BadRequest, "public key of %d bytes", n)
		}
		for _, n := range []int{0, 4626, 4628} {
			s := sig.Copy()
			s.Signature = resize(s.Signature, n)
			require.False(t, s.Verify(nil, txn), "signature of %d bytes", n)
			require.ErrorIs(t, CheckUserSignatureStructure(s), errors.BadRequest, "signature of %d bytes", n)
		}
		require.NoError(t, CheckUserSignatureStructure(sig))
	})

	t.Run("Initiator", func(t *testing.T) {
		sig, _ := mldsa87SignedTxn(t, seed)
		_, err := sig.Initiator()
		require.ErrorIs(t, err, ErrCannotInitiate)

		_, err = (&DelegatedSignature{Signature: sig, Delegator: AccountUrl("bob", "book", "1")}).Initiator()
		require.Error(t, err)
	})

	t.Run("Merkle initiator hash does not initiate", func(t *testing.T) {
		// The Merkle hash that an Ed25519 signature with the same fields
		// would produce
		sig, txn := mldsa87SignedTxn(t, seed)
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
		sig, _ := mldsa87SignedTxn(t, seed)
		h := sha256.Sum256(sig.PublicKey)
		require.Equal(t, h[:], sig.GetPublicKeyHash())
		kh, err := PublicKeyHash(sig.PublicKey, SignatureTypeMLDSA87)
		require.NoError(t, err)
		require.Equal(t, h[:], kh)
		require.Equal(t, LiteAuthorityForHash(h[:]).String(), LiteAuthorityForKey(sig.PublicKey, SignatureTypeMLDSA87).String())
	})

	t.Run("Encoding", func(t *testing.T) {
		sig, _ := mldsa87SignedTxn(t, seed)
		require.Equal(t, "mldsa87", SignatureTypeMLDSA87.String())
		require.Equal(t, SignatureType(18), SignatureTypeMLDSA87)

		b, err := sig.MarshalBinary()
		require.NoError(t, err)
		s2, err := UnmarshalSignature(b)
		require.NoError(t, err)
		require.True(t, EqualSignature(sig, s2))

		j, err := json.Marshal(sig)
		require.NoError(t, err)
		require.Contains(t, string(j), `"type":"mldsa87"`)
		s3, err := UnmarshalSignatureJSON(j)
		require.NoError(t, err)
		require.True(t, EqualSignature(sig, s3))
	})

	t.Run("Unrecognized field", func(t *testing.T) {
		pk, err := MLDSA87KeyFromSeed(seed)
		require.NoError(t, err)
		base := &MLDSA87Signature{PublicKey: pk, Signer: AccountUrl("alice", "book", "1"), SignerVersion: 1, Timestamp: 1}
		b, err := base.MarshalBinary()
		require.NoError(t, err)

		// Append field 11 (bytes) and decode
		b = append(b, 11, 3, 'a', 'b', 'c')
		s, err := UnmarshalSignature(b)
		require.NoError(t, err)
		sig := s.(*MLDSA87Signature)
		require.NotEqual(t, base.Metadata().Hash(), sig.Metadata().Hash(), "the unrecognized field is part of the metadata")

		txn := mldsa87TestTxn(sig)
		require.NoError(t, SignMLDSA87(sig, seed, nil, txn.GetHash()))
		require.True(t, sig.Verify(nil, txn))

		// Without the field, the signature does not verify
		stripped := base.Copy()
		stripped.Signature = sig.Signature
		require.False(t, stripped.Verify(nil, txn))
	})

	t.Run("Bad seed", func(t *testing.T) {
		_, err := MLDSA87KeyFromSeed(make([]byte, 31))
		require.Error(t, err)
		require.Error(t, SignMLDSA87(new(MLDSA87Signature), make([]byte, 64), nil, make([]byte, 32)))
	})
}

func publicKey(t testing.TB, b []byte) *mldsa87.PublicKey {
	pk := new(mldsa87.PublicKey)
	require.NoError(t, pk.UnmarshalBinary(b))
	return pk
}

func resize(b []byte, n int) []byte {
	c := make([]byte, n)
	copy(c, b)
	return c
}

// hashMLDSARepresentative returns OID(SHA-256) || SHA-256(m), the
// pre-hashed message representative of HashML-DSA (FIPS 204 Algorithm 4),
// without the HashML-DSA domain separator, which the library's external
// interface cannot produce.
func hashMLDSARepresentative(t testing.TB, m []byte) []byte {
	oid, err := asn1.Marshal(asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 2, 1})
	require.NoError(t, err)
	h := sha256.Sum256(m)
	return append(oid, h[:]...)
}

// TestMLDSA87ACVP runs NIST ACVP ML-DSA-87 vectors through the library's
// external interface. See testdata/acvp-mldsa87.json for the source.
func TestMLDSA87ACVP(t *testing.T) {
	type test struct {
		TcID       int    `json:"tcId"`
		Seed       string `json:"seed"`
		Pk         string `json:"pk"`
		Sk         string `json:"sk"`
		Message    string `json:"message"`
		Context    string `json:"context"`
		HashAlg    string `json:"hashAlg"`
		Signature  string `json:"signature"`
		TestPassed *bool  `json:"testPassed"`
		Reason     string `json:"reason"`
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
	b, err := os.ReadFile("testdata/acvp-mldsa87.json")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(b, &file))
	require.Equal(t, "c719d09ba78c58c8a2083f0967c23fafb2e088bc", file.Commit)

	unhex := func(t testing.TB, s string) []byte {
		b, err := hex.DecodeString(s)
		require.NoError(t, err)
		return b
	}

	var n int
	t.Run("keyGen", func(t *testing.T) {
		for _, g := range file.KeyGen.TestGroups {
			require.Equal(t, "ML-DSA-87", g.ParameterSet)
			for _, c := range g.Tests {
				n++
				seed := unhex(t, c.Seed)
				pk, sk := mldsa87.NewKeyFromSeed((*[32]byte)(seed))
				require.Equal(t, unhex(t, c.Pk), pk.Bytes(), "tc %d", c.TcID)
				require.Equal(t, unhex(t, c.Sk), sk.Bytes(), "tc %d", c.TcID)

				pk2, err := MLDSA87KeyFromSeed(seed)
				require.NoError(t, err)
				require.Equal(t, unhex(t, c.Pk), pk2, "tc %d", c.TcID)
			}
		}
	})

	t.Run("sigGen", func(t *testing.T) {
		for _, g := range file.SigGen.TestGroups {
			require.Equal(t, "ML-DSA-87", g.ParameterSet)
			require.Equal(t, "external", g.Interface)
			for _, c := range g.Tests {
				n++
				sk := new(mldsa87.PrivateKey)
				require.NoError(t, sk.UnmarshalBinary(unhex(t, c.Sk)))
				pk := publicKey(t, unhex(t, c.Pk))
				msg, ctx, want := unhex(t, c.Message), unhex(t, c.Context), unhex(t, c.Signature)

				switch g.PreHash {
				case "pure":
					// Deterministic pure signing reproduces the vector
					require.True(t, g.Deterministic)
					got := make([]byte, mldsa87.SignatureSize)
					require.NoError(t, mldsa87.SignTo(sk, msg, ctx, false, got))
					require.Equal(t, want, got, "tc %d", c.TcID)
					require.True(t, mldsa87.Verify(pk, msg, ctx, want), "tc %d", c.TcID)

				case "preHash":
					// A HashML-DSA signature does not verify as pure ML-DSA
					// over the same message and context
					require.False(t, mldsa87.Verify(pk, msg, ctx, want), "tc %d (%s)", c.TcID, c.HashAlg)

				default:
					t.Fatalf("unexpected preHash %q", g.PreHash)
				}
			}
		}
	})

	t.Run("sigVer", func(t *testing.T) {
		var pass, fail int
		for _, g := range file.SigVer.TestGroups {
			require.Equal(t, "ML-DSA-87", g.ParameterSet)
			require.Equal(t, "external", g.Interface)
			require.Equal(t, "pure", g.PreHash)
			for _, c := range g.Tests {
				n++
				require.NotNil(t, c.TestPassed)
				pk := publicKey(t, unhex(t, c.Pk))
				ok := mldsa87.Verify(pk, unhex(t, c.Message), unhex(t, c.Context), unhex(t, c.Signature))
				require.Equal(t, *c.TestPassed, ok, "tc %d: %s", c.TcID, c.Reason)
				if ok {
					pass++
				} else {
					fail++
				}
			}
		}
		require.NotZero(t, pass)
		require.NotZero(t, fail)
	})

	require.NotZero(t, n)
}

// The worked examples of AIP-057 section 7.2.
func TestMLDSA87FeeExamples(t *testing.T) {
	const timestamp = 1733356800000 // A millisecond timestamp (6-byte varint)
	s := new(FeeSchedule)

	key := func(typ SignatureType, memo int) KeySignature {
		signer := url.MustParse("acc://alice.acme/book/1")
		switch typ {
		case SignatureTypeMLDSA87:
			return &MLDSA87Signature{
				PublicKey:       make([]byte, MLDSA87PublicKeySize),
				Signature:       make([]byte, MLDSA87SignatureSize),
				Signer:          signer,
				SignerVersion:   1,
				Timestamp:       timestamp,
				TransactionHash: [32]byte{1},
				Memo:            string(bytes.Repeat([]byte{'m'}, memo)),
			}
		default:
			return &ED25519Signature{
				PublicKey:       make([]byte, 32),
				Signature:       make([]byte, 64),
				Signer:          signer,
				SignerVersion:   1,
				Timestamp:       timestamp,
				TransactionHash: [32]byte{1},
				Memo:            string(bytes.Repeat([]byte{'m'}, memo)),
			}
		}
	}
	delegate := func(sig Signature, n int) Signature {
		for _, d := range []string{"acc://bob.acme/book/1", "acc://carol.acme/book/1"}[:n] {
			sig = &DelegatedSignature{Signature: sig, Delegator: url.MustParse(d)}
		}
		return sig
	}

	cases := []struct {
		name          string
		typ           SignatureType
		memo, layers  int
		size, v, fees int
	}{
		{"MLDSA87, no memo", SignatureTypeMLDSA87, 0, 0, 7294, 75, 29},
		{"MLDSA87, 300-byte memo", SignatureTypeMLDSA87, 300, 0, 7597, 378, 30},
		{"MLDSA87, one delegation", SignatureTypeMLDSA87, 0, 1, 7322, 103, 30},
		{"MLDSA87, two delegations", SignatureTypeMLDSA87, 0, 2, 7352, 133, 31},
		{"Ed25519, no memo", SignatureTypeED25519, 0, 0, 169, 169, 1},
		{"Ed25519, 300-byte memo", SignatureTypeED25519, 300, 0, 472, 472, 2},
		{"Ed25519, one delegation", SignatureTypeED25519, 0, 1, 197, 197, 2},
		{"Ed25519, two delegations", SignatureTypeED25519, 0, 2, 227, 227, 3},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sig := delegate(key(c.typ, c.memo), c.layers)
			sz, err := MeasureUserSignature(sig)
			require.NoError(t, err)
			require.Equal(t, c.size, sz.Size)
			require.Equal(t, c.v, sz.Variable)
			require.Equal(t, c.layers, sz.Layers)

			fee, err := s.ComputeSignatureFeeForVersion(sig, ExecutorVersionV2Starbase)
			require.NoError(t, err)
			require.Equal(t, Fee(c.fees), fee)

			if c.typ != SignatureTypeMLDSA87 {
				old, err := s.ComputeSignatureFee(sig)
				require.NoError(t, err)
				require.Equal(t, old, fee)
			}
		})
	}

	t.Run("Initiator", func(t *testing.T) {
		sig := key(SignatureTypeMLDSA87, 0)
		txn := mldsa87TestTxn(sig)
		b, err := txn.MarshalBinary()
		require.NoError(t, err)
		require.LessOrEqual(t, len(b), 256)

		sigFee, err := s.ComputeSignatureFeeForVersion(sig, ExecutorVersionV2Starbase)
		require.NoError(t, err)
		txnFee, err := s.ComputeTransactionFee(txn)
		require.NoError(t, err)
		require.Equal(t, Fee(29), sigFee)
		require.Equal(t, Fee(328), sigFee+txnFee-FeeSignature)

		// Multisignature: the initiator and two more MLDSA87 signers
		other, err := s.ComputeSignatureFeeForVersion(sig, ExecutorVersionV2Starbase)
		require.NoError(t, err)
		require.Equal(t, Fee(386), sigFee+txnFee-FeeSignature+2*other)
	})

	t.Run("Memo boundary", func(t *testing.T) {
		sz, err := MeasureUserSignature(key(SignatureTypeMLDSA87, 946))
		require.NoError(t, err)
		require.Equal(t, 1024, sz.Variable)
		_, err = MeasureUserSignature(key(SignatureTypeMLDSA87, 947))
		require.ErrorIs(t, err, errors.BadRequest)
	})

	t.Run("Before V2Starbase", func(t *testing.T) {
		// Before V2 Starbase the fee is that of ComputeSignatureFee, which
		// rejects an MLDSA87 signature as oversize
		sig := key(SignatureTypeMLDSA87, 0)
		_, err := s.ComputeSignatureFeeForVersion(sig, ExecutorVersionV2Kourou)
		require.ErrorIs(t, err, errors.BadRequest)
	})
}

// sizedSignature returns a key signature of the given type whose variable size
// V is exactly v, wrapped in the given number of delegation layers.
func sizedSignature(t testing.TB, typ SignatureType, layers, v int) Signature {
	t.Helper()
	build := func(memo, data int) Signature {
		var sig KeySignature
		signer := url.MustParse("acc://alice.acme/book/1")
		m := string(bytes.Repeat([]byte{'m'}, memo))
		d := bytes.Repeat([]byte{'d'}, data)
		switch typ {
		case SignatureTypeMLDSA87:
			sig = &MLDSA87Signature{PublicKey: make([]byte, MLDSA87PublicKeySize), Signature: make([]byte, MLDSA87SignatureSize), Signer: signer, SignerVersion: 1, Timestamp: 1, Memo: m, Data: d}
		case SignatureTypeSLHDSAShake256s:
			sig = &SLHDSAShake256sSignature{PublicKey: make([]byte, SLHDSAShake256sPublicKeySize), Signature: make([]byte, SLHDSAShake256sSignatureSize), Signer: signer, SignerVersion: 1, Timestamp: 1, Memo: m, Data: d}
		case SignatureTypeED25519:
			sig = &ED25519Signature{PublicKey: make([]byte, 32), Signature: make([]byte, 64), Signer: signer, SignerVersion: 1, Timestamp: 1, Memo: m, Data: d}
		case SignatureTypeLegacyED25519:
			sig = &LegacyED25519Signature{PublicKey: make([]byte, 32), Signature: make([]byte, 64), Signer: signer, SignerVersion: 1, Timestamp: 1}
		case SignatureTypeRCD1:
			sig = &RCD1Signature{PublicKey: make([]byte, 32), Signature: make([]byte, 64), Signer: signer, SignerVersion: 1, Timestamp: 1, Memo: m, Data: d}
		case SignatureTypeBTC:
			sig = &BTCSignature{PublicKey: make([]byte, 33), Signature: make([]byte, 72), Signer: signer, SignerVersion: 1, Timestamp: 1, Memo: m, Data: d}
		case SignatureTypeBTCLegacy:
			sig = &BTCLegacySignature{PublicKey: make([]byte, 65), Signature: make([]byte, 72), Signer: signer, SignerVersion: 1, Timestamp: 1, Memo: m, Data: d}
		case SignatureTypeETH:
			sig = &ETHSignature{PublicKey: make([]byte, 65), Signature: make([]byte, 65), Signer: signer, SignerVersion: 1, Timestamp: 1, Memo: m, Data: d}
		case SignatureTypeRsaSha256:
			sig = &RsaSha256Signature{PublicKey: make([]byte, 270), Signature: make([]byte, 256), Signer: signer, SignerVersion: 1, Timestamp: 1, Memo: m, Data: d}
		case SignatureTypeEcdsaSha256:
			sig = &EcdsaSha256Signature{PublicKey: make([]byte, 91), Signature: make([]byte, 72), Signer: signer, SignerVersion: 1, Timestamp: 1, Memo: m, Data: d}
		case SignatureTypeTypedData:
			sig = &TypedDataSignature{PublicKey: make([]byte, 65), Signature: make([]byte, 65), Signer: signer, SignerVersion: 1, Timestamp: 1, Memo: m, Data: d, ChainID: big.NewInt(281)}
		default:
			t.Fatalf("unsupported type %v", typ)
		}
		var out Signature = sig
		for i := 0; i < layers; i++ {
			out = &DelegatedSignature{Signature: out, Delegator: url.MustParse("acc://bob.acme/book/1")}
		}
		return out
	}

	size := func(sig Signature) int {
		b, err := sig.MarshalBinary()
		require.NoError(t, err)
		return len(b) - SignatureFixedSize(typ)
	}

	// Legacy ED25519 has no memo or data field; size it with the public key
	if typ == SignatureTypeLegacyED25519 {
		sig := build(0, 0)
		base := size(sig)
		if v < base {
			return nil
		}
		for extra := 0; extra < 1200; extra++ {
			s := build(0, 0)
			var inner Signature = s
			for {
				d, ok := inner.(*DelegatedSignature)
				if !ok {
					break
				}
				inner = d.Signature
			}
			k := inner.(*LegacyED25519Signature)
			k.PublicKey = make([]byte, 32+extra)
			if size(s) == v {
				return s
			}
		}
		return nil
	}

	for memo := 0; memo <= 1100; memo++ {
		for data := 0; data < 4; data++ {
			sig := build(memo, data)
			if size(sig) == v {
				return sig
			}
		}
	}
	return nil
}

func TestSignatureStructureAndFee(t *testing.T) {
	s := new(FeeSchedule)

	t.Run("Boundaries", func(t *testing.T) {
		for _, typ := range []SignatureType{SignatureTypeMLDSA87, SignatureTypeED25519} {
			for _, c := range []struct{ v, chunks int }{
				{255, 1}, {256, 1}, {257, 2}, {511, 2}, {512, 2}, {513, 3}, {1024, 4}, {1025, 0},
			} {
				sig := sizedSignature(t, typ, 0, c.v)
				require.NotNil(t, sig, "%v V=%d", typ, c.v)
				sz, err := MeasureUserSignature(sig)
				if c.chunks == 0 {
					require.ErrorIs(t, err, errors.BadRequest, "%v V=%d", typ, c.v)
					_, err = s.ComputeSignatureFeeForVersion(sig, ExecutorVersionV2Starbase)
					require.ErrorIs(t, err, errors.BadRequest, "%v V=%d", typ, c.v)
					continue
				}
				require.NoError(t, err, "%v V=%d", typ, c.v)
				require.Equal(t, c.v, sz.Variable)
				fee, err := s.ComputeSignatureFeeForVersion(sig, ExecutorVersionV2Starbase)
				require.NoError(t, err)
				want := Fee(c.chunks)
				if typ == SignatureTypeMLDSA87 {
					// The fee is on the full size S = V + F
					want = Fee((c.v + SignatureFixedSize(typ) + 255) / 256)
				}
				require.Equal(t, want, fee, "%v V=%d", typ, c.v)
			}
		}
	})

	// AIP-057 section 7.2: S = 7,424, 7,425 and 8,243 give 29, 30 and 33 chunks
	t.Run("Chunks on S", func(t *testing.T) {
		for _, c := range []struct{ s, chunks int }{{7424, 29}, {7425, 30}, {8243, 33}} {
			sig := sizedSignature(t, SignatureTypeMLDSA87, 0, c.s-SignatureFixedSize(SignatureTypeMLDSA87))
			require.NotNil(t, sig)
			sz, err := MeasureUserSignature(sig)
			require.NoError(t, err)
			require.Equal(t, c.s, sz.Size)
			fee, err := s.ComputeSignatureFeeForVersion(sig, ExecutorVersionV2Starbase)
			require.NoError(t, err)
			require.Equal(t, Fee(c.chunks), fee, "S=%d", c.s)
		}
	})

	t.Run("Classical fees unchanged", func(t *testing.T) {
		types := []SignatureType{
			SignatureTypeLegacyED25519,
			SignatureTypeED25519,
			SignatureTypeRCD1,
			SignatureTypeBTC,
			SignatureTypeBTCLegacy,
			SignatureTypeETH,
			SignatureTypeRsaSha256,
			SignatureTypeEcdsaSha256,
			SignatureTypeTypedData,
		}
		var checked int
		for _, typ := range types {
			for _, layers := range []int{0, 1, 2, 3, DelegationDepthLimit} {
				for _, v := range []int{255, 256, 257, 511, 512, 513, 767, 768, 769, 1023, 1024, 1025} {
					sig := sizedSignature(t, typ, layers, v)
					if sig == nil {
						continue // Below the minimum size for this type and depth
					}
					checked++
					want, wantErr := s.ComputeSignatureFee(sig)
					for _, ver := range []ExecutorVersion{ExecutorVersionV2Kourou, ExecutorVersionV2Starbase, ExecutorVersionVNext} {
						got, err := s.ComputeSignatureFeeForVersion(sig, ver)
						if wantErr != nil {
							require.Error(t, err, "%v L=%d V=%d %v", typ, layers, v, ver)
							continue
						}
						require.NoError(t, err, "%v L=%d V=%d %v", typ, layers, v, ver)
						require.Equal(t, want, got, "%v L=%d V=%d %v", typ, layers, v, ver)
					}
				}
			}
		}
		require.Greater(t, checked, 300)
	})

	// An EthereumData signature (AIP-054) is a user signature type of its
	// own: from Starbase it passes the structural check with F = 0 and L = 0,
	// its fee is unchanged, and it is not a key signature inside a delegation
	t.Run("EthereumData", func(t *testing.T) {
		sig := &EthereumDataSignature{
			Signer:          url.MustParse("acc://0123456789abcdef0123456789abcdef01234567"),
			SignerVersion:   1,
			Timestamp:       1,
			TransactionHash: [32]byte{1},
			ExpectedChainId: 1,
		}
		data, err := sig.MarshalBinary()
		require.NoError(t, err)
		sz, err := MeasureUserSignature(sig)
		require.NoError(t, err)
		require.Equal(t, UserSignatureSize{Size: len(data), Variable: len(data)}, sz)

		want, err := s.ComputeSignatureFee(sig)
		require.NoError(t, err)
		for _, ver := range []ExecutorVersion{ExecutorVersionV2Canaveral, ExecutorVersionV2Starbase} {
			got, err := s.ComputeSignatureFeeForVersion(sig, ver)
			require.NoError(t, err, "%v", ver)
			require.Equal(t, want, got, "%v", ver)
		}

		require.ErrorIs(t, CheckUserSignatureStructure((*EthereumDataSignature)(nil)), errors.BadRequest)
		require.ErrorIs(t, CheckUserSignatureStructure(&DelegatedSignature{Signature: sig, Delegator: url.MustParse("acc://bob.acme/book/1")}), errors.BadRequest)
	})

	t.Run("Delegation depth", func(t *testing.T) {
		sig := sizedSignature(t, SignatureTypeMLDSA87, DelegationDepthLimit, 1000)
		require.NotNil(t, sig)
		require.NoError(t, CheckUserSignatureStructure(sig))
		sig = &DelegatedSignature{Signature: sig, Delegator: url.MustParse("acc://bob.acme/book/1")}
		require.ErrorIs(t, CheckUserSignatureStructure(sig), errors.BadRequest)
	})

	t.Run("Invalid terminals", func(t *testing.T) {
		for name, sig := range map[string]Signature{
			"Nil":                   nil,
			"Delegated nil":         &DelegatedSignature{Delegator: url.MustParse("acc://bob.acme/book/1")},
			"Delegated partition":   &DelegatedSignature{Signature: &PartitionSignature{}, Delegator: url.MustParse("acc://bob.acme/book/1")},
			"Partition":             &PartitionSignature{},
			"Nil delegated":         (*DelegatedSignature)(nil),
			"Delegated nil layer":   &DelegatedSignature{Signature: (*DelegatedSignature)(nil)},
			"Authority":             &AuthoritySignature{},
			"Set":                   &SignatureSet{},
			"Remote":                &RemoteSignature{},
			"Internal":              &InternalSignature{},
			"Receipt":               &ReceiptSignature{},
			"Delegated authority":   &DelegatedSignature{Signature: &AuthoritySignature{}},
			"Delegated set":         &DelegatedSignature{Signature: &SignatureSet{}},
			"Delegated remote":      &DelegatedSignature{Signature: &RemoteSignature{}},
			"Delegated internal":    &DelegatedSignature{Signature: &InternalSignature{}},
			"Delegated receipt":     &DelegatedSignature{Signature: &ReceiptSignature{}},
			"Nil MLDSA87 fields":    &MLDSA87Signature{},
			"Short MLDSA87 fields":  &MLDSA87Signature{PublicKey: []byte{1}, Signature: []byte{1}},
			"Nil MLDSA87":           (*MLDSA87Signature)(nil),
			"Delegated nil MLDSA87": &DelegatedSignature{Signature: (*MLDSA87Signature)(nil)},
			"Delegated nil ED25519": &DelegatedSignature{Signature: (*ED25519Signature)(nil)},
		} {
			t.Run(name, func(t *testing.T) {
				require.NotPanics(t, func() {
					require.ErrorIs(t, CheckUserSignatureStructure(sig), errors.BadRequest)
				})
			})
		}
	})

	t.Run("Truncated encodings", func(t *testing.T) {
		// Every prefix of an encoded signature either fails to decode, or
		// decodes to a signature that the structural check or verification
		// rejects, or is the whole signature without trailing fields that
		// are not signed (TransactionHash)
		sig, txn := mldsa87SignedTxn(t, mldsa87TestSeed(t.Name()))
		outer := &DelegatedSignature{Signature: sig.Copy(), Delegator: url.MustParse("acc://bob.acme/book/1")}
		inner := outer.Signature.(*MLDSA87Signature)
		require.NoError(t, SignMLDSA87(inner, mldsa87TestSeed(t.Name()), outer.Metadata().Hash(), txn.GetHash()))
		require.True(t, VerifyUserSignature(outer, txn))
		require.True(t, VerifyUserSignature(sig, txn))

		for _, full := range []UserSignature{sig, outer} {
			b, err := full.MarshalBinary()
			require.NoError(t, err)
			var decoded, rejected, accepted int
			for n := 0; n < len(b); n++ {
				require.NotPanics(t, func() {
					s, err := UnmarshalSignature(b[:n])
					if err != nil {
						return
					}
					decoded++
					us, ok := s.(UserSignature)
					require.True(t, ok, "truncated at %d: %T", n, s)
					if k, ok := innerKeySig(us).(*MLDSA87Signature); ok && (len(k.PublicKey) != MLDSA87PublicKeySize || len(k.Signature) != MLDSA87SignatureSize) {
						require.ErrorIs(t, CheckUserSignatureStructure(us), errors.BadRequest, "truncated at %d has wrong lengths", n)
					}
					err = CheckUserSignatureStructure(us)
					if err != nil {
						require.ErrorIs(t, err, errors.BadRequest, "truncated at %d", n)
						rejected++
						return
					}
					if VerifyUserSignature(us, txn) {
						require.Equal(t, full.Metadata().Hash(), us.Metadata().Hash(), "truncated at %d is accepted", n)
						got, _ := innerKeySig(us).(*MLDSA87Signature)
						require.NotNil(t, got)
						require.Equal(t, innerKeySig(full).(*MLDSA87Signature).Signature, got.Signature)
						accepted++
					}
				}, "truncated at %d", n)
			}
			t.Logf("%v: %d prefixes decode, %d of them fail the structural check, %d verify", full.Type(), decoded, rejected, accepted)
		}
	})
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
