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
	"os"
	"testing"

	"github.com/cloudflare/circl/sign/slhdsa"
	"github.com/stretchr/testify/require"
	. "gitlab.com/accumulatenetwork/accumulate/protocol"
)

// slhdsaVectorsFile holds the AIP-061 protocol vectors. Set
// SLHDSA_VECTORS_UPDATE=1 to rewrite it.
const slhdsaVectorsFile = "testdata/slhdsa-shake256s-vectors.json"

type slhdsaVectors struct {
	Comment      string             `json:"comment"`
	SkSeed       string             `json:"skSeed"`
	SkPrf        string             `json:"skPrf"`
	PkSeed       string             `json:"pkSeed"`
	PrivateKey   string             `json:"privateKey"`
	PublicKey    string             `json:"publicKey"`
	KeyHash      string             `json:"keyHash"`
	LiteIdentity string             `json:"liteIdentity"`
	Context      string             `json:"context"`
	Cases        []slhdsaVectorCase `json:"cases"`
}

type slhdsaVectorCase struct {
	Name string `json:"name"`

	// Transaction is the binary encoding of the transaction, whose header
	// Initiator is MetadataHash.
	Transaction string `json:"transaction"`

	// Metadata is the binary encoding of the metadata of the outer signature.
	Metadata string `json:"metadata"`

	MetadataHash    string `json:"metadataHash"`    // H_md
	TransactionHash string `json:"transactionHash"` // H_tx
	SigningHash     string `json:"signingHash"`     // M = SHA-256(H_md || H_tx)
	Message         string `json:"message"`         // M' = 0x00 || 0x18 || ctx || M

	// InnerSigningHash is M computed from the metadata of the innermost
	// signature, for a delegated case. The signature does not verify for it.
	InnerSigningHash string `json:"innerSigningHash,omitempty"`

	// Signature is the deterministic-variant (addrnd = PK.seed)
	// SLH-DSA-SHAKE-256s signature of M under ctx. Production signing is
	// hedged and gives other signatures.
	Signature string `json:"signature"`

	// SignatureBinary is the binary encoding of the complete outer signature,
	// Signature included, and SignatureJSON its JSON encoding.
	SignatureBinary string          `json:"signatureBinary"`
	SignatureJSON   json.RawMessage `json:"signatureJSON"`

	Note string `json:"note,omitempty"`
}

func slhdsaVectorSeeds() (skSeed, skPrf, pkSeed []byte) {
	all := make([]byte, 96)
	for i := range all {
		all[i] = byte(i)
	}
	return all[:32], all[32:64], all[64:]
}

func buildSLHDSAVectors(t *testing.T) *slhdsaVectors {
	skSeed, skPrf, pkSeed := slhdsaVectorSeeds()
	sk, err := SLHDSAShake256sKeyFromSeeds(append(append(append([]byte{}, skSeed...), skPrf...), pkSeed...))
	require.NoError(t, err)
	pkb := slhdsaPublicKey(t, sk)
	keyHash := sha256.Sum256(pkb)
	key := circlSLHDSAKey(t, sk)

	v := &slhdsaVectors{
		Comment:      "AIP-061 protocol vectors: SLH-DSA-SHAKE-256s key from fixed seeds, and an undelegated, a two-layer delegated and an extended-field signature of a fixed transaction. Hex-encoded.",
		SkSeed:       hex.EncodeToString(skSeed),
		SkPrf:        hex.EncodeToString(skPrf),
		PkSeed:       hex.EncodeToString(pkSeed),
		PrivateKey:   hex.EncodeToString(sk),
		PublicKey:    hex.EncodeToString(pkb),
		KeyHash:      hex.EncodeToString(keyHash[:]),
		LiteIdentity: LiteAuthorityForKey(pkb, SignatureTypeSLHDSAShake256s).String(),
		Context:      string(SLHDSAContext()),
	}

	inner := func() *SLHDSAShake256sSignature {
		return &SLHDSAShake256sSignature{
			PublicKey:     pkb,
			Signer:        AccountUrl("alice", "book", "1"),
			SignerVersion: 1,
			Timestamp:     1,
		}
	}
	type vectorCase struct {
		name  string
		inner *SLHDSAShake256sSignature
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
	unknown := s.(*SLHDSAShake256sSignature)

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
		mp := append([]byte{0x00, byte(len(SLHDSAContext()))}, SLHDSAContext()...)
		mp = append(mp, m[:]...)
		require.Len(t, mp, 58)

		sig, err := slhdsa.SignDeterministic(key, slhdsa.NewMessage(m[:]), SLHDSAContext())
		require.NoError(t, err)

		// The deterministic signature verifies through the protocol
		c.inner.Signature = sig
		c.inner.TransactionHash = *(*[32]byte)(htx)
		require.True(t, c.outer.(UserSignature).Verify(nil, txn), "%s does not verify", c.name)

		sigBytes, err := c.outer.MarshalBinary()
		require.NoError(t, err)
		sigJSON, err := json.Marshal(c.outer)
		require.NoError(t, err)

		vc := slhdsaVectorCase{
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
		}
		if c.outer != Signature(c.inner) {
			mi := sha256.Sum256(append(append([]byte{}, c.inner.Metadata().Hash()...), htx...))
			vc.InnerSigningHash = hex.EncodeToString(mi[:])
		}
		v.Cases = append(v.Cases, vc)
	}
	return v
}

