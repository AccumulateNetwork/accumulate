// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package signing_test

import (
	"crypto/ed25519"
	"crypto/sha256"
	"math/big"
	"testing"

	"github.com/cloudflare/circl/sign/mldsa/mldsa87"
	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/pkg/build"
	"gitlab.com/accumulatenetwork/accumulate/pkg/client/signing"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/address"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

func mldsa87Txn() *protocol.Transaction {
	txn := new(protocol.Transaction)
	txn.Header.Principal = protocol.AccountUrl("alice", "tokens")
	txn.Body = &protocol.SendTokens{To: []*protocol.TokenRecipient{{Url: protocol.AccountUrl("bob", "tokens"), Amount: *big.NewInt(1)}}}
	return txn
}

func mldsa87Builder(t *testing.T) *signing.Builder {
	seed := sha256.Sum256([]byte(t.Name()))
	b := new(signing.Builder).
		SetType(protocol.SignatureTypeMLDSA87).
		SetUrl(protocol.AccountUrl("alice", "book", "1")).
		SetVersion(1).
		SetTimestamp(1).
		SetPrivateKey(seed[:])
	return b
}

func TestBuilderMLDSA87(t *testing.T) {
	t.Run("Default mode initiates with a simple hash", func(t *testing.T) {
		b := mldsa87Builder(t)
		require.Equal(t, signing.InitWithDefault, b.InitMode)
		txn := mldsa87Txn()
		sig, err := b.Initiate(txn)
		require.NoError(t, err)
		require.IsType(t, (*protocol.MLDSA87Signature)(nil), sig)
		require.Equal(t, sig.Metadata().Hash(), txn.Header.Initiator[:])
		require.True(t, protocol.VerifyUserSignature(sig.(protocol.UserSignature), txn))
		ok, merkle := protocol.SignatureDidInitiate(sig, txn.Header.Initiator[:], nil)
		require.True(t, ok)
		require.False(t, merkle)
	})

	t.Run("Explicit Merkle request fails", func(t *testing.T) {
		b := mldsa87Builder(t).UseMerkleHash() //nolint:staticcheck // Testing the deprecated mode
		_, err := b.Initiate(mldsa87Txn())
		require.ErrorContains(t, err, "cannot initiate with a Merkle hash")

		// Switching back to the simple hash succeeds
		_, err = b.UseSimpleHash().Initiate(mldsa87Txn())
		require.NoError(t, err)
	})

	t.Run("Explicit Merkle request through the field fails", func(t *testing.T) {
		b := mldsa87Builder(t)
		b.InitMode = signing.InitWithMerkleHash //nolint:staticcheck // Testing the deprecated mode
		txn := mldsa87Txn()
		_, err := b.Initiate(txn)
		require.ErrorContains(t, err, "cannot initiate with a Merkle hash")
		require.Zero(t, txn.Header.Initiator, "the initiator was set")

		seed := sha256.Sum256([]byte(t.Name()))
		lit := &signing.Builder{
			InitMode: signing.InitWithMerkleHash, //nolint:staticcheck // Testing the deprecated mode
			Type:     protocol.SignatureTypeMLDSA87,
			Url:      protocol.AccountUrl("alice", "book", "1"),
			Version:  1,
		}
		lit.SetTimestamp(1).SetPrivateKey(seed[:])
		_, err = lit.Initiate(mldsa87Txn())
		require.ErrorContains(t, err, "cannot initiate with a Merkle hash")

		b.InitMode = signing.InitWithSimpleHash
		_, err = b.Initiate(mldsa87Txn())
		require.NoError(t, err)
	})

	t.Run("Delegated", func(t *testing.T) {
		b := mldsa87Builder(t)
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
		b := mldsa87Builder(t)
		s1, err := b.Sign(txn.GetHash())
		require.NoError(t, err)
		s2, err := b.Sign(txn.GetHash())
		require.NoError(t, err)
		require.NotEqual(t, s1.(*protocol.MLDSA87Signature).Signature, s2.(*protocol.MLDSA87Signature).Signature)
		require.True(t, protocol.VerifyUserSignature(s1.(protocol.UserSignature), txn))
		require.True(t, protocol.VerifyUserSignature(s2.(protocol.UserSignature), txn))
	})

	t.Run("Import", func(t *testing.T) {
		txn := mldsa87Txn()
		sig, err := mldsa87Builder(t).Initiate(txn)
		require.NoError(t, err)
		b, err := new(signing.Builder).Import(sig)
		require.NoError(t, err)
		require.Equal(t, protocol.SignatureTypeMLDSA87, b.Type)
		require.Equal(t, protocol.AccountUrl("alice", "book", "1").String(), b.Url.String())
		require.Equal(t, uint64(1), b.Version)
	})

	t.Run("Bad seed", func(t *testing.T) {
		b := mldsa87Builder(t).SetPrivateKey(make([]byte, 64))
		_, err := b.Initiate(mldsa87Txn())
		require.Error(t, err)
	})
}

// The default and explicit modes for a classical signature are unchanged:
// the default and an explicit Merkle request initiate with a Merkle hash.
func TestBuilderInitModeEd25519(t *testing.T) {
	seed := sha256.Sum256([]byte(t.Name()))
	for _, c := range []struct {
		name   string
		mode   signing.InitHashMode
		merkle bool
	}{
		{"default", signing.InitWithDefault, true},
		{"simple", signing.InitWithSimpleHash, false},
		{"Merkle", signing.InitWithMerkleHash, true}, //nolint:staticcheck // Testing the deprecated mode
	} {
		t.Run(c.name, func(t *testing.T) {
			b := new(signing.Builder).
				SetType(protocol.SignatureTypeED25519).
				SetUrl(protocol.AccountUrl("alice", "book", "1")).
				SetVersion(1).
				SetTimestamp(1).
				SetPrivateKey(ed25519PrivateKey(seed[:]))
			b.InitMode = c.mode
			txn := mldsa87Txn()
			sig, err := b.Initiate(txn)
			require.NoError(t, err)
			ok, merkle := protocol.SignatureDidInitiate(sig, txn.Header.Initiator[:], nil)
			require.True(t, ok)
			require.Equal(t, c.merkle, merkle)
		})
	}
}

func TestBuildMLDSA87(t *testing.T) {
	seed := sha256.Sum256([]byte(t.Name()))
	key, err := address.FromMLDSA87Seed(seed[:])
	require.NoError(t, err)
	signer := url.MustParse("acc://alice.acme/book/1")

	t.Run("Initiate", func(t *testing.T) {
		env, err := build.Transaction().For(protocol.AccountUrl("alice", "tokens")).
			Body(&protocol.SendTokens{To: []*protocol.TokenRecipient{{Url: protocol.AccountUrl("bob", "tokens"), Amount: *big.NewInt(1)}}}).
			SignWith(signer).Version(1).Timestamp(1).PrivateKey(key).
			Done()
		require.NoError(t, err)
		sig := env.Signatures[0]
		require.Equal(t, protocol.SignatureTypeMLDSA87, sig.Type())
		require.Equal(t, sig.Metadata().Hash(), env.Transaction[0].Header.Initiator[:])
		require.True(t, protocol.VerifyUserSignature(sig.(protocol.UserSignature), env.Transaction[0]))
	})

	t.Run("AS4 string", func(t *testing.T) {
		env, err := build.Transaction().For(protocol.AccountUrl("alice", "tokens")).
			Body(&protocol.SendTokens{To: []*protocol.TokenRecipient{{Url: protocol.AccountUrl("bob", "tokens"), Amount: *big.NewInt(1)}}}).
			SignWith(signer).Version(1).Timestamp(1).PrivateKey(key.String()).
			Done()
		require.NoError(t, err)
		require.Equal(t, protocol.SignatureTypeMLDSA87, env.Signatures[0].Type())
	})

	t.Run("External signer", func(t *testing.T) {
		// A build.Signer that holds the key itself signs the 32-byte hash
		// under the MLDSA87 context
		pk, err := protocol.MLDSA87KeyFromSeed(seed[:])
		require.NoError(t, err)
		ext := mldsa87ExternalSigner{seed: seed[:], pk: pk}
		env, err := build.Transaction().For(protocol.AccountUrl("alice", "tokens")).
			Body(&protocol.SendTokens{To: []*protocol.TokenRecipient{{Url: protocol.AccountUrl("bob", "tokens"), Amount: *big.NewInt(1)}}}).
			SignWith(signer).Version(1).Timestamp(1).Signer(ext).
			Done()
		require.NoError(t, err)
		sig := env.Signatures[0]
		require.IsType(t, (*protocol.MLDSA87Signature)(nil), sig)
		require.Equal(t, sig.Metadata().Hash(), env.Transaction[0].Header.Initiator[:])
		require.True(t, protocol.VerifyUserSignature(sig.(protocol.UserSignature), env.Transaction[0]))
	})

	t.Run("Explicit Merkle request fails", func(t *testing.T) {
		b := build.Transaction().For(protocol.AccountUrl("alice", "tokens")).
			Body(&protocol.SendTokens{To: []*protocol.TokenRecipient{{Url: protocol.AccountUrl("bob", "tokens"), Amount: *big.NewInt(1)}}}).
			SignWith(signer).Version(1).Timestamp(1).PrivateKey(key)
		b.InitMerkle = true //nolint:staticcheck // SA1019: deliberately testing that the deprecated Merkle initiator is rejected for MLDSA87
		_, err := b.Done()
		require.Error(t, err)
	})
}

func ed25519PrivateKey(seed []byte) []byte {
	return ed25519.NewKeyFromSeed(seed)
}

// mldsa87ExternalSigner is a [build.Signer] that keeps an ML-DSA-87 seed.
type mldsa87ExternalSigner struct{ seed, pk []byte }

func (s mldsa87ExternalSigner) Address() address.Address {
	return &address.PublicKey{Type: protocol.SignatureTypeMLDSA87, Key: s.pk}
}

func (s mldsa87ExternalSigner) Sign(message []byte) ([]byte, error) {
	_, sk := mldsa87.NewKeyFromSeed((*[mldsa87.SeedSize]byte)(s.seed))
	sig := make([]byte, mldsa87.SignatureSize)
	err := mldsa87.SignTo(sk, message, protocol.MLDSA87Context(), true, sig)
	return sig, err
}
