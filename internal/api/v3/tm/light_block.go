// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package tm

import (
	"context"

	abci "github.com/cometbft/cometbft/abci/types"
	coretypes "github.com/cometbft/cometbft/rpc/core/types"
	sm "github.com/cometbft/cometbft/state"
	"github.com/cometbft/cometbft/types"
	"github.com/cosmos/gogoproto/proto"
	"gitlab.com/accumulatenetwork/accumulate/pkg/api/v3"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
)

// LightBlockClient is the part of a CometBFT client that serves the signed
// header, validator set and results of a block. The node's local client
// implements it.
type LightBlockClient interface {
	Commit(ctx context.Context, height *int64) (*coretypes.ResultCommit, error)
	Validators(ctx context.Context, height *int64, page, perPage *int) (*coretypes.ResultValidators, error)
	BlockResults(ctx context.Context, height *int64) (*coretypes.ResultBlockResults, error)
}

// addLightBlock sets the signed header, validator set and results of the
// requested block, or of the latest block whose canonical commit this node
// holds if the height is zero.
//
// The errors follow the historical API: a block below what this node holds
// (pruned, or before a state sync) is IncompleteChain, and a block beyond what
// it holds is NotReady.
//
// The commit is always canonical — the one block H+1 carries as its
// LastCommit. The latest block has none yet, so a request for the latest
// returns the block before it, and a request for the latest block by height is
// NotReady.
//
// The results of block H are not committed by header H: they are committed by
// header H+1 (LastResultsHash, and AppHash for the state they produce). A
// client must fetch the light block for H+1 to verify them. If this node has
// discarded the results, the light block is returned without them.
func (s *ConsensusService) addLightBlock(ctx context.Context, res *api.ConsensusStatus, status *coretypes.ResultStatus, height uint64) error {
	c, ok := s.local.(LightBlockClient)
	if !ok {
		return errors.NotAllowed.With("this node cannot serve blocks")
	}

	earliest, latest := status.SyncInfo.EarliestBlockHeight, status.SyncInfo.LatestBlockHeight
	res.EarliestBlock = uint64(earliest)

	var h int64
	if height == 0 {
		// The latest block whose canonical commit exists
		h = latest - 1
		if h < earliest || h < 1 {
			return errors.NotReady.WithFormat("no block has a canonical commit yet: the latest block is %d", latest)
		}
	} else {
		if height > uint64(latest) {
			return errors.NotReady.WithFormat("block %d is beyond this node's latest block %d", height, latest)
		}
		h = int64(height)
		if h < earliest {
			return errors.IncompleteChain.WithFormat("block %d precedes this node's earliest block %d", h, earliest)
		}
	}

	commit, err := c.Commit(ctx, &h)
	switch {
	case err != nil:
		return errors.UnknownError.WithFormat("get commit: %w", err)
	case commit == nil:
		// CometBFT returns nothing when it has no metadata for the block
		return errors.IncompleteChain.WithFormat("this node does not hold block %d", h)
	case !commit.CanonicalCommit:
		return errors.NotReady.WithFormat("block %d has no canonical commit yet", h)
	}

	// Collect every page of the validator set
	var vals []*types.Validator
	perPage := 100
	for page := 1; ; page++ {
		p := page
		r, err := c.Validators(ctx, &h, &p, &perPage)
		if err != nil {
			var noVals sm.ErrNoValSetForHeight
			if errors.As(err, &noVals) {
				return errors.IncompleteChain.WithFormat("this node does not hold the validator set of block %d: %w", h, err)
			}
			return errors.UnknownError.WithFormat("get validators: %w", err)
		}
		vals = append(vals, r.Validators...)
		if len(vals) >= r.Total || len(r.Validators) == 0 {
			break
		}
	}

	lb := &types.LightBlock{
		SignedHeader: &commit.SignedHeader,
		ValidatorSet: types.NewValidatorSet(vals),
	}
	lbp, err := lb.ToProto()
	if err != nil {
		return errors.EncodingError.WithFormat("encode light block: %w", err)
	}
	res.LightBlock, err = proto.Marshal(lbp)
	if err != nil {
		return errors.EncodingError.WithFormat("encode light block: %w", err)
	}

	results, err := c.BlockResults(ctx, &h)
	if err != nil {
		// Results this node does not keep are left out; the light block
		// stands without them
		var noResults sm.ErrNoABCIResponsesForHeight
		if errors.Is(err, sm.ErrFinalizeBlockResponsesNotPersisted) || errors.As(err, &noResults) {
			return nil
		}
		return errors.UnknownError.WithFormat("get block results: %w", err)
	}
	res.BlockResults, err = proto.Marshal(&abci.ResponseFinalizeBlock{
		TxResults:             results.TxsResults,
		Events:                results.FinalizeBlockEvents,
		ValidatorUpdates:      results.ValidatorUpdates,
		ConsensusParamUpdates: results.ConsensusParamUpdates,
		AppHash:               results.AppHash,
	})
	if err != nil {
		return errors.EncodingError.WithFormat("encode block results: %w", err)
	}
	return nil
}
