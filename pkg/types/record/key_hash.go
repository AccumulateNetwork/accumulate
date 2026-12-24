// Copyright 2025 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package record

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"sync"
)

const KeyHashLength = 32

const debugPrintKeys = false

var debugKeyMap = map[KeyHash]string{}
var debugKeyMu = new(sync.RWMutex)

type KeyHash [KeyHashLength]byte

// String hex encodes the key. If debugging is enabled, String looks up the original composite key.
func (k KeyHash) String() string {
	if len(k) == 0 {
		return "(empty)"
	}
	if !debugKeys {
		return fmt.Sprintf("%X", k[:])
	}

	debugKeyMu.RLock()
	v := debugKeyMap[k]
	debugKeyMu.RUnlock()

	if v != "" {
		return v
	}
	return fmt.Sprintf("%X", k[:])
}

// MarshalJSON is implemented for JSON-based logging
func (k KeyHash) MarshalJSON() ([]byte, error) {
	return json.Marshal(k.String())
}

// Append extends the key hash with the given key parts. Append panics if a
// part has a type that has no key hash encoding, such as a transaction ID or a
// time; use [KeyHash.TryAppend] for keys that come from outside the node.
func (k KeyHash) Append(key ...interface{}) KeyHash {
	h, err := k.TryAppend(key...)
	if err != nil {
		panic(err)
	}
	return h
}

// TryAppend extends the key hash with the given key parts. TryAppend returns
// the same hash as [KeyHash.Append] wherever Append succeeds, and returns an
// error instead of panicking for a part whose type has no key hash encoding.
// Transaction IDs and times can be record key parts, but no database record
// is keyed by one, so there is no established hash for them and none is
// invented here.
func (k KeyHash) TryAppend(key ...interface{}) (KeyHash, error) {
	// If k is the zero value, don't stringify it
	var s string
	if debugKeys && k != (KeyHash{}) {
		s = k.String()
	}

	for _, key := range key {
		bytes, printv, err := convert(key)
		if err != nil {
			return KeyHash{}, err
		}
		b := make([]byte, KeyHashLength+len(bytes))
		copy(b, k[:])
		copy(b[KeyHashLength:], bytes)
		k = sha256.Sum256(b)

		if debugKeys {
			if printv {
				s += fmt.Sprintf(".%v", key)
			} else {
				s += fmt.Sprintf(".%X", bytes)
			}
		}
	}

	if !debugKeys {
		return k, nil
	}

	// If k was originally the zero value, remove the leading dot
	if len(s) > 0 && s[0] == '.' {
		s = s[1:]
	}

	debugKeyMu.Lock()
	debugKeyMap[k] = s
	debugKeyMu.Unlock()

	if debugPrintKeys {
		fmt.Printf("Key %s => %X\n", s, k[:]) //nolint:noprint
	}
	return k, nil
}

func convert(key interface{}) (bytes []byte, printVal bool, err error) {
	bytes, err = tryKeyBytes(key)
	if err != nil {
		return nil, false, err
	}

	switch key.(type) {
	case nil, []byte, [32]byte, *[32]byte, interface{ Bytes() []byte }:
		return bytes, false, nil
	default:
		return bytes, true, nil
	}
}

func tryKeyBytes(v interface{}) ([]byte, error) {
	switch v := v.(type) {
	case nil:
		return []byte{}, nil
	case []byte:
		return v, nil
	case [32]byte:
		return v[:], nil
	case *[32]byte:
		return v[:], nil
	case string:
		return []byte(v), nil
	case interface{ Bytes() []byte }:
		return v.Bytes(), nil
	case interface{ AccountID() []byte }:
		return v.AccountID(), nil
	case uint:
		return encodeUint(uint64(v)), nil
	case uint8:
		return encodeUint(uint64(v)), nil
	case uint16:
		return encodeUint(uint64(v)), nil
	case uint32:
		return encodeUint(uint64(v)), nil
	case uint64:
		return encodeUint(v), nil
	case int:
		return encodeInt(int64(v)), nil
	case int8:
		return encodeInt(int64(v)), nil
	case int16:
		return encodeInt(int64(v)), nil
	case int32:
		return encodeInt(int64(v)), nil
	case int64:
		return encodeInt(v), nil
	default:
		return nil, fmt.Errorf("cannot use %T as a v", v)
	}
}

func encodeUint(v uint64) []byte {
	var buf [16]byte
	n := binary.PutUvarint(buf[:], v)
	return buf[:n]
}

func encodeInt(v int64) []byte {
	var buf [16]byte
	n := binary.PutVarint(buf[:], v)
	return buf[:n]
}
