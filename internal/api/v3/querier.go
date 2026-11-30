// Copyright 2025 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package api

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"time"

	"github.com/cometbft/cometbft/libs/log"
	"gitlab.com/accumulatenetwork/accumulate/internal/api/routing"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/internal/database/indexing"
	"gitlab.com/accumulatenetwork/accumulate/internal/logging"
	"gitlab.com/accumulatenetwork/accumulate/internal/node/config"
	"gitlab.com/accumulatenetwork/accumulate/pkg/api/v3"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/merkle"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

const defaultPageSize = 50
const maxPageSize = 100

type Querier struct {
	logger    logging.OptionalLogger
	db        database.Viewer
	partition config.NetworkUrl
	consensus api.ConsensusService

	// era reads the databases as they were before the reorg (#4567), for a
	// receipt of an entry written before it. Nil without a sidecar.
	era       database.Viewer
	eraHealth EraHealth
	eraRoute  struct {
		sync.Mutex
		db     database.Viewer // where the routing table is read; era if nil
		tree   *routing.RouteTree
		failed time.Time // when loading the table last failed
	}
	dataViews dataViews
}

var _ api.Querier = (*Querier)(nil)

type QuerierParams struct {
	Logger    log.Logger
	Database  database.Viewer
	Partition string
	Consensus api.ConsensusService

	// Era is the databases as they were before the reorg (#4567), read
	// through the sidecar's era; optional.
	Era database.Viewer

	// EraRouting is where the era's routing table is read: the sidecar's era
	// alone, with nothing behind it. Era has the live store behind the
	// sidecar, so while the sidecar is down a read through Era finds the live
	// routing table, or none, instead of failing. If nil, Era is used.
	EraRouting database.Viewer

	// EraHealth, if set, says whether the sidecar behind Era is failing.
	// While it is, the querier answers without the era, and it does not keep
	// anything it derived from the era while a read failed.
	EraHealth EraHealth
}

// EraHealth reports how the sidecar behind a querier's era is doing; see
// [sidecar.Health].
type EraHealth interface {
	Failures() uint64
	Down(window time.Duration) bool
}

func NewQuerier(params QuerierParams) *Querier {
	s := new(Querier)
	s.logger.L = params.Logger
	s.db = params.Database
	s.consensus = params.Consensus
	s.partition.URL = protocol.PartitionUrl(params.Partition)
	s.era = params.Era
	s.eraRoute.db = params.EraRouting
	s.eraHealth = params.EraHealth
	return s
}

// eraRetry is how long a querier answers without its era after the era's
// routing table could not be loaded, before it tries again.
var eraRetry = 30 * time.Second

// withEra calls fn with batch and the era, if this querier has one, and with
// nil otherwise. The era's routing table is read once and kept.
//
// If the routing table cannot be loaded, because the sidecar is down or does
// not have it, fn is called with nil: the querier answers as a node without a
// sidecar instead of failing the query. Nothing is cached, and the table is
// tried again after eraRetry.
//
// A failed sidecar read is answered as not found, and a read through the era
// then falls through to the live store, so it can find the wrong value rather
// than fail. If a sidecar read fails while fn runs with the era, what fn found
// is dropped and fn is called again, without the era and with a new batch of
// the live database: batch remembers the failed read as not found. fn must
// therefore be safe to call twice, it may only assign its results, and it
// must read only through the batch it is given and finish every read before
// it returns.
func (s *Querier) withEra(batch *database.Batch, fn func(*database.Batch, *indexing.Era) error) error {
	if s.era == nil || s.eraDown() {
		return fn(batch, nil)
	}
	tree, ok := s.eraRouteTree()
	if !ok {
		return fn(batch, nil)
	}
	failures := s.eraFailures()
	err := s.era.View(func(era *database.Batch) error {
		return fn(batch, &indexing.Era{Batch: era, Route: tree.Route})
	})
	if s.eraFailures() == failures {
		return err
	}
	s.logger.Info("Answering without the era: a sidecar read failed during the query")
	return s.db.View(func(batch *database.Batch) error {
		return fn(batch, nil)
	})
}

// withDataView calls fn with a batch and the view of the account's data
// index (dataView), through the era when this querier has one. fn must read
// through the batch it is given; see withEra.
func withDataView[T any](s *Querier, batch *database.Batch, u *url.URL, fn func(*database.Batch, *dataView) (T, error)) (T, error) {
	var r T
	err := s.withEra(batch, func(batch *database.Batch, era *indexing.Era) error {
		dv, err := s.dataView(batch, era, u)
		if err != nil {
			return err
		}
		r, err = fn(batch, dv)
		return err
	})
	return r, err
}

func (s *Querier) eraDown() bool {
	return s.eraHealth != nil && s.eraHealth.Down(eraRetry)
}

func (s *Querier) eraFailures() uint64 {
	if s.eraHealth == nil {
		return 0
	}
	return s.eraHealth.Failures()
}

// eraRouteTree returns the era's route tree, loading it on first use. It
// reports false if the tree cannot be loaded now.
func (s *Querier) eraRouteTree() (*routing.RouteTree, bool) {
	s.eraRoute.Lock()
	defer s.eraRoute.Unlock()
	if s.eraRoute.tree != nil {
		return s.eraRoute.tree, true
	}
	if !s.eraRoute.failed.IsZero() && time.Since(s.eraRoute.failed) < eraRetry {
		return nil, false
	}

	db := s.eraRoute.db
	if db == nil {
		db = s.era
	}
	var tree *routing.RouteTree
	failures := s.eraFailures()
	err := db.View(func(batch *database.Batch) error {
		table, err := (&indexing.Era{Batch: batch}).RouteTable()
		if err != nil {
			return err
		}
		tree, err = routing.NewRouteTree(table)
		if err != nil {
			return errors.UnknownError.WithFormat("build the era's route tree: %w", err)
		}
		if s.eraFailures() != failures {
			return errors.UnknownError.With("a sidecar read failed while loading the routing table")
		}
		return nil
	})
	if err != nil {
		s.eraRoute.failed = time.Now()
		s.logger.Error("Answering without the era: cannot load its routing table", "error", err, "retry-in", eraRetry)
		return nil, false
	}
	s.eraRoute.tree = tree
	s.eraRoute.failed = time.Time{}
	return tree, true
}

