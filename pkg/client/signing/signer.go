// Copyright 2025 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package signing

import (
	"crypto/x509"
	"fmt"

	altcrypto "gitlab.com/accumulatenetwork/accumulate/pkg/crypto"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

type Signer interface {
	SetPublicKey(protocol.Signature) error
	Sign(protocol.Signature, []byte, []byte) error
}

type PrivateKey []byte

func (k PrivateKey) SetPublicKey(sig protocol.Signature) error {
	switch sig := sig.(type) {
	case *protocol.LegacyED25519Signature:
		sig.PublicKey = k[32:]

	case *protocol.ED25519Signature:
		sig.PublicKey = k[32:]

	case *protocol.RCD1Signature:
		sig.PublicKey = k[32:]

	case *protocol.BTCSignature:
		_, pubKey := altcrypto.BTCPrivKeyFromBytes(altcrypto.S256(), k)
		sig.PublicKey = altcrypto.SerializeCompressed(pubKey)

	case *protocol.BTCLegacySignature:
		_, pubKey := altcrypto.BTCPrivKeyFromBytes(altcrypto.S256(), k)
		sig.PublicKey = altcrypto.SerializeUncompressed(pubKey)

	case *protocol.ETHSignature:
		_, pubKey := altcrypto.BTCPrivKeyFromBytes(altcrypto.S256(), k)
		sig.PublicKey = altcrypto.SerializeUncompressed(pubKey)

	case *protocol.RsaSha256Signature:
		privKey, err := x509.ParsePKCS1PrivateKey(k)
		if err != nil {
			return err
		}
		sig.PublicKey = x509.MarshalPKCS1PublicKey(&privKey.PublicKey)

	case *protocol.EcdsaSha256Signature:
		privKey, err := x509.ParseECPrivateKey(k)
		if err != nil {
			return err
		}
		sig.PublicKey, err = x509.MarshalPKIXPublicKey(&privKey.PublicKey)
		if err != nil {
			return err
		}

	case *protocol.MLDSA87Signature:
		// k is the 32-byte ML-DSA-87 seed
		pubKey, err := protocol.MLDSA87KeyFromSeed(k)
		if err != nil {
			return err
		}
		sig.PublicKey = pubKey

	case *protocol.SLHDSAShake256sSignature:
		// k is the 128-byte SLH-DSA-SHAKE-256s private key
		pubKey, err := protocol.SLHDSAShake256sPublicKey(k)
		if err != nil {
			return err
		}
		sig.PublicKey = pubKey

	default:
		return fmt.Errorf("cannot set the public key on a %T", sig)
	}

	return nil
}

func (k PrivateKey) Sign(sig protocol.Signature, sigMdHash, message []byte) error {
	switch sig := sig.(type) {
	case *protocol.LegacyED25519Signature:
		protocol.SignLegacyED25519(sig, k, sigMdHash, message)

	case *protocol.ED25519Signature:
		protocol.SignED25519(sig, k, sigMdHash, message)

	case *protocol.RCD1Signature:
		protocol.SignRCD1(sig, k, sigMdHash, message)

	case *protocol.BTCSignature:
		return protocol.SignBTC(sig, k, sigMdHash, message)

	case *protocol.BTCLegacySignature:
		return protocol.SignBTCLegacy(sig, k, sigMdHash, message)

	case *protocol.ETHSignature:
		return protocol.SignETH(sig, k, sigMdHash, message)

	case *protocol.RsaSha256Signature:
		return protocol.SignRsaSha256(sig, k, sigMdHash, message)

	case *protocol.EcdsaSha256Signature:
		return protocol.SignEcdsaSha256(sig, k, sigMdHash, message)

	case *protocol.MLDSA87Signature:
		return protocol.SignMLDSA87(sig, k, sigMdHash, message)

	case *protocol.SLHDSAShake256sSignature:
		return protocol.SignSLHDSAShake256s(sig, k, sigMdHash, message)

	default:
		return fmt.Errorf("cannot sign %T with a key", sig)
	}
	return nil
}
