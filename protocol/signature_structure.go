// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package protocol

import (
	"reflect"

	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
)

// SignatureFixedSize returns the fixed cryptographic size F of a key signature
// type (AIP-057 section 6.1, AIP-061 section 7.1): the combined length of the
// public key and signature of an ML-DSA-87 or SLH-DSA-SHAKE-256s signature,
// and zero for every other type. An SLH-DSA-SHAKE-256s signature never reaches
// a fee or size computation before V2 Wallops, since an envelope that holds
// one is rejected as a whole, so its row needs no version.
func SignatureFixedSize(typ SignatureType) int {
	switch typ {
	case SignatureTypeMLDSA87:
		return MLDSA87PublicKeySize + MLDSA87SignatureSize
	case SignatureTypeSLHDSAShake256s:
		return SLHDSAShake256sPublicKeySize + SLHDSAShake256sSignatureSize
	}
	return 0
}

// signatureExactSizes returns the exact public key and signature lengths of a
// key signature type with fixed-size fields (AIP-057 section 6.2, AIP-061
// section 7.2).
func signatureExactSizes(typ SignatureType) (publicKey, signature int, ok bool) {
	switch typ {
	case SignatureTypeMLDSA87:
		return MLDSA87PublicKeySize, MLDSA87SignatureSize, true
	case SignatureTypeSLHDSAShake256s:
		return SLHDSAShake256sPublicKeySize, SLHDSAShake256sSignatureSize, true
	}
	return 0, 0, false
}

// UserSignatureSize describes the size of a user signature (AIP-057 section
// 6.1).
type UserSignatureSize struct {
	// Size is S, the length of the canonical binary encoding of the
	// signature.
	Size int

	// Fixed is F, the fixed cryptographic size of the innermost key
	// signature.
	Fixed int

	// Variable is V = S - F.
	Variable int

	// Layers is L, the number of delegation layers around the key signature.
	Layers int
}

// CheckUserSignatureStructure performs the structural check of AIP-057
// section 6.2 on a user signature: the innermost signature must be a key
// signature within at most [DelegationDepthLimit] delegation layers, an
// ML-DSA-87 or SLH-DSA-SHAKE-256s key and signature must have their exact lengths, and the variable
// part of the signature must not exceed [SignatureSizeMax]. Every failure is a
// [errors.BadRequest].
func CheckUserSignatureStructure(sig Signature) error {
	_, err := MeasureUserSignature(sig)
	return err
}

// MeasureUserSignature performs the structural check of AIP-057 section 6.2
// and returns the measured size of the signature. Its delegation loop and
// depth limit follow UserSignature.unwrapDelegated in the v2 executor
// (internal/core/execute/v2/block/sig_user.go); keep the two in step.
func MeasureUserSignature(sig Signature) (UserSignatureSize, error) {
	var sz UserSignatureSize

	// Delegation
	var inner KeySignature
	for s := sig; inner == nil; {
		switch t := s.(type) {
		case *DelegatedSignature:
			if t == nil {
				return sz, errors.BadRequest.With("invalid user signature: nil delegated signature")
			}
			sz.Layers++
			if sz.Layers > DelegationDepthLimit {
				return sz, errors.BadRequest.WithFormat("delegated signature exceeded the depth limit (%d)", DelegationDepthLimit)
			}
			s = t.Signature
		case KeySignature:
			if v := reflect.ValueOf(t); v.Kind() == reflect.Pointer && v.IsNil() {
				return sz, errors.BadRequest.With("invalid user signature: nil key signature")
			}
			inner = t
		case nil:
			return sz, errors.BadRequest.With("invalid user signature: missing key signature")
		default:
			return sz, errors.BadRequest.WithFormat("invalid user signature: expected delegated or key, got %v", t.Type())
		}
	}

	// Exact lengths
	if wantKey, wantSig, ok := signatureExactSizes(inner.Type()); ok {
		if n := len(inner.GetPublicKey()); n != wantKey {
			return sz, errors.BadRequest.WithFormat("malformed %v signature: public key is %d bytes, want %d", inner.Type(), n, wantKey)
		}
		if n := len(inner.GetSignature()); n != wantSig {
			return sz, errors.BadRequest.WithFormat("malformed %v signature: signature is %d bytes, want %d", inner.Type(), n, wantSig)
		}
	}

	// Variable part
	data, err := sig.MarshalBinary()
	if err != nil {
		return sz, errors.BadRequest.WithFormat("encode signature: %w", err)
	}
	sz.Size = len(data)
	sz.Fixed = SignatureFixedSize(inner.Type())
	sz.Variable = sz.Size - sz.Fixed
	if sz.Variable > SignatureSizeMax {
		return sz, errors.BadRequest.WithFormat("signature size exceeds %v byte entry limit", SignatureSizeMax)
	}
	return sz, nil
}
