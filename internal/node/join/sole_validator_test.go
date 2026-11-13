// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package join

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/bootstrap/nodestate"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/bootstrap/pull"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/pkg/api/v3"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// noPeerSources is a partition no node but this one serves: QueryPeers'
// answer when the only service found is this node's own.
type noPeerSources struct{ noValidators }

func (noPeerSources) For(context.Context, *url.URL) ([]pull.Source, *url.URL, error) {
	return nil, nil, errors.NotReady.With("no peer other than this node serves BVN0; this node cannot pull its state")
}

func (noPeerSources) Querier(*url.URL) api.Querier { return nil }

// ledgerPeer is a peer that serves its partition's ledger at block, or, with
// joining set, refuses as a joining node that executed block.
type ledgerPeer struct {
	pull.Source
	block   uint64
	joining bool
}

func (p ledgerPeer) QueryAccount(_ context.Context, u *url.URL, _ *api.DefaultQuery) (*api.AccountRecord, error) {
	if p.joining {
		return nil, nodestate.RefuseJoiningAt("BVN0", p.block)
	}
	return &api.AccountRecord{Account: &protocol.SystemLedger{Url: u, Index: p.block}}, nil
}

type ledgerPeers struct {
	noValidators
	partition *url.URL
	peers     []pull.Source
}

func (p ledgerPeers) For(context.Context, *url.URL) ([]pull.Source, *url.URL, error) {
	return p.peers, p.partition, nil
}

func (ledgerPeers) Querier(*url.URL) api.Querier { return nil }

func onePeerAt(block uint64, joining bool) Sources {
	return ledgerPeers{partition: protocol.PartitionUrl("BVN0"), peers: []pull.Source{ledgerPeer{block: block, joining: joining}}}
}

// soleBlock is the block of its own every node of these tests executed.
const soleBlock = 20

// soleStore is a BVN0 store at soleBlock, of a network whose BVN0 has
// validators validators.
func soleStore(t *testing.T, validators int) (*database.Database, []ed25519.PrivateKey) {
	t.Helper()
	here := protocol.PartitionUrl("BVN0")
	db := database.OpenInMemory(nil)
	t.Cleanup(func() { _ = db.Close() })
	values, keys := genesisValues(t, validators)
	putNetwork(t, db, here, values)
	id, _ := protocol.ParsePartitionUrl(here)
	batch := db.Begin(true)
	require.NoError(t, batch.Account(here.JoinPath(protocol.Ledger)).Main().Put(&protocol.SystemLedger{Url: here.JoinPath(protocol.Ledger), Index: soleBlock}))
	require.NoError(t, batch.SystemData(id).ExecutedBlock().Put(soleBlock))
	require.NoError(t, batch.Commit())
	return db, keys
}

func stateOn(t *testing.T, db *database.Database, self [32]byte, sources Sources) *PulledState {
	t.Helper()
	s, err := NewState(StateOptions{Partition: protocol.PartitionUrl("BVN0"), Database: db, Sources: sources, ExecutedBlock: soleBlock, ValidatorKeyHash: self})
	require.NoError(t, err)
	return s
}

func keyHashOf(k ed25519.PrivateKey) [32]byte { return sha256.Sum256(k[32:]) }

func pullStarted(t *testing.T, db *database.Database) uint64 {
	t.Helper()
	batch := db.Begin(false)
	defer batch.Discard()
	n, err := batch.SystemData("BVN0").PullStarted().Get()
	if errors.Is(err, errors.NotFound) {
		return 0
	}
	require.NoError(t, err)
	return n
}

// resumesAfterARound runs one round of the join's pull and reports whether
// the node may then resume from its own block.
func resumesAfterARound(t *testing.T, s *PulledState) bool {
	t.Helper()
	require.NoError(t, s.Pull(context.Background()))
	_, ok := s.Resumable()
	return ok
}

// TestASoleValidatorResumesFromItsOwnBlock: a node whose
// partition's validator set is its own key alone has no peer to join from and
// no peer that can sign an anchor for it: with nobody serving, it resumes
// from its own committed block. A node of a partition with more validators,
// or one that is not the validator, does not: it joins.
func TestASoleValidatorResumesFromItsOwnBlock(t *testing.T) {
	t.Run("sole validator, no peer", func(t *testing.T) {
		db, keys := soleStore(t, 1)
		s := stateOn(t, db, keyHashOf(keys[0]), noPeerSources{})
		require.True(t, s.soleValidator())
		require.True(t, resumesAfterARound(t, s), "the sole validator did not resume from its own block")
	})

	t.Run("no key", func(t *testing.T) {
		db, _ := soleStore(t, 1)
		s := stateOn(t, db, [32]byte{}, noPeerSources{})
		require.False(t, s.soleValidator())
		require.False(t, resumesAfterARound(t, s), "a node that did not say whose key it holds resumed with no peer")
	})

	t.Run("a follower of a one-validator partition", func(t *testing.T) {
		// A key of its own, not in the set: the set has one member, and
		// it is not this node.
		db, _ := soleStore(t, 1)
		_, other := genesisValues(t, 1)
		s := stateOn(t, db, keyHashOf(other[0]), noPeerSources{})
		require.False(t, s.soleValidator())
		require.False(t, resumesAfterARound(t, s), "a follower resumed with no peer")
	})

	t.Run("one of several validators, no peer", func(t *testing.T) {
		// Its peers are down, not absent: it holds no quorum, and joins
		// once they serve.
		db, keys := soleStore(t, 3)
		s := stateOn(t, db, keyHashOf(keys[0]), noPeerSources{})
		require.False(t, s.soleValidator())
		require.False(t, resumesAfterARound(t, s), "one of three validators resumed with no peer")
	})

	t.Run("a store an earlier pull wrote into", func(t *testing.T) {
		// Its network definition may be a peer's, so it does not say who
		// the validators are.
		db, keys := soleStore(t, 1)
		batch := db.Begin(true)
		require.NoError(t, batch.SystemData("BVN0").PullStarted().Put(soleBlock))
		require.NoError(t, batch.Commit())
		s := stateOn(t, db, keyHashOf(keys[0]), noPeerSources{})
		require.False(t, s.soleValidator())
	})
}