func (s *Querier) Type() api.ServiceType { return api.ServiceTypeQuery }

func (s *Querier) Query(ctx context.Context, scope *url.URL, query api.Query) (api.Record, error) {
	// Ensure the query parameters are valid
	if query == nil {
		query = new(api.DefaultQuery)
	}
	err := query.IsValid()
	if err != nil {
		return nil, errors.UnknownError.WithFormat("query is invalid: %w", err)
	}

	switch query := query.(type) {
	case *api.ChainQuery:
		fixRange(query.Range)
	case *api.DataQuery:
		fixRange(query.Range)
	case *api.DirectoryQuery:
		fixRange(query.Range)
	case *api.PendingQuery:
		fixRange(query.Range)
	case *api.BlockQuery:
		fixRange(query.MinorRange)
		fixRange(query.MajorRange)
		fixRange(query.EntryRange)
	}

	// Start a batch. If the ABCI were updated to commit in the middle of a
	// block, this would no longer be safe.
	var r api.Record
	err = s.db.View(func(batch *database.Batch) error {
		r, err = s.query(ctx, batch, scope, query)
		return err
	})
	return r, err
}

func (s *Querier) getLastBlockTime(ctx context.Context, batch *database.Batch) *time.Time {
	if s.consensus != nil {
		var no = false
		cs, err := s.consensus.ConsensusStatus(ctx, api.ConsensusStatusOptions{
			IncludePeers:      &no,
			IncludeAccumulate: &no,
		})
		if err == nil {
			return &cs.LastBlock.Time
		}
	}

	var ledger *protocol.SystemLedger
	if batch.Account(s.partition.Ledger()).Main().GetAs(&ledger) == nil {
		return &ledger.Timestamp
	}

	// Cannot determine last block time
	return nil
}

func (s *Querier) query(ctx context.Context, batch *database.Batch, scope *url.URL, query api.Query) (api.Record, error) {
	switch query := query.(type) {
	case *api.DefaultQuery:
		if txid, err := scope.AsTxID(); err == nil {
			r, err := s.queryMessage(ctx, batch, txid)
			if r != nil {
				r.LastBlockTime = s.getLastBlockTime(ctx, batch)
			}
			return r, err
		}

		r, err := s.queryAccount(ctx, batch, batch.Account(scope), query.IncludeReceipt)
		if r != nil {
			r.LastBlockTime = s.getLastBlockTime(ctx, batch)
		}
		return r, err

	case *api.ChainQuery:
		if query.Name == "" {
			if txid, err := scope.AsTxID(); err == nil {
				h := txid.Hash()
				r, err := s.queryTransactionChains(ctx, batch, h[:], query.IncludeReceipt)
				if r != nil {
					r.LastBlockTime = s.getLastBlockTime(ctx, batch)
				}
				return r, err
			}
			r, err := s.queryAccountChains(ctx, batch.Account(scope))
			if r != nil {
				r.LastBlockTime = s.getLastBlockTime(ctx, batch)
			}
			return r, err
		}

		record, err := batch.Account(scope).ChainByName(query.Name)
		if err != nil {
			return nil, errors.InternalError.WithFormat("get chain %s: %w", query.Name, err)
		}

		if query.Index != nil {
			r, err := s.queryChainEntryByIndex(ctx, batch, record, *query.Index, true, query.IncludeReceipt)
			if r != nil {
				r.LastBlockTime = s.getLastBlockTime(ctx, batch)
			}
			return r, err
		}

		if query.Entry != nil {
			r, err := s.queryChainEntryByValue(ctx, batch, record, query.Entry, true, query.IncludeReceipt)
			if r != nil {
				r.LastBlockTime = s.getLastBlockTime(ctx, batch)
			}
			return r, err
		}

		if query.Range != nil {
			r, err := s.queryChainEntryRange(ctx, batch, record, query.Range)
			if r != nil {
				r.LastBlockTime = s.getLastBlockTime(ctx, batch)
			}
			return r, err
		}

		r, err := s.queryChain(ctx, record)
		if r != nil {
			r.LastBlockTime = s.getLastBlockTime(ctx, batch)
		}
		return r, err

	case *api.DataQuery:
		if query.Index != nil {
			r, err := withDataView(s, batch, scope, func(batch *database.Batch, dv *dataView) (*api.ChainEntryRecord[*api.MessageRecord[*messaging.TransactionMessage]], error) {
				return s.queryDataEntryByIndex(ctx, batch, dv, *query.Index, true)
			})
			if r != nil {
				r.LastBlockTime = s.getLastBlockTime(ctx, batch)
			}
			return r, err
		}

		if query.Entry != nil {
			r, err := withDataView(s, batch, scope, func(batch *database.Batch, dv *dataView) (*api.ChainEntryRecord[*api.MessageRecord[*messaging.TransactionMessage]], error) {
				return s.queryDataEntryByHash(ctx, batch, dv, query.Entry, true)
			})
			if r != nil {
				r.LastBlockTime = s.getLastBlockTime(ctx, batch)
			}
			return r, err
		}

		if query.Range != nil {
			r, err := withDataView(s, batch, scope, func(batch *database.Batch, dv *dataView) (*api.RecordRange[*api.ChainEntryRecord[*api.MessageRecord[*messaging.TransactionMessage]]], error) {
				return s.queryDataEntryRange(ctx, batch, dv, query.Range)
			})
			if r != nil {
				r.LastBlockTime = s.getLastBlockTime(ctx, batch)
			}
			return r, err
		}

		r, err := withDataView(s, batch, scope, func(batch *database.Batch, dv *dataView) (*api.ChainEntryRecord[*api.MessageRecord[*messaging.TransactionMessage]], error) {
			return s.queryLastDataEntry(ctx, batch, dv)
		})
		if r != nil {
			r.LastBlockTime = s.getLastBlockTime(ctx, batch)
		}
		return r, err

	case *api.DirectoryQuery:
		r, err := s.queryDirectoryRange(ctx, batch, batch.Account(scope), query.Range)
		if r != nil {
			r.LastBlockTime = s.getLastBlockTime(ctx, batch)
		}
		return r, err

	case *api.PendingQuery:
		r, err := s.queryPendingRange(ctx, batch, batch.Account(scope), query.Range)
		if r != nil {
			r.LastBlockTime = s.getLastBlockTime(ctx, batch)
		}
		return r, err

	case *api.BlockQuery:
		if query.Minor != nil {
			r, err := s.queryMinorBlock(ctx, batch, *query.Minor, query.EntryRange)
			if r != nil {
				r.LastBlockTime = s.getLastBlockTime(ctx, batch)
			}
			return r, err
		}

		if query.Major != nil {
			r, err := s.queryMajorBlock(ctx, batch, *query.Major, query.MinorRange, query.OmitEmpty)
			if r != nil {
				r.LastBlockTime = s.getLastBlockTime(ctx, batch)
			}
			return r, err
		}

		if query.MinorRange != nil {
			r, err := s.queryMinorBlockRange(ctx, batch, query.MinorRange, query.OmitEmpty)
			if r != nil {
				r.LastBlockTime = s.getLastBlockTime(ctx, batch)
			}
			return r, err
		}

		r, err := s.queryMajorBlockRange(ctx, batch, query.MajorRange, query.OmitEmpty)
		if r != nil {
			r.LastBlockTime = s.getLastBlockTime(ctx, batch)
		}
		return r, err

	case *api.AnchorSearchQuery:
		r, err := s.searchForAnchor(ctx, batch, batch.Account(scope), query.Anchor, query.IncludeReceipt)
		if r != nil {
			r.LastBlockTime = s.getLastBlockTime(ctx, batch)
		}
		return r, err

	case *api.PublicKeySearchQuery:
		hash, err := protocol.PublicKeyHash(query.PublicKey, query.Type)
		if err != nil {
			return nil, errors.UnknownError.WithFormat("hash key: %w", err)
		}
		r, err := s.searchForKeyEntry(ctx, batch, scope, func(s protocol.Signer) (int, protocol.KeyEntry, bool) {
			return s.EntryByKeyHash(hash)
		})
		if r != nil {
			r.LastBlockTime = s.getLastBlockTime(ctx, batch)
		}
		return r, err

	case *api.PublicKeyHashSearchQuery:
		r, err := s.searchForKeyEntry(ctx, batch, scope, func(s protocol.Signer) (int, protocol.KeyEntry, bool) {
			return s.EntryByKeyHash(query.PublicKeyHash)
		})
		if r != nil {
			r.LastBlockTime = s.getLastBlockTime(ctx, batch)
		}
		return r, err

	case *api.DelegateSearchQuery:
		r, err := s.searchForKeyEntry(ctx, batch, scope, func(s protocol.Signer) (int, protocol.KeyEntry, bool) {
			return s.EntryByDelegate(query.Delegate)
		})
		if r != nil {
			r.LastBlockTime = s.getLastBlockTime(ctx, batch)
		}
		return r, err

	case *api.MessageHashSearchQuery:
		r, err := s.searchForTransactionHash(ctx, batch, query.Hash)
		if r != nil {
			r.LastBlockTime = s.getLastBlockTime(ctx, batch)
		}
		return r, err

	default:
		return nil, errors.NotAllowed.WithFormat("unknown query type %v", query.QueryType())
	}
}

