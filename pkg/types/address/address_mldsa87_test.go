// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package address

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

func TestMLDSA87Address(t *testing.T) {
	const (
		ac4  = "AC42jWw3iqvdCqg11QTLFK9qdgABjknGUnLuX2sLiJMokWcAdK2DD"
		as4  = "AS42jWw3iqvdCqg11QTLFK9qdgABjknGUnLuX2sLiJMokWc9mF2eT"
		hash = "e43be90e349210456662d8b8bdc9cc9e5e46ccb07f2129e7b57a8195e5e916d5"
	)
	b, err := hex.DecodeString(hash)
	require.NoError(t, err)

	t.Run("AC4", func(t *testing.T) {
		require.Equal(t, ac4, FormatAC4(b))
		require.Equal(t, ac4, (&PublicKeyHash{Type: protocol.SignatureTypeMLDSA87, Hash: b}).String())

		addr, err := Parse(ac4)
		require.NoError(t, err)
		require.Equal(t, protocol.SignatureTypeMLDSA87, addr.GetType())
		h, ok := addr.GetPublicKeyHash()
		require.True(t, ok)
		require.Equal(t, b, h)
		require.Equal(t, ac4, addr.String())
	})

	t.Run("AS4", func(t *testing.T) {
		require.Equal(t, as4, FormatAS4(b))

		addr, err := Parse(as4)
		require.NoError(t, err)
		require.Equal(t, protocol.SignatureTypeMLDSA87, addr.GetType())
		sk, ok := addr.GetPrivateKey()
		require.True(t, ok)
		require.Equal(t, b, sk, "the private key is the 32-byte seed")
		require.Equal(t, as4, addr.String())

		// The public key is derived from the seed
		pk, ok := addr.GetPublicKey()
		require.True(t, ok)
		want, err := protocol.MLDSA87KeyFromSeed(b)
		require.NoError(t, err)
		require.Equal(t, want, pk)
		require.Len(t, pk, protocol.MLDSA87PublicKeySize)

		// The key hash is SHA-256 of the public key, and the public key
		// formats as its AC4 address
		kh, ok := addr.GetPublicKeyHash()
		require.True(t, ok)
		h := sha256.Sum256(pk)
		require.Equal(t, h[:], kh)
		require.Equal(t, FormatAC4(h[:]), (&PublicKey{Type: protocol.SignatureTypeMLDSA87, Key: pk}).String())
	})

	t.Run("FromPrivateKeyBytes", func(t *testing.T) {
		addr, err := FromPrivateKeyBytes(b, protocol.SignatureTypeMLDSA87)
		require.NoError(t, err)
		require.Equal(t, as4, addr.String())

		addr2, err := FromMLDSA87Seed(b)
		require.NoError(t, err)
		require.Equal(t, addr, addr2)

		_, err = FromPrivateKeyBytes(b[:31], protocol.SignatureTypeMLDSA87)
		require.Error(t, err)
		_, err = FromPrivateKeyBytes(append(b, b...), protocol.SignatureTypeMLDSA87)
		require.Error(t, err)
	})

	t.Run("Invalid", func(t *testing.T) {
		// A 64-byte AS4 payload is rejected
		_, err := Parse(format2(append(b, b...), "AS4"))
		require.Error(t, err)

		// A bad checksum is rejected
		_, err = Parse(ac4[:len(ac4)-1] + "E")
		require.Error(t, err)
	})
}
