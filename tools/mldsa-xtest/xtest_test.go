// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

// Package xtest cross-tests MLDSA87 signatures between the library the
// protocol uses (CIRCL) and Go's crypto/mldsa: each verifies the other's
// signatures of the exact signing message M under the exact context, for an
// undelegated and a delegated signature.
package xtest

import (
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"os"
	"testing"

	"github.com/cloudflare/circl/sign/mldsa/mldsa87"
	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

func seedFor(name string) []byte {
	h := sha256.Sum256([]byte(name))
	return h[:]
}

func goKey(t *testing.T, seed []byte) *mldsa.PrivateKey {
	sk, err := mldsa.NewPrivateKey(mldsa.MLDSA87(), seed)
	require.NoError(t, err)
	return sk
}

func goVerify(pk []byte, m, sig []byte, ctx string) bool {
	k, err := mldsa.NewPublicKey(mldsa.MLDSA87(), pk)
	if err != nil {
		return false
	}
	return mldsa.Verify(k, m, sig, &mldsa.Options{Context: ctx}) == nil
}

func TestParameters(t *testing.T) {
	require.Equal(t, protocol.MLDSA87PublicKeySize, mldsa.MLDSA87().PublicKeySize())
	require.Equal(t, protocol.MLDSA87SignatureSize, mldsa.MLDSA87().SignatureSize())
	require.Equal(t, mldsa87.PublicKeySize, mldsa.MLDSA87().PublicKeySize())
	require.Equal(t, mldsa87.SignatureSize, mldsa.MLDSA87().SignatureSize())
}

// Both libraries derive the same key pair from a seed.
func TestKeyGen(t *testing.T) {
	for _, name := range []string{"a", "b", "c", "d"} {
		seed := seedFor(name)
		pk, err := protocol.MLDSA87KeyFromSeed(seed)
		require.NoError(t, err)
		require.Equal(t, pk, goKey(t, seed).PublicKey().Bytes())
		require.Equal(t, seed, goKey(t, seed).Bytes())
	}
}

type signed struct {
	name  string
	seed  []byte
	inner *protocol.MLDSA87Signature
	outer protocol.UserSignature
	txn   *protocol.Transaction
}

// m returns M = SHA-256(H_md || H_tx) for the outer signature.
func (s *signed) m() []byte {
	m := sha256.Sum256(append(append([]byte{}, s.outer.Metadata().Hash()...), s.txn.GetHash()...))
	return m[:]
}

func cases(t *testing.T) []*signed {
	var r []*signed
	for _, depth := range []int{0, 1, 2} {
		seed := seedFor("xtest")
		pk, err := protocol.MLDSA87KeyFromSeed(seed)
		require.NoError(t, err)
		inner := &protocol.MLDSA87Signature{
			PublicKey:     pk,
			Signer:        protocol.AccountUrl("alice", "book", "1"),
			SignerVersion: 1,
			Timestamp:     1,
		}
		var outer protocol.UserSignature = inner
		for i := 0; i < depth; i++ {
			outer = &protocol.DelegatedSignature{Signature: outer, Delegator: protocol.AccountUrl("d"+string(rune('a'+i)), "book", "1")}
		}
		txn := new(protocol.Transaction)
		txn.Header.Principal = protocol.AccountUrl("alice", "tokens")
		txn.Header.Initiator = [32]byte(outer.Metadata().Hash())
		txn.Body = &protocol.SendTokens{To: []*protocol.TokenRecipient{{Url: protocol.AccountUrl("bob", "tokens"), Amount: *big.NewInt(1)}}}
		inner.TransactionHash = [32]byte(txn.GetHash())
		name := "undelegated"
		if depth > 0 {
			name = "delegated " + string(rune('0'+depth))
		}
		r = append(r, &signed{name, seed, inner, outer, txn})
	}
	return r
}

// A CIRCL signature made by the protocol verifies with crypto/mldsa for M
// under the context, and for nothing else.
func TestCIRCLToGo(t *testing.T) {
	ctx := string(protocol.MLDSA87Context())
	for _, c := range cases(t) {
		t.Run(c.name, func(t *testing.T) {
			var md []byte
			if _, ok := c.outer.(*protocol.DelegatedSignature); ok {
				md = c.outer.Metadata().Hash()
			}
			require.NoError(t, protocol.SignMLDSA87(c.inner, c.seed, md, c.txn.GetHash()))
			require.True(t, protocol.VerifyUserSignature(c.outer, c.txn))

			m := c.m()
			require.True(t, goVerify(c.inner.PublicKey, m, c.inner.Signature, ctx))
			requireOnlyM(t, c, c.inner.Signature, goVerify)
		})
	}
}

// A crypto/mldsa signature of M under the context, hedged or deterministic,
// verifies through the protocol (CIRCL); one of any other message or under any
// other context does not.
func TestGoToCIRCL(t *testing.T) {
	ctx := string(protocol.MLDSA87Context())
	for _, c := range cases(t) {
		t.Run(c.name, func(t *testing.T) {
			sk := goKey(t, c.seed)
			m := c.m()

			hedged, err := sk.Sign(nil, m, &mldsa.Options{Context: ctx})
			require.NoError(t, err)
			c.inner.Signature = hedged
			require.True(t, protocol.VerifyUserSignature(c.outer, c.txn))
			require.NoError(t, protocol.CheckUserSignatureStructure(c.outer))

			det, err := sk.SignDeterministic(m, &mldsa.Options{Context: ctx})
			require.NoError(t, err)
			c.inner.Signature = det
			require.True(t, protocol.VerifyUserSignature(c.outer, c.txn))

			// Deterministic signing gives the same bytes in both libraries
			_, csk := mldsa87.NewKeyFromSeed((*[32]byte)(c.seed))
			cdet := make([]byte, mldsa87.SignatureSize)
			require.NoError(t, mldsa87.SignTo(csk, m, protocol.MLDSA87Context(), false, cdet))
			require.Equal(t, det, cdet)

			circlVerify := func(pk, m, sig []byte, ctx string) bool {
				k := new(mldsa87.PublicKey)
				if k.UnmarshalBinary(pk) != nil {
					return false
				}
				return mldsa87.Verify(k, m, []byte(ctx), sig)
			}
			requireOnlyM(t, c, hedged, circlVerify)

			// Signed with crypto/mldsa over other messages and contexts: the
			// protocol rejects each
			for name, w := range wrongInputs(c) {
				sig, err := sk.Sign(nil, w.m, &mldsa.Options{Context: w.ctx})
				require.NoError(t, err)
				c.inner.Signature = sig
				require.False(t, protocol.VerifyUserSignature(c.outer, c.txn), name)
			}
		})
	}
}

type input struct {
	m   []byte
	ctx string
}

func wrongInputs(c *signed) map[string]input {
	m := c.m()
	ctx := string(protocol.MLDSA87Context())
	mp := append([]byte{0x00, byte(len(ctx))}, ctx...)
	mp = append(mp, m...)
	inner := sha256.Sum256(append(append([]byte{}, c.inner.Metadata().Hash()...), c.txn.GetHash()...))
	r := map[string]input{
		"empty context":             {m, ""},
		"context accumulate/sig/v2": {m, "accumulate/sig/v2"},
		"H_md || H_tx":              {append(append([]byte{}, c.outer.Metadata().Hash()...), c.txn.GetHash()...), ctx},
		"prefixed M'":               {mp, ctx},
		"prefixed M', no context":   {mp, ""},
	}
	if _, ok := c.outer.(*protocol.DelegatedSignature); ok {
		r["inner metadata"] = input{inner[:], ctx}
	}
	return r
}

// requireOnlyM checks that sig verifies for M under the context and not for
// any wrong input, and that malformed copies of it do not verify.
func requireOnlyM(t *testing.T, c *signed, sig []byte, verify func(pk, m, sig []byte, ctx string) bool) {
	t.Helper()
	m := c.m()
	ctx := string(protocol.MLDSA87Context())
	pk := c.inner.PublicKey
	require.True(t, verify(pk, m, sig, ctx))
	for name, w := range wrongInputs(c) {
		require.False(t, verify(pk, w.m, sig, w.ctx), name)
	}

	mutated := append([]byte{}, sig...)
	mutated[100] ^= 1
	require.False(t, verify(pk, m, mutated, ctx), "mutated")
	require.False(t, verify(pk, m, sig[:len(sig)-1], ctx), "truncated")
	require.False(t, verify(pk, m, append(append([]byte{}, sig...), 0), ctx), "extended")
	require.False(t, verify(pk[:len(pk)-1], m, sig, ctx), "short public key")
	badPK := append([]byte{}, pk...)
	badPK[0] ^= 1
	require.False(t, verify(badPK, m, sig, ctx), "mutated public key")
}

// The published protocol vectors verify with crypto/mldsa, and crypto/mldsa
// reproduces their deterministic signatures.
func TestProtocolVectors(t *testing.T) {
	b, err := os.ReadFile("../../protocol/testdata/mldsa87-vectors.json")
	require.NoError(t, err)
	var v struct {
		Seed      string `json:"seed"`
		PublicKey string `json:"publicKey"`
		Context   string `json:"context"`
		Cases     []struct {
			Name            string `json:"name"`
			Transaction     string `json:"transaction"`
			SigningHash     string `json:"signingHash"`
			Signature       string `json:"signature"`
			SignatureBinary string `json:"signatureBinary"`
		} `json:"cases"`
	}
	require.NoError(t, json.Unmarshal(b, &v))
	unhex := func(s string) []byte {
		b, err := hex.DecodeString(s)
		require.NoError(t, err)
		return b
	}
	sk := goKey(t, unhex(v.Seed))
	require.Equal(t, unhex(v.PublicKey), sk.PublicKey().Bytes())
	require.NotEmpty(t, v.Cases)
	for _, c := range v.Cases {
		t.Run(c.Name, func(t *testing.T) {
			m := unhex(c.SigningHash)
			sig := unhex(c.Signature)
			require.True(t, goVerify(unhex(v.PublicKey), m, sig, v.Context))
			det, err := sk.SignDeterministic(m, &mldsa.Options{Context: v.Context})
			require.NoError(t, err)
			require.Equal(t, sig, det)

			// M is what the protocol computes for the published encodings
			txn := new(protocol.Transaction)
			require.NoError(t, txn.UnmarshalBinary(unhex(c.Transaction)))
			s, err := protocol.UnmarshalSignature(unhex(c.SignatureBinary))
			require.NoError(t, err)
			got := sha256.Sum256(append(append([]byte{}, s.Metadata().Hash()...), txn.GetHash()...))
			require.Equal(t, m, got[:])
		})
	}
}
