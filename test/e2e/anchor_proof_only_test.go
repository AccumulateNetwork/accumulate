// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package e2e

import (
	"crypto/sha256"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/execute"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/internal/database/record"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/keyvalue"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/keyvalue/memory"
	dbmerkle "gitlab.com/accumulatenetwork/accumulate/pkg/database/merkle"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	. "gitlab.com/accumulatenetwork/accumulate/protocol"
	. "gitlab.com/accumulatenetwork/accumulate/test/harness"
	"gitlab.com/accumulatenetwork/accumulate/test/simulator"
)

// An anchor without a signature is refused, whatever proof it carries, and
// the network keeps making blocks. Before this, such an anchor passed
// validation and crashed the node in a block, so no executed block holds one,
// and the refusal applies under v2-kourou without waiting for KourouPatch1.
func TestUnsignedAnchorIsRefused(t *testing.T) {
	values := new(core.GlobalValues)
	values.ExecutorVersion = ExecutorVersionV2Kourou
	sim := NewSim(t,
		simulator.SimpleNetwork(t.Name(), 1, 1),
		simulator.GenesisWith(GenesisTime, values),
	)
	sim.StepN(5)

	body := new(DirectoryAnchor)
	body.Source = DnUrl()
	body.MinorBlockIndex = 1000

	// A valid collection proof over a chain made up for the purpose
	stored := new(Transaction)
	stored.Body = body
	h := stored.GetHash()
	tx := memory.New(nil).Begin(nil, true)
	defer tx.Discard()
	chain := dbmerkle.NewChain(nil, keyvalue.RecordStore{Store: tx}, record.NewKey("forged"), 8, dbmerkle.ChainTypeTransaction, "forged")
	other := sha256.Sum256([]byte("other"))
	require.NoError(t, chain.AddEntry(other[:], false))
	require.NoError(t, chain.AddEntry(h, false))
	list, err := dbmerkle.GetReceiptList(chain, 0, 1)
	require.NoError(t, err)
	require.True(t, list.Validate(nil))

	anchor := &messaging.BlockAnchor{
		Anchor: &messaging.SequencedMessage{
			Message: &messaging.TransactionMessage{Transaction: &Transaction{
				Header: TransactionHeader{Principal: PartitionUrl("BVN0").JoinPath(AnchorPool)},
				Body:   body,
			}},
			Source:      DnUrl(),
			Destination: PartitionUrl("BVN0"),
			Number:      1000,
		},
		Proof: &AnnotatedReceipt{
			Anchor:      &AnchorMetadata{Account: UnknownUrl()},
			ReceiptList: list,
		},
	}

	// Submitted, it is refused
	statuses, err := sim.SubmitTo("BVN0", &messaging.Envelope{Messages: []messaging.Message{anchor}})
	require.NoError(t, err)
	require.Len(t, statuses, 1)
	require.ErrorIs(t, statuses[0].AsError(), errors.BadRequest, "submitted")

	// Put it in a block, past validation
	sim.S.SetNodeBlockHook("BVN0", func(_ int, _ execute.BlockParams, envs []*messaging.Envelope) ([]*messaging.Envelope, bool) {
		return append(envs, &messaging.Envelope{Messages: []messaging.Message{anchor}}), false
	})

	// The network keeps making blocks, and BVN0 refused the anchor in the block
	sim.StepN(5)
	var status *TransactionStatus
	require.NoError(t, sim.Database("BVN0").View(func(batch *database.Batch) error {
		var err error
		status, err = batch.Transaction2(anchor.Hash()).Status().Get()
		return err
	}))
	require.ErrorIs(t, status.AsError(), errors.BadRequest)
}
