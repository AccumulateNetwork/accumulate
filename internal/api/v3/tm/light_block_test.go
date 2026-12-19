// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package tm_test

import (
	"context"
	"fmt"
	"testing"

	abci "github.com/cometbft/cometbft/abci/types"
	"github.com/cometbft/cometbft/crypto/ed25519"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	cmtversion "github.com/cometbft/cometbft/proto/tendermint/version"
	coretypes "github.com/cometbft/cometbft/rpc/core/types"
	sm "github.com/cometbft/cometbft/state"
	"github.com/cometbft/cometbft/types"
	"github.com/cometbft/cometbft/version"
	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"
	. "gitlab.com/accumulatenetwork/accumulate/internal/api/v3/tm"
	"gitlab.com/accumulatenetwork/accumulate/pkg/api/v3"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
	acctesting "gitlab.com/accumulatenetwork/accumulate/test/testing"
)

// ConsensusStatus with IncludeLightBlock returns the block's signed header and
// validator set as a CometBFT LightBlock, its results, and the earliest block
// the node holds. A node whose client cannot serve blocks says so.
func TestConsensusStatusLightBlock(t *testing.T) {
	val := types.NewValidator(ed25519.GenPrivKeyFromSecret([]byte("v")).PubKey(), 10)
	vals := types.NewValidatorSet([]*types.Validator{val})
	c := &blockClient{
		vals: vals,
		header: types.Header{
			Version:        cmtversion.Consensus{Block: version.BlockProtocol},
			ChainID:        "test",
			Height:         5,
			ValidatorsHash: vals.Hash(),
		},
		appHash: []byte{1, 2, 3},
	}

	logger := acctesting.NewTestLogger(t)
	svc := NewConsensusService(ConsensusServiceParams{
		Logger:        logger,
		Local:         c,
		PartitionID:   protocol.Directory,
		PartitionType: protocol.PartitionTypeDirectory,
	})

	yes, no := true, false
	s, err := svc.ConsensusStatus(context.Background(), api.ConsensusStatusOptions{
		IncludeLightBlock: &yes,
		IncludePeers:      &no,
		IncludeAccumulate: &no,
		Height:            5,
	})
	require.NoError(t, err)
	require.Equal(t, uint64(2), s.EarliestBlock)
	require.Equal(t, int64(5), c.asked)

	lbp := new(cmtproto.LightBlock)
	require.NoError(t, proto.Unmarshal(s.LightBlock, lbp))
	require.Equal(t, int64(5), lbp.SignedHeader.Header.Height)
	require.Equal(t, int64(5), lbp.SignedHeader.Commit.Height)
	gotVals, err := types.ValidatorSetFromProto(lbp.ValidatorSet)
	require.NoError(t, err)
	require.Equal(t, vals.Hash(), gotVals.Hash())
	require.Equal(t, vals.Hash(), lbp.SignedHeader.Header.ValidatorsHash)

	br := new(abci.ResponseFinalizeBlock)
	require.NoError(t, proto.Unmarshal(s.BlockResults, br))
	require.Equal(t, []byte{1, 2, 3}, br.AppHash)

	// Zero means the latest block with a canonical commit: the one before the
	// latest block
	s, err = svc.ConsensusStatus(context.Background(), api.ConsensusStatusOptions{IncludeLightBlock: &yes, IncludePeers: &no, IncludeAccumulate: &no})
	require.NoError(t, err)
	require.Equal(t, int64(122), c.asked)
	require.NotEmpty(t, s.LightBlock)

	// Not asked for: nothing is returned
	s, err = svc.ConsensusStatus(context.Background(), api.ConsensusStatusOptions{IncludePeers: &no, IncludeAccumulate: &no})
	require.NoError(t, err)
	require.Empty(t, s.LightBlock)

	// Results this node discarded are left out; the light block is still served
	c.noResults = true
	s, err = svc.ConsensusStatus(context.Background(), api.ConsensusStatusOptions{IncludeLightBlock: &yes, IncludePeers: &no, IncludeAccumulate: &no, Height: 5})
	require.NoError(t, err)
	require.NotEmpty(t, s.LightBlock)
	require.Empty(t, s.BlockResults)
	c.noResults = false

	// A client that cannot serve blocks
	svc = NewConsensusService(ConsensusServiceParams{
		Logger:        logger,
		Local:         staticClient{},
		PartitionID:   protocol.Directory,
		PartitionType: protocol.PartitionTypeDirectory,
	})
	_, err = svc.ConsensusStatus(context.Background(), api.ConsensusStatusOptions{IncludeLightBlock: &yes, IncludePeers: &no, IncludeAccumulate: &no})
	require.ErrorIs(t, err, errors.NotAllowed)
}

