// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/bootstrap/bptproof"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/bootstrap/nodestate"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/internal/database/indexing"
	"gitlab.com/accumulatenetwork/accumulate/internal/logging"
	"gitlab.com/accumulatenetwork/accumulate/internal/node/config"
	"gitlab.com/accumulatenetwork/accumulate/pkg/api/v3"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/bpt"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/merkle"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

const defaultPageSize = 50
const maxPageSize = 100

// A range of a chain's entries is answered with at most maxChainEntries
// entries and, once it holds one, stops before it passes maxChainEntryBytes
// (executor spec, "Sync", "Past the match"; #4493). Records says how many it
// holds; the asker asks again from the entry after the last.
const maxChainEntries = 200
const maxChainEntryBytes = 50_000

// What a joining node refused to answer, by the call (#4297). It is the
// querier's half of accumulate_node_not_serving_total, which counts the
// sequencer's.
var mNotQuerying = promauto.NewCounterVec(prometheus.CounterOpts{
	Namespace: "accumulate",
	Subsystem: "node",
	Name:      "not_querying_total",
	Help:      "Queries refused because this node is joining and does not hold what they ask for, by call",
}, []string{"partition", "call"})

type Querier struct {
	logger    logging.OptionalLogger
	db        database.Viewer
	partition config.NetworkUrl
	consensus api.ConsensusService
	nodeState nodestate.Serving
	redirect  func(context.Context) []string
	gate      *Gate
}

var _ api.Querier = (*Querier)(nil)

type QuerierParams struct {
	Logger    logging.Logger
	Database  database.Viewer
	Partition string
	Consensus api.ConsensusService

	// NodeState is this node's join state. While it is BOOTING the querier
	// refuses every read with NotReady (servingFor; executor spec, "Sync",
	// step 6; #4368): its store is the one the pull is filling, and another
	// node's pull must not take an unverified spine from it (#4297). Nil
	// means the node has not said, and it refuses like a joining one: a
	// node that never joined passes nodestate.Always (#4335).
	NodeState nodestate.Serving

	// Redirect names the partition's other peers serving queries. A read
	// this node refuses because it has not loaded the section it falls in
	// names them, so the asker can ask a node that holds it (executor spec,
	// "Sync", Redirection; Paul, 2026-10-02). Nil names nobody.
	Redirect func(context.Context) []string

	// QueryGate admits the querier's queries. Nil is the process's gate,
	// which every querier of a node shares (gate.go).
	QueryGate *Gate
}

func NewQuerier(params QuerierParams) *Querier {
	s := new(Querier)
	s.logger.L = params.Logger
	s.db = params.Database
	s.consensus = params.Consensus
	s.nodeState = params.NodeState
	if s.nodeState == nil {
		s.nodeState = nodestate.Never{}
	}
	s.redirect = params.Redirect
	s.gate = params.QueryGate
	if s.gate == nil {
		s.gate = queryGate
	}
	s.partition.URL = protocol.PartitionUrl(params.Partition)
	return s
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
		fixRangeTo(query.Range, maxChainEntries)
	case *api.DataQuery:
		fixRange(query.Range)
	case *api.FactomTokenQuery:
		if query.Index == nil && query.TxID == nil && query.Range == nil {
			query.Range = new(api.RangeOptions)
		}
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

	// A joining node answers nothing (see servingFor). Before the gate, because a refusal costs nothing and the point is not to touch
	// the store at all.
	if err := s.servingFor(query); err != nil {
		return nil, err
	}

	// Admission control BEFORE the database is touched — see gate.go. An
	// ungated query path let pollers drive 45% of validator CPU into state
	// reads and collapse the network (#4164).
	if err := s.gate.enter(ctx); err != nil {
		return nil, err
	}
	defer s.gate.exit()

	// Start a batch. If the ABCI were updated to commit in the middle of a
	// block, this would no longer be safe.
	var r api.Record
	err = s.db.View(func(batch *database.Batch) error {
		r, err = s.query(ctx, batch, scope, query)
		return err
	})
	if err != nil {
		return nil, s.redirected(ctx, err)
	}
	return r, nil
}

// redirected is a refusal of a section this node has not loaded, naming the
// peers to ask instead (executor spec, "Sync", Redirection). Any other error
// is returned as it is.
func (s *Querier) redirected(ctx context.Context, err error) error {
	d, ok := database.NotLoadedOf(err)
	if !ok || s.redirect == nil || len(d.Redirect) > 0 {
		return err
	}
	d.Redirect = s.redirect(ctx)
	if len(d.Redirect) == 0 {
		return err
	}
	e := errors.NotReady.WithCauseAndFormat(err, "section %d of this node's state tree is not loaded; ask %d other peers", *d.Section, len(d.Redirect))
	e.Data, _ = json.Marshal(d)
	return e
}

