// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package protocol

import (
	"sort"
	"strconv"
	"strings"

	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
)

// SignatureFamily is a family of signature types that share a key algorithm
// (AIP-058 section 1).
type SignatureFamily uint64

// Family returns the signature family of a key signature type (AIP-058
// section 1). Family returns false for a type that is not a key signature type
// or that has no family. A delegated signature has the family of its innermost
// key signature; use [SignatureFamilyOf] for a signature.
func Family(typ SignatureType) (SignatureFamily, bool) {
	switch typ {
	case SignatureTypeLegacyED25519,
		SignatureTypeED25519,
		SignatureTypeRCD1:
		return SignatureFamilyEd25519, true

	case SignatureTypeBTC,
		SignatureTypeBTCLegacy,
		SignatureTypeETH,
		SignatureTypeTypedData,
		SignatureTypeEthereumData:
		return SignatureFamilySecp256k1, true

	case SignatureTypeRsaSha256:
		return SignatureFamilyRsa, true

	case SignatureTypeEcdsaSha256:
		return SignatureFamilyEcdsaNist, true

	case SignatureTypeMLDSA87:
		return SignatureFamilyMLDSA, true

	case SignatureTypeSLHDSAShake256s:
		return SignatureFamilySLHDSA, true
	}
	return SignatureFamilyUnknown, false
}

// SignatureFamilyOf returns the signature family of a key signature or of the
// innermost key signature of a delegated signature. SignatureFamilyOf returns
// false if the signature is not a key signature, or a delegated signature
// wrapping one, or if its type has no family.
func SignatureFamilyOf(sig Signature) (SignatureFamily, bool) {
	for {
		switch s := sig.(type) {
		case *DelegatedSignature:
			sig = s.Signature
		case *EthereumDataSignature:
			// Not a key signature, but a signature type of the secp256k1
			// family (AIP-058 section 1, where AIP-054 is adopted)
			return Family(s.Type())
		case KeySignature:
			return Family(s.Type())
		default:
			return SignatureFamilyUnknown, false
		}
	}
}

// SignatureFamilyEnabledAt returns true if at least one signature type of the
// family is accepted as a user signature at the given executor version (AIP-058
// section 1).
func SignatureFamilyEnabledAt(family SignatureFamily, version ExecutorVersion) bool {
	switch family {
	case SignatureFamilyEd25519, SignatureFamilySecp256k1:
		return true
	case SignatureFamilyRsa, SignatureFamilyEcdsaNist:
		return version.V2VandenbergEnabled()
	case SignatureFamilyMLDSA:
		return version.V2StarbaseEnabled()
	case SignatureFamilySLHDSA:
		return version.V2WallopsEnabled()
	}
	return false
}

// HasSignaturePolicy returns true if either of the book's signature family
// sets is not empty (AIP-058 section 2).
func (b *KeyBook) HasSignaturePolicy() bool {
	return len(b.AcceptedFamilies) > 0 || len(b.RequiredFamilies) > 0
}

// AcceptsFamilies returns true if every family of the set may be counted for
// the book: the set is not empty, every family is defined and, when the book's
// accepted set is not empty, the set is a subset of it. A family this release
// does not define is never accepted, even if the book's accepted set holds it.
func (b *KeyBook) AcceptsFamilies(set []SignatureFamily) bool {
	if len(set) == 0 {
		return false
	}
	for _, f := range set {
		if !f.IsDefined() {
			return false
		}
	}
	return len(b.AcceptedFamilies) == 0 || SignatureFamilySetIsSubset(set, b.AcceptedFamilies)
}

// CheckSignatureFamilySet verifies a set of families is in canonical form:
// ascending by value, with no duplicates and only defined families, so
// without Unknown (AIP-058 section 1).
func CheckSignatureFamilySet(set []SignatureFamily) error {
	for i, f := range set {
		if !f.IsDefined() {
			return errors.BadRequest.WithFormat("a signature family set cannot contain %v", f)
		}
		if i > 0 && set[i-1] >= f {
			if set[i-1] == f {
				return errors.BadRequest.WithFormat("duplicate signature family %v", f)
			}
			return errors.BadRequest.WithFormat("signature families are not in ascending order: %v before %v", set[i-1], f)
		}
	}
	return nil
}

// SignatureFamilySetContains returns true if the set contains the family.
func SignatureFamilySetContains(set []SignatureFamily, family SignatureFamily) bool {
	for _, f := range set {
		if f == family {
			return true
		}
	}
	return false
}

// SignatureFamilySetIsSubset returns true if every family of a is in b.
func SignatureFamilySetIsSubset(a, b []SignatureFamily) bool {
	for _, f := range a {
		if !SignatureFamilySetContains(b, f) {
			return false
		}
	}
	return true
}

// SignatureFamilySetUnion returns the union of the given sets, in canonical
// form. SignatureFamilySetUnion returns nil if the union is empty.
func SignatureFamilySetUnion(sets ...[]SignatureFamily) []SignatureFamily {
	var u []SignatureFamily
	for _, set := range sets {
		for _, f := range set {
			if f != SignatureFamilyUnknown && !SignatureFamilySetContains(u, f) {
				u = append(u, f)
			}
		}
	}
	sort.Slice(u, func(i, j int) bool { return u[i] < u[j] })
	return u
}

// SignatureFamilySetIntersect returns the families of a that are also in b, in
// canonical form. SignatureFamilySetIntersect returns nil if the intersection
// is empty.
func SignatureFamilySetIntersect(a, b []SignatureFamily) []SignatureFamily {
	var u []SignatureFamily
	for _, f := range SignatureFamilySetUnion(a) {
		if SignatureFamilySetContains(b, f) {
			u = append(u, f)
		}
	}
	return u
}

// IsDefined returns true if the family is one this release defines. Unknown
// and any value without a name are not defined.
func (f SignatureFamily) IsDefined() bool {
	switch f {
	case SignatureFamilyEd25519,
		SignatureFamilySecp256k1,
		SignatureFamilyRsa,
		SignatureFamilyEcdsaNist,
		SignatureFamilyMLDSA,
		SignatureFamilySLHDSA:
		return true
	}
	return false
}

// signatureFamilyRegistry lets a SignatureFamily hold a value that this
// release does not define, so that a book or a vote carrying one decodes and
// encodes again unchanged. Such a value is named "family" followed by the
// value in decimal, and is never accepted (see [SignatureFamily.IsDefined]).
var signatureFamilyRegistry undefinedSignatureFamilies

type undefinedSignatureFamilies struct{}

func (undefinedSignatureFamilies) TypeByValue(v uint64) (SignatureFamily, bool) {
	return SignatureFamily(v), true
}

func (undefinedSignatureFamilies) TypeName(v SignatureFamily) (string, bool) {
	return "family" + strconv.FormatUint(uint64(v), 10), true
}

func (undefinedSignatureFamilies) TypeByName(name string) (SignatureFamily, bool) {
	s, ok := strings.CutPrefix(strings.ToLower(name), "family")
	if !ok || s == "" || (len(s) > 1 && s[0] == '0') {
		return 0, false
	}
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, false
	}
	f := SignatureFamily(v)
	if f == SignatureFamilyUnknown || f.IsDefined() {
		return 0, false
	}
	return f, true
}
