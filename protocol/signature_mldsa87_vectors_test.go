// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package protocol_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"

	"github.com/cloudflare/circl/sign/mldsa/mldsa87"
	"github.com/stretchr/testify/require"
	. "gitlab.com/accumulatenetwork/accumulate/protocol"
)

// mldsa87VectorsFile holds the AIP-057 protocol vectors. Set
// MLDSA87_VECTORS_UPDATE=1 to rewrite it.
const mldsa87VectorsFile = "testdata/mldsa87-vectors.json"

type mldsa87Vectors struct {
	Comment   string              `json:"comment"`
	Seed      string              `json:"seed"`
	PublicKey string              `json:"publicKey"`
	KeyHash   string              `json:"keyHash"`
	Context   string              `json:"context"`
	Cases     []mldsa87VectorCase `json:"cases"`
}

type mldsa87VectorCase struct {
	Name string `json:"name"`

	// Transaction is the binary encoding of the transaction, whose header
	// Initiator is MetadataHash.
	Transaction string `json:"transaction"`

	// Metadata is the binary encoding of the metadata of the outer signature.
	Metadata string `json:"metadata"`

	MetadataHash    string `json:"metadataHash"`    // H_md
	TransactionHash string `json:"transactionHash"` // H_tx
	SigningHash     string `json:"signingHash"`     // M = SHA-256(H_md || H_tx)
	Message         string `json:"message"`         // M' = 0x00 || 0x11 || ctx || M

	// Signature is the deterministic-variant (rnd = 0) ML-DSA-87 signature of
	// M under ctx. Production signing is hedged and gives other signatures.
	Signature string `json:"signature"`

	// SignatureBinary is the binary encoding of the complete outer signature,
	// Signature included, and SignatureJSON its JSON encoding.
	SignatureBinary string          `json:"signatureBinary"`
	SignatureJSON   json.RawMessage `json:"signatureJSON"`

	Note string `json:"note,omitempty"`
}

func buildMLDSA87Vectors(t *testing.T) *mldsa87Vectors {
	seed := make([]byte, MLDSA87SeedSize)
	for i := range seed {
		seed[i] = byte(i)
	}
	pk, sk := mldsa87.NewKeyFromSeed((*[mldsa87.SeedSize]byte)(seed))
	pkb := pk.Bytes()
	keyHash := sha256.Sum256(pkb)

	pubKey, err := MLDSA87KeyFromSeed(seed)
	require.NoError(t, err)
	require.Equal(t, pkb, pubKey)

	v := &mldsa87Vectors{
		Comment:   "AIP-057 protocol vectors: ML-DSA-87 key from a fixed seed, and an undelegated, a two-layer delegated and an extended-field signature of a fixed transaction. Hex-encoded.",
		Seed:      hex.EncodeToString(seed),
		PublicKey: hex.EncodeToString(pkb),
		KeyHash:   hex.EncodeToString(keyHash[:]),
		Context:   string(MLDSA87Context()),
	}

	inner := func() *MLDSA87Signature {
		return &MLDSA87Signature{
			PublicKey:     pkb,
			Signer:        AccountUrl("alice", "book", "1"),
			SignerVersion: 1,
			Timestamp:     1,
		}
	}
	type vectorCase struct {
		name  string
		inner *MLDSA87Signature
		outer Signature
		note  string
	}
	direct := inner()
	delegated := inner()

	// An undelegated signature with field 11 (bytes, "abc"), which no
	// release defines. The field is part of the metadata.
	b, err := inner().MarshalBinary()
	require.NoError(t, err)
	s, err := UnmarshalSignature(append(b, 11, 3, 'a', 'b', 'c'))
	require.NoError(t, err)
	unknown := s.(*MLDSA87Signature)

	cases := []vectorCase{
		{"undelegated", direct, direct, ""},
		{"two delegation layers", delegated, &DelegatedSignature{
			Signature: &DelegatedSignature{Signature: delegated, Delegator: AccountUrl("bob", "book", "1")},
			Delegator: AccountUrl("carol", "book", "1"),
		}, ""},
		{"unrecognized field", unknown, unknown, "The signature carries field 11 (bytes), which no release defines; it is part of the metadata and of both encodings."},
	}

	for _, c := range cases {
		md, err := c.outer.Metadata().MarshalBinary()
		require.NoError(t, err)
		hmd := sha256.Sum256(md)
		require.Equal(t, hmd[:], c.outer.Metadata().Hash())

		txn := mldsa87TestTxn(c.outer)
		require.Equal(t, hmd, txn.Header.Initiator)
		txnBytes, err := txn.MarshalBinary()
		require.NoError(t, err)
		htx := txn.GetHash()

		m := sha256.Sum256(append(append([]byte{}, hmd[:]...), htx...))
		mp := append([]byte{0x00, byte(len(MLDSA87Context()))}, MLDSA87Context()...)
		mp = append(mp, m[:]...)
		require.Len(t, mp, 51)

		sig := make([]byte, MLDSA87SignatureSize)
		require.NoError(t, mldsa87.SignTo(sk, m[:], MLDSA87Context(), false, sig))

		// The deterministic signature verifies through the protocol
		c.inner.Signature = sig
		c.inner.TransactionHash = *(*[32]byte)(htx)
		require.True(t, c.outer.(UserSignature).Verify(nil, txn), "%s does not verify", c.name)

		sigBytes, err := c.outer.MarshalBinary()
		require.NoError(t, err)
		sigJSON, err := json.Marshal(c.outer)
		require.NoError(t, err)

		v.Cases = append(v.Cases, mldsa87VectorCase{
			Name:            c.name,
			Transaction:     hex.EncodeToString(txnBytes),
			Metadata:        hex.EncodeToString(md),
			MetadataHash:    hex.EncodeToString(hmd[:]),
			TransactionHash: hex.EncodeToString(htx),
			SigningHash:     hex.EncodeToString(m[:]),
			Message:         hex.EncodeToString(mp),
			Signature:       hex.EncodeToString(sig),
			SignatureBinary: hex.EncodeToString(sigBytes),
			SignatureJSON:   sigJSON,
			Note:            c.note,
		})
	}
	return v
}