// Blocks this node does not hold map to the errors the historical API uses:
// IncompleteChain below what it holds, NotReady beyond it.
func TestConsensusStatusLightBlockErrors(t *testing.T) {
	val := types.NewValidator(ed25519.GenPrivKeyFromSecret([]byte("v")).PubKey(), 10)
	vals := types.NewValidatorSet([]*types.Validator{val})
	c := &blockClient{
		vals: vals,
		header: types.Header{
			Version:        cmtversion.Consensus{Block: version.BlockProtocol},
			ChainID:        "test",
			Height:         5,
			ValidatorsHash: vals.Hash(),
		},
	}
	svc := NewConsensusService(ConsensusServiceParams{
		Logger:        acctesting.NewTestLogger(t),
		Local:         c,
		PartitionID:   protocol.Directory,
		PartitionType: protocol.PartitionTypeDirectory,
	})

	yes, no := true, false
	get := func(height uint64) error {
		_, err := svc.ConsensusStatus(context.Background(), api.ConsensusStatusOptions{
			IncludeLightBlock: &yes,
			IncludePeers:      &no,
			IncludeAccumulate: &no,
			Height:            height,
		})
		return err
	}

	// A future block (the latest is 123)
	require.ErrorIs(t, get(200), errors.NotReady)

	// The latest block, whose canonical commit does not exist yet
	require.ErrorIs(t, get(123), errors.NotReady)

	// A pruned block (the earliest is 2)
	require.ErrorIs(t, get(1), errors.IncompleteChain)

	// A block whose metadata is missing
	c.noMeta = true
	require.ErrorIs(t, get(5), errors.IncompleteChain)
	c.noMeta = false

	// A block whose validator set is missing, as after a state sync
	c.noVals = true
	require.ErrorIs(t, get(5), errors.IncompleteChain)
	c.noVals = false

	require.NoError(t, get(5))
}

type blockClient struct {
	staticClient
	vals    *types.ValidatorSet
	header  types.Header
	appHash []byte
	asked   int64

	noMeta, noVals, noResults bool
}

func (c *blockClient) Status(ctx context.Context) (*coretypes.ResultStatus, error) {
	s, err := c.staticClient.Status(ctx)
	if err == nil {
		s.SyncInfo.EarliestBlockHeight = 2
	}
	return s, err
}

func (c *blockClient) Commit(_ context.Context, height *int64) (*coretypes.ResultCommit, error) {
	if height != nil {
		c.asked = *height
	}
	if c.noMeta {
		return nil, nil
	}
	h := c.header
	return &coretypes.ResultCommit{
		SignedHeader: types.SignedHeader{
			Header: &h,
			Commit: &types.Commit{Height: h.Height, BlockID: types.BlockID{Hash: h.Hash()}},
		},
		// Only the latest block (123) has no canonical commit
		CanonicalCommit: height == nil || *height < 123,
	}, nil
}

func (c *blockClient) Validators(_ context.Context, height *int64, page, perPage *int) (*coretypes.ResultValidators, error) {
	if c.noVals {
		return nil, fmt.Errorf("couldn't find validators: %w", sm.ErrNoValSetForHeight{Height: *height})
	}
	return &coretypes.ResultValidators{BlockHeight: *height, Validators: c.vals.Validators, Count: len(c.vals.Validators), Total: len(c.vals.Validators)}, nil
}

func (c *blockClient) BlockResults(_ context.Context, height *int64) (*coretypes.ResultBlockResults, error) {
	if c.noResults {
		return nil, sm.ErrFinalizeBlockResponsesNotPersisted
	}
	return &coretypes.ResultBlockResults{Height: *height, AppHash: c.appHash}, nil
}
