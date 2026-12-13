// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package block

import (
	"gitlab.com/accumulatenetwork/accumulate/internal/core/execute"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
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
// pending version is the executor's own for an executing block.
//
// A collected block does not know the pending version, and it must not guess
// high: an envelope it admits is held in staging and released without this
// check, so admitting what executing peers refuse (a network update's
// SetSignaturePolicy from the Directory Network, before the partition has
// received the activation of V2Wallops) would leave the joining node holding
// what its peers do not. It takes the pending version to be the active one
// and refuses the exception. The error is on the safe side: an envelope that
// is not staged is executed by Process, which decides it with the live
// pending version, and a message the peers delivered is covered by the pulled
// state.
func (b *Block) checkEnvelopeWireElements(envelope *messaging.Envelope) error {
	pending := b.executorVersion
	if !b.collected {
		pending = b.Executor.globals().Pending.ExecutorVersion
	}
	return execute.CheckEnvelopeWireElements(b.executorVersion, pending, envelope)
}

// checkStagedEnvelopeWireElements applies [execute.CheckEnvelopeWireElements]
// for staging, with the executor version of the block as both the active and
// the pending version, in an executing block as in a collected one. Staging
// classifies the envelopes before any of them runs, so an executing block and
// a collected block stage the same envelopes even if something before
// classification changed the pending version. An envelope this refuses and
// [Block.checkEnvelopeWireElements] admits is executed by Process instead of
// staged.
func (b *Block) checkStagedEnvelopeWireElements(envelope *messaging.Envelope) error {
	return execute.CheckEnvelopeWireElements(b.executorVersion, b.executorVersion, envelope)
}