// servingFor refuses every query while this node cannot serve current state
// (executor.md, "Sync", step 6; #4368).
//
// A BOOTING node's store is whatever its pull has filled so far: its leaves
// and root are half-built, and an account, a chain entry or a block read from
// it is an answer about state it has not verified, just as much as a BPT page
// or a receipt is. The pull reads are the compounding case -- a second joining
// node taking its spine from the first, unverified by construction, and never
// pulling the spine again (#4297) -- but not the only wrong answer.
//
// Only the querier. Submit and Validate are not reads and a BOOTING node
// relays them (#4366); node info and consensus status must keep answering, or
// a relay's standing check and peer discovery break. The join reads from
// peers, never from this querier, so refusing here cannot starve it.
//
// A node that took nothing from a peer says so with nodestate.Always; no
// state at all refuses (#4335). NotReady, so the caller asks another node.
func (s *Querier) servingFor(query api.Query) error {
	if s.nodeState.CanServeCurrent() {
		return nil
	}
	mNotQuerying.WithLabelValues(strings.ToLower(s.partition.PartitionID()), queryCall(query)).Inc()
	if n, ok := s.ownExecuted(); ok {
		return nodestate.RefuseJoiningAt(s.partition.PartitionID(), n)
	}
	return nodestate.RefuseJoining(s.partition.PartitionID())
}

// ownExecuted is the block of this node's own execution, when its store is
// that: the executor's record, and no pull started over it (#4501). A store a
// pull has written into is no block's state, and states none.
func (s *Querier) ownExecuted() (uint64, bool) {
	var n uint64
	var ok bool
	_ = s.db.View(func(batch *database.Batch) error {
		id := s.partition.PartitionID()
		started, err := batch.SystemData(id).PullStarted().Get()
		if err == nil && started != 0 {
			return nil
		}
		v, err := batch.SystemData(id).ExecutedBlock().Get()
		if err == nil && v > 0 {
			n, ok = v, true
		}
		return nil
	})
	return n, ok
}

// queryCall names a query for the not-querying metric by its type, with an
// account read carrying a receipt named apart since that is what a pull takes.
func queryCall(query api.Query) string {
	if q, ok := query.(*api.DefaultQuery); ok && q.IncludeReceipt.Yes() {
		return "QueryAccountWithReceipt"
	}
	return strings.TrimPrefix(fmt.Sprintf("%T", query), "*api.")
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
			r, err := s.queryChainEntryRange(ctx, batch, record, query.Range, maxChainEntryBytes)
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
			r, err := s.queryDataEntryByIndex(ctx, batch, indexing.Data(batch, scope), *query.Index, true)
			if r != nil {
				r.LastBlockTime = s.getLastBlockTime(ctx, batch)
			}
			return r, err
		}

		if query.Entry != nil {
			r, err := s.queryDataEntryByHash(ctx, batch, indexing.Data(batch, scope), query.Entry, true)
			if r != nil {
				r.LastBlockTime = s.getLastBlockTime(ctx, batch)
			}
			return r, err
		}

		if query.Range != nil {
			r, err := s.queryDataEntryRange(ctx, batch, indexing.Data(batch, scope), query.Range)
			if r != nil {
				r.LastBlockTime = s.getLastBlockTime(ctx, batch)
			}
			return r, err
		}

		r, err := s.queryLastDataEntry(ctx, batch, indexing.Data(batch, scope))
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

	case *api.BptPageQuery:
		return s.queryBptPage(batch, scope, query)

	case *api.BptBlockQuery:
		return s.queryBptBlock(batch, scope, query)

	case *api.ChangedAccountStatesQuery:
		return s.queryChangedAccountStates(ctx, batch, scope, query)

	case *api.AccountStatesQuery:
		return s.queryAccountStates(ctx, batch, scope, query)

	case *api.FactomTokenQuery:
		return s.queryFactomTokens(batch, scope, query)

	default:
		return nil, errors.NotAllowed.WithFormat("unknown query type %v", query.QueryType())
	}
}

const (
	defaultBptPageSize = 256
	maxBptPageSize     = 4096
)

// bptPageCount is the page size the server will serve for a client's asking.
// An omitted count is the default; a count past the cap is the cap, not the
// default — asking for more than the server serves gets the most it serves.
func bptPageCount(requested uint64) int {
	switch {
	case requested == 0:
		return defaultBptPageSize
	case requested > maxBptPageSize:
		return maxBptPageSize
	default:
		return int(requested)
	}
}

