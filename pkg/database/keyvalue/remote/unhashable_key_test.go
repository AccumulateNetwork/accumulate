// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package remote

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/keyvalue/memory"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/record"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// A remote call whose key cannot be hashed gets an error response instead of
// crashing the server.
func TestExecuteCall_RefusesUnhashableKey(t *testing.T) {
	store := memory.New(nil).Begin(nil, true)
	key := record.NewKey("Account", protocol.AccountUrl("foo").WithTxID([32]byte{1}))
	for _, c := range []call{
		&getCall{keyOrHash: keyOrHash{Key: key}},
		&putCall{keyOrHash: keyOrHash{Key: key}, Value: []byte{1}},
		&deleteCall{keyOrHash: keyOrHash{Key: key}},
	} {
		var r response
		require.NotPanics(t, func() { r = executeCall(store, nil, nil, c, nil) })
		require.IsType(t, (*errorResponse)(nil), r)
	}

	// A hashable key still works
	ok := record.NewKey("Account", protocol.AccountUrl("foo"))
	r := executeCall(store, nil, nil, &putCall{keyOrHash: keyOrHash{Key: ok}, Value: []byte{1}}, nil)
	require.IsType(t, (*okResponse)(nil), r)
	r = executeCall(store, nil, nil, &getCall{keyOrHash: keyOrHash{Key: ok}}, nil)
	require.Equal(t, []byte{1}, r.(*valueResponse).Value)
}
