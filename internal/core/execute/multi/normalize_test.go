// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package execute

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/execute"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// A block of the v1 executor normalizes as v1 did, through the multi-executor
// block the ABCI holds, so that delivery refuses an envelope exactly when v1
// did; any later block normalizes with every check (#4667).
func TestBlockNormalizesAsItsExecutor(t *testing.T) {
	env := func() *messaging.Envelope {
		return &messaging.Envelope{Signatures: []protocol.Signature{
			&protocol.ED25519Signature{TransactionHash: [32]byte{1}},
		}}
	}

	var v1 execute.Block = &multiBlock{Block: &BlockV1{}}
	n, ok := v1.(execute.EnvelopeNormalizer)
	require.True(t, ok)
	_, err := n.Normalize(env())
	require.NoError(t, err)

	var later execute.Block = &multiBlock{Block: laterBlock{}}
	n, ok = later.(execute.EnvelopeNormalizer)
	require.True(t, ok)
	_, err = n.Normalize(env())
	require.Error(t, err)
}

type laterBlock struct{ execute.Block }