// queryBptPage serves one page of this partition's BPT to a node pulling the
// state (executor.md, "Sync"). The page says which accounts exist and what
// their leaves hash to; it carries no proof, because each account is verified
// on its own, when it is pulled, against the root the Directory anchored.
// The page is the partition's whole tree, so it is asked for by naming the
// partition, not an account in it.
func (s *Querier) queryBptPage(batch *database.Batch, scope *url.URL, query *api.BptPageQuery) (*api.BptPageRecord, error) {
	if scope == nil || !s.partition.URL.Equal(scope) {
		return nil, errors.BadRequest.WithFormat(
			"a BPT page is the partition's tree: this node serves %v, and the query is scoped to %v",
			s.partition.URL, scope)
	}

	count := bptPageCount(query.Count)

	startKey := query.StartHash
	if startKey == ([32]byte{}) {
		startKey = bptproof.FullScanStart()
	}

	// The page carries the block of the view it was read from, so a node
	// walking the tree knows what the page is of without asking the ledger
	// separately (executor.md, "Sync", §3; #4453).
	block, err := s.viewBlock(batch)
	if err != nil {
		return nil, errors.UnknownError.Wrap(err)
	}

	// As of this view's own block the current tree is the block's: a node
	// loading a section as of the block it last committed asks a peer that
	// stands there too (executor.md, "Sync", §3a; #4485).
	if query.ForHeight != 0 && query.ForHeight != block {
		return s.queryBptPageAt(batch, startKey, count, query.ForHeight)
	}
	r, err := bptPageRecord(bptproof.GetPage(bptproof.Current(batch), startKey, count))
	if r != nil {
		r.Block = block
	}
	return r, err
}

// bptPageRecord is the one place a bptproof page becomes an API record. Both
// pages -- the current tree's and an anchored block's -- are the same leaves
// read from a different version of the same tree, so they are the same
// mapping; it was written twice (#4361) before bptproof took the tree as an
// argument.
func bptPageRecord(page *bptproof.Page, err error) (*api.BptPageRecord, error) {
	if err != nil {
		return nil, errors.UnknownError.Wrap(err)
	}
	out := &api.BptPageRecord{
		NextStart: page.NextStart,
		BptRoot:   page.BptRoot,
		Done:      page.Done,
		Entries:   make([]*api.BptLeafSummary, len(page.Entries)),
	}
	for i, e := range page.Entries {
		if bpt.IsSectionMarker(e.KeyHash) {
			// A section this node has not loaded: the page would name
			// none of its accounts (executor.md, "Sync", §3a; #4485). A
			// page that reached it after other leaves ends before it, so
			// the sections it did read are served; a page that starts in
			// it is refused, naming the section.
			if i == 0 {
				return nil, database.NotLoadedError(bpt.SectionOf(e.KeyHash), "section %d of this node's state tree is not loaded yet", bpt.SectionOf(e.KeyHash))
			}
			out.Entries = out.Entries[:i]
			out.NextStart = page.Entries[i-1].KeyHash
			out.Done = false
			break
		}
		out.Entries[i] = &api.BptLeafSummary{
			KeyHash:   e.KeyHash,
			ValueHash: e.ValueHash,
			Account:   e.Account,
		}
	}
	return out, nil
}

// queryBptPageAt serves one page of this partition's BPT AS OF an anchored
// block (#4361).
//
// A page taken from the peer's current tree names the accounts the peer holds
// now; the difference a joining node computes from it is a difference against a
// moving target, and the leaves it names are leaves no anchor covers. At a
// named block the page is the tree the anchored root commits to, so the
// difference is the set the node must pull to reach that root and BptRoot is
// the StateTreeAnchor the block's anchor carries.
//
// It refuses on the same boundaries as an account request, with the same status
// codes, and never falls back to the current tree: a page said to be as of a
// block and taken from the current tree names wrong accounts with wrong leaves
// and carries no proof for the caller to catch it with.
//
// The walk is the current path's — [bpt.BPT.GetRangeAt] is [bpt.BPT.GetRange]
// with the node loads redirected to retained versions — and so is the page it
// builds: bptproof.GetPage takes the tree to read, so this path and the
// current one are one call and one mapping.
func (s *Querier) queryBptPageAt(batch *database.Batch, startKey [32]byte, count int, height uint64) (*api.BptPageRecord, error) {
	entry, err := indexing.ResolveRetainedBlock(s.partition, batch, height)
	if err != nil {
		return nil, errors.UnknownError.Wrap(err)
	}
	root, block, err := indexing.BPTRootAt(s.partition, batch, height)
	if err != nil {
		return nil, errors.UnknownError.Wrap(err)
	}
	if block != entry.BlockIndex {
		return nil, errors.InternalError.WithFormat(
			"resolution and root lookup disagree: block %d against %d", entry.BlockIndex, block)
	}

	r, err := bptPageRecord(bptproof.GetPage(bptproof.AsOf(batch, block, root), startKey, count))
	if r != nil {
		r.Block = block
	}
	return r, err
}

