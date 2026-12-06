// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package protocol

import "github.com/cloudflare/circl/sign/mldsa/mldsa87"

// VerifyMLDSA87Hash returns true if signature is a valid ML-DSA-87 signature of
// the signing hash m under the public key and [MLDSA87Context]. It is for a
// caller that obtains a signature of the signing hash from an external signer
// and checks it before use.
func VerifyMLDSA87Hash(publicKey, m, signature []byte) bool {
	if len(signature) != MLDSA87SignatureSize {
		return false
	}
	pk := new(mldsa87.PublicKey)
	if pk.UnmarshalBinary(publicKey) != nil {
		return false
	}
	return mldsa87.Verify(pk, m, MLDSA87Context(), signature)
}
