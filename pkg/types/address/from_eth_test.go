// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package address

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
	altcrypto "gitlab.com/accumulatenetwork/accumulate/pkg/crypto"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// TestFromETHPrivateKeyLeadingZero signs with a key whose leading byte is
// zero. FromECDSA used to export such a key short, and SignETH refused it.
func TestFromETHPrivateKeyLeadingZero(t *testing.T) {
	d := bytes.Repeat([]byte{0x11}, 32)
	d[0] = 0
	key, err := altcrypto.ToECDSA(d)
	require.NoError(t, err)

	priv := FromETHPrivateKey(key)
	require.Len(t, priv.Key, 32)

	sig := new(protocol.ETHSignature)
	require.NoError(t, protocol.SignETH(sig, priv.Key, nil, make([]byte, 32)))
	require.NotEmpty(t, sig.Signature)
}
