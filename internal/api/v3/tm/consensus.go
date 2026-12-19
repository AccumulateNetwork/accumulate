// Copyright 2025 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package tm

import (
	"context"
	"net/url"
	"strconv"
	"strings"

	"github.com/cometbft/cometbft/libs/log"
	coretypes "github.com/cometbft/cometbft/rpc/core/types"
	"gitlab.com/accumulatenetwork/accumulate"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/crosschain"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/events"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/internal/database/indexing"
	"gitlab.com/accumulatenetwork/accumulate/internal/logging"
	"gitlab.com/accumulatenetwork/accumulate/internal/node/config"
	"gitlab.com/accumulatenetwork/accumulate/pkg/api/v3"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

type NodeStatusClient interface {
	Status(context.Context) (*coretypes.ResultStatus, error)
	NetInfo(context.Context) (*coretypes.ResultNetInfo, error)
}

type ConsensusService struct {
	logger        logging.OptionalLogger
	local         NodeStatusClient
	db            database.Viewer
	partitionID   string
	partitionType protocol.PartitionType
	partition     config.NetworkUrl
	nodeKeyHash   [32]byte
	valKeyHash    [32]byte
	heals         *crosschain.HealCounters
}

var _ api.ConsensusService = (*ConsensusService)(nil)

type ConsensusServiceParams struct {
	Logger           log.Logger
	Local            NodeStatusClient
	Database         database.Viewer
	PartitionID      string
	PartitionType    protocol.PartitionType
	EventBus         *events.Bus
	NodeKeyHash      [32]byte
	ValidatorKeyHash [32]byte

	// Heals reports the conductor's healing counters (#4064). Optional.
	Heals *crosschain.HealCounters
}

func NewConsensusService(params ConsensusServiceParams) *ConsensusService {
	s := new(ConsensusService)
	s.logger.L = params.Logger
	s.local = params.Local
	s.db = params.Database
	s.partitionID = params.PartitionID
	s.partitionType = params.PartitionType
	s.partition.URL = protocol.PartitionUrl(params.PartitionID)
	s.nodeKeyHash = params.NodeKeyHash
	s.valKeyHash = params.ValidatorKeyHash
	s.heals = params.Heals
	return s
}

func (s *ConsensusService) Type() api.ServiceType { return api.ServiceTypeConsensus }

func (s *ConsensusService) ConsensusStatus(ctx context.Context, opts api.ConsensusStatusOptions) (*api.ConsensusStatus, error) {
	// Basic data
	res := new(api.ConsensusStatus)
	res.Ok = true
	res.Version = accumulate.Version
	res.Commit = accumulate.Commit
	res.NodeKeyHash = s.nodeKeyHash
	res.ValidatorKeyHash = s.valKeyHash
	res.PartitionID = s.partitionID
	res.PartitionType = s.partitionType
	if s.heals != nil {
		res.SyntheticHeals = s.heals.Synthetic.Load()
		res.AnchorHeals = s.heals.Anchor.Load()
	}

	// Load values from the database
	res.LastBlock = new(api.LastBlock)
	if s.db != nil && boolOpt(opts.IncludeAccumulate, true) {
		err := s.db.View(func(batch *database.Batch) error {
			c, err := batch.Account(s.partition.Ledger()).RootChain().Get()
			if err != nil {
				return errors.UnknownError.WithFormat("load root chain: %w", err)
			}
			res.LastBlock.ChainRoot = *(*[32]byte)(c.Anchor())

			c, err = batch.Account(s.partition.AnchorPool()).AnchorChain(protocol.Directory).Root().Get()
			if err != nil {
				return errors.UnknownError.WithFormat("load root anchor chain for the DN: %w", err)
			}
			res.LastBlock.DirectoryAnchorHeight = uint64(c.Height())

			// Advertise what this node can prove about the past. The range comes
			// from what was actually retained and is predictive: every height
			// inside it is answerable and every height below it is refused. It is
			// left nil when the node retains nothing, which is the default, and a
			// client cannot distinguish that from a node too old to report it —
			// which does not matter, because the safe action is the same.
			retained, err := indexing.RetainedBlockRange(s.partition, batch)
			if err != nil {
				return errors.UnknownError.WithFormat("load retained block range: %w", err)
			}
			if !retained.IsEmpty() {
				res.RetainedBlocks = &api.BlockRange{
					Earliest: retained.Earliest,
					Latest:   retained.Latest,
				}
			}
			return nil
		})
		if err != nil {
			return nil, errors.UnknownError.Wrap(err)
		}
	}

	// Get the latest block info from Tendermint
	status, err := s.local.Status(ctx)
	if err != nil {
		return nil, errors.UnknownError.WithFormat("get status: %w", err)
	}
	res.LastBlock.Height = status.SyncInfo.LatestBlockHeight
	res.LastBlock.Time = status.SyncInfo.LatestBlockTime
	switch len(status.SyncInfo.LatestBlockHash) {
	case 0: // No block yet
	case 32:
		res.LastBlock.StateRoot = *(*[32]byte)(status.SyncInfo.LatestBlockHash)
	default:
		return nil, errors.InternalError.WithFormat("invalid block hash returned from Tendermint")
	}

	// Expose whether the node is catching up to the network
	res.CatchingUp = status.SyncInfo.CatchingUp

	// The signed header, validator set and results of a block
	if boolOpt(opts.IncludeLightBlock, false) {
		err = s.addLightBlock(ctx, res, status, opts.Height)
		if err != nil {
			return nil, errors.UnknownError.Wrap(err)
		}
	}

	if !boolOpt(opts.IncludePeers, true) {
		return res, nil
	}

	// Get peers from Tendermint
	netInfo, err := s.local.NetInfo(ctx)
	if err != nil {
		return nil, errors.UnknownError.WithFormat("get net info: %w", err)
	}
	res.Peers = make([]*api.ConsensusPeerInfo, len(netInfo.Peers))
	for i, src := range netInfo.Peers {
		peer := new(api.ConsensusPeerInfo)
		peer.NodeID = string(src.NodeInfo.ID())
		res.Peers[i] = peer

		addr := src.NodeInfo.ListenAddr
		if !strings.Contains(addr, "://") {
			addr = "tcp://" + addr
		}
		u, err := url.Parse(addr)
		if err == nil && u.Scheme == "" {
			u, err = url.Parse("tcp://" + u.Scheme)
		}
		if err != nil {
			continue
		}
		peer.Host = u.Hostname()

		port, err := strconv.ParseUint(u.Port(), 10, 64)
		if err == nil {
			peer.Port = port
		}
	}

	return res, nil
}

func boolOpt(v *bool, def bool) bool {
	if v == nil {
		return def
	}
	return *v
}
