// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package protocol

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"fmt"
	"io"

	"github.com/cloudflare/circl/sign/slhdsa"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/hash"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
)

/*
 * SLH-DSA-SHAKE-256s Signature (AIP-061)
 */

const (
	// SLHDSAShake256sPublicKeySize is the length of an SLH-DSA-SHAKE-256s
	// public key, PK.seed || PK.root (FIPS 205).
	SLHDSAShake256sPublicKeySize = 64

	// SLHDSAShake256sSignatureSize is the length of an SLH-DSA-SHAKE-256s
	// signature, R || SIG_FORS || SIG_HT (FIPS 205).
	SLHDSAShake256sSignatureSize = 29792

	// SLHDSAShake256sPrivateKeySize is the length of an SLH-DSA-SHAKE-256s
	// private key as stored by Accumulate: the FIPS 205 encoding
	// SK.seed || SK.prf || PK.seed || PK.root.
	SLHDSAShake256sPrivateKeySize = 128

	// slhdsaN is the security parameter n of SLH-DSA-SHAKE-256s, the length
	// of each seed and of addrnd.
	slhdsaN = 32
)

// slhdsaContext is the FIPS 205 context string of every SLH-DSA user
// signature (AIP-061 section 4).
const slhdsaContext = "accumulate/sig/slhdsa/v1"

// SLHDSAContext returns a new copy of the SLH-DSA context string, so that no
// caller can change the one every signature is verified under.
func SLHDSAContext() []byte { return []byte(slhdsaContext) }

// slhdsaParams is the only SLH-DSA parameter set accepted (AIP-061 section 1).
const slhdsaParams = slhdsa.SHAKE_256s

func init() {
	// Check that the constants match the library
	s := slhdsaParams.Scheme()
	if s.PublicKeySize() != SLHDSAShake256sPublicKeySize ||
		s.SignatureSize() != SLHDSAShake256sSignatureSize ||
		s.PrivateKeySize() != SLHDSAShake256sPrivateKeySize {
		panic(fmt.Sprintf("SLH-DSA-SHAKE-256s sizes do not match the library: %d, %d, %d",
			s.PublicKeySize(), s.SignatureSize(), s.PrivateKeySize()))
	}
}

// GenerateSLHDSAShake256sKey generates an SLH-DSA-SHAKE-256s key pair (FIPS
// 205 slh_keygen) from three 32-byte values read from crypto/rand and returns
// the 128-byte private key.
func GenerateSLHDSAShake256sKey() ([]byte, error) {
	seeds := make([]byte, 3*slhdsaN)
	if _, err := io.ReadFull(rand.Reader, seeds); err != nil {
		return nil, errors.InternalError.WithFormat("generate SLH-DSA key: %w", err)
	}
	return SLHDSAShake256sKeyFromSeeds(seeds)
}

// SLHDSAShake256sKeyFromSeeds runs FIPS 205 slh_keygen_internal on
// SK.seed || SK.prf || PK.seed (96 bytes) and returns the 128-byte private
// key.
func SLHDSAShake256sKeyFromSeeds(seeds []byte) ([]byte, error) {
	if len(seeds) != 3*slhdsaN {
		return nil, errors.BadRequest.WithFormat("invalid SLH-DSA seeds: want %d bytes, got %d", 3*slhdsaN, len(seeds))
	}
	// GenerateKey reads SK.seed, SK.prf and PK.seed in that order, n bytes
	// each
	_, sk, err := slhdsa.GenerateKey(bytes.NewReader(seeds), slhdsaParams)
	if err != nil {
		return nil, errors.InternalError.Wrap(err)
	}
	b, err := sk.MarshalBinary()
	if err != nil {
		return nil, errors.InternalError.Wrap(err)
	}
	return b, nil
}

// SLHDSAShake256sPublicKey checks a 128-byte SLH-DSA-SHAKE-256s private key
// and returns its 64-byte public key. It recomputes PK.root from the three
// seeds and rejects a key whose stored PK.root does not match (AIP-061 section
// 6).
func SLHDSAShake256sPublicKey(privateKey []byte) ([]byte, error) {
	sk, err := parseSLHDSAShake256sPrivateKey(privateKey)
	if err != nil {
		return nil, err
	}
	pk := sk.PublicKey()
	return pk.MarshalBinary()
}

