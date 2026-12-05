// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

//go:build !production
// +build !production

package chain

import (
	"sync"

	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// policyTestHooks lets tests disable a signature family, as AIP-059 governance
// would, and remove the family of a signature type. Both are empty unless a
// test sets them. A production build (tag production, as the Makefile and the
// Docker image build) does not contain the hooks or their setters (see
// signature_policy_hooks_prod.go).
var policyTestHooks struct {
	sync.RWMutex
	disabled map[protocol.SignatureFamily]bool
	noFamily map[protocol.SignatureType]bool
}

// DisableSignatureFamilyForTest disables a signature family for the AIP-058
// rules until the returned function is called. It is a test hook that stands
// in for AIP-059 governance, and does not exist in a production build.
func DisableSignatureFamilyForTest(family protocol.SignatureFamily) (restore func()) {
	policyTestHooks.Lock()
	defer policyTestHooks.Unlock()
	if policyTestHooks.disabled == nil {
		policyTestHooks.disabled = map[protocol.SignatureFamily]bool{}
	}
	policyTestHooks.disabled[family] = true
	return func() {
		policyTestHooks.Lock()
		defer policyTestHooks.Unlock()
		delete(policyTestHooks.disabled, family)
	}
}

// RemoveSignatureTypeFamilyForTest makes a signature type a key signature type
// without a family for the AIP-058 rules until the returned function is
// called. It is a test hook, and does not exist in a production build.
func RemoveSignatureTypeFamilyForTest(typ protocol.SignatureType) (restore func()) {
	policyTestHooks.Lock()
	defer policyTestHooks.Unlock()
	if policyTestHooks.noFamily == nil {
		policyTestHooks.noFamily = map[protocol.SignatureType]bool{}
	}
	policyTestHooks.noFamily[typ] = true
	return func() {
		policyTestHooks.Lock()
		defer policyTestHooks.Unlock()
		delete(policyTestHooks.noFamily, typ)
	}
}

// SignatureFamilyIsDisabled returns true if a test has disabled the family.
func SignatureFamilyIsDisabled(family protocol.SignatureFamily) bool {
	policyTestHooks.RLock()
	defer policyTestHooks.RUnlock()
	return policyTestHooks.disabled[family]
}

// signatureTypeHasNoFamily returns true if a test has removed the family of
// the signature type.
func signatureTypeHasNoFamily(typ protocol.SignatureType) bool {
	policyTestHooks.RLock()
	defer policyTestHooks.RUnlock()
	return policyTestHooks.noFamily[typ]
}
