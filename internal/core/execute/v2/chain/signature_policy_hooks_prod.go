// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

//go:build production
// +build production

package chain

import "gitlab.com/accumulatenetwork/accumulate/protocol"

// SignatureFamilyIsDisabled returns false: no family is disabled until AIP-059
// governance exists. A production build has no test hooks (see
// signature_policy_hooks_dev.go).
func SignatureFamilyIsDisabled(protocol.SignatureFamily) bool { return false }

// signatureTypeHasNoFamily returns false: every key signature type has a
// family.
func signatureTypeHasNoFamily(protocol.SignatureType) bool { return false }