func (s *Querier) queryAccount(ctx context.Context, batch *database.Batch, record *database.Account, wantReceipt *api.ReceiptOptions) (*api.AccountRecord, error) {
	r := new(api.AccountRecord)

	state, err := record.Main().Get()
	if err != nil {
		return nil, errors.UnknownError.WithFormat("load state: %w", err)
	}
	r.Account = state

	switch state.Type() {
	case protocol.AccountTypeIdentity, protocol.AccountTypeKeyBook:
		directory, err := record.Directory().Get()
		if err != nil {
			return nil, errors.UnknownError.WithFormat("load directory: %w", err)
		}
		r.Directory, _ = api.MakeRange(directory, 0, defaultPageSize, func(v *url.URL) (*api.UrlRecord, error) {
			return &api.UrlRecord{Value: v}, nil
		})
		r.Directory.Total = uint64(len(directory))
	}

	pending, err := record.Pending().Get()
	if err != nil {
		return nil, errors.UnknownError.WithFormat("load pending: %w", err)
	}
	r.Pending, _ = api.MakeRange(pending, 0, defaultPageSize, func(v *url.TxID) (*api.TxIDRecord, error) {
		return &api.TxIDRecord{Value: v}, nil
	})
	r.Pending.Total = uint64(len(pending))

	if !wantReceipt.Yes() {
		return r, nil
	}

	// A historical request must branch BEFORE the current-state receipt is
	// built. ReceiptOptions.Yes reports true for a ForHeight-only query
	// (pkg/api/v3/query.go:104-106), so this path is already reached today and
	// already answers such a request with a current-state receipt — which is
	// the behaviour AIP-58 exists to stop. There is deliberately no fallback:
	// a node that cannot prove the past refuses.
	if wantReceipt.ForHeight != 0 {
		err = s.historicalStateReceipt(batch, record, r, wantReceipt.ForHeight)
		return r, errors.UnknownError.Wrap(err)
	}

	block, receipt, err := indexing.ReceiptForAccountState(s.partition, batch, record)
	if err != nil {
		return nil, errors.UnknownError.WithFormat("get state receipt: %w", err)
	}

	r.Receipt = new(api.Receipt)
	r.Receipt.Receipt = *receipt
	r.Receipt.LocalBlock = block.BlockIndex
	if block.BlockTime != nil {
		r.Receipt.LocalBlockTime = *block.BlockTime
	}

	// Whether there is a second call to make. The receipt terminates at this
	// partition's current BPT root; on the directory that is already a
	// directory root, elsewhere it reaches one only after an anchor round trip.
	r.Receipt.Partition = s.partition.PartitionID()
	r.Receipt.Complete = s.partition.URL.Equal(protocol.DnUrl())
	return r, nil
}

