// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package remote

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/record"
)

// Calls written to a stream read back unchanged, including one larger than
// the up-front allocation limit.
func TestStream_RoundTrip(t *testing.T) {
	buf := new(bytes.Buffer)
	calls := []*putCall{
		{keyOrHash: keyOrHash{Key: record.NewKey("a", 1)}, Value: []byte{1, 2, 3}},
		{keyOrHash: keyOrHash{Key: record.NewKey("b")}, Value: bytes.Repeat([]byte{7}, 200000)},
	}
	for _, c := range calls {
		require.NoError(t, write(buf, c))
	}
	rd := bufio.NewReader(buf)
	for _, c := range calls {
		got, err := read(rd, unmarshalCall)
		require.NoError(t, err)
		require.True(t, c.Equal(got.(*putCall)))
	}
}

// A peer that declares a huge length and sends a short body gets an error,
// and the reader allocates in proportion to the bytes sent (#4637).
func TestStream_DeclaredLengthDoesNotDriveAllocation(t *testing.T) {
	for _, n := range []uint64{1 << 30, 1 << 40, 1 << 63, 1<<64 - 1} {
		raw := binary.AppendUvarint(nil, n)
		raw = append(raw, 1, 2, 3)
		rd := bufio.NewReader(bytes.NewReader(raw))
		var err error
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		_, err = read(rd, unmarshalCall)
		runtime.ReadMemStats(&after)
		require.Error(t, err)
		alloc := after.TotalAlloc - before.TotalAlloc
		require.Less(t, alloc, uint64(1<<20), "n=%d allocated %d bytes", n, alloc)
	}
}
