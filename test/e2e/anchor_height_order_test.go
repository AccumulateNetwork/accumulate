// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package e2e

import (
	"context"
	"crypto/ed25519"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core"
	"gitlab.com/accumulatenetwork/accumulate/pkg/build"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/network"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	. "gitlab.com/accumulatenetwork/accumulate/protocol"
	. "gitlab.com/accumulatenetwork/accumulate/test/harness"
	. "gitlab.com/accumulatenetwork/accumulate/test/helpers"
	"gitlab.com/accumulatenetwork/accumulate/test/simulator"
	acctesting "gitlab.com/accumulatenetwork/accumulate/test/testing"
)

// Once the network turns on KourouPatch1, the directory refuses an anchor for a
// block at or before one it already has from the same partition, even when the
// anchor is properly signed and in sequence. Under v2-kourou without the patch
// it executes the anchor, so blocks executed before the patch replay as they
// did.
func TestAnchorForAnEarlierBlockIsRefused(t *testing.T) {
	t.Run("Patched", func(t *testing.T) { testAnchorForAnEarlierBlock(t, network.KourouPatch1) })
	t.Run("Kourou", func(t *testing.T) { testAnchorForAnEarlierBlock(t, 0) })
}

func testAnchorForAnEarlierBlock(t *testing.T, patch uint64) {
	var trap bool
	var held *messaging.SequencedMessage
	isTarget := func(msg messaging.Message) (*messaging.SequencedMessage, bool) {
		blk, ok := msg.(*messaging.BlockAnchor)
		if !ok {
			return nil, false
		}
		seq, ok := blk.Anchor.(*messaging.SequencedMessage)
		if !ok || !DnUrl().Equal(seq.Destination) || !PartitionUrl("BVN0").Equal(seq.Source) {
			return nil, false
		}
		return seq, true
	}
	capture := func(_ context.Context, env *messaging.Envelope) (bool, error) {
		if !trap {
			return true, nil
		}

		// Hold back every signature for the first anchor seen, and let
		// everything else through
		var keep []messaging.Message
		for _, msg := range env.Messages {
			seq, ok := isTarget(msg)
			switch {
			case !ok:
				keep = append(keep, msg)
			case held == nil:
				held = seq
			case held.Number != seq.Number:
				keep = append(keep, msg)
			}
		}
		env.Messages = keep
		return len(keep) > 0, nil
	}

	values := new(core.GlobalValues)
	values.ExecutorVersion = ExecutorVersionV2Kourou
	values.Globals = &NetworkGlobals{KourouPatch: patch}
	sim := NewSim(t,
		simulator.SimpleNetwork(t.Name(), 1, 1),
		simulator.GenesisWith(GenesisTime, values),
		simulator.CaptureDispatchedMessages(capture),
	)
	alice := url.MustParse("alice")
	aliceKey := acctesting.GenerateKey(alice)
	MakeIdentity(t, sim.DatabaseFor(alice), alice, aliceKey[32:])
	CreditCredits(t, sim.DatabaseFor(alice), alice.JoinPath("book", "1"), 1e9)
	sim.StepN(10)

	// Hold back BVN0's next anchor to the directory. A partition anchors a
	// block only if something happened in it, so give BVN0 something to do.
	trap = true
	sim.BuildAndSubmitTxnSuccessfully(
		build.Transaction().For(alice, "book", "1").BurnCredits(1).
			SignWith(alice, "book", "1").Version(1).Timestamp(1).PrivateKey(aliceKey))
	sim.StepUntil(True(func(*Harness) bool { return held != nil }))

	// Send one in its place, in sequence and signed by BVN0's validator, for an
	// earlier block
	txn := held.Message.(*messaging.TransactionMessage).Transaction.Copy()
	body := txn.Body.(*BlockValidatorAnchor)
	require.Greater(t, body.MinorBlockIndex, uint64(2))
	body.MinorBlockIndex = 2
	seq := &messaging.SequencedMessage{
		Message:     &messaging.TransactionMessage{Transaction: txn},
		Source:      held.Source,
		Destination: held.Destination,
		Number:      held.Number,
	}
	key := ed25519.PrivateKey(sim.S.SignWithNode("BVN0", 0).Key())
	hash := seq.Hash()
	sig := &ED25519Signature{
		PublicKey:       key[32:],
		Signer:          PartitionUrl("BVN0").JoinPath(Network),
		SignerVersion:   1,
		TransactionHash: hash,
	}
	SignED25519(sig, key, nil, hash[:])
	sts, err := sim.SubmitTo(Directory, &messaging.Envelope{Messages: []messaging.Message{
		&messaging.BlockAnchor{Signature: sig, Anchor: seq},
	}})
	require.NoError(t, err)
	for _, st := range sts {
		require.NoError(t, st.AsError())
	}

	if patch >= network.KourouPatch1 {
		sim.StepUntil(
			Txn(txn.ID()).Fails())
	} else {
		sim.StepUntil(
			Txn(txn.ID()).Succeeds())
	}

	// Anchoring carries on
	trap = false
	sim.StepN(10)
}