// historicalStateReceipt answers a ForHeight request for an account's state.
//
// The receipt starts at the account's state hash as of the resolved block and
// terminates at the partition's CURRENT BPT root, passing through the historical
// root on the way. Terminating at the historical root instead would hand the
// caller a root it cannot check: only the sparse subset of roots that reached an
// anchor(<partition>)-bpt chain is covered by a quorum signature, and the root
// for an arbitrary block is generally not among them. The current root is the
// one the network is about to anchor, so it is the one worth reaching.
//
// Receipt.ForHeight carries the RESOLVED block, which is the last state-changing
// block at or before the requested height. That is exact rather than
// approximate: a block that changed nothing carries its predecessor's root.
// LocalBlock keeps its existing meaning and describes the anchor, which is
// current — reporting the resolved block there would make it disagree with the
// root the receipt actually ends at.
//
// WHERE THE RECEIPT STARTS DEPENDS ON WHAT THE NODE CAN PRODUCE, and a caller
// must read Receipt.StartsAtMainState rather than assume.
//
// When the node can produce the account's main state as of the resolved block -
// retained beside its state receipt, or unchanged since - the proof starts at a
// simple hash of that MAIN STATE, as the current-state path does, and THAT
// STATE is the body this response carries. A verifier recomputes the starting
// point from the body it was handed, and the proof checks offline.
//
// When it cannot - retention off, nothing retained at or before the block, or a
// retained receipt that does not reach the entry - the proof starts at the
// account's whole BPT entry: the merkle hash over main state, secondary state,
// chain anchors and pending. That is still a correct proof, but no body is
// served beside it: the only body the node has is the current one, and a
// current body beside a past receipt is two halves that do not fit.
//
// Directory and Pending are not retained per block, so on every historical
// answer they are cleared rather than served as if they were that block's.
func (s *Querier) historicalStateReceipt(batch *database.Batch, record *database.Account, r *api.AccountRecord, height uint64) error {
	proof, err := indexing.HistoricalAccountStateProof(s.partition, batch, record, height)
	if err != nil {
		// NotFound, IncompleteChain and BadRequest are all meaningful to the
		// caller and must reach it unchanged
		return errors.UnknownError.Wrap(err)
	}

	// The anchor is the current root, so the block it belongs to is the latest
	// indexed one — the same value the current-state path reports
	ledger := batch.Account(s.partition.Ledger())
	block, err := indexing.LoadIndexEntryFromEnd(ledger.RootChain().Index(), 1)
	if err != nil {
		return errors.UnknownError.Wrap(err)
	}
	if block == nil {
		return errors.InternalError.With("root index chain is empty")
	}

	// THE BODY IS THE BODY AT THAT BLOCK, or there is none. queryAccount filled
	// this record from the account as it stands NOW.
	r.Account = proof.State
	r.Directory = nil
	r.Pending = nil

	r.Receipt = new(api.Receipt)
	r.Receipt.Receipt = *proof.Receipt
	r.Receipt.ForHeight = proof.Block
	r.Receipt.StartsAtMainState = proof.StartsAtMainState
	r.Receipt.LocalBlock = block.BlockIndex
	if block.BlockTime != nil {
		r.Receipt.LocalBlockTime = *block.BlockTime
	}

	// Tell the caller whether there is a second call to make.
	//
	// A BPT is a tree of current state — every account that changes rewrites
	// the path to the root — so an account cannot be proved against a past BPT.
	// The proof is built against the current one, and that root reaches the
	// directory only after an anchor round trip. On the directory it is already
	// local, so the receipt is complete as it stands.
	r.Receipt.Partition = proof.Partition
	r.Receipt.Complete = protocol.PartitionUrl(proof.Partition).Equal(protocol.DnUrl())
	return nil
}

func (s *Querier) queryMessage(ctx context.Context, batch *database.Batch, txid *url.TxID) (*api.MessageRecord[messaging.Message], error) {
	return loadMessage(batch, txid)
}

func (s *Querier) queryTransaction(ctx context.Context, batch *database.Batch, txid *url.TxID) (*api.MessageRecord[*messaging.TransactionMessage], error) {
	r, err := s.queryMessage(ctx, batch, txid)
	if err != nil {
		return nil, errors.UnknownError.Wrap(err)
	}
	r2, err := api.MessageRecordAs[*messaging.TransactionMessage](r)
	if err != nil {
		return nil, errors.UnknownError.WithFormat("%v is not a transaction: %w", txid, err)
	}
	return r2, nil
}

func (s *Querier) queryAccountChains(ctx context.Context, record *database.Account) (*api.RecordRange[*api.ChainRecord], error) {
	chains, err := record.Chains().Get()
	if err != nil {
		return nil, errors.UnknownError.WithFormat("load chains index: %w", err)
	}

	r := new(api.RecordRange[*api.ChainRecord])
	r.Total = uint64(len(chains))
	r.Records = make([]*api.ChainRecord, len(chains))
	for i, c := range chains {
		cr, err := s.queryChainByName(ctx, record, c.Name)
		if err != nil {
			return nil, errors.UnknownError.WithFormat("chain %s: %w", c.Name, err)
		}

		r.Records[i] = cr
	}
	return r, nil
}

func (s *Querier) queryTransactionChains(ctx context.Context, batch *database.Batch, hash []byte, wantReceipt *api.ReceiptOptions) (*api.RecordRange[*api.ChainEntryRecord[api.Record]], error) {
	entries, err := batch.Transaction(hash).Chains().Get()
	if err != nil {
		return nil, errors.UnknownError.WithFormat("load transaction chains: %w", err)
	}

	return api.MakeRange(entries, 0, 0, func(e *database.TransactionChainEntry) (*api.ChainEntryRecord[api.Record], error) {
		c, err := batch.Account(e.Account).ChainByName(e.Chain)
		if err != nil {
			return nil, errors.UnknownError.WithFormat("load %v %s chain: %w", e.Account, e.Chain, err)
		}

		// We could try to be smart and use e.ChainIndex to find the entry, but
		// that is the index of an index chain entry (**not** the index of the
		// transaction's entry on the chain), and on top of that if there were
		// multiple transactions in the block, the index entry may not point to
		// this transaction's entry.
		r, err := s.queryChainEntryByValue(ctx, batch, c, hash, false, wantReceipt)
		if err != nil {
			return nil, errors.UnknownError.Wrap(err)
		}

		if r.Receipt != nil && !bytes.Equal(r.Receipt.Start, hash) {
			return nil, errors.InternalError.With("receipt does not belong to the transaction")
		}

		r.Account = e.Account
		return r, nil
	})
}

