// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package signing_test

import (
	"bytes"
	"crypto/sha256"
	"math/big"
	"testing"

	"github.com/cloudflare/circl/sign/slhdsa"
	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/pkg/build"
	"gitlab.com/accumulatenetwork/accumulate/pkg/client/signing"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/address"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

func slhdsaKey(t *testing.T, name string) []byte {
	var seeds []byte
	for i := 0; i < 3; i++ {
		h := sha256.Sum256([]byte{byte(i)})
		h = sha256.Sum256(append(h[:], name...))
		seeds = append(seeds, h[:]...)
	}
	sk, err := protocol.SLHDSAShake256sKeyFromSeeds(seeds)
	require.NoError(t, err)
	return sk
}

func slhdsaBuilder(t *testing.T) *signing.Builder {
	return new(signing.Builder).
		SetType(protocol.SignatureTypeSLHDSAShake256s).
		SetUrl(protocol.AccountUrl("alice", "book", "1")).
		SetVersion(1).
		SetTimestamp(1).
		SetPrivateKey(slhdsaKey(t, "builder"))
}

func TestBuilderSLHDSAShake256s(t *testing.T) {
	t.Run("Default mode initiates with a simple hash", func(t *testing.T) {
		b := slhdsaBuilder(t)
		require.Equal(t, signing.InitWithDefault, b.InitMode)
		txn := mldsa87Txn()
		sig, err := b.Initiate(txn)
		require.NoError(t, err)
		require.IsType(t, (*protocol.SLHDSAShake256sSignature)(nil), sig)
		require.Equal(t, sig.Metadata().Hash(), txn.Header.Initiator[:])
		require.True(t, protocol.VerifyUserSignature(sig.(protocol.UserSignature), txn))
		ok, merkle := protocol.SignatureDidInitiate(sig, txn.Header.Initiator[:], nil)
		require.True(t, ok)
		require.False(t, merkle)
	})

	t.Run("Explicit Merkle request fails", func(t *testing.T) {
		b := slhdsaBuilder(t).UseMerkleHash() //nolint:staticcheck // Testing the deprecated mode
		txn := mldsa87Txn()
		_, err := b.Initiate(txn)
		require.ErrorContains(t, err, "cannot initiate with a Merkle hash")
		require.Zero(t, txn.Header.Initiator, "the initiator was set")

		b = slhdsaBuilder(t)
		b.InitMode = signing.InitWithMerkleHash //nolint:staticcheck // Testing the deprecated mode
		_, err = b.Initiate(mldsa87Txn())
		require.ErrorContains(t, err, "cannot initiate with a Merkle hash")

		// Switching back to the simple hash succeeds
		_, err = b.UseSimpleHash().Initiate(mldsa87Txn())
		require.NoError(t, err)
	})

	t.Run("Delegated", func(t *testing.T) {
		b := slhdsaBuilder(t)
		b.AddDelegator(protocol.AccountUrl("bob", "book", "1"))
		b.AddDelegator(protocol.AccountUrl("carol", "book", "1"))
		txn := mldsa87Txn()
		sig, err := b.Initiate(txn)
		require.NoError(t, err)
		require.IsType(t, (*protocol.DelegatedSignature)(nil), sig)
		require.Equal(t, sig.Metadata().Hash(), txn.Header.Initiator[:])
		require.True(t, protocol.VerifyUserSignature(sig.(protocol.UserSignature), txn))
		require.NoError(t, protocol.CheckUserSignatureStructure(sig))
	})

	t.Run("Secondary signature is hedged", func(t *testing.T) {
		txn := mldsa87Txn()
		txn.Header.Initiator = [32]byte{1}
		b := slhdsaBuilder(t)
		s1, err := b.Sign(txn.GetHash())
		require.NoError(t, err)
		s2, err := b.Sign(txn.GetHash())
		require.NoError(t, err)
		require.NotEqual(t, s1.(*protocol.SLHDSAShake256sSignature).Signature, s2.(*protocol.SLHDSAShake256sSignature).Signature)
		require.True(t, protocol.VerifyUserSignature(s1.(protocol.UserSignature), txn))
		require.True(t, protocol.VerifyUserSignature(s2.(protocol.UserSignature), txn))
	})

	t.Run("Import", func(t *testing.T) {
		sig := &protocol.SLHDSAShake256sSignature{Signer: protocol.AccountUrl("alice", "book", "1"), SignerVersion: 1, Timestamp: 7, Memo: "m"}
		b, err := new(signing.Builder).Import(&protocol.DelegatedSignature{Signature: sig, Delegator: protocol.AccountUrl("bob", "book", "1")})
		require.NoError(t, err)
		require.Equal(t, protocol.SignatureTypeSLHDSAShake256s, b.Type)
		require.Equal(t, protocol.AccountUrl("alice", "book", "1").String(), b.Url.String())
		require.Equal(t, uint64(1), b.Version)
		require.Equal(t, "m", b.Memo)
		require.Len(t, b.Delegators, 1)
	})

	t.Run("Bad key", func(t *testing.T) {
		for _, n := range []int{32, 64, 127} {
			_, err := slhdsaBuilder(t).SetPrivateKey(make([]byte, n)).Initiate(mldsa87Txn())
			require.Error(t, err, "%d bytes", n)
		}
		bad := slhdsaKey(t, "builder")
		bad[100] ^= 1
		_, err := slhdsaBuilder(t).SetPrivateKey(bad).Initiate(mldsa87Txn())
		require.Error(t, err, "PK.root mismatch")
	})
}

func TestBuildSLHDSAShake256s(t *testing.T) {
	sk := slhdsaKey(t, "build")
	key, err := address.FromSLHDSAShake256sPrivateKey(sk)
	require.NoError(t, err)
	signer := url.MustParse("acc://alice.acme/book/1")
	body := func() *protocol.SendTokens {
		return &protocol.SendTokens{To: []*protocol.TokenRecipient{{Url: protocol.AccountUrl("bob", "tokens"), Amount: *big.NewInt(1)}}}
	}

	t.Run("Initiate", func(t *testing.T) {
		env, err := build.Transaction().For(protocol.AccountUrl("alice", "tokens")).Body(body()).
			SignWith(signer).Version(1).Timestamp(1).PrivateKey(key).
			Done()
		require.NoError(t, err)
		sig := env.Signatures[0]
		require.Equal(t, protocol.SignatureTypeSLHDSAShake256s, sig.Type())
		require.Equal(t, sig.Metadata().Hash(), env.Transaction[0].Header.Initiator[:])
		require.True(t, protocol.VerifyUserSignature(sig.(protocol.UserSignature), env.Transaction[0]))
	})

	t.Run("AS5 string", func(t *testing.T) {
		env, err := build.Transaction().For(protocol.AccountUrl("alice", "tokens")).Body(body()).
			SignWith(signer).Version(1).Timestamp(1).PrivateKey(key.String()).
			Done()
		require.NoError(t, err)
		require.Equal(t, protocol.SignatureTypeSLHDSAShake256s, env.Signatures[0].Type())
	})

	t.Run("External signer", func(t *testing.T) {
		// A build.Signer that holds the key itself signs the 32-byte hash
		// under the SLH-DSA context
		ext := slhdsaExternalSigner{t: t, sk: sk, pk: sk[64:]}
		env, err := build.Transaction().For(protocol.AccountUrl("alice", "tokens")).Body(body()).
			SignWith(signer).Version(1).Timestamp(1).Signer(ext).
			Done()
		require.NoError(t, err)
		sig := env.Signatures[0]
		require.IsType(t, (*protocol.SLHDSAShake256sSignature)(nil), sig)
		require.Equal(t, sig.Metadata().Hash(), env.Transaction[0].Header.Initiator[:])
		require.True(t, protocol.VerifyUserSignature(sig.(protocol.UserSignature), env.Transaction[0]))
	})

	t.Run("External signer output is checked", func(t *testing.T) {
		for name, out := range map[string][]byte{
			"empty":         {},
			"short":         make([]byte, protocol.SLHDSAShake256sSignatureSize-1),
			"unverifiable":  make([]byte, protocol.SLHDSAShake256sSignatureSize),
			"MLDSA87 sized": make([]byte, protocol.MLDSA87SignatureSize),
		} {
			ext := slhdsaExternalSigner{t: t, sk: sk, pk: sk[64:], out: out}
			_, err := build.Transaction().For(protocol.AccountUrl("alice", "tokens")).Body(body()).
				SignWith(signer).Version(1).Timestamp(1).Signer(ext).
				Done()
			require.Error(t, err, name)
		}
	})

	t.Run("Explicit Merkle request fails", func(t *testing.T) {
		b := build.Transaction().For(protocol.AccountUrl("alice", "tokens")).Body(body()).
			SignWith(signer).Version(1).Timestamp(1).PrivateKey(key)
		b.InitMerkle = true //nolint:staticcheck // SA1019: deliberately tests that the Merkle initiator is refused
		_, err := b.Done()
		require.Error(t, err)
	})
}

// slhdsaExternalSigner is a [build.Signer] that keeps an SLH-DSA-SHAKE-256s
// key, or returns a fixed output.
type slhdsaExternalSigner struct {
	t      *testing.T
	sk, pk []byte
	out    []byte
}

func (s slhdsaExternalSigner) Address() address.Address {
	return &address.PublicKey{Type: protocol.SignatureTypeSLHDSAShake256s, Key: s.pk}
}

func (s slhdsaExternalSigner) Sign(message []byte) ([]byte, error) {
	if s.out != nil {
		return s.out, nil
	}
	sk := &slhdsa.PrivateKey{ID: slhdsa.SHAKE_256s}
	require.NoError(s.t, sk.UnmarshalBinary(s.sk))
	return slhdsa.SignRandomized(sk, bytes.NewReader(make([]byte, 32)), slhdsa.NewMessage(message), protocol.SLHDSAContext())
}
