// Copyright 2025 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package address

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rsa"
	"crypto/x509"
	"fmt"

	altcrypto "gitlab.com/accumulatenetwork/accumulate/pkg/crypto"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

func FromED25519PublicKey(key []byte) *PublicKey {
	if len(key) != ed25519.PublicKeySize {
		panic("invalid ed25519 public key")
	}
	return &PublicKey{
		Type: protocol.SignatureTypeED25519,
		Key:  key,
	}
}

func FromED25519PrivateKey(key []byte) *PrivateKey {
	switch len(key) {
	default:
		skt, err := x509.ParsePKCS8PrivateKey(key)
		if err != nil {
			panic(fmt.Errorf("invalid ed25519 key length: want 32 or 64, got %d", len(key)))
		}
		var ok bool
		key, ok = skt.(ed25519.PrivateKey)
		if !ok {
			panic("invalid ed25519 private key")
		}
	case ed25519.SeedSize:
		key = ed25519.NewKeyFromSeed(key)
	case ed25519.PrivateKeySize:
		// Ok
	}

	return &PrivateKey{
		PublicKey: *FromED25519PublicKey(key[32:]),
		Key:       key,
	}
}

func FromRSAPublicKey(key *rsa.PublicKey) *PublicKey {
	return &PublicKey{
		Type: protocol.SignatureTypeRsaSha256,
		Key:  x509.MarshalPKCS1PublicKey(key),
	}
}

func FromRSAPrivateKey(key *rsa.PrivateKey) *PrivateKey {
	return &PrivateKey{
		PublicKey: *FromRSAPublicKey(&key.PublicKey),
		Key:       x509.MarshalPKCS1PrivateKey(key),
	}
}

func FromEcdsaPublicKeyAsPKIX(key *ecdsa.PublicKey) *PublicKey {
	var err error
	publicKey := new(PublicKey)
	publicKey.Type = protocol.SignatureTypeEcdsaSha256
	publicKey.Key, err = x509.MarshalPKIXPublicKey(key)
	if err != nil {
		panic(err)
	}
	return publicKey
}

func FromEcdsaPrivateKey(key *ecdsa.PrivateKey) *PrivateKey {
	var err error
	priv := new(PrivateKey)
	priv.Type = protocol.SignatureTypeEcdsaSha256
	priv.Key, err = x509.MarshalECPrivateKey(key)
	if err != nil {
		panic(err)
	}
	priv.PublicKey.Type = protocol.SignatureTypeEcdsaSha256
	priv.PublicKey.Key, err = x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		panic(err)
	}
	return priv
}

func FromETHPrivateKey(key *ecdsa.PrivateKey) *PrivateKey {
	priv := new(PrivateKey)
	priv.Type = protocol.SignatureTypeEcdsaSha256
	priv.Key = altcrypto.FromECDSA(key)
	priv.PublicKey.Type = protocol.SignatureTypeEcdsaSha256
	priv.PublicKey.Key = altcrypto.FromECDSAPub(&key.PublicKey)
	return priv
}

// FromMLDSA87Seed returns the ML-DSA-87 private key derived from the 32-byte
// FIPS 204 key generation seed. The private key is stored as the seed.
func FromMLDSA87Seed(seed []byte) (*PrivateKey, error) {
	return FromPrivateKeyBytes(seed, protocol.SignatureTypeMLDSA87)
}

// FromSLHDSAShake256sPrivateKey returns the SLH-DSA-SHAKE-256s private key
// with the 128-byte FIPS 205 encoding SK.seed || SK.prf || PK.seed || PK.root.
// It rejects a key whose PK.root does not match its seeds.
func FromSLHDSAShake256sPrivateKey(priv []byte) (*PrivateKey, error) {
	return FromPrivateKeyBytes(priv, protocol.SignatureTypeSLHDSAShake256s)
}

// FromSLHDSAShake256sSeeds generates the SLH-DSA-SHAKE-256s private key from
// the three 32-byte FIPS 205 key generation values SK.seed || SK.prf ||
// PK.seed.
func FromSLHDSAShake256sSeeds(seeds []byte) (*PrivateKey, error) {
	priv, err := protocol.SLHDSAShake256sKeyFromSeeds(seeds)
	if err != nil {
		return nil, err
	}
	return FromSLHDSAShake256sPrivateKey(priv)
}

func FromPrivateKeyBytes(priv []byte, typ protocol.SignatureType) (*PrivateKey, error) {
	var pub []byte
	switch typ {
	case protocol.SignatureTypeUnknown:
		return nil, fmt.Errorf("key type must be specified")
	default:
		return nil, fmt.Errorf("unknown key type %v", typ)

	case protocol.SignatureTypeED25519,
		protocol.SignatureTypeLegacyED25519,
		protocol.SignatureTypeRCD1:

		switch len(priv) {
		case ed25519.PrivateKeySize:
			// Ok
		case ed25519.SeedSize:
			priv = ed25519.NewKeyFromSeed(priv)
		default:
			skt, err := x509.ParsePKCS8PrivateKey(priv)
			if err != nil {
				return nil, fmt.Errorf("invalid ed25519 key length: want 32 or 64, got %d", len(priv))
			}
			var ok bool
			priv, ok = skt.(ed25519.PrivateKey)
			if !ok {
				return nil, fmt.Errorf("private key is not an edcsa key")
			}
		}
		pub = priv[32:]

	case protocol.SignatureTypeETH,
		protocol.SignatureTypeBTCLegacy,
		protocol.SignatureTypeTypedData:
		_, pk := altcrypto.BTCPrivKeyFromBytes(altcrypto.S256(), priv)
		pub = altcrypto.FromECDSAPub(pk) // Use uncompressed format

	case protocol.SignatureTypeBTC:
		_, pk := altcrypto.BTCPrivKeyFromBytes(altcrypto.S256(), priv)
		// Use compressed format (33 bytes: 0x02/0x03 prefix + 32 bytes X coordinate)
		pub = altcrypto.SerializeCompressed(pk)

	case protocol.SignatureTypeRsaSha256:
		sk, err := x509.ParsePKCS1PrivateKey(priv)
		if err != nil {
			skt, err := x509.ParsePKCS8PrivateKey(priv)
			if err != nil {
				return nil, err
			}
			var ok bool
			sk, ok = skt.(*rsa.PrivateKey)
			if !ok {
				return nil, fmt.Errorf("private key is not an rsa key")
			}
		}
		pub = x509.MarshalPKCS1PublicKey(&sk.PublicKey)

	case protocol.SignatureTypeEcdsaSha256:
		sk, err := x509.ParseECPrivateKey(priv)
		if err != nil {
			skt, err := x509.ParsePKCS8PrivateKey(priv)
			if err != nil {
				return nil, err
			}
			var ok bool
			sk, ok = skt.(*ecdsa.PrivateKey)
			if !ok {
				return nil, fmt.Errorf("private key is not an ecdsa key")
			}
		}
		pub, err = x509.MarshalPKIXPublicKey(&sk.PublicKey)
		if err != nil {
			return nil, err
		}

	case protocol.SignatureTypeMLDSA87:
		// The private key is the 32-byte seed
		var err error
		pub, err = protocol.MLDSA87KeyFromSeed(priv)
		if err != nil {
			return nil, err
		}

	case protocol.SignatureTypeSLHDSAShake256s:
		// The private key is the 128-byte FIPS 205 encoding
		var err error
		pub, err = protocol.SLHDSAShake256sPublicKey(priv)
		if err != nil {
			return nil, err
		}
	}

	return &PrivateKey{Key: priv, PublicKey: PublicKey{Type: typ, Key: pub}}, nil
}
