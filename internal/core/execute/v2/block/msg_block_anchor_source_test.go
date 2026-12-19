// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package block

import (
	"crypto/ed25519"
	"crypto/sha256"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/network"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// An anchor is accepted only from the partition its body names, once the
// network turns on KourouPatch1. Until then, including under v2-kourou as Kermit
// ran it, a validator of one partition could send an anchor naming another, and
// the directory recorded it as the other's.
func TestBlockAnchorSourceMatchesSigner(t *testing.T) {
	seed := sha256.Sum256([]byte("BVN2 validator"))
	key := ed25519.NewKeyFromSeed(seed[:])

	run := func(version protocol.ExecutorVersion, patch uint64, signedBy, named string) error {
		body := new(protocol.BlockValidatorAnchor)
		body.Source = protocol.PartitionUrl(named)
		body.MinorBlockIndex = 10
		txn := new(protocol.Transaction)
		txn.Header.Principal = protocol.DnUrl().JoinPath(protocol.AnchorPool)
		txn.Body = body

		seq := &messaging.SequencedMessage{
			Message:     &messaging.TransactionMessage{Transaction: txn},
			Source:      protocol.PartitionUrl(signedBy),
			Destination: protocol.DnUrl(),
			Number:      1,
		}
		hash := seq.Hash()
		sig := &protocol.ED25519Signature{
			PublicKey:       key[32:],
			Signer:          protocol.PartitionUrl(signedBy).JoinPath(protocol.Network),
			SignerVersion:   1,
			TransactionHash: hash,
		}
		protocol.SignED25519(sig, key, nil, hash[:])

		globals := new(Globals)
		globals.Active.ExecutorVersion = version
		globals.Active.Globals = &protocol.NetworkGlobals{KourouPatch: patch}
		globals.Active.Network = &protocol.NetworkDefinition{
			Partitions: []*protocol.PartitionInfo{
				{ID: protocol.Directory, Type: protocol.PartitionTypeDirectory},
				{ID: "BVN1", Type: protocol.PartitionTypeBlockValidator},
				{ID: "BVN2", Type: protocol.PartitionTypeBlockValidator},
			},
			Validators: []*protocol.ValidatorInfo{{
				PublicKey:     key[32:],
				PublicKeyHash: sha256.Sum256(key[32:]),
				Partitions:    []*protocol.ValidatorPartitionInfo{{ID: "BVN2", Active: true}},
			}},
		}

		ctx := &MessageContext{
			bundle:  &bundle{Block: &Block{Executor: &Executor{globals: globals}}},
			message: &messaging.BlockAnchor{Signature: sig, Anchor: seq},
		}
		batch := database.OpenInMemory(nil).Begin(false)
		defer batch.Discard()
		_, err := BlockAnchor{}.check(ctx, batch)
		return err
	}

	require.NoError(t, run(protocol.ExecutorVersionV2Kourou, network.KourouPatch1, "BVN2", "BVN2"), "a partition's own anchor")
	require.ErrorIs(t, run(protocol.ExecutorVersionV2Kourou, network.KourouPatch1, "BVN2", "BVN1"), errors.Unauthorized, "another partition's anchor")
	require.NoError(t, run(protocol.ExecutorVersionV2Kourou, 0, "BVN2", "BVN2"), "a partition's own anchor under v2-kourou without the patch")
	require.NoError(t, run(protocol.ExecutorVersionV2Kourou, 0, "BVN2", "BVN1"), "another partition's anchor under v2-kourou without the patch")
	require.NoError(t, run(protocol.ExecutorVersionV2Jiuquan, 0, "BVN2", "BVN1"), "another partition's anchor before v2-kourou")
}
