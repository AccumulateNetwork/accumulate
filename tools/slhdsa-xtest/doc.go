// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

// Package xtest cross-tests SLHDSAShake256s signatures (AIP-061) between the
// library the protocol uses (CIRCL) and Trail of Bits go-slh-dsa: each
// verifies the other's signatures of the exact signing message M under the
// exact context, for an undelegated and a delegated signature, and both agree
// on rejecting other messages, contexts and malformed inputs.
//
// linkname.s is empty. It lets the tests declare CIRCL's unexported
// slh_sign_internal and slh_verify_internal (go:linkname) to run the NIST
// ACVP internal-interface vectors, which no exported function accepts.
package xtest
