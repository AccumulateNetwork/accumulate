// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package xtest

import (
	"bytes"
	"crypto"
	"crypto/mldsa"
	"crypto/sha256"
	"crypto/sha3"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"
	_ "unsafe" // go:linkname

	"github.com/cloudflare/circl/sign/mldsa/mldsa87"
	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// circlVerifyInternal is CIRCL's ML-DSA.Verify_internal (FIPS 204 Algorithm
// 8): it verifies a signature of the internal message M' as given.
//
//go:linkname circlVerifyInternal github.com/cloudflare/circl/sign/mldsa/mldsa87.unsafeVerifyInternal
func circlVerifyInternal(pk *mldsa87.PublicKey, msg, sig []byte) bool

// hashMLDSAFile holds the HashML-DSA signature of the negative wallet vector
// neg-mldsa87-hashmldsa. The protocol's vector generator
// (protocol/pq_wallet_vectors_test.go) copies it into pq-wallet-vectors.json.
// Set MLDSA_XTEST_UPDATE=1 to rewrite it.
const hashMLDSAFile = "../../protocol/testdata/pq-wallet-hashmldsa87.json"

type hashMLDSAVector struct {
	Comment         string `json:"comment"`
	Seed            string `json:"seed"`
	Context         string `json:"context"`
	PreHash         string `json:"preHash"`
	SignedMessage   string `json:"signedMessage"`
	InternalMessage string `json:"internalMessage"`
	Signature       string `json:"signature"`
}

// sha256OID is the DER encoding of OID 2.16.840.1.101.3.4.2.1 (SHA-256).
var sha256OID = []byte{0x06, 0x09, 0x60, 0x86, 0x48, 0x01, 0x65, 0x03, 0x04, 0x02, 0x01}

// internalMessage returns M' = prefix || len(ctx) || ctx || msg (FIPS 204
// Algorithms 2 and 4).
func internalMessage(prefix byte, ctx, msg []byte) []byte {
	return append(append([]byte{prefix, byte(len(ctx))}, ctx...), msg...)
}

// hashMLDSAInternal returns the HashML-DSA (SHA-256) internal message of msg.
func hashMLDSAInternal(ctx, msg []byte) []byte {
	ph := sha256.Sum256(msg)
	return internalMessage(1, ctx, append(bytes.Clone(sha256OID), ph[:]...))
}

// mu returns the message representative mu = SHAKE256(tr || M', 64) with
// tr = SHAKE256(pk, 64) (FIPS 204 Algorithm 7, lines 6 and 7).
func mu(pk, mp []byte) []byte {
	tr := sha3.SumSHAKE256(pk, 64)
	return sha3.SumSHAKE256(append(tr, mp...), 64)
}

// TestHashMLDSA produces a real deterministic HashML-DSA (FIPS 204 Algorithm
// 4, SHA-256) signature of the protocol vector's M with the vector key, through
// crypto/mldsa's external-mu interface, and checks the construction against
// the pure mode and the NIST ACVP HashML-DSA vector.
func TestHashMLDSA(t *testing.T) {
	unhex := func(s string) []byte {
		b, err := hex.DecodeString(s)
		require.NoError(t, err)
		return b
	}

	// The external-mu construction reproduces pure ML-DSA signing
	sk := goKey(t, seedFor("hashmldsa"))
	pk := sk.PublicKey().Bytes()
	ctx := protocol.MLDSA87Context()
	m := seedFor("message")
	pure, err := sk.SignDeterministic(m, &mldsa.Options{Context: string(ctx)})
	require.NoError(t, err)
	viaMu, err := sk.SignDeterministic(mu(pk, internalMessage(0, ctx, m)), crypto.MLDSAMu)
	require.NoError(t, err)
	require.Equal(t, pure, viaMu)

	// The HashML-DSA internal message matches the NIST ACVP preHash SHA2-256
	// vector
	b, err := os.ReadFile("../../protocol/testdata/acvp-mldsa87.json")
	require.NoError(t, err)
	var acvp struct {
		SigGen struct {
			TestGroups []struct {
				PreHash string `json:"preHash"`
				Tests   []struct {
					Message   string `json:"message"`
					Pk        string `json:"pk"`
					Context   string `json:"context"`
					HashAlg   string `json:"hashAlg"`
					Signature string `json:"signature"`
				} `json:"tests"`
			} `json:"testGroups"`
		} `json:"sigGen"`
	}
	require.NoError(t, json.Unmarshal(b, &acvp))
	var checked int
	for _, g := range acvp.SigGen.TestGroups {
		for _, v := range g.Tests {
			if g.PreHash != "preHash" || v.HashAlg != "SHA2-256" {
				continue
			}
			vpk := new(mldsa87.PublicKey)
			require.NoError(t, vpk.UnmarshalBinary(unhex(v.Pk)))
			require.True(t, circlVerifyInternal(vpk, hashMLDSAInternal(unhex(v.Context), unhex(v.Message)), unhex(v.Signature)))
			checked++
		}
	}
	require.NotZero(t, checked)

	// The negative wallet vector: the key and M of mldsa87-vectors.json,
	// undelegated case
	b, err = os.ReadFile("../../protocol/testdata/mldsa87-vectors.json")
	require.NoError(t, err)
	var pv struct {
		Seed      string `json:"seed"`
		PublicKey string `json:"publicKey"`
		Cases     []struct {
			Name        string `json:"name"`
			SigningHash string `json:"signingHash"`
		} `json:"cases"`
	}
	require.NoError(t, json.Unmarshal(b, &pv))
	require.Equal(t, "undelegated", pv.Cases[0].Name)
	vsk := goKey(t, unhex(pv.Seed))
	vpkb := vsk.PublicKey().Bytes()
	require.Equal(t, unhex(pv.PublicKey), vpkb)
	vm := unhex(pv.Cases[0].SigningHash)
	mp := hashMLDSAInternal(ctx, vm)
	sig, err := vsk.SignDeterministic(mu(vpkb, mp), crypto.MLDSAMu)
	require.NoError(t, err)

	vpk := new(mldsa87.PublicKey)
	require.NoError(t, vpk.UnmarshalBinary(vpkb))
	require.True(t, circlVerifyInternal(vpk, mp, sig), "a valid HashML-DSA signature")
	require.False(t, mldsa87.Verify(vpk, vm, ctx, sig), "not a pure ML-DSA signature (CIRCL)")
	require.False(t, goVerify(vpkb, vm, sig, string(ctx)), "not a pure ML-DSA signature (crypto/mldsa)")

	got := &hashMLDSAVector{
		Comment:         "Deterministic HashML-DSA (FIPS 204 Algorithm 4, SHA-256) signature of M of mldsa87-vectors.json#undelegated under accumulate/sig/v1, made with Go crypto/mldsa through its external-mu interface (tools/mldsa-xtest). Used by neg-mldsa87-hashmldsa.",
		Seed:            pv.Seed,
		Context:         string(ctx),
		PreHash:         "SHA-256",
		SignedMessage:   hex.EncodeToString(vm),
		InternalMessage: hex.EncodeToString(mp),
		Signature:       hex.EncodeToString(sig),
	}
	out, err := json.MarshalIndent(got, "", "  ")
	require.NoError(t, err)
	out = append(out, '\n')
	if os.Getenv("MLDSA_XTEST_UPDATE") == "1" {
		require.NoError(t, os.WriteFile(hashMLDSAFile, out, 0644))
		return
	}
	want, err := os.ReadFile(hashMLDSAFile)
	require.NoError(t, err)
	require.Equal(t, string(want), string(out))
}