func parseSLHDSAShake256sPrivateKey(privateKey []byte) (*slhdsa.PrivateKey, error) {
	if len(privateKey) != SLHDSAShake256sPrivateKeySize {
		return nil, errors.BadRequest.WithFormat("invalid SLH-DSA-SHAKE-256s private key: want %d bytes, got %d", SLHDSAShake256sPrivateKeySize, len(privateKey))
	}
	want, err := SLHDSAShake256sKeyFromSeeds(privateKey[:3*slhdsaN])
	if err != nil {
		return nil, err
	}
	if subtle.ConstantTimeCompare(want, privateKey) != 1 {
		return nil, errors.BadRequest.With("invalid SLH-DSA-SHAKE-256s private key: PK.root does not match the seeds")
	}
	sk := &slhdsa.PrivateKey{ID: slhdsaParams}
	if err := sk.UnmarshalBinary(privateKey); err != nil {
		return nil, errors.BadRequest.WithFormat("invalid SLH-DSA-SHAKE-256s private key: %w", err)
	}
	return sk, nil
}

// slhdsaBackend produces an SLH-DSA signature of a message under a context,
// with addrnd read from the given reader. It is
// [slhdsa.SignRandomized] in production; tests substitute faulty backends.
type slhdsaBackend func(sk *slhdsa.PrivateKey, addrnd io.Reader, msg, ctx []byte) ([]byte, error)

func circlSLHDSASign(sk *slhdsa.PrivateKey, addrnd io.Reader, msg, ctx []byte) ([]byte, error) {
	return slhdsa.SignRandomized(sk, addrnd, slhdsa.NewMessage(msg), ctx)
}

// SignSLHDSAShake256s signs the signing hash M with the 128-byte
// SLH-DSA-SHAKE-256s private key: pure SLH-DSA, hedged, under
// [SLHDSAContext] (AIP-061 sections 4 and 6). The signature's public key must
// be the private key's; if it is empty and no metadata hash is given, it is
// set first. It reads the 32 bytes of addrnd from crypto/rand in full and
// fails if it cannot, checks the length of the produced signature and
// verifies it under the signature's public key (section 4 step 8) before
// setting it on sig.
func SignSLHDSAShake256s(sig *SLHDSAShake256sSignature, privateKey, sigMdHash, txnHash []byte) error {
	return signSLHDSAShake256s(sig, privateKey, sigMdHash, txnHash, rand.Reader, circlSLHDSASign)
}

func signSLHDSAShake256s(sig *SLHDSAShake256sSignature, privateKey, sigMdHash, txnHash []byte, random io.Reader, backend slhdsaBackend) error {
	sk, err := parseSLHDSAShake256sPrivateKey(privateKey)
	if err != nil {
		return err
	}
	pk := sk.PublicKey()
	pkBytes, err := pk.MarshalBinary()
	if err != nil {
		return errors.InternalError.WithFormat("SLH-DSA signing: %w", err)
	}
	err = setSigningPublicKey(&sig.PublicKey, pkBytes, sigMdHash, "SLH-DSA")
	if err != nil {
		return err
	}

	// Hedged signing: n fresh random bytes, read in full. There is no
	// deterministic fallback.
	addrnd := make([]byte, slhdsaN)
	if _, err := io.ReadFull(random, addrnd); err != nil {
		return errors.InternalError.WithFormat("SLH-DSA signing: read randomness: %w", err)
	}

	m := signingHash(sig, doSha256, sigMdHash, txnHash)
	out, err := backend(sk, bytes.NewReader(addrnd), m, SLHDSAContext())
	if err != nil {
		return errors.InternalError.WithFormat("SLH-DSA signing: %w", err)
	}
	if len(out) != SLHDSAShake256sSignatureSize {
		return errors.InternalError.WithFormat("SLH-DSA signing: signature is %d bytes, want %d", len(out), SLHDSAShake256sSignatureSize)
	}

	// Verify before release, as a validator does: under the signature's
	// public key
	if !VerifySLHDSAShake256sHash(sig.PublicKey, m, out) {
		return errors.InternalError.With("SLH-DSA signing: the produced signature does not verify")
	}
	sig.Signature = out
	return nil
}

