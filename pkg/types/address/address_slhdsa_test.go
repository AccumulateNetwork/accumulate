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

func TestSLHDSAShake256sAddress(t *testing.T) {
	const (
		ac5  = "AC52jWw3iqvdCqg11QTLFK9qdgABjknGUnLuX2sLiJMokWc9abWCi"
		hash = "e43be90e349210456662d8b8bdc9cc9e5e46ccb07f2129e7b57a8195e5e916d5"
	)
	b, err := hex.DecodeString(hash)
	require.NoError(t, err)

	// The private key generated from the seeds 00 01 ... 5f
	seeds := make([]byte, 96)
	for i := range seeds {
		seeds[i] = byte(i)
	}
	sk, err := protocol.SLHDSAShake256sKeyFromSeeds(seeds)
	require.NoError(t, err)
	require.Len(t, sk, protocol.SLHDSAShake256sPrivateKeySize)

	t.Run("AC5", func(t *testing.T) {
		require.Equal(t, ac5, FormatAC5(b))
		require.Equal(t, ac5, (&PublicKeyHash{Type: protocol.SignatureTypeSLHDSAShake256s, Hash: b}).String())

		addr, err := Parse(ac5)
		require.NoError(t, err)
		require.Equal(t, protocol.SignatureTypeSLHDSAShake256s, addr.GetType())
		h, ok := addr.GetPublicKeyHash()
		require.True(t, ok)
		require.Equal(t, b, h)
		require.Equal(t, ac5, addr.String())
	})

	t.Run("AS5", func(t *testing.T) {
		as5 := FormatAS5(sk)
		require.Equal(t, "AS5", as5[:3])

		addr, err := Parse(as5)
		require.NoError(t, err)
		require.Equal(t, protocol.SignatureTypeSLHDSAShake256s, addr.GetType())
		got, ok := addr.GetPrivateKey()
		require.True(t, ok)
		require.Equal(t, sk, got, "the private key is the 128-byte FIPS 205 encoding")
		require.Equal(t, as5, addr.String())

		// The public key is the last 64 bytes, PK.seed || PK.root
		pk, ok := addr.GetPublicKey()
		require.True(t, ok)
		want, err := protocol.SLHDSAShake256sPublicKey(sk)
		require.NoError(t, err)
		require.Equal(t, want, pk)
		require.Equal(t, sk[64:], pk)
		require.Equal(t, seeds[64:], pk[:32])
		require.Len(t, pk, protocol.SLHDSAShake256sPublicKeySize)

		// The key hash is SHA-256 of the public key, and the public key
		// formats as its AC5 address
		kh, ok := addr.GetPublicKeyHash()
		require.True(t, ok)
		h := sha256.Sum256(pk)
		require.Equal(t, h[:], kh)
		require.Equal(t, FormatAC5(h[:]), (&PublicKey{Type: protocol.SignatureTypeSLHDSAShake256s, Key: pk}).String())
		require.Equal(t, FormatAC5(h[:]), addr.(*PrivateKey).PublicKey.String())
	})

	t.Run("FromPrivateKeyBytes", func(t *testing.T) {
		addr, err := FromPrivateKeyBytes(sk, protocol.SignatureTypeSLHDSAShake256s)
		require.NoError(t, err)
		require.Equal(t, FormatAS5(sk), addr.String())

		addr2, err := FromSLHDSAShake256sPrivateKey(sk)
		require.NoError(t, err)
		require.Equal(t, addr, addr2)

		addr3, err := FromSLHDSAShake256sSeeds(seeds)
		require.NoError(t, err)
		require.Equal(t, addr, addr3)

		_, err = FromPrivateKeyBytes(sk[:127], protocol.SignatureTypeSLHDSAShake256s)
		require.Error(t, err)
		_, err = FromPrivateKeyBytes(append(sk, 0), protocol.SignatureTypeSLHDSAShake256s)
		require.Error(t, err)
		_, err = FromSLHDSAShake256sSeeds(seeds[:95])
		require.Error(t, err)
	})

	t.Run("Invalid", func(t *testing.T) {
		// A 32-byte or 96-byte AS5 payload is rejected
		_, err := Parse(format2(b, "AS5"))
		require.Error(t, err)
		_, err = Parse(format2(seeds, "AS5"))
		require.Error(t, err)

		// A private key whose PK.root does not match its seeds is rejected
		bad := append([]byte{}, sk...)
		bad[127] ^= 1
		_, err = Parse(format2(bad, "AS5"))
		require.Error(t, err)

		// A bad checksum is rejected
		_, err = Parse(ac5[:len(ac5)-1] + "E")
		require.Error(t, err)
	})
}
