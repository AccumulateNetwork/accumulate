// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package messaging

import (
	"bytes"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/record"
)

// envelopeWithKey returns a marshalled envelope carrying a block summary whose
// record update key is encoded as keyBytes. keyBytes must be exactly 10 bytes,
// the length of the encoding of the placeholder key.
func envelopeWithKey(t *testing.T, keyBytes []byte) []byte {
	t.Helper()

	placeholder, err := record.NewKey("abcdefg").MarshalBinary()
	require.NoError(t, err)
	require.Len(t, keyBytes, len(placeholder))

	env := &Envelope{Messages: []Message{&BlockSummary{
		Partition:     "BVN0",
		Index:         1,
		RecordUpdates: []*RecordUpdate{{Key: record.NewKey("abcdefg"), Value: []byte{1}}},
	}}}
	b, err := env.MarshalBinary()
	require.NoError(t, err)
	require.Equal(t, 1, bytes.Count(b, placeholder))
	return bytes.Replace(b, placeholder, keyBytes, 1)
}

func allocatedBy(fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// A submitted envelope reaches the record key decoder (a block summary's
// record update carries a key). A key that declares more components than its
// input holds must be refused without allocating for the declared count
// (#4637).
func TestEnvelope_KeyCountDoesNotDriveAllocation(t *testing.T) {
	// Sanity: the placeholder round trips.
	good := envelopeWithKey(t, mustKey(t, "abcdefg"))
	env := new(Envelope)
	require.NoError(t, env.UnmarshalBinary(good))
	require.True(t, record.NewKey("abcdefg").Equal(env.Messages[0].(*BlockSummary).RecordUpdates[0].Key))

	cases := map[string][]byte{
		// Declares 2^20 components (16 MiB of slots before the fix), holds one
		// string component.
		"count 2^20": {0x80, 0x80, 0x40, 0x04, 0x05, 'a', 'b', 'c', 'd', 'e'},
		// Declares 2^32-1 components (64 GiB of slots before the fix).
		"count 2^32-1": {0xff, 0xff, 0xff, 0xff, 0x0f, 0x04, 0x03, 'a', 'b', 'c'},
		// Declares 2^63 components.
		"count 2^63": {0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x01},
	}
	for name, kb := range cases {
		t.Run(name, func(t *testing.T) {
			raw := envelopeWithKey(t, kb)
			var err error
			n := allocatedBy(func() { err = new(Envelope).UnmarshalBinary(raw) })
			require.Error(t, err)
			require.Less(t, n, uint64(1<<20), "decoding allocated %d bytes", n)
		})
	}
}

// A key string component that declares more bytes than the input holds is
// refused without allocating the declared length.
func TestEnvelope_KeyStringLengthDoesNotDriveAllocation(t *testing.T) {
	// One component, a string declaring 2^23 bytes (8 MiB, under the 16 MiB
	// value limit), with only a few bytes present.
	raw := envelopeWithKey(t, []byte{0x01, 0x04, 0x80, 0x80, 0x80, 0x04, 'a', 'b', 'c', 'd'})
	var err error
	n := allocatedBy(func() { err = new(Envelope).UnmarshalBinary(raw) })
	require.Error(t, err)
	require.Less(t, n, uint64(1<<20), "decoding allocated %d bytes", n)
}

func mustKey(t *testing.T, v ...any) []byte {
	b, err := record.NewKey(v...).MarshalBinary()
	require.NoError(t, err)
	return b
}

// A key URL or transaction ID component that is empty or does not parse is
// refused instead of crashing the decoder.
func TestEnvelope_KeyWithMissingURLIsRefused(t *testing.T) {
	cases := map[string][]byte{
		"empty url":    {0x02, 0x04, 0x05, 'a', 'b', 'c', 'd', 'e', 0x07, 0x00},
		"empty txid":   {0x02, 0x04, 0x05, 'a', 'b', 'c', 'd', 'e', 0x0e, 0x00},
		"invalid url":  {0x02, 0x04, 0x04, 'a', 'b', 'c', 'd', 0x07, 0x01, '%'},
		"invalid txid": {0x02, 0x04, 0x04, 'a', 'b', 'c', 'd', 0x0e, 0x01, 'x'},
	}
	for name, kb := range cases {
		t.Run(name, func(t *testing.T) {
			raw := envelopeWithKey(t, kb)
			require.NotPanics(t, func() {
				require.Error(t, new(Envelope).UnmarshalBinary(raw))
			})
		})
	}
}
