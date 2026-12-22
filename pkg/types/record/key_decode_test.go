// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package record

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"math/rand"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/encoding"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	binary2 "gitlab.com/accumulatenetwork/core/schema/pkg/binary"
)

// referenceUnmarshal is the key decoder as it was before #4637, which
// allocated the declared component count up front. It is kept here only to
// check that the bounded decoder gives the same result for every input the old
// one did not crash on. ok is false if the old decoder would have panicked.
func referenceUnmarshal(b []byte) (values []any, err error, ok bool) {
	br := encoding.BytesReader(bytes.NewBuffer(b))
	n, err := binary.ReadUvarint(br)
	if err != nil {
		return nil, errors.UnknownError.WithFormat("decode Key: %w", err), true
	}
	if n > 1<<16 {
		return nil, nil, false // Would have allocated n slots or panicked
	}
	values = make([]any, n)
	r := encoding.NewReader(br)
	for i := range values {
		v, err := binary.ReadUvarint(br)
		if err != nil {
			return nil, errors.UnknownError.WithFormat("decode Key: %w", err), true
		}
		p, err := newKeyPart(typeCode(v))
		if err != nil {
			return nil, errors.UnknownError.Wrap(err), true
		}
		if p.ReadBinary(r) != nil {
			return nil, nil, false // The old decoder dereferenced nil here
		}
		values[i] = p.Value()
	}
	_, err = r.Reset(nil)
	if err != nil {
		return nil, errors.UnknownError.WithFormat("decode Key: %w", err), true
	}
	return values, nil, true
}

func randomKeyPart(rng *rand.Rand) any {
	switch rng.Intn(8) {
	case 0:
		return rng.Int63() - rng.Int63()
	case 1:
		return rng.Uint64()
	case 2:
		b := make([]byte, rng.Intn(40))
		rng.Read(b)
		return string(b)
	case 3:
		var h [32]byte
		rng.Read(h[:])
		return h
	case 4:
		b := make([]byte, 1+rng.Intn(40))
		rng.Read(b)
		return b
	case 5:
		return url.MustParse("acc://foo.acme/bar")
	case 6:
		return url.MustParse("acc://foo.acme").WithTxID([32]byte{byte(rng.Intn(256))})
	default:
		return time.Unix(rng.Int63n(1<<40), 0).UTC()
	}
}

// Every valid encoding decodes to the value it encodes, including keys longer
// than the initial capacity and the empty key.
func TestKeyDecode_RoundTrip(t *testing.T) {
	rng := rand.New(rand.NewSource(4637))
	for _, n := range []int{0, 1, 2, 5, 15, 16, 17, 40, 200} {
		for range 20 {
			parts := make([]any, n)
			for i := range parts {
				parts[i] = randomKeyPart(rng)
			}
			k := NewKey(parts...)
			if n == 0 {
				k = new(Key)
			}
			b, err := k.MarshalBinary()
			require.NoError(t, err)

			// V1 decoder from bytes
			var l Key
			require.NoError(t, l.UnmarshalBinary(b))
			require.True(t, k.Equal(&l))
			require.NotNil(t, l.values)
			c, err := l.MarshalBinary()
			require.NoError(t, err)
			require.Equal(t, b, c)

			// V1 decoder from a reader without Len
			var m Key
			require.NoError(t, m.UnmarshalBinaryFrom(bufio.NewReader(bytes.NewReader(b))))
			require.True(t, k.Equal(&m))

			// V2 decoder
			var o Key
			require.NoError(t, o.UnmarshalBinaryV2(binary2.NewDecoder(bytes.NewReader(b))))
			require.True(t, k.Equal(&o))
			require.NotNil(t, o.values)

			// Same as the old decoder
			v, err, ok := referenceUnmarshal(b)
			require.True(t, ok)
			require.NoError(t, err)
			requireSameParts(t, v, l.values)
		}
	}
}