// TestMLDSA87ProtocolVectors regenerates the AIP-057 protocol vectors and
// compares them with the published file.
func TestMLDSA87ProtocolVectors(t *testing.T) {
	got := buildMLDSA87Vectors(t)
	b, err := json.MarshalIndent(got, "", "  ")
	require.NoError(t, err)
	b = append(b, '\n')

	if os.Getenv("MLDSA87_VECTORS_UPDATE") == "1" {
		require.NoError(t, os.WriteFile(mldsa87VectorsFile, b, 0644))
		return
	}

	want, err := os.ReadFile(mldsa87VectorsFile)
	require.NoError(t, err)
	if !bytes.Equal(want, b) {
		// Show the first difference field by field
		var w mldsa87Vectors
		require.NoError(t, json.Unmarshal(want, &w))
		require.Equal(t, &w, got)
		t.Fatal("the vectors file differs in formatting only")
	}

	// Check the published file on its own
	var pub mldsa87Vectors
	require.NoError(t, json.Unmarshal(want, &pub))
	unhex := func(s string) []byte {
		b, err := hex.DecodeString(s)
		require.NoError(t, err)
		return b
	}
	pk := new(mldsa87.PublicKey)
	require.NoError(t, pk.UnmarshalBinary(unhex(pub.PublicKey)))
	ctx := []byte(pub.Context)
	for _, c := range pub.Cases {
		t.Run(c.Name, func(t *testing.T) {
			txn := new(Transaction)
			require.NoError(t, txn.UnmarshalBinary(unhex(c.Transaction)))
			require.Equal(t, unhex(c.TransactionHash), txn.GetHash())

			// The binary encoding decodes, re-encodes to the same bytes, and
			// verifies
			sigBytes := unhex(c.SignatureBinary)
			sig, err := UnmarshalSignature(sigBytes)
			require.NoError(t, err)
			again, err := sig.MarshalBinary()
			require.NoError(t, err)
			require.Equal(t, sigBytes, again)
			require.Equal(t, unhex(c.MetadataHash), sig.Metadata().Hash())
			require.True(t, VerifyUserSignature(sig.(UserSignature), txn))
			require.NoError(t, CheckUserSignatureStructure(sig))

			// The JSON encoding decodes to the same signature
			sig2, err := UnmarshalSignatureJSON(c.SignatureJSON)
			require.NoError(t, err)
			b2, err := sig2.MarshalBinary()
			require.NoError(t, err)
			require.Equal(t, sigBytes, b2)
			j, err := json.Marshal(sig)
			require.NoError(t, err)
			require.JSONEq(t, string(c.SignatureJSON), string(j))

			// The published signature verifies for M under ctx only
			m := unhex(c.SigningHash)
			raw := unhex(c.Signature)
			require.True(t, mldsa87.Verify(pk, m, ctx, raw))
			wrong := map[string]struct{ msg, ctx []byte }{
				"empty context":                   {m, nil},
				"context accumulate/sig/v2":       {m, []byte("accumulate/sig/v2")},
				"H_md || H_tx":                    {append(unhex(c.MetadataHash), unhex(c.TransactionHash)...), ctx},
				"prefixed message M'":             {unhex(c.Message), ctx},
				"prefixed message M', no ctx":     {unhex(c.Message), nil},
				"HashML-DSA-style representative": {hashMLDSARepresentative(t, m), ctx},
			}
			for name, w := range wrong {
				require.False(t, mldsa87.Verify(pk, w.msg, w.ctx, raw), name)
			}
		})
	}
}
