// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package snapshot

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

// referenceReadRecordAt is readRecordAt as it was before #4637, which
// allocated the declared length up front.
func referenceReadRecordAt(rd io.ReaderAt, off int64) ([]byte, int64, error) {
	var v [8]byte
	n, err := readFullAt(rd, off, v[:])
	if err != nil {
		return nil, int64(n), err
	}
	l := binary.BigEndian.Uint64(v[:])
	b := make([]byte, l)
	m, err := readFullAt(rd, off+int64(len(v)), b)
	n += m
	if err != nil {
		return nil, int64(n), err
	}
	return b, int64(n), nil
}

func recordBytes(declared uint64, body []byte) []byte {
	b := binary.BigEndian.AppendUint64(nil, declared)
	return append(b, body...)
}

// Records read back the same as before, from a stream and at an offset,
// whether or not the declared length is present.
func TestReadRecord_SameAsBefore(t *testing.T) {
	body := make([]byte, 200000)
	for i := range body {
		body[i] = byte(i * 3)
	}
	for _, have := range []int{0, 1, 100, 1 << 16, 1<<16 + 1, 150000, 200000} {
		for _, n := range []uint64{0, 1, 100, 1 << 16, 1<<16 + 1, 1<<17 + 5, 150000, 200000, 200001} {
			label := fmt.Sprintf("have=%d/want=%d", have, n)
			raw := append([]byte{9, 9, 9}, recordBytes(n, body[:have])...)

			wb, wn, werr := referenceReadRecordAt(bytes.NewReader(raw), 3)
			gb, gn, gerr := readRecordAt(bytes.NewReader(raw), 3)
			require.Equal(t, wn, gn, label)
			require.Equal(t, fmt.Sprint(werr), fmt.Sprint(gerr), label)
			if werr == nil {
				require.Equal(t, wb, gb, label)
				require.NotNil(t, gb, label)
			}

			// The stream reader matches io.ReadFull
			rb, rn, rerr := readRecord(bytes.NewReader(raw[3:]))
			want := make([]byte, n)
			m, ferr := io.ReadFull(bytes.NewReader(body[:have]), want)
			require.Equal(t, int64(8+m), rn, label)
			require.Equal(t, fmt.Sprint(ferr), fmt.Sprint(rerr), label)
			if ferr == nil {
				require.Equal(t, want, rb, label)
			}
		}
	}
}

// A snapshot record that declares a huge length with a short body is refused
// without allocating the declared length (#4637).
func TestReadRecord_DeclaredLengthDoesNotDriveAllocation(t *testing.T) {
	for _, n := range []uint64{1 << 30, 1 << 40, 1 << 63, 1<<64 - 1} {
		raw := recordBytes(n, []byte{1, 2, 3})
		for name, fn := range map[string]func() error{
			"stream": func() error { _, _, err := readRecord(bytes.NewReader(raw)); return err },
			"at":     func() error { _, _, err := readRecordAt(bytes.NewReader(raw), 0); return err },
		} {
			var err error
			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			err = fn()
			runtime.ReadMemStats(&after)
			require.Error(t, err)
			alloc := after.TotalAlloc - before.TotalAlloc
			require.Less(t, alloc, uint64(1<<20), "%s n=%d allocated %d bytes", name, n, alloc)
		}
	}
}
