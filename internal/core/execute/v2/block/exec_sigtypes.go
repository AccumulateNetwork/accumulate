// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package block

import (
	"gitlab.com/accumulatenetwork/accumulate/internal/core/execute"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// checkEnvelopeWireElements applies [execute.CheckEnvelopeWireElements] with
// the active executor version and the pending one, which differs from the
// active one only during the block that applies a version change. It is for
// validating a submission, which is judged against the version the next block
// will execute with; a block judges its envelopes with
// [Block.checkEnvelopeWireElements].
func (x *Executor) checkEnvelopeWireElements(envelope *messaging.Envelope) error {
	g := x.globals()
	return execute.CheckEnvelopeWireElements(g.Active.ExecutorVersion, g.Pending.ExecutorVersion, envelope)
}

// checkEnvelopeWireElements applies [execute.CheckEnvelopeWireElements] with
// the executor version of the block being processed, so every node decides a
// committed envelope the same way whatever its executor last loaded. The
// pending version is the executor's own for an executing block. A collected
// block does not know it, so it takes the latest: classification then admits
// what only the pending version could admit (a network update's
// SetSignaturePolicy from the Directory Network, see
// [execute.CheckEnvelopeWireElements]) and leaves the decision to execution,
// which applies that operation only for an authentic network update.
func (b *Block) checkEnvelopeWireElements(envelope *messaging.Envelope) error {
	pending := protocol.ExecutorVersionLatest
	if !b.collected {
		pending = b.Executor.globals().Pending.ExecutorVersion
	}
	return execute.CheckEnvelopeWireElements(b.executorVersion, pending, envelope)
}