// TestSLHDSAProtocolVectors regenerates the AIP-061 protocol vectors and
// compares them with the published file.
func TestSLHDSAProtocolVectors(t *testing.T) {
	got := buildSLHDSAVectors(t)
	b, err := json.MarshalIndent(got, "", "  ")
	require.NoError(t, err)
	b = append(b, '\n')

	if os.Getenv("SLHDSA_VECTORS_UPDATE") == "1" {
		require.NoError(t, os.WriteFile(slhdsaVectorsFile, b, 0644))
		return
	}

	want, err := os.ReadFile(slhdsaVectorsFile)
	require.NoError(t, err)
	if !bytes.Equal(want, b) {
		// Show the first difference field by field
		var w slhdsaVectors
		require.NoError(t, json.Unmarshal(want, &w))
		require.Equal(t, &w, got)
		t.Fatal("the vectors file differs in formatting only")
	}

	// Check the published file on its own
	var pub slhdsaVectors
	require.NoError(t, json.Unmarshal(want, &pub))
	unhex := func(s string) []byte {
		b, err := hex.DecodeString(s)
		require.NoError(t, err)
		return b
	}
	pkb := unhex(pub.PublicKey)
	kh := sha256.Sum256(pkb)
	require.Equal(t, unhex(pub.KeyHash), kh[:])
	require.Equal(t, LiteAuthorityForHash(kh[:]).String(), pub.LiteIdentity)
	require.Equal(t, unhex(pub.PrivateKey)[64:], pkb)
	require.Equal(t, unhex(pub.PkSeed), pkb[:32])
	pk := circlSLHDSAPublicKey(t, pkb)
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
			require.True(t, slhdsa.Verify(pk, slhdsa.NewMessage(m), raw, ctx))
			require.True(t, VerifySLHDSAShake256sHash(pkb, m, raw))
			ph, err := slhdsa.NewPreHashWithHash(crypto.SHA256)
			require.NoError(t, err)
			_, _ = ph.Write(m)
			phMsg, err := ph.BuildMessage()
			require.NoError(t, err)
			wrong := map[string]struct {
				msg *slhdsa.Message
				ctx []byte
			}{
				"empty context":                    {slhdsa.NewMessage(m), nil},
				"context accumulate/sig/v1":        {slhdsa.NewMessage(m), []byte("accumulate/sig/v1")},
				"context accumulate/sig/slhdsa/v2": {slhdsa.NewMessage(m), []byte("accumulate/sig/slhdsa/v2")},
				"HashSLH-DSA with SHA-256":         {phMsg, ctx},
				"H_md || H_tx":                     {slhdsa.NewMessage(append(unhex(c.MetadataHash), unhex(c.TransactionHash)...)), ctx},
				"prefixed message M'":              {slhdsa.NewMessage(unhex(c.Message)), ctx},
				"prefixed message M', no ctx":      {slhdsa.NewMessage(unhex(c.Message)), nil},
			}
			if c.InnerSigningHash != "" {
				wrong["M from the inner metadata"] = struct {
					msg *slhdsa.Message
					ctx []byte
				}{slhdsa.NewMessage(unhex(c.InnerSigningHash)), ctx}
			}
			for name, w := range wrong {
				require.False(t, slhdsa.Verify(pk, w.msg, raw, w.ctx), name)
			}
		})
	}
}
