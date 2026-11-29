// Copyright 2025 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package sidecar

import (
	"sync/atomic"
	"time"
)

// Health records how a sidecar's reads have gone. [Client] reports a read it
// could not answer as not found, so a reader that keeps what it derives from
// the sidecar (a count, a routing table) needs this to tell an answer from
// an outage. Share one Health between a client and its [Client.AsEra].
type Health struct {
	failures atomic.Uint64
	lastFail atomic.Int64 // unix nanoseconds
	lastOK   atomic.Int64
}

func (h *Health) fail() {
	if h != nil {
		h.failures.Add(1)
		h.lastFail.Store(time.Now().UnixNano())
	}
}

func (h *Health) ok() {
	if h != nil {
		h.lastOK.Store(time.Now().UnixNano())
	}
}

// Failures returns the number of reads that have failed so far. A reader can
// compare it before and after deriving something, and discard the result if
// a read failed in between.
func (h *Health) Failures() uint64 {
	if h == nil {
		return 0
	}
	return h.failures.Load()
}

// Down reports whether the last read failed, within window. A read that
// succeeds, or answers not found, ends it.
func (h *Health) Down(window time.Duration) bool {
	if h == nil {
		return false
	}
	fail := h.lastFail.Load()
	return fail != 0 && fail > h.lastOK.Load() && time.Since(time.Unix(0, fail)) < window
}