// queryBptBlock serves one stored block of this partition's BPT -- the
// positions eight levels below a prefix -- to a node locating where its root
// differs from the partition's (executor.md, "Sync", "Two mismatches" 1;
// #4441). The node compares the positions with its own and asks again only
// under those that differ, so a repair costs what is wrong rather than the
// size of the tree.
//
// As of a block it resolves and refuses exactly as a BPT page does, with one
// answer made explicit: the newest indexed block's root is not on the ledger's
// bpt chain until the next state-changing block commits, and a request for it
// is NotReady -- "not yet" -- rather than the IncompleteChain the retained
// range would give it, which a requester reads as "never, from this peer".
func (s *Querier) queryBptBlock(batch *database.Batch, scope *url.URL, query *api.BptBlockQuery) (*api.BptBlockRecord, error) {
	if scope == nil || !s.partition.URL.Equal(scope) {
		return nil, errors.BadRequest.WithFormat(
			"a BPT block is the partition's tree: this node serves %v, and the query is scoped to %v",
			s.partition.URL, scope)
	}

	tree := batch.BPT()
	// The current tree is the tree of this view's block, and says so: a node
	// taking the top of the tree takes it as of that block (executor.md,
	// "Sync", §3a; #4485).
	block, err := s.viewBlock(batch)
	if err != nil {
		return nil, errors.UnknownError.Wrap(err)
	}
	if query.ForHeight == 0 || query.ForHeight == block {
		root, err := tree.GetRootHash()
		if err != nil {
			return nil, errors.UnknownError.Wrap(err)
		}
		return bptBlockRecord(block, root)(tree.GetStoredBlock(query.Prefix))
	}

	root, block, err := s.retainedRootAt(batch, query.ForHeight)
	if err != nil {
		return nil, errors.UnknownError.Wrap(err)
	}
	return bptBlockRecord(block, root)(tree.GetStoredBlockAt(block, root, query.Prefix))
}

// retainedRootAt resolves a height to the block and root a historical BPT
// answer is given as of, refusing what this node cannot answer.
func (s *Querier) retainedRootAt(batch *database.Batch, height uint64) ([32]byte, uint64, error) {
	// Heights this node has not indexed, or indexed before its horizon, are
	// refused as they are for every historical request.
	_, _, err := indexing.ResolveBlockAtOrBefore(s.partition, batch, height)
	if err != nil {
		return [32]byte{}, 0, errors.UnknownError.Wrap(err)
	}

	// With the height resolved, the one refusal left here is the newest
	// indexed block's: its root is recorded one block late. A node that
	// retains history will serve it once the next state-changing block
	// commits, so that is "not yet"; a node that retains none never will.
	root, block, err := indexing.BPTRootAt(s.partition, batch, height)
	switch {
	case err == nil:
	case errors.Is(err, errors.IncompleteChain):
		_, retains, rerr := batch.BPT().EarliestRetained()
		if rerr != nil {
			return root, 0, errors.UnknownError.Wrap(rerr)
		}
		if !retains {
			return root, 0, errors.IncompleteChain.WithFormat("this node retains no BPT history: %w", err)
		}
		return root, 0, errors.NotReady.WithFormat("%v", err)
	default:
		return root, 0, errors.UnknownError.Wrap(err)
	}

	entry, err := indexing.ResolveRetainedBlock(s.partition, batch, height)
	if err != nil {
		return root, 0, errors.UnknownError.Wrap(err)
	}
	if block != entry.BlockIndex {
		return root, 0, errors.InternalError.WithFormat(
			"resolution and root lookup disagree: block %d against %d", entry.BlockIndex, block)
	}
	return root, block, nil
}

// bptBlockRecord maps a stored block to its API record.
func bptBlockRecord(block uint64, root [32]byte) func(*bpt.StoredBlock, error) (*api.BptBlockRecord, error) {
	return func(b *bpt.StoredBlock, err error) (*api.BptBlockRecord, error) {
		if err != nil {
			return nil, errors.UnknownError.Wrap(err)
		}
		out := &api.BptBlockRecord{
			Prefix:  b.Prefix,
			Block:   block,
			BptRoot: root,
			Hash:    b.Hash,
			Slots:   make([]*api.BptBlockSlot, len(b.Slots)),
		}
		for i, s := range b.Slots {
			out.Slots[i] = &api.BptBlockSlot{
				Index:   uint64(s.Index),
				Branch:  s.Branch,
				KeyHash: s.KeyHash,
				Hash:    s.Hash,
			}
		}
		return out, nil
	}
}

