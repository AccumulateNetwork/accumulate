// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package encoding

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"runtime"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"
)

// ReadFull returns the same bytes, count and error as io.ReadFull with a
// buffer of the declared length.
func TestReadFull_SameAsIoReadFull(t *testing.T) {
	data := make([]byte, 200000)
	for i := range data {
		data[i] = byte(i * 13)
	}
	readers := map[string]func([]byte) io.Reader{
		"bytes":   func(d []byte) io.Reader { return bytes.NewReader(d) },
		"half":    func(d []byte) io.Reader { return iotest.HalfReader(bytes.NewReader(d)) },
		"onebyte": func(d []byte) io.Reader { return iotest.OneByteReader(bytes.NewReader(d)) },
		"dataerr": func(d []byte) io.Reader { return iotest.DataErrReader(bytes.NewReader(d)) },
		"error": func(d []byte) io.Reader {
			return io.MultiReader(bytes.NewReader(d), iotest.ErrReader(errors.New("boom")))
		},
	}
	sizes := []int{0, 1, 100, 1 << 16, 1<<16 + 1, 150000, 200000}
	lengths := []uint64{0, 1, 99, 100, 101, 1 << 16, 1<<16 + 1, 150000, 199999, 200000, 200001}
	for name, mk := range readers {
		for _, size := range sizes {
			for _, n := range lengths {
				label := fmt.Sprintf("%s/have=%d/want=%d", name, size, n)
				want := make([]byte, n)
				wm, werr := io.ReadFull(mk(data[:size]), want)

				got, gm, gerr := ReadFull(mk(data[:size]), n)
				require.Equal(t, wm, gm, label)
				require.Equal(t, fmt.Sprint(werr), fmt.Sprint(gerr), label)
				if werr == nil {
					require.Equal(t, want, got, label)
					require.NotNil(t, got, label)
				}
			}
		}
	}
}

// A declared length beyond what the reader holds is refused without
// allocating the declared length.
func TestReadFull_DeclaredLengthDoesNotDriveAllocation(t *testing.T) {
	for _, n := range []uint64{1 << 23, 1 << 30, 1 << 40, 1<<63 - 1, 1 << 63, 1<<64 - 1} {
		var err error
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		_, _, err = ReadFull(bytes.NewReader([]byte{1, 2, 3}), n)
		runtime.ReadMemStats(&after)
		require.Error(t, err)
		alloc := after.TotalAlloc - before.TotalAlloc
		require.Less(t, alloc, uint64(1<<20), "n=%d allocated %d bytes", n, alloc)
	}
}
