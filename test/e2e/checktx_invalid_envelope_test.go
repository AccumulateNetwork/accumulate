// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package e2e

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/execute"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	. "gitlab.com/accumulatenetwork/accumulate/protocol"
	. "gitlab.com/accumulatenetwork/accumulate/test/harness"
	"gitlab.com/accumulatenetwork/accumulate/test/simulator"
)

// CheckTx refuses an envelope if any of its messages fails, even when none of
// them is a user message (#4673). Anchors keep flowing, and an anchor that
// arrives again after it was delivered is still admitted.
func TestCheckTxRefusesInvalidSystemEnvelope(t *testing.T) {
	// Capture an anchor included in a block of the BVN
	var captured []messaging.Message
	sim := NewSim(t,
		simulator.SimpleNetwork(t.Name(), 1, 1),
		simulator.Genesis(GenesisTime),
		simulator.UseABCI(), // Go through Accumulator.CheckTx
	)
	sim.SetBlockHook("BVN0", func(_ execute.BlockParams, envelopes []*messaging.Envelope) (_ []*messaging.Envelope, keepHook bool) {
		for _, env := range envelopes {
			for _, msg := range env.Messages {
				if _, ok := msg.(*messaging.BlockAnchor); ok && captured == nil {
					captured = env.Copy().Messages
				}
			}
		}
		return envelopes, captured == nil
	})

	// Anchors flow and are delivered
	sim.StepUntil(True(func(*Harness) bool { return captured != nil }))
	sim.StepN(10)

	// An anchor that was already delivered is still admitted
	_, err := sim.SubmitTo("BVN0", &messaging.Envelope{Messages: captured})
	require.NoError(t, err)

	// A message with no executor is refused
	_, err = sim.SubmitTo("BVN0", &messaging.Envelope{Messages: []messaging.Message{
		&messaging.BlockSummary{Partition: Directory, Index: 10},
	}})
	require.Error(t, err)
	require.Contains(t, err.Error(), "unsupported message type")

	// It is refused beside a valid message, too
	_, err = sim.SubmitTo("BVN0", &messaging.Envelope{Messages: append(append([]messaging.Message{}, captured...),
		&messaging.BlockSummary{Partition: Directory, Index: 10},
	)})
	require.Error(t, err)
	require.Contains(t, err.Error(), "unsupported message type")

	// An envelope whose only message fails is refused
	anchor := &messaging.BlockAnchor{
		Anchor: &messaging.SequencedMessage{
			Message: &messaging.TransactionMessage{Transaction: &Transaction{
				Header: TransactionHeader{Principal: PartitionUrl("BVN0").JoinPath(AnchorPool)},
				Body:   &DirectoryAnchor{},
			}},
			Source:      DnUrl(),
			Destination: PartitionUrl("BVN0"),
			Number:      1,
		},
	}
	_, err = sim.SubmitTo("BVN0", &messaging.Envelope{Messages: []messaging.Message{anchor}})
	require.Error(t, err)
	require.Contains(t, err.Error(), "missing signature")

	// It is refused beside a valid anchor, too
	_, err = sim.SubmitTo("BVN0", &messaging.Envelope{Messages: append(append([]messaging.Message{}, captured...), anchor)})
	require.Error(t, err)
	require.Contains(t, err.Error(), "missing signature")
}
