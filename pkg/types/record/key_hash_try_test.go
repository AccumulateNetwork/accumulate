// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package record_test

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"math/rand"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	. "gitlab.com/accumulatenetwork/accumulate/pkg/types/record"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// Key hashes are BPT keys: they must not change. These values were computed
// with the key hashing as it was before TryHash was added.
func TestKeyHash_Golden(t *testing.T) {
	cases := []struct {
		key  *Key
		hash string
	}{
		{NewKey("Account", protocol.AccountUrl("foo.acme"), "MainChain", "Element", uint64(7)), "26cbdfe4b3a29d8e088eb41023b99eeedaaadb1dc864a073b7399115d127d599"},
		{NewKey(int64(-5), uint64(1<<40), "x", [32]byte{1, 2, 3}, []byte{9, 8}), "5c0e1d6ddd9ea7cdcf897361840af300a83702e483c002d19e224bd4ae65b153"},
		{NewKey(KeyHash{4, 5}, "Url"), "ab697e25f689cf69933d824068836012cf1a60193f83093e0db9569fb59b45ba"},
	}
	for _, c := range cases {
		h := c.key.Copy().Hash()
		require.Equal(t, c.hash, hex.EncodeToString(h[:]))

		th, err := c.key.Copy().TryHash()
		require.NoError(t, err)
		require.Equal(t, c.hash, hex.EncodeToString(th[:]))
	}
}

// referenceKeyHash is the key hash as documented by the original
// implementation: each part's bytes are appended to the running hash.
func referenceKeyHash(parts ...any) [32]byte {
	var h [32]byte
	for _, p := range parts {
		var b []byte
		switch p := p.(type) {
		case string:
			b = []byte(p)
		case []byte:
			b = p
		case [32]byte:
			b = p[:]
		case *url.URL:
			b = p.AccountID()
		case uint64:
			b = binary.AppendUvarint(nil, p)
		case int64:
			b = binary.AppendVarint(nil, p)
		default:
			panic("unsupported")
		}
		h = sha256.Sum256(append(h[:], b...))
	}
	return h
}

// For every key that hashes, TryHash and Hash agree with the original
// algorithm.
func TestKeyHash_TryHashMatchesHash(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for range 500 {
		parts := make([]any, 1+rng.Intn(6))
		for i := range parts {
			switch rng.Intn(6) {
			case 0:
				parts[i] = "s" + string(rune('a'+rng.Intn(26)))
			case 1:
				b := make([]byte, rng.Intn(40))
				rng.Read(b)
				parts[i] = b
			case 2:
				var h [32]byte
				rng.Read(h[:])
				parts[i] = h
			case 3:
				parts[i] = protocol.AccountUrl("foo", "bar")
			case 4:
				parts[i] = rng.Uint64()
			default:
				parts[i] = rng.Int63() - rng.Int63()
			}
		}
		want := referenceKeyHash(parts...)
		require.Equal(t, want, [32]byte(NewKey(parts...).Hash()))
		got, err := NewKey(parts...).TryHash()
		require.NoError(t, err)
		require.Equal(t, want, [32]byte(got))
	}
}

// A key with a transaction ID or time part has no hash. TryHash refuses it
// instead of panicking.
func TestKeyHash_TryHashRefusesUnhashableParts(t *testing.T) {
	txid := protocol.AccountUrl("foo").WithTxID([32]byte{1})
	for _, k := range []*Key{
		NewKey("Account", txid),
		NewKey(txid),
		NewKey(KeyHash{1}, txid),
		NewKey("Time", time.Unix(1000, 0).UTC()),
	} {
		require.NotPanics(t, func() {
			_, err := k.TryHash()
			require.Error(t, err)
		})
		require.Panics(t, func() { k.Hash() })

		// A key decoded from bytes behaves the same (a key hash part does
		// not marshal)
		if _, ok := k.Get(0).(KeyHash); ok {
			continue
		}
		b, err := k.MarshalBinary()
		require.NoError(t, err)
		var l Key
		require.NoError(t, l.UnmarshalBinary(b))
		_, err = l.TryHash()
		require.Error(t, err)
	}
}
