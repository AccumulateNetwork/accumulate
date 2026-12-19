// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package e2e

import (
	"crypto/ed25519"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/network"
	. "gitlab.com/accumulatenetwork/accumulate/protocol"
	. "gitlab.com/accumulatenetwork/accumulate/test/harness"
	"gitlab.com/accumulatenetwork/accumulate/test/simulator"
)

// Once the network turns on KourouPatch1, the directory refuses a block anchor
// whose body names a partition other than the one whose validator sent it.
// Under v2-kourou without the patch it does not check, so blocks executed
// before the patch replay as they did.
func TestBlockAnchorFromAnotherPartition(t *testing.T) {
	submit := func(t *testing.T, patch uint64) *TransactionStatus {
		values := new(core.GlobalValues)
		values.ExecutorVersion = ExecutorVersionV2Kourou
		values.Globals = &NetworkGlobals{KourouPatch: patch}
		sim := NewSim(t,
			simulator.SimpleNetwork(t.Name(), 2, 1),
			simulator.GenesisWith(GenesisTime, values),
		)

		// A BVN1 validator sends an anchor whose body names BVN0
		body := new(BlockValidatorAnchor)
		body.Source = PartitionUrl("BVN0")
		body.MinorBlockIndex = 1000
		seq := &messaging.SequencedMessage{
			Message: &messaging.TransactionMessage{Transaction: &Transaction{
				Header: TransactionHeader{Principal: DnUrl().JoinPath(AnchorPool)},
				Body:   body,
			}},
			Source:      PartitionUrl("BVN1"),
			Destination: DnUrl(),
			Number:      1000,
		}
		key := ed25519.PrivateKey(sim.S.SignWithNode("BVN1", 0).Key())
		hash := seq.Hash()
		sig := &ED25519Signature{
			PublicKey:       key[32:],
			Signer:          PartitionUrl("BVN1").JoinPath(Network),
			SignerVersion:   1,
			TransactionHash: hash,
		}
		SignED25519(sig, key, nil, hash[:])

		statuses, err := sim.SubmitTo(Directory, &messaging.Envelope{Messages: []messaging.Message{
			&messaging.BlockAnchor{Signature: sig, Anchor: seq},
		}})
		require.NoError(t, err)
		require.Len(t, statuses, 1)
		return statuses[0]
	}

	t.Run("Patched", func(t *testing.T) {
		st := submit(t, network.KourouPatch1)
		require.ErrorIs(t, st.AsError(), errors.Unauthorized)
		require.ErrorContains(t, st.AsError(), "cannot be sent by")
	})
	t.Run("Kourou", func(t *testing.T) {
		st := submit(t, 0)
		require.NoError(t, st.AsError())
	})
}
