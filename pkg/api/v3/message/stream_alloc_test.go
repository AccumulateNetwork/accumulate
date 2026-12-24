// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package message

import (
	"bytes"
	"encoding/binary"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/pkg/api/v3"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
)

func streamAllocated(fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// Messages written to a stream read back unchanged, including one larger than
// the up-front allocation limit.
func TestStream_RoundTrip(t *testing.T) {
	buf := new(bytes.Buffer)
	s := NewStream(buf)
	big := bytes.Repeat([]byte{'x'}, 200000)
	msgs := []Message{
		&NodeInfoRequest{},
		&ErrorResponse{Error: errors.NotFound.With("nope")},
		&ErrorResponse{Error: errors.BadRequest.With(string(big))},
		&PrivateSequenceRequest{},
		&NetworkStatusResponse{Value: &api.NetworkStatus{}},
	}
	for _, m := range msgs {
		require.NoError(t, s.Write(m))
	}
	for _, m := range msgs {
		got, err := s.Read()
		require.NoError(t, err)
		require.True(t, Equal(m, got), "%T", m)
	}
}

// A peer that declares a huge length and sends a short body gets an error,
// and the reader allocates in proportion to the bytes sent (#4637).
func TestStream_DeclaredLengthDoesNotDriveAllocation(t *testing.T) {
	for _, n := range []uint64{1 << 30, 1 << 40, 1 << 63, 1<<64 - 1} {
		raw := binary.AppendUvarint(nil, n)
		raw = append(raw, 1, 2, 3)
		s := NewStream(bytes.NewBuffer(raw))
		var err error
		alloc := streamAllocated(func() { _, err = s.Read() })
		require.Error(t, err)
		require.Less(t, alloc, uint64(1<<20), "n=%d allocated %d bytes", n, alloc)
	}
}
