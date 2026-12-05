// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

// Package xtest cross-tests MLDSA87 signatures (AIP-057) between the library
// the protocol uses (CIRCL) and Go's crypto/mldsa.
//
// linkname.s is empty. It lets the tests declare CIRCL's unexported
// ML-DSA.Verify_internal (go:linkname), which checks a HashML-DSA signature
// against its internal message; no exported function of either library
// verifies HashML-DSA.
package xtest
