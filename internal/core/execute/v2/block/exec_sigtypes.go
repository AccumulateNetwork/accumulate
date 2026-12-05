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
// with the active executor version.
func (x *Executor) checkEnvelopeSignatureTypes(envelope *messaging.Envelope) error {
	return execute.CheckEnvelopeSignatureTypes(x.globals.Active.ExecutorVersion, envelope)
}
