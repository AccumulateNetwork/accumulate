// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package protocol

// ExecutorVersion is an executor version number.
type ExecutorVersion uint64

// ExecutorVersionLatest is the latest version of the executor.
// ExecutorVersionLatest is intended primarily for testing.
const ExecutorVersionLatest = ExecutorVersionV2Wallops

func init() {
	// Verify that ExecutorVersionLatest has been updated, so that tests can
	// verify that it has been tested.
	//
	// TODO Can this be turned into a compile-time check?
	if ExecutorVersionLatest+1 != ExecutorVersionVNext {
		panic("ExecutorVersionLatest is out of date")
	}
}

// SignatureAnchoringEnabled checks if the version is at least V1 signature anchoring.
func (v ExecutorVersion) SignatureAnchoringEnabled() bool {
	return v >= ExecutorVersionV1SignatureAnchoring
}

// DoubleHashEntriesEnabled checks if the version is at least V1 double-hash entries.
func (v ExecutorVersion) DoubleHashEntriesEnabled() bool {
	return v >= ExecutorVersionV1DoubleHashEntries
}

// HaltV1 checks if the version is at least V1 halt.
func (v ExecutorVersion) HaltV1() bool {
	return v >= ExecutorVersionV1Halt
}

// V2Enabled checks if the version is at least V2Enabled.
func (v ExecutorVersion) V2Enabled() bool {
	return v >= ExecutorVersionV2
}

// V2BaikonurEnabled checks if the version is at least V2 Baikonur.
func (v ExecutorVersion) V2BaikonurEnabled() bool {
	return v >= ExecutorVersionV2Baikonur
}

// V2VandenbergEnabled checks if the version is at least V2 Vandenberg.
func (v ExecutorVersion) V2VandenbergEnabled() bool {
	return v >= ExecutorVersionV2Vandenberg
}

// V2JiuquanEnabled checks if the version is at least V2 Jiuquan.
func (v ExecutorVersion) V2JiuquanEnabled() bool {
	return v >= ExecutorVersionV2Jiuquan
}

// V2TanegashimaEnabled checks if the version is at least V2 Tanegashima.
func (v ExecutorVersion) V2TanegashimaEnabled() bool {
	return v >= ExecutorVersionV2Tanegashima
}

// V2KourouEnabled checks if the version is at least V2 Kourou. Kourou
// activates collection proofs for cross-partition messaging (#4048).
func (v ExecutorVersion) V2KourouEnabled() bool {
	return v >= ExecutorVersionV2Kourou
}

// V2CanaveralEnabled checks if the version is at least V2 Canaveral.
// Canaveral activates the DAG-BFT consensus rules, the first version after
// Kourou, which Kermit already runs.
func (v ExecutorVersion) V2CanaveralEnabled() bool {
	return v >= ExecutorVersionV2Canaveral
}

// V2StarbaseEnabled checks if the version is at least V2 Starbase. Starbase
// enables ML-DSA-87 user signatures, the structural signature check, and the
// signature fee that excludes the fixed ML-DSA-87 key and signature bytes
// (AIP-057).
func (v ExecutorVersion) V2StarbaseEnabled() bool {
	return v >= ExecutorVersionV2Starbase
}

// V2WallopsEnabled checks if the version is at least V2 Wallops. Wallops
// enables signature-type policies on key books (AIP-058).
func (v ExecutorVersion) V2WallopsEnabled() bool {
	return v >= ExecutorVersionV2Wallops
}
