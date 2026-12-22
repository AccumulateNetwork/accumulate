// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package encoding

import (
	"bytes"
	"fmt"
	"io"
	"math"
)

// maxUncheckedAlloc is the largest declared length allocated up front when the
// reader cannot report how many bytes remain. Larger reads grow their buffer
// as data arrives.
const maxUncheckedAlloc = 1 << 16

// ReadFull reads exactly n bytes from rd. It returns the same bytes, byte
// count and error as [io.ReadFull] with a buffer of length n, but when n is
// large it allocates in proportion to the bytes actually read rather than to
// n. Use it wherever n is a length declared by the input (a peer, a client or
// a file), so a large declared length with a short body cannot force a large
// allocation.
//
// A length no input can hold (over [math.MaxInt64]) is refused with an error.
func ReadFull(rd io.Reader, n uint64) ([]byte, int, error) {
	if n > math.MaxInt64 {
		return nil, 0, fmt.Errorf("length too big: %d", n)
	}
	if n <= maxUncheckedAlloc {
		b := make([]byte, n)
		m, err := io.ReadFull(rd, b)
		return b, m, err
	}

	buf := new(bytes.Buffer)
	m, err := io.CopyN(buf, rd, int64(n))
	if err == io.EOF && m > 0 {
		// Match io.ReadFull: EOF only if nothing was read
		err = io.ErrUnexpectedEOF
	}
	return buf.Bytes(), int(m), err
}