func (s *Querier) queryAccount(ctx context.Context, batch *database.Batch, record *database.Account, wantReceipt *api.ReceiptOptions) (*api.AccountRecord, error) {
	r := new(api.AccountRecord)

	// An account with no main state has no leaf either (executor spec,
	// invariant 13; #4437), so NotFound here is the whole answer: there is no
	// receipt to serve for it.
	state, err := record.Main().Get()
	if err != nil {
		return nil, errors.UnknownError.WithFormat("load state: %w", err)
	}

	// The body is served exactly as it is stored. It must be: the receipt
	// built below is built from the stored state, so a body with anything
	// synthesised into it does not hash to the leaf its own receipt proves,
	// and every node pulling that account refuses it forever (#4295). A
	// sequence ledger's Received is in it: every block writes it (#4412), so
	// nothing is derived from this node's staging and nothing is served
	// beside the body.
	r.Account = state

	var typ protocol.AccountType
	if state != nil {
		typ = state.Type()
	}
	switch typ {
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
	// (pkg/api/v3/query.go:104), so this path is already reached today and
	// already answers such a request with a current-state receipt — which is
	// exactly what #4361 exists to stop. There is deliberately no fallback: a
	// node that cannot prove the past refuses.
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
	// directory root, elsewhere it reaches one only after an anchor round trip
	// (#4274).
	r.Receipt.Partition = s.partition.PartitionID()
	r.Receipt.Complete = s.partition.URL.Equal(protocol.DnUrl())

	// What else the leaf the receipt proves is hashed from (#4399). Read from
	// the batch the receipt was built from, so the two cannot disagree.
	r.Leaf, err = s.leafBesideBody(record)
	if err != nil {
		return nil, errors.UnknownError.Wrap(err)
	}
	return r, nil
}

// leafBesideBody is the part of a system account's leaf that no other query
// serves: the synthetic ledger's delivery queues and the partition ledger's
// scheduled events (observer_prod.go, hashSecondaryState). Without them a node
// pulling the account rebuilds it with whatever it held itself, and under load
// the local delivery queue is never empty, so every peer's answer was refused
// for ever (#4399). Nil for every other account.
func (s *Querier) leafBesideBody(record *database.Account) (*api.AccountLeaf, error) {
	u := record.Url()
	switch {
	case u.Equal(s.partition.Synthetic()):
		l := new(api.AccountLeaf)
		var err error
		l.LocalDeliveryQueue, err = record.LocalDeliveryQueue().Get()
		if err != nil {
			return nil, errors.UnknownError.WithFormat("load local delivery queue: %w", err)
		}
		l.CascadeDeliveryQueue, err = record.CascadeDeliveryQueue().Get()
		if err != nil {
			return nil, errors.UnknownError.WithFormat("load cascade delivery queue: %w", err)
		}
		return l, nil

	case u.Equal(s.partition.Ledger()):
		l := new(api.AccountLeaf)
		ev, err := ledgerEvents(record.Events())
		if err != nil {
			return nil, errors.UnknownError.WithFormat("load scheduled events: %w", err)
		}
		l.Events = ev
		l.EventsRoot, err = record.Events().BPT().GetRootHash()
		if err != nil {
			return nil, errors.UnknownError.WithFormat("load scheduled events root: %w", err)
		}
		return l, nil
	}
	return nil, nil
}

// ledgerEvents reads a partition ledger's scheduled events: everything its
// events BPT holds, and the block lists the executor finds them by.
func ledgerEvents(events *database.AccountEvents) (*api.LedgerEvents, error) {
	ev := new(api.LedgerEvents)
	var err error
	ev.MinorBlocks, err = events.Minor().Blocks().Get()
	if err != nil {
		return nil, errors.UnknownError.Wrap(err)
	}
	for _, b := range ev.MinorBlocks {
		votes, err := events.Minor().Votes(b).Get()
		if err != nil {
			return nil, errors.UnknownError.Wrap(err)
		}
		if len(votes) > 0 {
			ev.MinorVotes = append(ev.MinorVotes, &api.BlockVotes{Block: b, Votes: votes})
		}
	}
	ev.MajorBlocks, err = events.Major().Blocks().Get()
	if err != nil {
		return nil, errors.UnknownError.Wrap(err)
	}
	for _, b := range ev.MajorBlocks {
		pending, err := events.Major().Pending(b).Get()
		if err != nil {
			return nil, errors.UnknownError.Wrap(err)
		}
		if len(pending) > 0 {
			ev.MajorPending = append(ev.MajorPending, &api.BlockPending{Block: b, Pending: pending})
		}
	}
	ev.Expired, err = events.Backlog().Expired().Get()
	if err != nil {
		return nil, errors.UnknownError.Wrap(err)
	}
	return ev, nil
}

// historicalStateReceipt answers a ForHeight request for an account's state
// (#4361).
//
// The receipt starts at the account's state hash as of the resolved block and
// TERMINATES AT THAT BLOCK'S BPT ROOT — not at the partition's current root,
// which is where `main`'s AIP-58 path terminates. The root as of block B is the
// StateTreeAnchor the partition's anchor for B carries, so a joining node that
// has verified that anchor (executor.md, "Sync", §1) can check this receipt
// against a value it already holds, on the round it fetched the account, with
// no waiting and no bound. Terminating at the current root is what makes a hot
// account impossible to settle, because no anchor ever covers the root it was
// served at.
//
// Nothing is lost by cutting here. This line anchors the ledger's bpt chain
// into the root chain (#4272), so ProofService.AnchorReceipt binds ANY root on
// that chain — a past one included — to a directory root. A caller wanting the
// reach `main` gives makes that second call with this receipt's Anchor.
//
// Receipt.ForHeight carries the RESOLVED block, which is the last
// state-changing block at or before the requested height. That is exact rather
// than approximate: a block that changed nothing carries its predecessor's
// root. LocalBlock keeps its existing meaning and describes the node, which is
// current.
//
// THE RESPONSE IS COHERENT OR IT IS A REFUSAL. The body carried is the body as
// of the resolved block, and the receipt starts at a plain hash of it, so a
// verifier recomputes the starting point from what it was handed —
// Receipt.StartsAtMainState says so on every historical answer. Where the node
// cannot produce the body for that block the whole request is refused with
// IncompleteChain, rather than served as a past receipt beside a present body:
// that pairing does not check, and the caller that does not check keeps state
// no anchor covers.
func (s *Querier) historicalStateReceipt(batch *database.Batch, record *database.Account, r *api.AccountRecord, height uint64) error {
	proof, err := indexing.HistoricalAccountStateProof(s.partition, batch, record, height)
	if err != nil {
		// NotFound, IncompleteChain, NotReady and BadRequest are all meaningful
		// to the caller and must reach it unchanged
		return errors.UnknownError.Wrap(err)
	}

	// LocalBlock describes this node, not the proof: the latest block it has
	// indexed. Reporting the resolved block here would make it disagree with
	// ForHeight, which is where the proof's block is said.
	block, err := indexing.LoadIndexEntryFromEnd(batch.Account(s.partition.Ledger()).RootChain().Index(), 1)
	if err != nil {
		return errors.UnknownError.Wrap(err)
	}
	if block == nil {
		return errors.InternalError.With("root index chain is empty")
	}

	// THE BODY IS THE BODY AT THAT BLOCK, and what cannot be said as of that
	// block is not said at all. queryAccount filled this record from the
	// account as it stands NOW — the body, its directory and its pending
	// list. A past receipt served with a present body
	// is two halves that do not fit: the body does not hash to the receipt's
	// start, so a pulling node refuses it and a trusting one keeps state no
	// anchor covers (executor.md, "Sync", §2). The directory, the pending list
	// and the rest of the leaf are retained per block, so they are served as of
	// it, in full.
	r.Account = proof.State
	r.Directory = nil
	r.Pending = nil
	if proof.Leaf != nil {
		err = s.serveLeaf(record, r, proof.Leaf)
		if err != nil {
			return errors.UnknownError.Wrap(err)
		}
	}

	r.Receipt = new(api.Receipt)
	r.Receipt.Receipt = *proof.Receipt
	r.Receipt.ForHeight = proof.Block
	r.Receipt.StartsAtMainState = proof.StartsAtMainState
	r.Receipt.LocalBlock = block.BlockIndex
	if block.BlockTime != nil {
		r.Receipt.LocalBlockTime = *block.BlockTime
	}

	// There is a second call to make, on every partition including the
	// directory: the terminus is a PAST root, and a past directory root is not
	// the current directory root a `Complete` receipt promises.
	r.Receipt.Partition = proof.Partition
	r.Receipt.Complete = false
	return nil
}

// serveLeaf fills in the directory, the pending list and the rest of the BPT
// leaf from what the node retained for a block. Nothing is paged: a caller
// rebuilds the leaf from these, and a page of a directory rebuilds nothing.
func (s *Querier) serveLeaf(record *database.Account, r *api.AccountRecord, leaf *database.RetainedLeaf) error {
	switch r.Account.Type() {
	case protocol.AccountTypeIdentity, protocol.AccountTypeKeyBook:
		r.Directory = new(api.RecordRange[*api.UrlRecord])
	}
	if len(leaf.Directory) > 0 && r.Directory == nil {
		r.Directory = new(api.RecordRange[*api.UrlRecord])
	}
	if r.Directory != nil {
		r.Directory.Total = uint64(len(leaf.Directory))
		for _, u := range leaf.Directory {
			r.Directory.Records = append(r.Directory.Records, &api.UrlRecord{Value: u})
		}
	}

	r.Pending = new(api.RecordRange[*api.TxIDRecord])
	r.Pending.Total = uint64(len(leaf.Pending))
	for _, p := range leaf.Pending {
		r.Pending.Records = append(r.Pending.Records, &api.TxIDRecord{Value: p.TxID})
	}

	l := new(api.AccountLeaf)
	l.EventsRoot = leaf.EventsRoot
	l.LocalDeliveryQueue = leaf.LocalDeliveryQueue
	l.CascadeDeliveryQueue = leaf.CascadeDeliveryQueue
	for _, c := range leaf.Chains {
		chain, err := record.ChainByName(c.Name)
		if err != nil {
			return errors.UnknownError.WithFormat("get chain %s: %w", c.Name, err)
		}
		l.Chains = append(l.Chains, &api.ChainRecord{Name: c.Name, Type: chain.Type(), Count: c.Count, State: c.Pending})
	}
	for _, p := range leaf.Pending {
		v, err := pendingSets(p)
		if err != nil {
			return errors.UnknownError.Wrap(err)
		}
		l.Pending = append(l.Pending, v)
	}
	for _, p := range leaf.BookPending {
		v, err := pendingSets(p)
		if err != nil {
			return errors.UnknownError.Wrap(err)
		}
		l.BookPending = append(l.BookPending, v)
	}
	r.Leaf = l
	return nil
}

// pendingSets converts a retained pending transaction to its API form. Votes
// and signatures go through their encoding, because the encoding is what the
// leaf hashes: an API type that did not marshal as the store's does would fail
// here rather than serve a leaf that does not rebuild.
func pendingSets(p *database.RetainedPendingTransaction) (*api.PendingTransactionSets, error) {
	v := new(api.PendingTransactionSets)
	v.TxID = p.TxID
	v.V1Hashes = p.V1Hashes
	v.Payments = p.Payments
	v.ValidatorSignatures = p.ValidatorSignatures
	for _, e := range p.Votes {
		x := new(api.PendingVote)
		err := reencode(e, x)
		if err != nil {
			return nil, errors.UnknownError.WithFormat("vote: %w", err)
		}
		v.Votes = append(v.Votes, x)
	}
	for _, e := range p.Signatures {
		x := new(api.PendingSignature)
		err := reencode(e, x)
		if err != nil {
			return nil, errors.UnknownError.WithFormat("signature: %w", err)
		}
		v.Signatures = append(v.Signatures, x)
	}
	return v, nil
}

func reencode(from interface{ MarshalBinary() ([]byte, error) }, to interface {
	MarshalBinary() ([]byte, error)
	UnmarshalBinary([]byte) error
}) error {
	a, err := from.MarshalBinary()
	if err != nil {
		return err
	}
	err = to.UnmarshalBinary(a)
	if err != nil {
		return err
	}
	b, err := to.MarshalBinary()
	if err != nil {
		return err
	}
	if !bytes.Equal(a, b) {
		return errors.InternalError.With("the served form does not marshal as the stored form")
	}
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

// servedSigned refuses an anchor transaction that this node holds without its
// signatures.
//
// An anchor is worth only the quorum that signed it, and a node can hold an
// anchor with no signatures behind them: since #4416 and #4421 the pull
// rebuilds the pool's signature history from the entries it takes, but a
// store written by an earlier join holds its pulled range as entries and
// bodies without it, and the signatures are read from nowhere else
// (loadMessage). Served
// as it is, the anchor is refused by every reader that checks it
// (anchorsrc.verify) and read by any reader that does not as an anchor nobody
// signed. So it is not served: NotReady, and the caller asks a node that
// executed it (executor spec, "Sync", step 6; #4413).
//
// The pool's main chain only: it holds the anchors this partition RECEIVED
// and executed, which are the ones a quorum's signatures were collected for.
// The anchor-sequence chain holds the anchors this partition SENT, and a
// producer never holds its outgoing anchors' signatures -- the receivers do --
// so refusing those would refuse every pull of every anchor pool on every
// node.
func servedSigned(record *database.Chain2, v api.Record) error {
	if record.Name() != "main" {
		return nil
	}
	rec, ok := v.(*api.MessageRecord[messaging.Message])
	if !ok || rec == nil {
		return nil
	}
	txn, ok := rec.Message.(*messaging.TransactionMessage)
	if !ok || txn.Transaction == nil || txn.Transaction.Body == nil {
		return nil
	}
	if !txn.Transaction.Body.Type().IsAnchor() {
		return nil
	}
	if rec.Signatures != nil && len(rec.Signatures.Records) > 0 {
		return nil
	}
	return errors.NotReady.WithFormat(
		"this node holds anchor %x without its signatures and cannot serve it", txn.Hash())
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
				if err := servedSigned(record, r.Value); err != nil {
					return nil, err
				}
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
	block, rootIndexIndex, receipt, err := indexing.ReceiptForChainIndex(s.partition, batch, record, int64(index), targetHeight)
	if err != nil {
		return nil, errors.UnknownError.WithFormat("get chain receipt: %w", err)
	}

	// These values aren't meaningful once multiple receipts have been combined
	receipt.StartIndex = 0
	receipt.EndIndex = 0

	r.Receipt = new(api.Receipt)
	r.Receipt.Receipt = *receipt
	r.Receipt.LocalBlock = block.BlockIndex
	if block.BlockTime != nil {
		r.Receipt.LocalBlockTime = *block.BlockTime
	}

	// Find the major block
	rxc, err := batch.Account(s.partition.AnchorPool()).MajorBlockChain().Get()
	if err != nil {
		return nil, errors.InternalError.WithFormat("load root index chain: %w", err)
	}
	_, major, err := indexing.SearchIndexChain(rxc, 0, indexing.MatchAfter, indexing.SearchIndexChainByRootIndexIndex(rootIndexIndex))
	switch {
	case err == nil:
		r.Receipt.MajorBlock = major.BlockIndex
	case errors.Is(err, errors.NotFound):
		// Not in a major block yet
	default:
		return nil, errors.InternalError.WithFormat("locate major block for root index entry %d: %w", rootIndexIndex, err)
	}
	return r, nil
}

func (s *Querier) queryDataEntryByIndex(ctx context.Context, batch *database.Batch, record *indexing.DataIndexer, index uint64, expand bool) (*api.ChainEntryRecord[*api.MessageRecord[*messaging.TransactionMessage]], error) {
	entryHash, err := record.Entry(index)
	if err != nil {
		return nil, errors.UnknownError.WithFormat("get entry hash: %w", err)
	}

	return s.queryDataEntry(ctx, batch, record, index, entryHash, expand)
}

func (s *Querier) queryLastDataEntry(ctx context.Context, batch *database.Batch, record *indexing.DataIndexer) (*api.ChainEntryRecord[*api.MessageRecord[*messaging.TransactionMessage]], error) {
	count, err := record.Count()
	if err != nil {
		return nil, errors.UnknownError.WithFormat("get count: %w", err)
	}
	if count == 0 {
		return nil, errors.NotFound.WithFormat("account has no data entries")
	}
	return s.queryDataEntryByIndex(ctx, batch, record, count-1, true)
}

func (s *Querier) queryDataEntryByHash(ctx context.Context, batch *database.Batch, record *indexing.DataIndexer, entryHash []byte, expand bool) (*api.ChainEntryRecord[*api.MessageRecord[*messaging.TransactionMessage]], error) {
	// TODO: Find a way to get the index without scanning the entire set
	return s.queryDataEntry(ctx, batch, record, 0, entryHash, expand)
}

func (s *Querier) queryDataEntry(ctx context.Context, batch *database.Batch, record *indexing.DataIndexer, index uint64, entryHash []byte, expand bool) (*api.ChainEntryRecord[*api.MessageRecord[*messaging.TransactionMessage]], error) {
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

// queryChainEntryRange answers a range of record's entries. With maxBytes, the
// answer stops at the first entry that would take it past maxBytes, holding
// at least one.
func (s *Querier) queryChainEntryRange(ctx context.Context, batch *database.Batch, record *database.Chain2, opts *api.RangeOptions, maxBytes int) (*api.RecordRange[*api.ChainEntryRecord[api.Record]], error) {
	head, err := record.Head().Get()
	if err != nil {
		return nil, errors.UnknownError.WithFormat("get head: %w", err)
	}

	r := new(api.RecordRange[*api.ChainEntryRecord[api.Record]])
	r.Total = uint64(head.Count)
	allocRange(r, opts, zeroBased)

	var expand bool
	if opts.Expand != nil {
		expand = *opts.Expand
	}
	// Filled from the end a range is asked from: a range asked from the end
	// that does not fit keeps its newest entries, and starts later.
	var size int
	n := len(r.Records)
	for k := 0; k < n; k++ {
		i := k
		if opts.FromEnd {
			i = n - 1 - k
		}
		r.Records[i], err = s.queryChainEntryByIndex(ctx, batch, record, r.Start+uint64(i), expand, nil)
		if err != nil {
			return nil, errors.UnknownError.WithFormat("get entry %d: %w", r.Start+uint64(i), err)
		}
		if maxBytes <= 0 {
			continue
		}
		b, err := r.Records[i].MarshalBinary()
		if err != nil {
			return nil, errors.UnknownError.WithFormat("measure entry %d: %w", r.Start+uint64(i), err)
		}
		size += len(b)
		if size <= maxBytes || k == 0 {
			continue
		}
		if opts.FromEnd {
			r.Records = r.Records[i+1:]
			r.Start += uint64(i + 1)
		} else {
			r.Records = r.Records[:i]
		}
		break
	}
	return r, nil
}

func (s *Querier) queryDataEntryRange(ctx context.Context, batch *database.Batch, record *indexing.DataIndexer, opts *api.RangeOptions) (*api.RecordRange[*api.ChainEntryRecord[*api.MessageRecord[*messaging.TransactionMessage]]], error) {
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

	// Expand explicitly false asks for the block ledger's record and nothing
	// else: the (account, chain, index) triples, with no chain entry read back
	// and no message loaded. That is what a joining node needs and all it
	// needs -- the set of accounts the block changed (executor.md, "Sync",
	// step 3) -- and expanding every entry of every block in (R, Q] to find a
	// list of names costs a message load per transaction. Expand unset keeps
	// the expanded form every existing caller gets.
	names := entryRange.Expand != nil && !*entryRange.Expand

	var didAnchor *protocol.BlockEntry
	allocRange(r.Entries, entryRange, zeroBased)
	for i := range r.Entries.Records {
		e := allEntries[r.Entries.Start+uint64(i)]
		if s.partition.AnchorPool().Equal(e.Account) && e.Chain == "main" {
			didAnchor = e
		}

		if names {
			r.Entries.Records[i] = &api.ChainEntryRecord[api.Record]{
				Account: e.Account,
				Name:    e.Chain,
				Index:   e.Index,
			}
			continue
		}

		r.Entries.Records[i], err = loadBlockEntry(batch, e)
		if err == nil {
			continue
		}

		if errors.Code(err).IsServerError() {
			return nil, errors.UnknownError.Wrap(err)
		}
	}

	if names || didAnchor == nil || !s.partition.Equal(protocol.DnUrl()) {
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