// VerifySLHDSAShake256sHash returns true if signature is a valid
// SLH-DSA-SHAKE-256s signature of the 32-byte signing hash M under
// [SLHDSAContext], with the exact key and signature lengths. Signers that do
// not hold the private key use it to check a signature before releasing it.
func VerifySLHDSAShake256sHash(publicKey, m, signature []byte) bool {
	if len(publicKey) != SLHDSAShake256sPublicKeySize || len(signature) != SLHDSAShake256sSignatureSize {
		return false
	}
	pk := &slhdsa.PublicKey{ID: slhdsaParams}
	if pk.UnmarshalBinary(publicKey) != nil {
		return false
	}
	return slhdsa.Verify(pk, slhdsa.NewMessage(m), signature, SLHDSAContext())
}

// GetSigner returns Signer.
func (s *SLHDSAShake256sSignature) GetSigner() *url.URL { return s.Signer }

// RoutingLocation returns Signer.
func (s *SLHDSAShake256sSignature) RoutingLocation() *url.URL { return s.Signer }

// GetSignerVersion returns SignerVersion.
func (s *SLHDSAShake256sSignature) GetSignerVersion() uint64 { return s.SignerVersion }

// GetTimestamp returns Timestamp.
func (s *SLHDSAShake256sSignature) GetTimestamp() uint64 { return s.Timestamp }

// GetPublicKeyHash returns the SHA-256 hash of PublicKey.
func (s *SLHDSAShake256sSignature) GetPublicKeyHash() []byte { return doSha256(s.PublicKey) }

// GetPublicKey returns PublicKey.
func (s *SLHDSAShake256sSignature) GetPublicKey() []byte { return s.PublicKey }

// GetSignature returns Signature.
func (s *SLHDSAShake256sSignature) GetSignature() []byte { return s.Signature }

// GetTransactionHash returns TransactionHash.
func (s *SLHDSAShake256sSignature) GetTransactionHash() [32]byte { return s.TransactionHash }

// Hash returns the hash of the signature.
func (s *SLHDSAShake256sSignature) Hash() []byte { return signatureHash(s) }

// Metadata returns the signature's metadata.
func (s *SLHDSAShake256sSignature) Metadata() Signature {
	r := s.Copy()                  // Copy the struct
	r.Signature = nil              // Clear the signature
	r.TransactionHash = [32]byte{} // And the transaction hash
	return r
}

// Initiator returns [ErrCannotInitiate]. [SLHDSAShake256sSignature] only
// supports simple initiator hashes.
func (s *SLHDSAShake256sSignature) Initiator() (hash.Hasher, error) {
	return nil, ErrCannotInitiate
}

// GetVote returns how the signer votes on a particular transaction
func (s *SLHDSAShake256sSignature) GetVote() VoteType {
	return s.Vote
}

// Verify returns true if this signature is a valid SLH-DSA-SHAKE-256s
// signature, under [SLHDSAContext], of M = SHA-256(metadata hash ||
// transaction hash), where the metadata is that of the outer signature. M is
// the only message checked.
func (e *SLHDSAShake256sSignature) Verify(sig Signature, msg Signable) bool {
	if len(e.PublicKey) != SLHDSAShake256sPublicKeySize || len(e.Signature) != SLHDSAShake256sSignatureSize {
		return false
	}
	pk := &slhdsa.PublicKey{ID: slhdsaParams}
	if pk.UnmarshalBinary(e.PublicKey) != nil {
		return false
	}
	return verifySig(e, sig, false, msg, func(m []byte) bool {
		return slhdsa.Verify(pk, slhdsa.NewMessage(m), e.Signature, SLHDSAContext())
	})
}