func (s *Querier) queryChainByName(ctx context.Context, record *database.Account, name string) (*api.ChainRecord, error) {
	chain, err := record.ChainByName(name)
	if err != nil {
		return nil, errors.InternalError.WithFormat("get chain %s: %w", name, err)
	}

	return s.queryChain(ctx, chain)
}

func (s *Querier) queryChain(ctx context.Context, record *database.Chain2) (*api.ChainRecord, error) {
	head, err := record.Head().Get()
	if err != nil {
		return nil, errors.UnknownError.WithFormat("load head: %w", err)
	}

	r := new(api.ChainRecord)
	r.Name = record.Name()
	r.Type = record.Type()
	r.Count = uint64(head.Count)
	r.State = head.Pending
	return r, nil
}

func (s *Querier) queryChainEntryByIndex(ctx context.Context, batch *database.Batch, record *database.Chain2, index uint64, expand bool, wantReceipt *api.ReceiptOptions) (*api.ChainEntryRecord[api.Record], error) {
	value, err := record.Entry(int64(index))
	if err != nil {
		return nil, errors.UnknownError.WithFormat("get entry: %w", err)
	}
	return s.queryChainEntry(ctx, batch, record, index, value, expand, wantReceipt)
}

func (s *Querier) queryChainEntryByValue(ctx context.Context, batch *database.Batch, record *database.Chain2, value []byte, expand bool, wantReceipt *api.ReceiptOptions) (*api.ChainEntryRecord[api.Record], error) {
	index, err := record.IndexOf(value)
	if err != nil {
		return nil, errors.UnknownError.WithFormat("get entry index: %w", err)
	}
	return s.queryChainEntry(ctx, batch, record, uint64(index), value, expand, wantReceipt)
}

