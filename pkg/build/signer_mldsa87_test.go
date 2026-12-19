// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package build

import (
	"crypto/sha256"
	"testing"

	"github.com/cloudflare/circl/sign/mldsa/mldsa87"
	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/address"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// mldsaTestSigner is an external ML-DSA-87 signer that can misbehave.
type mldsaTestSigner struct {
	sk      *mldsa87.PrivateKey
	addr    address.Address
	context []byte
	corrupt bool
}

func (s *mldsaTestSigner) Address() address.Address { return s.addr }

func (s *mldsaTestSigner) Sign(m []byte) ([]byte, error) {
	out := make([]byte, protocol.MLDSA87SignatureSize)
	err := mldsa87.SignTo(s.sk, m, s.context, true, out)
	if s.corrupt {
		out[10] ^= 1
	}
	return out, err
}

func newMLDSATestSigner(t *testing.T, seedName string) *mldsaTestSigner {
	seed := sha256.Sum256([]byte(seedName))
	_, sk := mldsa87.NewKeyFromSeed((*[32]byte)(seed[:]))
	addr, err := address.FromMLDSA87Seed(seed[:])
	require.NoError(t, err)
	return &mldsaTestSigner{sk: sk, addr: addr, context: protocol.MLDSA87Context()}
}

func TestSignerMLDSA87ChecksOutput(t *testing.T) {
	txn := &protocol.Transaction{Header: protocol.TransactionHeader{Principal: protocol.AccountUrl("alice", "tokens")}, Body: &protocol.BurnTokens{}}
	txnHash := txn.GetHash()
	newSig := func() *protocol.MLDSA87Signature {
		return &protocol.MLDSA87Signature{Signer: protocol.AccountUrl("alice", "book", "1"), SignerVersion: 1, Timestamp: 1}
	}

	t.Run("Valid", func(t *testing.T) {
		s := newMLDSATestSigner(t, "a")
		sig := newSig()
		shim := signerShim{s}
		require.NoError(t, shim.SetPublicKey(sig))
		require.NoError(t, shim.Sign(sig, nil, txnHash))
		sig.TransactionHash = *(*[32]byte)(txnHash)
		require.True(t, sig.Verify(nil, txn))
	})

	t.Run("Wrong key", func(t *testing.T) {
		s := newMLDSATestSigner(t, "a")
		other := newMLDSATestSigner(t, "b")
		sig := newSig()
		sig.PublicKey, _ = other.addr.GetPublicKey()
		require.Error(t, signerShim{s}.Sign(sig, nil, txnHash))
		require.Nil(t, sig.Signature)
	})

	t.Run("Wrong context", func(t *testing.T) {
		s := newMLDSATestSigner(t, "a")
		s.context = []byte("other/context")
		sig := newSig()
		shim := signerShim{s}
		require.NoError(t, shim.SetPublicKey(sig))
		require.Error(t, shim.Sign(sig, nil, txnHash))
		require.Nil(t, sig.Signature)
	})

	t.Run("Corrupted output", func(t *testing.T) {
		s := newMLDSATestSigner(t, "a")
		s.corrupt = true
		sig := newSig()
		shim := signerShim{s}
		require.NoError(t, shim.SetPublicKey(sig))
		require.Error(t, shim.Sign(sig, nil, txnHash))
		require.Nil(t, sig.Signature)
	})
}
