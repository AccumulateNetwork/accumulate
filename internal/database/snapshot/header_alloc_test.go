// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package snapshot

import (
	"bytes"
	"encoding/binary"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

// A header round trips unchanged.
func TestHeader_RoundTrip(t *testing.T) {
	h := &Header{Version: Version1, Height: 123, RootHash: [32]byte{1, 2, 3}}
	buf := new(bytes.Buffer)
	_, err := h.WriteTo(buf)
	require.NoError(t, err)
	g := new(Header)
	_, err = g.ReadFrom(buf)
	require.NoError(t, err)
	require.True(t, h.Equal(g))
}

// A snapshot header that declares a huge length with a short body is refused
// without allocating the declared length (#4637).
func TestHeader_DeclaredLengthDoesNotDriveAllocation(t *testing.T) {
	for _, n := range []uint64{1 << 30, 1 << 40, 1 << 63, 1<<64 - 1} {
		raw := binary.BigEndian.AppendUint64(nil, n)
		raw = append(raw, 1, 2, 3)
		var err error
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		_, err = new(Header).ReadFrom(bytes.NewReader(raw))
		runtime.ReadMemStats(&after)
		require.Error(t, err)
		alloc := after.TotalAlloc - before.TotalAlloc
		require.Less(t, alloc, uint64(1<<20), "n=%d allocated %d bytes", n, alloc)
	}
}
