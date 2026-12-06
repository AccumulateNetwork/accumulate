// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package build_test

import (
	"crypto/sha256"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/pkg/build"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/address"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// A preset signature type signs only with a key of its own family. A key of
// another family is refused with an error instead of reaching that type's
// signer (an SLHDSAShake256s key given to the Ed25519 signer would panic).
// Types of one family share keys as before.
func TestSignatureTypeMatchesKey(t *testing.T) {
	var seeds []byte
	for _, part := range []string{"a", "b", "c"} {
		h := sha256.Sum256([]byte(t.Name() + part))
		seeds = append(seeds, h[:]...)
	}
	slh, err := address.FromSLHDSAShake256sSeeds(seeds)
	require.NoError(t, err)
	gen := func(typ protocol.SignatureType) *address.PrivateKey {
		return build.Identity("keys").Book("book").Page(1).GenerateKey(typ, t.Name()).(*address.PrivateKey)
	}

	sign := func(typ protocol.SignatureType, key *address.PrivateKey) error {
		_, err := build.Transaction().For(protocol.AccountUrl("alice", "tokens")).
			BurnTokens(1, 0).
			SignWith(protocol.AccountUrl("alice", "book", "1")).Version(1).Timestamp(1).
			Type(typ).PrivateKey(key).Done()
		return err
	}

	for _, typ := range []protocol.SignatureType{protocol.SignatureTypeED25519, protocol.SignatureTypeETH, protocol.SignatureTypeMLDSA87} {
		require.NotPanics(t, func() {
			require.ErrorContains(t, sign(typ, slh), "cannot sign as")
		}, "%v", typ)
	}
	require.ErrorContains(t, sign(protocol.SignatureTypeSLHDSAShake256s, gen(protocol.SignatureTypeED25519)), "cannot sign as")
	require.NoError(t, sign(protocol.SignatureTypeSLHDSAShake256s, slh))
	require.NoError(t, sign(protocol.SignatureTypeLegacyED25519, gen(protocol.SignatureTypeED25519)))
	require.NoError(t, sign(protocol.SignatureTypeETH, gen(protocol.SignatureTypeBTC)))
}