func (s *Querier) queryChainEntry(ctx context.Context, batch *database.Batch, record *database.Chain2, index uint64, value []byte, expand bool, wantReceipt *api.ReceiptOptions) (*api.ChainEntryRecord[api.Record], error) {
	r := new(api.ChainEntryRecord[api.Record])
	r.Name = record.Name()
	r.Type = record.Type()
	r.Index = index
	r.Entry = *(*[32]byte)(value)

	ms, err := record.Inner().StateAt(int64(index))
	if err != nil {
		return nil, errors.UnknownError.WithFormat("load state: %w", err)
	}
	r.State = ms.Pending

	if expand {
		// The data model incorrectly labels synthetic sequence chains as
		// transaction chains when in reality they are index chains
		typ := r.Type
		if strings.HasPrefix(r.Name, "synthetic-sequence(") {
			typ = merkle.ChainTypeIndex
		}

		switch typ {
		case merkle.ChainTypeIndex:
			v := new(protocol.IndexEntry)
			err := v.UnmarshalBinary(value)
			if err == nil {
				r.Value = &api.IndexEntryRecord{Value: v}
			} else {
				r.Value = &api.ErrorRecord{
					Value: errors.UnknownError.Wrap(err).(*errors.Error),
				}
			}

		case merkle.ChainTypeTransaction:
			var err error
			r.Value, err = s.queryMessage(ctx, batch, protocol.UnknownUrl().WithTxID(r.Entry))
			switch {
			case err == nil:
				// Ok
			case errors.Is(err, errors.NotFound):
				r.Value = &api.ErrorRecord{
					Value: errors.UnknownError.Wrap(err).(*errors.Error),
				}
			default:
				return nil, errors.UnknownError.Wrap(err)
			}
		}
	}

	if !wantReceipt.Yes() {
		return r, nil
	}

	var targetHeight *uint64
	if wantReceipt.ForHeight != 0 {
		targetHeight = &wantReceipt.ForHeight
	}
	var cr *indexing.ChainReceipt
	var major *protocol.IndexEntry
	err = s.withEra(batch, func(batch *database.Batch, era *indexing.Era) error {
		// Every read is made here, through this batch, so that withEra sees
		// a sidecar read that fails during any of them
		record, err := batch.Account(record.Account()).ChainByName(record.Name())
		if err != nil {
			return errors.InternalError.WithFormat("get chain %s: %w", record.Name(), err)
		}
		cr, err = indexing.ChainReceiptFor(s.partition, batch, record, int64(index), targetHeight, era)
		if err != nil {
			return errors.UnknownError.WithFormat("get chain receipt: %w", err)
		}
		// The major block the root index entry is in, in the numbering of
		// the root chain the receipt terminates at: the live partition's, or
		// the era's for an entry written before the reorg
		anchors := batch.Account(s.partition.AnchorPool())
		if cr.Era {
			anchors = era.Batch.Account(protocol.PartitionUrl(cr.Partition).JoinPath(protocol.AnchorPool))
		}
		majorBlocks, err := anchors.MajorBlockChain().Get()
		if err != nil {
			return errors.InternalError.WithFormat("load major block chain: %w", err)
		}
		major = nil
		_, entry, err := indexing.SearchIndexChain(majorBlocks, 0, indexing.MatchAfter, indexing.SearchIndexChainByRootIndexIndex(cr.RootIndexIndex))
		switch {
		case err == nil:
			major = entry
		case errors.Is(err, errors.NotFound):
			// Not in a major block yet
		default:
			return errors.InternalError.WithFormat("locate major block for root index entry %d: %w", cr.RootIndexIndex, err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// These values aren't meaningful once multiple receipts have been combined
	receipt := cr.Receipt
	receipt.StartIndex = 0
	receipt.EndIndex = 0

	r.Receipt = new(api.Receipt)
	r.Receipt.Receipt = *receipt
	r.Receipt.LocalBlock = cr.RootEntry.BlockIndex
	if cr.RootEntry.BlockTime != nil {
		r.Receipt.LocalBlockTime = *cr.RootEntry.BlockTime
	}
	if cr.Era {
		// Whose root chain the receipt ends at, since it is not this node's
		r.Receipt.Partition = cr.Partition
	}
	if major != nil {
		r.Receipt.MajorBlock = major.BlockIndex
	}
	return r, nil
}

func (s *Querier) queryDataEntryByIndex(ctx context.Context, batch *database.Batch, record *dataView, index uint64, expand bool) (*api.ChainEntryRecord[*api.MessageRecord[*messaging.TransactionMessage]], error) {
	entryHash, err := record.Entry(index)
	if err != nil {
		return nil, errors.UnknownError.WithFormat("get entry hash: %w", err)
	}

	return s.queryDataEntry(ctx, batch, record, index, entryHash, expand)
}

func (s *Querier) queryLastDataEntry(ctx context.Context, batch *database.Batch, record *dataView) (*api.ChainEntryRecord[*api.MessageRecord[*messaging.TransactionMessage]], error) {
	count, err := record.Count()
	if err != nil {
		return nil, errors.UnknownError.WithFormat("get count: %w", err)
	}
	if count == 0 {
		return nil, errors.NotFound.WithFormat("account has no data entries")
	}
	return s.queryDataEntryByIndex(ctx, batch, record, count-1, true)
}

func (s *Querier) queryDataEntryByHash(ctx context.Context, batch *database.Batch, record *dataView, entryHash []byte, expand bool) (*api.ChainEntryRecord[*api.MessageRecord[*messaging.TransactionMessage]], error) {
	// TODO: Find a way to get the index without scanning the entire set
	return s.queryDataEntry(ctx, batch, record, 0, entryHash, expand)
}

func (s *Querier) queryDataEntry(ctx context.Context, batch *database.Batch, record *dataView, index uint64, entryHash []byte, expand bool) (*api.ChainEntryRecord[*api.MessageRecord[*messaging.TransactionMessage]], error) {
	txnHash, err := record.Transaction(entryHash)
	if err != nil {
		return nil, errors.UnknownError.WithFormat("get transaction hash: %w", err)
	}

	r := new(api.ChainEntryRecord[*api.MessageRecord[*messaging.TransactionMessage]])
	r.Name = "data"
	r.Type = protocol.ChainTypeTransaction
	r.Index = index
	r.Entry = *(*[32]byte)(entryHash)

	if expand {
		r.Value, err = s.queryTransaction(ctx, batch, protocol.UnknownUrl().WithTxID(*(*[32]byte)(txnHash)))
		if err != nil {
			return nil, errors.UnknownError.WithFormat("load transaction: %w", err)
		}
	}

	return r, nil
}

func (s *Querier) queryChainEntryRange(ctx context.Context, batch *database.Batch, record *database.Chain2, opts *api.RangeOptions) (*api.RecordRange[*api.ChainEntryRecord[api.Record]], error) {
	head, err := record.Head().Get()
	if err != nil {
		return nil, errors.UnknownError.WithFormat("get head: %w", err)
	}

	r := new(api.RecordRange[*api.ChainEntryRecord[api.Record]])
	r.Total = uint64(head.Count)
	allocRange(r, opts, zeroBased)

	for i := range r.Records {
		var expand bool
		if opts.Expand != nil {
			expand = *opts.Expand
		}
		r.Records[i], err = s.queryChainEntryByIndex(ctx, batch, record, r.Start+uint64(i), expand, nil)
		if err != nil {
			return nil, errors.UnknownError.WithFormat("get entry %d: %w", r.Start+uint64(i), err)
		}
	}
	return r, nil
}

func (s *Querier) queryDataEntryRange(ctx context.Context, batch *database.Batch, record *dataView, opts *api.RangeOptions) (*api.RecordRange[*api.ChainEntryRecord[*api.MessageRecord[*messaging.TransactionMessage]]], error) {
	total, err := record.Count()
	if err != nil {
		return nil, errors.UnknownError.WithFormat("get count: %w", err)
	}

	r := new(api.RecordRange[*api.ChainEntryRecord[*api.MessageRecord[*messaging.TransactionMessage]]])
	r.Total = total
	allocRange(r, opts, zeroBased)

	expand := true
	if opts.Expand != nil {
		expand = *opts.Expand
	}
	for i := range r.Records {
		r.Records[i], err = s.queryDataEntryByIndex(ctx, batch, record, r.Start+uint64(i), expand)
		if err != nil {
			return nil, errors.UnknownError.WithFormat("get entry %d: %w", r.Start+uint64(i), err)
		}
	}
	return r, nil
}

func (s *Querier) queryDirectoryRange(ctx context.Context, batch *database.Batch, record *database.Account, opts *api.RangeOptions) (*api.RecordRange[api.Record], error) {
	directory, err := record.Directory().Get()
	if err != nil {
		return nil, errors.UnknownError.WithFormat("load directory: %w", err)
	}
	r, err := api.MakeRange(directory, opts.Start, *opts.Count, func(v *url.URL) (api.Record, error) {
		if opts.Expand == nil || !*opts.Expand {
			return &api.UrlRecord{Value: v}, nil
		}

		r, err := s.queryAccount(ctx, batch, batch.Account(v), nil)
		if err != nil {
			return nil, errors.UnknownError.WithFormat("expand directory entry: %w", err)
		}
		return r, nil
	})
	return r, errors.UnknownError.Wrap(err)
}

func (s *Querier) queryPendingRange(ctx context.Context, batch *database.Batch, record *database.Account, opts *api.RangeOptions) (*api.RecordRange[api.Record], error) {
	pending, err := record.Pending().Get()
	if err != nil {
		return nil, errors.UnknownError.WithFormat("load pending: %w", err)
	}
	r, err := api.MakeRange(pending, opts.Start, *opts.Count, func(v *url.TxID) (api.Record, error) {
		if opts.Expand == nil || !*opts.Expand {
			return &api.TxIDRecord{Value: v}, nil
		}

		r, err := s.queryTransaction(ctx, batch, v)
		if err != nil {
			return nil, errors.UnknownError.WithFormat("expand pending entry: %w", err)
		}
		return r, nil
	})
	return r, errors.UnknownError.Wrap(err)
}

func (s *Querier) queryMinorBlock(ctx context.Context, batch *database.Batch, minorIndex uint64, entryRange *api.RangeOptions) (*api.MinorBlockRecord, error) {
	if entryRange == nil {
		entryRange = new(api.RangeOptions)
		entryRange.Count = new(uint64)
		*entryRange.Count = defaultPageSize
	}

	blockTime, allEntries, err := indexing.LoadBlockLedger(batch.Account(s.partition.Ledger()), minorIndex)
	if err != nil {
		return nil, errors.UnknownError.Wrap(err)
	}

	// allEntries, err := normalizeBlockEntries(batch, ledger)
	// if err != nil {
	// 	return nil, errors.InternalError.Wrap(err)
	// }

	// Convert entries into records
	r := new(api.MinorBlockRecord)
	r.Index = minorIndex
	r.Time = &blockTime
	r.Source = s.partition.URL
	r.Entries = new(api.RecordRange[*api.ChainEntryRecord[api.Record]])
	r.Entries.Total = uint64(len(allEntries))

	var didAnchor *protocol.BlockEntry
	allocRange(r.Entries, entryRange, zeroBased)
	for i := range r.Entries.Records {
		e := allEntries[r.Entries.Start+uint64(i)]
		if s.partition.AnchorPool().Equal(e.Account) && e.Chain == "main" {
			didAnchor = e
		}

		r.Entries.Records[i], err = loadBlockEntry(batch, e)
		if err == nil {
			continue
		}

		if errors.Code(err).IsServerError() {
			return nil, errors.UnknownError.Wrap(err)
		}
	}

	if didAnchor == nil || !s.partition.Equal(protocol.DnUrl()) {
		return r, nil
	}

	r.Anchored, err = s.loadAnchoredBlocks(ctx, batch, didAnchor.Index)
	if err != nil {
		return nil, errors.UnknownError.Wrap(err)
	}

	return r, nil
}

func (s *Querier) queryMinorBlockRange(ctx context.Context, batch *database.Batch, minorRange *api.RangeOptions, omitEmpty bool) (*api.RecordRange[*api.MinorBlockRecord], error) {
	var ledger *protocol.SystemLedger
	err := batch.Account(s.partition.Ledger()).Main().GetAs(&ledger)
	if err != nil {
		return nil, errors.UnknownError.WithFormat("load system ledger: %w", err)
	}

	r := new(api.RecordRange[*api.MinorBlockRecord])
	r.Total = ledger.Index
	allocRange(r, minorRange, oneBased)

	r.Records, err = s.queryMinorBlockRange2(ctx, batch, r.Records, r.Start, ledger.Index, omitEmpty)
	if err != nil {
		return nil, errors.UnknownError.Wrap(err)
	}
	return r, nil
}

func (s *Querier) queryMajorBlock(ctx context.Context, batch *database.Batch, majorIndex uint64, minorRange *api.RangeOptions, omitEmpty bool) (*api.MajorBlockRecord, error) {
	if minorRange == nil {
		minorRange = new(api.RangeOptions)
		minorRange.Count = new(uint64)
		*minorRange.Count = defaultPageSize
	}

	chain, err := batch.Account(s.partition.AnchorPool()).MajorBlockChain().Get()
	if err != nil {
		return nil, errors.UnknownError.WithFormat("load major block chain: %w", err)
	}
	if chain.Height() == 0 {
		return nil, errors.NotFound.WithFormat("no major blocks exist")
	}

	if majorIndex == 0 { // We don't have major block 0, avoid crash
		majorIndex = 1
	}

	entryIndex, entry, err := indexing.SearchIndexChain(chain, majorIndex-1, indexing.MatchExact, indexing.SearchIndexChainByBlock(majorIndex))
	if err != nil {
		return nil, errors.UnknownError.WithFormat("get major block %d: %w", majorIndex, err)
	}

	rootEntry, rootPrev, err := getMajorBlockBounds(s.partition, batch, entry, entryIndex)
	if err != nil {
		return nil, errors.UnknownError.Wrap(err)
	}

	r := new(api.MajorBlockRecord)
	r.Index = majorIndex
	r.Time = *entry.BlockTime
	r.MinorBlocks = new(api.RecordRange[*api.MinorBlockRecord])
	r.MinorBlocks.Total = rootEntry.BlockIndex - rootPrev.BlockIndex
	allocRange(r.MinorBlocks, minorRange, zeroBased)

	r.MinorBlocks.Records, err = s.queryMinorBlockRange2(ctx, batch, r.MinorBlocks.Records, rootPrev.BlockIndex+1, rootEntry.BlockIndex, omitEmpty)
	if err != nil {
		return nil, errors.UnknownError.Wrap(err)
	}
	return r, nil
}

func (s *Querier) queryMajorBlockRange(ctx context.Context, batch *database.Batch, major *api.RangeOptions, omitEmpty bool) (*api.RecordRange[*api.MajorBlockRecord], error) {
	chain, err := batch.Account(s.partition.AnchorPool()).MajorBlockChain().Get()
	if err != nil {
		return nil, errors.UnknownError.WithFormat("load major block chain: %w", err)
	}
	if chain.Height() == 0 {
		r := new(api.RecordRange[*api.MajorBlockRecord])
		r.Records = []*api.MajorBlockRecord{}
		return r, nil
	}

	r := new(api.RecordRange[*api.MajorBlockRecord])
	{
		last := new(protocol.IndexEntry)
		err = chain.EntryAs(chain.Height()-1, last)
		if err != nil {
			return nil, errors.UnknownError.WithFormat("load last major block entry: %w", err)
		}
		r.Total = last.BlockIndex
	}
	allocRange(r, major, oneBased)

	if r.Start == 0 { // We don't have major block 0, avoid crash
		r.Start = 1
	}

	index, _, err := indexing.SearchIndexChain(chain, r.Start-1, indexing.MatchAfter, indexing.SearchIndexChainByBlock(r.Start))
	if err != nil {
		return nil, errors.UnknownError.WithFormat("get major block %d: %w", r.Start, err)
	}

	var i int
	nextBlock := r.Start
	for i < len(r.Records) && index < uint64(chain.Height()) {
		entry := new(protocol.IndexEntry)
		err = chain.EntryAs(int64(index), entry)
		if err != nil {
			return nil, errors.UnknownError.WithFormat("get major block chain entry %d: %w", index, err)
		}

		if !omitEmpty {
			// Add nil entries if there are missing blocks
			for nextBlock < entry.BlockIndex {
				i++
				nextBlock++
			}
			if i >= len(r.Records) {
				break
			}
		}

		rootEntry, rootPrev, err := getMajorBlockBounds(s.partition, batch, entry, index)
		if err != nil {
			return nil, errors.UnknownError.Wrap(err)
		}

		block := new(api.MajorBlockRecord)
		block.Index = entry.BlockIndex
		block.Time = *entry.BlockTime
		r.Records[i] = block

		// This query should only provide the _number_ of minor blocks in each
		// major block
		block.MinorBlocks = new(api.RecordRange[*api.MinorBlockRecord])
		block.MinorBlocks.Total = rootEntry.BlockIndex - rootPrev.BlockIndex

		index++
		i++
		nextBlock = entry.BlockIndex + 1
	}
	if i < len(r.Records) {
		r.Records = r.Records[:i]
	}
	return r, nil
}

func (s *Querier) queryMinorBlockRange2(ctx context.Context, batch *database.Batch, blocks []*api.MinorBlockRecord, blockIndex, maxIndex uint64, omitEmpty bool) ([]*api.MinorBlockRecord, error) {
	var i int
	var err error
	for i < len(blocks) && blockIndex <= maxIndex {
		blocks[i], err = s.queryMinorBlock(ctx, batch, blockIndex, nil)
		if err == nil {
			// Got a block
			i++
			blockIndex++
			continue
		}

		if errors.Code(err) == errors.NotFound {
			if !omitEmpty {
				blocks[i] = &api.MinorBlockRecord{Index: blockIndex}
				i++
			}
			blockIndex++
			continue
		}

		var e2 *errors.Error
		if !errors.As(err, &e2) || e2.Code.IsServerError() {
			return nil, errors.UnknownError.Wrap(err)
		}
	}
	if i < len(blocks) {
		blocks = blocks[:i]
	}
	return blocks, nil
}

func (s *Querier) searchForAnchor(ctx context.Context, batch *database.Batch, record *database.Account, hash []byte, wantReceipt *api.ReceiptOptions) (*api.RecordRange[*api.ChainEntryRecord[api.Record]], error) {
	chains, err := record.Chains().Get()
	if err != nil {
		return nil, errors.UnknownError.WithFormat("load chains index: %w", err)
	}

	rr := new(api.RecordRange[*api.ChainEntryRecord[api.Record]])
	for _, c := range chains {
		if c.Type != merkle.ChainTypeAnchor {
			continue
		}

		chain, err := record.ChainByName(c.Name)
		if err != nil {
			return nil, errors.UnknownError.WithFormat("get chain %s: %w", c.Name, err)
		}

		r, err := s.queryChainEntryByValue(ctx, batch, chain, hash, true, wantReceipt)
		if err == nil {
			rr.Total++
			rr.Records = append(rr.Records, r)
		} else if !errors.Is(err, errors.NotFound) {
			return nil, errors.UnknownError.WithFormat("query chain entry: %w", err)
		}
	}
	if rr.Total == 0 {
		return nil, errors.NotFound.WithFormat("anchor %X not found", hash[:4])
	}
	return rr, nil
}

func (s *Querier) searchForKeyEntry(ctx context.Context, batch *database.Batch, scope *url.URL, search func(protocol.Signer) (int, protocol.KeyEntry, bool)) (*api.RecordRange[*api.KeyRecord], error) {
	auth, err := getAccountAuthoritySet(batch, scope)
	if err != nil {
		return nil, errors.UnknownError.WithFormat("load authority set: %w", err)
	}

	// For each local authority
	rs := new(api.RecordRange[*api.KeyRecord])
	for _, entry := range auth.Authorities {
		if !entry.Url.LocalTo(scope) {
			continue // Skip remote authorities
		}

		var authority protocol.Authority
		err = batch.Account(entry.Url).Main().GetAs(&authority)
		if err != nil {
			return nil, errors.UnknownError.WithFormat("load authority %v: %w", entry.Url, err)
		}

		// For each signer
		for _, signerUrl := range authority.GetSigners() {
			var signer protocol.Signer
			err = batch.Account(signerUrl).Main().GetAs(&signer)
			if err != nil {
				return nil, errors.UnknownError.WithFormat("load signer %v: %w", signerUrl, err)
			}

			// Check for a matching entry
			i, e, ok := search(signer)
			if !ok {
				continue
			}

			// Found it!
			rec := new(api.KeyRecord)
			rec.Authority = entry.Url
			rec.Signer = signerUrl
			rec.Version = signer.GetVersion()
			rec.Index = uint64(i)

			if ks, ok := e.(*protocol.KeySpec); ok {
				rec.Entry = ks
			} else {
				rec.Entry = new(protocol.KeySpec)
				rec.Entry.LastUsedOn = e.GetLastUsedOn()
			}
			rs.Records = append(rs.Records, rec)
		}
	}
	rs.Total = uint64(len(rs.Records))
	return rs, nil
}

func (s *Querier) searchForTransactionHash(ctx context.Context, batch *database.Batch, hash [32]byte) (*api.RecordRange[*api.TxIDRecord], error) {
	var msg messaging.MessageWithTransaction
	err := batch.Message(hash).Main().GetAs(&msg)
	switch {
	case errors.Is(err, errors.NotFound):
		return new(api.RecordRange[*api.TxIDRecord]), nil

	case err != nil:
		return nil, errors.UnknownError.Wrap(err)

	default:
		// TODO Replace with principal or signer as appropriate
		txid := s.partition.WithTxID(msg.Hash())
		r := new(api.RecordRange[*api.TxIDRecord])
		r.Total = 1
		r.Records = []*api.TxIDRecord{{Value: txid}}
		return r, nil
	}
}
