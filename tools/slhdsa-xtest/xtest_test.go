// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package xtest

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"math/big"
	"os"
	"testing"

	"github.com/cloudflare/circl/sign/slhdsa"
	"github.com/stretchr/testify/require"
	tob "github.com/trailofbits/go-slh-dsa/slh_dsa"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

func keyFor(t *testing.T, name string) []byte {
	var seeds []byte
	for _, part := range []string{"sk.seed", "sk.prf", "pk.seed"} {
		h := sha256.Sum256([]byte(name + "/" + part))
		seeds = append(seeds, h[:]...)
	}
	sk, err := protocol.SLHDSAShake256sKeyFromSeeds(seeds)
	require.NoError(t, err)
	return sk
}

func tobKey(t *testing.T, sk []byte) tob.SecretKey {
	k, err := tob.LoadSecretKey(tob.SlhDsaShake_256s(), sk)
	require.NoError(t, err)
	return k
}

func circlVerify(pk, m, sig, ctx []byte) bool {
	k := &slhdsa.PublicKey{ID: slhdsa.SHAKE_256s}
	if k.UnmarshalBinary(pk) != nil {
		return false
	}
	return slhdsa.Verify(k, slhdsa.NewMessage(m), sig, ctx)
}

func TestParameters(t *testing.T) {
	p := tob.SlhDsaShake_256s()
	require.Equal(t, uint8(32), p.N)
	require.Equal(t, protocol.SLHDSAShake256sPublicKeySize, 2*int(p.N))
	require.Equal(t, protocol.SLHDSAShake256sPrivateKeySize, 4*int(p.N))
	sigLen := int(p.N) + int(p.K)*(1+int(p.A))*int(p.N) + (int(p.H)+int(p.D)*int(p.GetWOTSLen()))*int(p.N)
	require.Equal(t, protocol.SLHDSAShake256sSignatureSize, sigLen)
	require.Equal(t, []uint8{64, 8, 8, 14, 22, 4, 47}, []uint8{p.H, p.D, p.Hp, p.A, p.K, p.Lgw, p.M})
}

// Both libraries derive the same public key from the 128-byte private key,
// and go-slh-dsa signatures with that key verify under the protocol's public
// key, which checks PK.root.
func TestKeys(t *testing.T) {
	sk := keyFor(t, "keys")
	pk, err := protocol.SLHDSAShake256sPublicKey(sk)
	require.NoError(t, err)
	k := tobKey(t, sk)
	require.Equal(t, sk, k.Bytes())
	require.Equal(t, pk, k.Public().(*tob.PublicKey).Bytes())
}

