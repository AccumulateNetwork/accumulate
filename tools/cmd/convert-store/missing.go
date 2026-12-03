// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package main

import (
	"bufio"
	"context"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"

	"gitlab.com/accumulatenetwork/accumulate/internal/logging"
)

// missingQuiet, once set, makes the missing log drop what it would write:
// collecting the converted store for --verify misses the same messages the
// source's collect did, and they are listed once.
var missingQuiet atomic.Bool

// missingLog takes the error collect logs for each message a chain names that
// the store does not hold -- mainnet's pre-reorg messages, which the sidecar
// serves -- and writes the hashes to a file instead of the log: Cyclops has
// tens of millions of them.
type missingLog struct {
	next slog.Handler
	mu   *sync.Mutex
	w    *bufio.Writer
	n    *int64
}

const missingMsg = "Failed to collect message"

func newMissingLog(next slog.Handler, path string) (*missingLog, func() (int64, error), error) {
	f, err := os.Create(path)
	if err != nil {
		return nil, nil, err
	}
	h := &missingLog{next: next, mu: new(sync.Mutex), w: bufio.NewWriterSize(f, 1<<20), n: new(int64)}
	done := func() (int64, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		if err := h.w.Flush(); err != nil {
			return *h.n, err
		}
		return *h.n, f.Close()
	}
	return h, done, nil
}

func (h *missingLog) Enabled(ctx context.Context, l slog.Level) bool { return h.next.Enabled(ctx, l) }

func (h *missingLog) Handle(ctx context.Context, r slog.Record) error {
	if r.Message != missingMsg {
		return h.next.Handle(ctx, r)
	}
	if missingQuiet.Load() {
		return nil
	}
	var hash, source, account, mismatch string
	r.Attrs(func(a slog.Attr) bool {
		switch a.Key {
		case "hash":
			switch b := a.Value.Any().(type) {
			case [32]byte:
				hash = hex.EncodeToString(b[:])
			case logging.LogAsHexValue:
				hash = hex.EncodeToString(b)
			default:
				hash = a.Value.String()
			}
		case "source":
			source = a.Value.String()
		case "account":
			account = a.Value.String()
		case "error":
			if a.Value.String() == "content does not match the hash" {
				mismatch = " mismatch"
			}
		}
		return true
	})
	h.mu.Lock()
	defer h.mu.Unlock()
	*h.n++
	_, err := fmt.Fprintf(h.w, "%s %s %q%s\n", hash, account, source, mismatch)
	return err
}

func (h *missingLog) WithAttrs(as []slog.Attr) slog.Handler {
	c := *h
	c.next = h.next.WithAttrs(as)
	return &c
}

func (h *missingLog) WithGroup(name string) slog.Handler {
	c := *h
	c.next = h.next.WithGroup(name)
	return &c
}
