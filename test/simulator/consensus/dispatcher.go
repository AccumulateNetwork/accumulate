// Copyright 2025 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package consensus

import (
	"bytes"
	"context"
	"crypto/sha256"
	"sort"
	"sync"

	"gitlab.com/accumulatenetwork/accumulate/internal/api/routing"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
)

type Dispatcher struct {
	router routing.Router
	mu     *sync.Mutex
	queue  []Message

	// Hold mode (simulator equivalence dumps only): submissions wait in queue
	// until Release moves them to ready, and only ready messages are received.
	hold    bool
	ready   []Message
	closed  bool
	onEmpty func()
	filter  func(*messaging.Envelope) bool
}

// SetReleaseFilter makes Release drop every envelope for which keep returns
// false. In hold mode a dispatch interceptor runs here, in the step's goroutine
// and in a fixed order, instead of in whichever task submitted.
func (d *Dispatcher) SetReleaseFilter(keep func(*messaging.Envelope) bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.filter = keep
}

// Hold makes the dispatcher keep what is submitted until Release.
func (d *Dispatcher) Hold() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.hold = true
}

// Release makes everything submitted so far available to Receive. Concurrent
// background tasks submit in any order, so anchors and synthetic messages are
// put in order of destination, source, sequence number and envelope hash; other
// envelopes keep their submission order after them.
func (d *Dispatcher) Release() {
	d.mu.Lock()
	defer d.mu.Unlock()
	keys := make(map[Message]heldKey, len(d.queue))
	for _, m := range d.queue {
		keys[m] = heldKeyOf(m)
	}
	sort.SliceStable(d.queue, func(i, j int) bool {
		return keys[d.queue[i]].less(keys[d.queue[j]])
	})
	for _, m := range d.queue {
		if sub, ok := m.(*SubmitEnvelope); ok && d.filter != nil && !d.filter(sub.Envelope) {
			continue
		}
		d.ready = append(d.ready, m)
	}
	d.queue = nil
}

type heldKey struct {
	network string
	kind    int // 1 anchor, 2 synthetic, 3 other
	source  string
	number  uint64
	hash    [32]byte
}

func heldKeyOf(m Message) heldKey {
	k := heldKey{kind: 3}
	sub, ok := m.(*SubmitEnvelope)
	if !ok || sub.Envelope == nil || len(sub.Envelope.Messages) == 0 {
		return k
	}
	k.network = sub.Network
	var seq messaging.Message
	switch msg := sub.Envelope.Messages[0].(type) {
	case *messaging.BlockAnchor:
		k.kind, seq = 1, msg.Anchor
	case *messaging.SyntheticMessage:
		k.kind, seq = 2, msg.Message
	case *messaging.BadSyntheticMessage:
		k.kind, seq = 2, msg.Message
	default:
		return k
	}
	if s, ok := seq.(*messaging.SequencedMessage); ok {
		k.source, k.number = s.Source.String(), s.Number
	}
	if b, err := sub.Envelope.MarshalBinary(); err == nil {
		k.hash = sha256.Sum256(b)
	}
	return k
}

func (a heldKey) less(b heldKey) bool {
	if a.network != b.network {
		return a.network < b.network
	}
	if a.kind != b.kind {
		return a.kind < b.kind
	}
	if a.kind == 3 {
		return false
	}
	if a.source != b.source {
		return a.source < b.source
	}
	if a.number != b.number {
		return a.number < b.number
	}
	return bytes.Compare(a.hash[:], b.hash[:]) < 0
}

// CloseWhenDrained calls fn once the dispatcher is closed and has handed out
// everything it holds; at once if it is not holding anything.
func (d *Dispatcher) CloseWhenDrained(fn func()) {
	d.mu.Lock()
	if !d.hold || len(d.queue)+len(d.ready) == 0 {
		d.mu.Unlock()
		fn()
		return
	}
	d.closed, d.onEmpty = true, fn
	d.mu.Unlock()
}

func NewDispatcher(router routing.Router) *Dispatcher {
	return &Dispatcher{router: router, mu: new(sync.Mutex)}
}

func (d *Dispatcher) Close() { /* Nothing to do */ }

// Submit adds an envelope to the queue.
func (d *Dispatcher) Submit(ctx context.Context, dest *url.URL, envelope *messaging.Envelope) error {
	partition, err := d.router.RouteAccount(dest)
	if err != nil {
		return err
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	d.queue = append(d.queue, &SubmitEnvelope{
		Network:  partition,
		Envelope: envelope,
	})
	return nil
}

// Send does nothing.
func (d *Dispatcher) Send(context.Context) <-chan error {
	ch := make(chan error)
	close(ch)
	return ch
}

// Receive returns the queued messages.
func (d *Dispatcher) Receive(messages ...Message) ([]Message, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.hold {
		ready := d.ready
		d.ready = nil
		if d.closed && len(d.queue) == 0 && d.onEmpty != nil {
			// Unregistering swaps the hub's module list atomically; it does
			// not take the hub's lock
			d.onEmpty()
			d.onEmpty = nil
		}
		return ready, nil
	}
	queue := d.queue
	d.queue = nil
	return queue, nil
}