type signed struct {
	name  string
	depth int
	sk    []byte
	inner *protocol.SLHDSAShake256sSignature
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
	sk := keyFor(t, "xtest")
	pk, err := protocol.SLHDSAShake256sPublicKey(sk)
	require.NoError(t, err)
	for _, depth := range []int{0, 1, 2} {
		inner := &protocol.SLHDSAShake256sSignature{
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
		r = append(r, &signed{name, depth, sk, inner, outer, txn})
	}
	return r
}

type input struct{ m, ctx []byte }

func wrongInputs(c *signed) map[string]input {
	m := c.m()
	ctx := protocol.SLHDSAContext()
	mp := append([]byte{0x00, byte(len(ctx))}, ctx...)
	mp = append(mp, m...)
	r := map[string]input{
		"empty context":                    {m, nil},
		"context accumulate/sig/v1":        {m, []byte("accumulate/sig/v1")},
		"context accumulate/sig/slhdsa/v2": {m, []byte("accumulate/sig/slhdsa/v2")},
		"H_md || H_tx":                     {append(append([]byte{}, c.outer.Metadata().Hash()...), c.txn.GetHash()...), ctx},
		"prefixed M'":                      {mp, ctx},
		"prefixed M', no context":          {mp, nil},
	}
	if c.depth > 0 {
		inner := sha256.Sum256(append(append([]byte{}, c.inner.Metadata().Hash()...), c.txn.GetHash()...))
		r["inner metadata"] = input{inner[:], ctx}
	}
	return r
}

// requireOnlyM checks that sig verifies for M under the context and not for
// any wrong input, and that malformed copies of it do not verify.
func requireOnlyM(t *testing.T, c *signed, sig []byte, verify func(pk, m, sig, ctx []byte) bool) {
	t.Helper()
	m := c.m()
	ctx := protocol.SLHDSAContext()
	pk := c.inner.PublicKey
	require.True(t, verify(pk, m, sig, ctx))
	for name, w := range wrongInputs(c) {
		require.False(t, verify(pk, w.m, sig, w.ctx), name)
	}

	for _, i := range []int{0, 100, 20000, len(sig) - 1} {
		mutated := bytes.Clone(sig)
		mutated[i] ^= 1
		require.False(t, verify(pk, m, mutated, ctx), "mutated at %d", i)
	}
	require.False(t, verify(pk, m, sig[:len(sig)-1], ctx), "truncated")
	require.False(t, verify(pk, m, append(bytes.Clone(sig), 0), ctx), "extended")
	require.False(t, verify(pk[:len(pk)-1], m, sig, ctx), "short public key")
	for _, i := range []int{0, 63} {
		badPK := bytes.Clone(pk)
		badPK[i] ^= 1
		require.False(t, verify(badPK, m, sig, ctx), "mutated public key at %d", i)
	}
}

// A signature made by the protocol (CIRCL, hedged) verifies with go-slh-dsa
// for M under the context, and for nothing else.
func TestCIRCLToSecond(t *testing.T) {
	for _, c := range cases(t) {
		t.Run(c.name, func(t *testing.T) {
			var md []byte
			if c.depth > 0 {
				md = c.outer.Metadata().Hash()
			}
			require.NoError(t, protocol.SignSLHDSAShake256s(c.inner, c.sk, md, c.txn.GetHash()))
			require.True(t, protocol.VerifyUserSignature(c.outer, c.txn))
			requireOnlyM(t, c, c.inner.Signature, tobVerify)
			requireOnlyM(t, c, c.inner.Signature, circlVerify)
		})
	}
}

// A go-slh-dsa signature of M under the context, hedged or deterministic,
// verifies through the protocol (CIRCL); one of any other message or under
// any other context does not.
func TestSecondToCIRCL(t *testing.T) {
	for _, c := range cases(t) {
		t.Run(c.name, func(t *testing.T) {
			sk := tobKey(t, c.sk)
			m := c.m()

			hedged, err := tob.SLHSign(rand.Reader, m, protocol.SLHDSAContext(), sk)
			require.NoError(t, err)
			c.inner.Signature = hedged.Bytes()
			require.True(t, protocol.VerifyUserSignature(c.outer, c.txn))
			require.NoError(t, protocol.CheckUserSignatureStructure(c.outer))
			requireOnlyM(t, c, hedged.Bytes(), circlVerify)

			if c.depth > 1 {
				return // Signing is slow: the deterministic and wrong-input checks run for depths 0 and 1
			}

			// Deterministic signing gives the same bytes in both libraries
			det, err := tob.SLHSignDeterministic(m, protocol.SLHDSAContext(), sk)
			require.NoError(t, err)
			c.inner.Signature = det.Bytes()
			require.True(t, protocol.VerifyUserSignature(c.outer, c.txn))
			ck := &slhdsa.PrivateKey{ID: slhdsa.SHAKE_256s}
			require.NoError(t, ck.UnmarshalBinary(c.sk))
			cdet, err := slhdsa.SignDeterministic(ck, slhdsa.NewMessage(m), protocol.SLHDSAContext())
			require.NoError(t, err)
			require.Equal(t, det.Bytes(), cdet)

			// Signed with go-slh-dsa over other messages and contexts: the
			// protocol rejects each
			wrong := wrongInputs(c)
			if c.depth == 1 {
				wrong = map[string]input{"inner metadata": wrong["inner metadata"]}
			}
			for name, w := range wrong {
				sig, err := tob.SLHSign(rand.Reader, w.m, w.ctx, sk)
				require.NoError(t, err)
				c.inner.Signature = sig.Bytes()
				require.NoError(t, protocol.CheckUserSignatureStructure(c.outer))
				require.False(t, protocol.VerifyUserSignature(c.outer, c.txn), name)
			}
		})
	}
}

// The published protocol vectors verify with go-slh-dsa, and go-slh-dsa
// reproduces their deterministic signatures from the published private key.
func TestProtocolVectors(t *testing.T) {
	b, err := os.ReadFile("../../protocol/testdata/slhdsa-shake256s-vectors.json")
	require.NoError(t, err)
	var v struct {
		PrivateKey string `json:"privateKey"`
		PublicKey  string `json:"publicKey"`
		Context    string `json:"context"`
		Cases      []struct {
			Name            string `json:"name"`
			Transaction     string `json:"transaction"`
			SigningHash     string `json:"signingHash"`
			Signature       string `json:"signature"`
			SignatureBinary string `json:"signatureBinary"`
		} `json:"cases"`
	}
	require.NoError(t, json.Unmarshal(b, &v))
	sk := tobKey(t, unhex(t, v.PrivateKey))
	require.Equal(t, unhex(t, v.PublicKey), sk.Public().(*tob.PublicKey).Bytes())
	require.NotEmpty(t, v.Cases)
	for _, c := range v.Cases {
		t.Run(c.Name, func(t *testing.T) {
			m := unhex(t, c.SigningHash)
			sig := unhex(t, c.Signature)
			require.True(t, tobVerify(unhex(t, v.PublicKey), m, sig, []byte(v.Context)))
			det, err := tob.SLHSignDeterministic(m, []byte(v.Context), sk)
			require.NoError(t, err)
			require.Equal(t, sig, det.Bytes())

			// M is what the protocol computes for the published encodings
			txn := new(protocol.Transaction)
			require.NoError(t, txn.UnmarshalBinary(unhex(t, c.Transaction)))
			s, err := protocol.UnmarshalSignature(unhex(t, c.SignatureBinary))
			require.NoError(t, err)
			got := sha256.Sum256(append(append([]byte{}, s.Metadata().Hash()...), txn.GetHash()...))
			require.Equal(t, m, got[:])
		})
	}
}
