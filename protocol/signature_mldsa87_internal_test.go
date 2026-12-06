// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package protocol

import (
	"crypto/sha256"
	"testing"

	"github.com/stretchr/testify/require"
)

// The signing function releases only a signature that verifies under the
// signature's own public key: a public key that is not the signing key's is
// refused and the signature stays unset; an empty public key is set to the
// signing key's, unless a metadata hash computed without it is given.
func TestMLDSA87SigningPublicKeyCheck(t *testing.T) {
	txn := &Transaction{Header: TransactionHeader{Principal: AccountUrl("alice", "tokens")}, Body: &BurnTokens{}}
	txnHash := txn.GetHash()

	seed := sha256.Sum256([]byte(t.Name()))
	pk, err := MLDSA87KeyFromSeed(seed[:])
	require.NoError(t, err)
	otherSeed := sha256.Sum256([]byte("other"))
	otherMLPK, err := MLDSA87KeyFromSeed(otherSeed[:])
	require.NoError(t, err)
	newSig := func(key []byte) *MLDSA87Signature {
		return &MLDSA87Signature{PublicKey: key, Signer: AccountUrl("alice", "book", "1"), SignerVersion: 1, Timestamp: 1}
	}

	sig := newSig(otherMLPK)
	require.ErrorContains(t, SignMLDSA87(sig, seed[:], nil, txnHash), "the signature's public key is not the signing key's")
	require.Nil(t, sig.Signature)

	sig = newSig(nil)
	require.ErrorContains(t, SignMLDSA87(sig, seed[:], sig.Metadata().Hash(), txnHash), "the signature has no public key")
	require.Nil(t, sig.Signature)

	sig = newSig(nil)
	require.NoError(t, SignMLDSA87(sig, seed[:], nil, txnHash))
	require.Equal(t, pk, sig.PublicKey)
	sig.TransactionHash = *(*[32]byte)(txnHash)
	require.True(t, sig.Verify(nil, txn))

	sig = newSig(pk)
	require.NoError(t, SignMLDSA87(sig, seed[:], nil, txnHash))
	sig.TransactionHash = *(*[32]byte)(txnHash)
	require.True(t, sig.Verify(nil, txn))
}

// MLDSA87Context returns a fresh copy each time
func TestMLDSA87ContextIsCopy(t *testing.T) {
	c := MLDSA87Context()
	c[0] ^= 0xff
	require.Equal(t, "accumulate/sig/v1", string(MLDSA87Context()))
}
