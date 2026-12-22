// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package encoding

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"runtime"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"
)

// referenceReadRaw is readRaw as it was before #4637, which allocated the
// declared length even when the reader knew less remained. It is kept here
// only to check that the bounded readRaw behaves the same.
func referenceReadRaw(r *Reader, field uint, n uint64) ([]byte, bool) {
	if r.err != nil {
		return nil, false
	}
	if n == 0 {
		return nil, true
	}
	if rl, ok := r.r.(interface{ Len() int }); ok && uint64(rl.Len()) < n {
		r.didRead(field, io.EOF, "failed to read field")
	}
	if !r.IgnoreSizeLimit && n >= MaxValueSize {
		r.didRead(field, fmt.Errorf("too big: %d > %d", n, MaxValueSize), "failed to read field")
		return nil, false
	}
	v := make([]byte, n)
	_, err := io.ReadFull(r.r, v)
	r.didRead(field, err, "failed to read field")
	return v, err == nil
}

type rawSource struct {
	name string
	make func(data []byte) (BytesReader, func() int)
}

var rawSources = []rawSource{
	{"bytes.Buffer", func(d []byte) (BytesReader, func() int) {
		b := bytes.NewBuffer(bytes.Clone(d))
		return b, b.Len
	}},
	{"bytes.Reader", func(d []byte) (BytesReader, func() int) {
		b := bytes.NewReader(d)
		return b, b.Len
	}},
	{"subFieldReader", func(d []byte) (BytesReader, func() int) {
		b := bytes.NewBuffer(bytes.Clone(d))
		return &subFieldReader{b, int64(len(d))}, b.Len
	}},
	{"subFieldReader over-declared", func(d []byte) (BytesReader, func() int) {
		b := bufio.NewReader(bytes.NewReader(d))
		return &subFieldReader{b, int64(len(d)) + 1000}, b.Buffered
	}},
	{"bufio", func(d []byte) (BytesReader, func() int) {
		src := bytes.NewReader(d)
		b := bufio.NewReaderSize(iotest.HalfReader(src), 16)
		return b, func() int { return src.Len() + b.Buffered() }
	}},
}

// readRaw returns the same result, error and input position as before for
// every declared length, whether or not the data is there.
func TestReadRaw_SameAsBefore(t *testing.T) {
	data := make([]byte, 200000)
	for i := range data {
		data[i] = byte(i * 7)
	}
	sizes := []int{0, 1, 2, 100, 1 << 16, 1<<16 + 1, 150000, 200000}
	lengths := []uint64{0, 1, 2, 99, 100, 101, 1 << 16, 1<<16 + 1, 150000, 199999, 200000, 200001, 1 << 20}

	for _, src := range rawSources {
		for _, ignore := range []bool{false, true} {
			for _, size := range sizes {
				for _, n := range lengths {
					name := fmt.Sprintf("%s/ignore=%v/have=%d/want=%d", src.name, ignore, size, n)
					d := data[:size]

					rd1, rem1 := src.make(d)
					r1 := &Reader{r: rd1, IgnoreSizeLimit: ignore}
					v1, ok1 := referenceReadRaw(r1, 1, n)
					_, err1 := r1.Reset(nil)

					rd2, rem2 := src.make(d)
					r2 := &Reader{r: rd2, IgnoreSizeLimit: ignore}
					v2, ok2 := r2.readRaw(1, n)
					_, err2 := r2.Reset(nil)

					require.Equal(t, ok1, ok2, name)
					require.Equal(t, fmt.Sprint(err1), fmt.Sprint(err2), name)
					require.Equal(t, rem1(), rem2(), "%s: input position", name)
					if ok1 {
						require.Equal(t, v1, v2, name)
					}
				}
			}
		}
	}
}

// The size limit check is unchanged at the boundary.
func TestReadRaw_SizeLimit(t *testing.T) {
	for _, n := range []uint64{MaxValueSize, MaxValueSize + 1, 1 << 40} {
		r := NewReader(bytes.NewBuffer([]byte{1, 2, 3}))
		_, ok := r.readRaw(1, n)
		require.False(t, ok)
		_, err := r.Reset(nil)
		require.EqualError(t, err, "failed to read field: EOF")

		r = NewReader(bufio.NewReader(bytes.NewReader([]byte{1, 2, 3})))
		_, ok = r.readRaw(1, n)
		require.False(t, ok)
		_, err = r.Reset(nil)
		require.EqualError(t, err, fmt.Sprintf("failed to read field: too big: %d > %d", n, MaxValueSize))
	}
}

// A declared length beyond the input is refused without allocating it, for
// every kind of reader, including with the size limit disabled (#4637).
func TestReadRaw_DeclaredLengthDoesNotDriveAllocation(t *testing.T) {
	for _, src := range rawSources {
		for _, ignore := range []bool{false, true} {
			for _, n := range []uint64{1 << 23, MaxValueSize - 1, 1 << 30, 1 << 40, 1 << 63, 1<<64 - 1} {
				if !ignore && n >= MaxValueSize {
					continue // Refused by the limit before anything else
				}
				rd, _ := src.make([]byte{1, 2, 3})
				r := &Reader{r: rd, IgnoreSizeLimit: ignore}
				var ok bool
				var before, after runtime.MemStats
				runtime.GC()
				runtime.ReadMemStats(&before)
				_, ok = r.readRaw(1, n)
				runtime.ReadMemStats(&after)
				require.False(t, ok)
				alloc := after.TotalAlloc - before.TotalAlloc
				require.Less(t, alloc, uint64(1<<20), "%s ignore=%v n=%d allocated %d bytes", src.name, ignore, n, alloc)
			}
		}
	}
}
