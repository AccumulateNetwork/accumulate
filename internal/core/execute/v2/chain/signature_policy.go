// Copyright 2025 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package chain

import (
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// SignatureFamilyIsEnabled returns true if the family is enabled at the
// version and is not disabled (AIP-058 section 1).
func SignatureFamilyIsEnabled(family protocol.SignatureFamily, version protocol.ExecutorVersion) bool {
	return protocol.SignatureFamilyEnabledAt(family, version) && !SignatureFamilyIsDisabled(family)
}

// KeySignatureFamily returns the family of a key signature or of the innermost
// key signature of a delegated signature (AIP-058 section 1).
func KeySignatureFamily(sig protocol.Signature) (protocol.SignatureFamily, bool) {
	for {
		d, ok := sig.(*protocol.DelegatedSignature)
		if !ok {
			break
		}
		sig = d.Signature
	}

	if signatureTypeHasNoFamily(sig.Type()) {
		return protocol.SignatureFamilyUnknown, false
	}
	return protocol.SignatureFamilyOf(sig)
}

// SignatureEntryFamilies returns the family set an entry of a signature set
// contributes to a vote (AIP-058 section 5, step 1): the Families of a
// delegated authority vote, or the family of a key signature. It returns nil
// if the entry has no family.
func SignatureEntryFamilies(sig protocol.Signature) []protocol.SignatureFamily {
	if auth, ok := sig.(*protocol.AuthoritySignature); ok {
		return protocol.SignatureFamilySetUnion(auth.Families)
	}
	if f, ok := KeySignatureFamily(sig); ok {
		return []protocol.SignatureFamily{f}
	}
	return nil
}

// SignatureEntryIsCounted returns true if an entry with the given family set
// is counted for a page of the book (AIP-058 section 5, step 2).
func SignatureEntryIsCounted(book *protocol.KeyBook, families []protocol.SignatureFamily) bool {
	if !book.AcceptsFamilies(families) {
		return false
	}
	for _, f := range families {
		if SignatureFamilyIsDisabled(f) {
			return false
		}
	}
	return true
}

// EffectiveRequiredFamilies returns the book's required families without the
// disabled families (AIP-058 section 5).
func EffectiveRequiredFamilies(book *protocol.KeyBook) []protocol.SignatureFamily {
	var r []protocol.SignatureFamily
	for _, f := range book.RequiredFamilies {
		if !SignatureFamilyIsDisabled(f) {
			r = append(r, f)
		}
	}
	return r
}

// LoadSignerBook loads the key book of a key page. LoadSignerBook returns nil
// if the signer is not a key page.
func LoadSignerBook(batch *database.Batch, signer protocol.Signer) (*protocol.KeyBook, error) {
	page, ok := signer.(*protocol.KeyPage)
	if !ok {
		return nil, nil
	}

	var book *protocol.KeyBook
	err := batch.Account(page.GetAuthority()).Main().GetAs(&book)
	if err != nil {
		return nil, errors.UnknownError.WithFormat("load key book %v: %w", page.GetAuthority(), err)
	}
	return book, nil
}

// LoadPolicyBookOf returns the key book with a signature policy that governs
// the account: the account itself if it is a key book with a policy, or the
// book of a key page whose book has a policy. LoadPolicyBookOf returns nil
// otherwise (AIP-058 section 7.3).
func LoadPolicyBookOf(batch *database.Batch, account protocol.Account) (*protocol.KeyBook, error) {
	var book *protocol.KeyBook
	switch account := account.(type) {
	case *protocol.KeyBook:
		book = account
	case *protocol.KeyPage:
		var err error
		book, err = LoadSignerBook(batch, account)
		if err != nil {
			return nil, errors.UnknownError.Wrap(err)
		}
	default:
		return nil, nil
	}
	if !book.HasSignaturePolicy() {
		return nil, nil
	}
	return book, nil
}
