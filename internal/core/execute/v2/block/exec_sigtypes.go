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

// checkEnvelopeSignatureTypes applies [execute.CheckEnvelopeSignatureTypes]
// with the active executor version. It is for validating a submission, which
// is judged against the version the next block will execute with; a block
// judges its envelopes with [Block.checkEnvelopeSignatureTypes].
func (x *Executor) checkEnvelopeSignatureTypes(envelope *messaging.Envelope) error {
	return execute.CheckEnvelopeSignatureTypes(x.globals().Active.ExecutorVersion, envelope)
}

// checkEnvelopeSignatureTypes applies [execute.CheckEnvelopeSignatureTypes]
// with the executor version of the block being processed, so every node
// decides a committed envelope the same way whatever its executor last
// loaded.
func (b *Block) checkEnvelopeSignatureTypes(envelope *messaging.Envelope) error {
	return execute.CheckEnvelopeSignatureTypes(b.executorVersion, envelope)
}
