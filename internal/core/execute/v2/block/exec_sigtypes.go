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
// active one only during the block that applies a version change.
func (x *Executor) checkEnvelopeWireElements(envelope *messaging.Envelope) error {
	return execute.CheckEnvelopeWireElements(x.globals.Active.ExecutorVersion, x.globals.Pending.ExecutorVersion, envelope)
}