// For arbitrary (mostly malformed) input, the bounded decoder returns exactly
// what the old decoder returned, wherever the old decoder did not crash.
func TestKeyDecode_SameAsBefore(t *testing.T) {
	rng := rand.New(rand.NewSource(4637))
	var inputs [][]byte
	for range 2000 {
		parts := make([]any, rng.Intn(6))
		for i := range parts {
			parts[i] = randomKeyPart(rng)
		}
		b, err := (&Key{values: parts}).MarshalBinary()
		require.NoError(t, err)
		inputs = append(inputs, b)

		// Truncated
		if len(b) > 0 {
			inputs = append(inputs, b[:rng.Intn(len(b))])
		}

		// Mutated
		c := bytes.Clone(b)
		for range 1 + rng.Intn(3) {
			if len(c) > 0 {
				c[rng.Intn(len(c))] = byte(rng.Intn(256))
			}
		}
		inputs = append(inputs, c)

		// Random bytes with a small declared count
		d := make([]byte, 1+rng.Intn(30))
		rng.Read(d)
		d[0] = byte(rng.Intn(8))
		inputs = append(inputs, d)
	}

	var compared int
	for _, b := range inputs {
		want, wantErr, ok := referenceUnmarshal(b)
		var k Key
		err := k.UnmarshalBinary(b)
		if !ok {
			// The old decoder crashed; the new one must refuse
			require.Error(t, err, "%x", b)
			continue
		}
		compared++
		if wantErr != nil {
			require.Error(t, err, "%x", b)
			require.Equal(t, wantErr.Error(), err.Error(), "%x", b)
			continue
		}
		require.NoError(t, err, "%x", b)
		requireSameParts(t, want, k.values)
	}
	require.Greater(t, compared, 4000)
}

// Malformed keys are refused, without panicking and without allocating for
// a declared count or length the input does not hold (#4637).
func TestKeyDecode_Malformed(t *testing.T) {
	cases := map[string][]byte{
		"empty":                     {},
		"truncated count":           {0x80},
		"count 2^20, no components": {0x80, 0x80, 0x40},
		"count 2^32-1, one string":  {0xff, 0xff, 0xff, 0xff, 0x0f, 0x04, 0x01, 'a'},
		"count 2^63":                {0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x01},
		"count 2^64-1":              {0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01},
		"missing type code":         {0x01},
		"unknown type code":         {0x01, 0x63},
		"string length 2^23":        {0x01, 0x04, 0x80, 0x80, 0x80, 0x04, 'a'},
		"string length 2^24":        {0x01, 0x04, 0x80, 0x80, 0x80, 0x08, 'a'},
		"bytes length 2^23":         {0x01, 0x06, 0x80, 0x80, 0x80, 0x04, 'a'},
		"string length 2^63":        {0x01, 0x04, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x01},
		"url length 2^23":           {0x01, 0x07, 0x80, 0x80, 0x80, 0x04, 'a'},
		"empty url":                 {0x01, 0x07, 0x00},
		"invalid url":               {0x01, 0x07, 0x01, '%'},
		"empty txid":                {0x01, 0x0e, 0x00},
		"invalid txid":              {0x01, 0x0e, 0x01, 'x'},
		"truncated hash":            {0x01, 0x05, 0x01, 0x02},
		"string then bad url":       {0x02, 0x04, 0x01, 'a', 0x07, 0x00},
	}
	for name, b := range cases {
		t.Run(name, func(t *testing.T) {
			for kind, rd := range map[string]func() error{
				"bytes":  func() error { return new(Key).UnmarshalBinary(b) },
				"bufio":  func() error { return new(Key).UnmarshalBinaryFrom(bufio.NewReader(bytes.NewReader(b))) },
				"binary": func() error { return new(Key).UnmarshalBinaryV2(binary2.NewDecoder(bytes.NewReader(b))) },
			} {
				// The V2 decoder reads byte lengths with an external module
				// (core/schema) that allocates the declared length; it is
				// only used for the node's own database files. Here only its
				// component count is checked.
				if kind == "binary" && strings.Contains(name, "length") {
					continue
				}

				var err error
				n := allocated(func() { err = rd() })
				require.Error(t, err, kind)
				require.Less(t, n, uint64(1<<20), "%s allocated %d bytes", kind, n)
			}
		})
	}
}

// requireSameParts checks that two decoded component lists hold the same
// values of the same types.
func requireSameParts(t *testing.T, want, got []any) {
	t.Helper()
	require.Equal(t, want == nil, got == nil)
	require.Len(t, got, len(want))
	for i := range want {
		require.Equal(t, reflect.TypeOf(want[i]), reflect.TypeOf(got[i]))
		require.True(t, keyPartsEqual(want[i], got[i]), "part %d: %v != %v", i, want[i], got[i])
	}
}

func allocated(fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}