// TestASoleValidatorNeverPullsOnAPeersClaim: a peer that serves
// its ledger ahead of a sole validator's own, beyond ResumeSlack, is a claim
// nothing can verify: no other validator signs an anchor. The node neither
// resumes nor pulls while the claim stands, and writes nothing of it: once the
// claim is gone it resumes, in this process or the next. Within the slack it
// resumes.
func TestASoleValidatorNeverPullsOnAPeersClaim(t *testing.T) {
	t.Run("follower at the same block", func(t *testing.T) {
		db, keys := soleStore(t, 1)
		s := stateOn(t, db, keyHashOf(keys[0]), onePeerAt(soleBlock, false))
		require.True(t, resumesAfterARound(t, s))
	})

	t.Run("follower within the slack", func(t *testing.T) {
		db, keys := soleStore(t, 1)
		s := stateOn(t, db, keyHashOf(keys[0]), onePeerAt(soleBlock+ResumeSlack, false))
		require.True(t, resumesAfterARound(t, s))
	})

	t.Run("follower ahead", func(t *testing.T) {
		db, keys := soleStore(t, 1)
		ahead := uint64(soleBlock + ResumeSlack + 1)
		s := stateOn(t, db, keyHashOf(keys[0]), onePeerAt(ahead, false))
		for i := 0; i < 3; i++ {
			require.False(t, resumesAfterARound(t, s), "the sole validator resumed while a peer claims block %d", ahead)
		}
		_, claimed := s.highestSoleClaim()
		require.Equal(t, ahead, claimed, "the claim is not the one said")
		require.Zero(t, pullStarted(t, db), "a peer's claim started a pull")
		require.False(t, s.pulled, "a peer's claim started a pull")
		require.Nil(t, s.sync, "a peer's claim started a pull")

		// The peer leaves: its claim stands for this process.
		s.sources = noPeerSources{}
		require.False(t, resumesAfterARound(t, s), "the claim ended when its peer left")

		// The next process on the same store resumes: nothing was written.
		next := stateOn(t, db, keyHashOf(keys[0]), noPeerSources{})
		require.True(t, resumesAfterARound(t, next), "a restart after the claim did not resume")
	})

	t.Run("joining peer naming a block ahead", func(t *testing.T) {
		// The block a joining reply names is the same unverified claim as
		// a served ledger's: it holds the sole validator.
		db, keys := soleStore(t, 1)
		s := stateOn(t, db, keyHashOf(keys[0]), onePeerAt(soleBlock+ResumeSlack+20, true))
		require.False(t, resumesAfterARound(t, s), "a joining peer's claim did not hold the sole validator")
		require.Zero(t, pullStarted(t, db))
	})

	t.Run("joining peer at the node's own block", func(t *testing.T) {
		// A whole restart with a follower that restarted too: a joining reply
		// within the slack does not hold it.
		db, keys := soleStore(t, 1)
		s := stateOn(t, db, keyHashOf(keys[0]), onePeerAt(soleBlock, true))
		require.True(t, resumesAfterARound(t, s), "a joining follower at the node's own block held the sole validator")
		require.Zero(t, pullStarted(t, db))
	})

	t.Run("one of several validators, joining peer ahead", func(t *testing.T) {
		// Unchanged for a partition with more validators: a joining peer
		// ahead holds the resume (#4501).
		db, keys := soleStore(t, 3)
		s := stateOn(t, db, keyHashOf(keys[0]), onePeerAt(soleBlock+ResumeSlack+20, true))
		require.False(t, resumesAfterARound(t, s))
	})
}

// TestASoleValidatorIsDecidedByItsOwnState: whether a node is
// its partition's sole validator is read from the validator set it executed,
// not from the trusted record the join verifies anchors by, which a sole
// validator never moves: a key rotation and validators added that the node
// itself executed are both seen.
func TestASoleValidatorIsDecidedByItsOwnState(t *testing.T) {
	here := protocol.PartitionUrl("BVN0")

	t.Run("key rotated", func(t *testing.T) {
		db, _ := soleStore(t, 1)
		_ = stateOn(t, db, [32]byte{}, noPeerSources{}) // records the trusted set: the old key
		rotated, keys := genesisValues(t, 1)
		rotated.Network.Version = 2
		putNetwork(t, db, here, rotated)
		s := stateOn(t, db, keyHashOf(keys[0]), noPeerSources{})
		require.True(t, s.soleValidator(), "the sole validator under its rotated key is not taken for one")
		require.True(t, resumesAfterARound(t, s))
	})

	t.Run("validators added", func(t *testing.T) {
		db, keys := soleStore(t, 1)
		s := stateOn(t, db, keyHashOf(keys[0]), noPeerSources{})
		require.True(t, s.soleValidator(), "precondition")
		grown, _ := genesisValues(t, 2)
		grown.Network.AddValidator(keys[0][32:], protocol.Directory, true)
		grown.Network.AddValidator(keys[0][32:], "BVN0", true)
		grown.Network.Version = 2
		putNetwork(t, db, here, grown)
		s = stateOn(t, db, keyHashOf(keys[0]), noPeerSources{})
		require.False(t, s.soleValidator(), "one of three validators is taken for the sole one")
		require.False(t, resumesAfterARound(t, s))
	})
}
