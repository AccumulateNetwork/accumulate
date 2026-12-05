// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package block

import (
	"crypto/ed25519"
	"sync"
	"sync/atomic"

	"gitlab.com/accumulatenetwork/accumulate/internal/core"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/events"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/execute"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/execute/v2/chain"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/synthcache"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/internal/database/smt/storage"
	"gitlab.com/accumulatenetwork/accumulate/internal/logging"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

var messageExecutors []ExecutorFactory1[messaging.MessageType, *MessageContext]
var signatureExecutors []ExecutorFactory1[protocol.SignatureType, *SignatureContext]

type Executor struct {
	// disproved is the source/Directory-block pairs a dropped proof was said
	// for (saidDisproved).
	disprovedMu sync.Mutex
	disproved   map[string]bool

	ExecutorOptions
	BlockTimers TimerSet

	// globalsPtr holds the network's global configuration. It is REPLACED,
	// never mutated: each value is a block-boundary snapshot, valid for a
	// definite range of blocks and unchanging within one — which is what the
	// note at the block-end update has always said ("don't change logic in
	// the middle of a block"). Storing that in a mutable field is what made
	// #4170: readers outside block execution — ValidateEnvelope, AnchorSigner,
	// the conductor — hold a value being overwritten under them, and a torn
	// read decides whether a code path is enabled and who may sign.
	globalsPtr         atomic.Pointer[Globals]
	executors          map[protocol.TransactionType]chain.TransactionExecutor
	messageExecutors   map[messaging.MessageType]ExecutorFactory2[messaging.MessageType, *MessageContext]
	signatureExecutors map[protocol.SignatureType]ExecutorFactory2[protocol.SignatureType, *SignatureContext]
	logger             logging.OptionalLogger
	streamLog          streamLogState
	runStopLog         runStopLogState
	headBlockLog       headBlockLogState
	producedLog        producedLogState
	db                 database.Beginner
	cacheOnce          sync.Once
	cacheDefault       *synthcache.Cache
	cacheSeedMu        sync.Mutex
	cacheSeeded        bool
	stagingOnce        sync.Once
	stagingDefault     *execute.Staging
	isValidator        bool
	isGenesis          bool
	mainDispatcher     Dispatcher

	// collectDeferred is the committed blocks, in order, a collecting node
	// has not taken into staging yet because no state it had said which
	// executor version decides their envelopes (CollectBlock).
	collectDeferredMu sync.Mutex
	collectDeferred   []deferredCollect
}

// synthCache is the producer's synthetic/anchor cache: the one the node
// shares with its sequencer, or a private one.
func (x *Executor) synthCache() *synthcache.Cache {
	if x.SynthCache != nil {
		return x.SynthCache
	}
	x.cacheOnce.Do(func() { x.cacheDefault = synthcache.New(0) })
	return x.cacheDefault
}

// staging is the partition's in-memory staging: the one the node shares with
// its API, or a private one.
func (x *Executor) staging() *execute.Staging {
	if x.Staging != nil {
		return x.Staging
	}
	x.stagingOnce.Do(func() { x.stagingDefault = execute.NewStaging() })
	return x.stagingDefault
}

// synthStream names the inbound synthetic stream from a source partition.
func (x *Executor) synthStream(source *url.URL) execute.StreamID {
	return execute.StreamID{Ledger: x.Describe.Synthetic(), Source: source}
}

// deepView runs fn against a reader that reaches past the store's window,
// for the one read the executor legitimately makes there: a transaction a
// signature or a remote copy refers to, pending for longer than the window
// (database spec, "Windowed stores"). On a store with no window it is an
// ordinary read.
func (x *Executor) deepView(fn func(*database.Batch) error) error {
	if d, ok := x.Database.(interface{ Deep() *database.Database }); ok {
		return d.Deep().View(fn)
	}
	batch := x.Database.Begin(false)
	defer batch.Discard()
	return fn(batch)
}

type ExecutorOptions = execute.Options
type Dispatcher = execute.Dispatcher

// NewExecutor creates a new Executor.
func NewExecutor(opts ExecutorOptions) (*Executor, error) {
	txnX := []chain.TransactionExecutor{
		// User transactions
		chain.AddCredits{},
		chain.BurnCredits{},
		chain.BurnTokens{},
		chain.CreateDataAccount{},
		chain.CreateIdentity{},
		chain.CreateKeyBook{},
		chain.CreateKeyPage{},
		chain.CreateLiteTokenAccount{},
		chain.CreateToken{},
		chain.CreateTokenAccount{},
		chain.IssueTokens{},
		chain.LockAccount{},
		chain.SendTokens{},
		chain.SetLiteAccountDelegate{},
		chain.TransferCredits{},
		chain.UpdateAccountAuth{},
		chain.UpdateKey{},
		chain.UpdateKeyPage{},
		chain.WriteData{},
		chain.WriteDataTo{},

		// Synthetic
		chain.SyntheticBurnTokens{},
		chain.SyntheticCreateIdentity{},
		chain.SyntheticDepositCredits{},
		chain.SyntheticDepositTokens{},
		chain.SyntheticWriteData{},

		// Operator transactions
		chain.ActivateProtocolVersion{},
		chain.NetworkMaintenance{},
	}

	switch opts.Describe.NetworkType {
	case protocol.PartitionTypeDirectory:
		txnX = append(txnX,
			chain.PartitionAnchor{},
			chain.DirectoryAnchor{},
		)

	case protocol.PartitionTypeBlockValidator:
		txnX = append(txnX,
			chain.DirectoryAnchor{},
		)

	default:
		return nil, errors.InternalError.WithFormat("invalid partition type %v", opts.Describe.NetworkType)
	}

	if opts.BackgroundTaskLauncher == nil {
		opts.BackgroundTaskLauncher = func(f func()) { go f() }
	}

	m := new(Executor)
	m.ExecutorOptions = opts
	m.executors = map[protocol.TransactionType]chain.TransactionExecutor{}
	m.messageExecutors = newExecutorMap(opts, messageExecutors)
	m.signatureExecutors = newExecutorMap(opts, signatureExecutors)
	m.db = opts.Database
	m.mainDispatcher = opts.NewDispatcher()
	m.isGenesis = false

	if opts.Logger != nil {
		m.logger.L = opts.Logger.With("module", "executor")
	}

	for _, x := range txnX {
		if _, ok := m.executors[x.Type()]; ok {
			panic(errors.InternalError.WithFormat("duplicate executor for %d", x.Type()))
		}
		m.executors[x.Type()] = x
	}

	batch := opts.Database.Begin(false)
	defer batch.Discard()

	// Listen to our own event (DRY)
	events.SubscribeSync(m.EventBus, func(e events.WillChangeGlobals) error {
		_, v, _ := e.New.Network.ValidatorByKey(m.Key[32:])
		m.isValidator = v.IsActiveOn(m.Describe.PartitionId)
		return nil
	})

	// Load globals if the database has been initialized
	var ledger *protocol.SystemLedger
	err := batch.Account(m.Describe.NodeUrl(protocol.Ledger)).Main().GetAs(&ledger)
	switch {
	case err == nil:
		// Database has been initialized
		// m.logger.Debug("Loaded", "height", ledger.Index, "hash", logging.AsHex(batch.BptRoot()).Slice(0, 4))

		// Load globals
		err = m.loadGlobals(opts.Database.View)
		if err != nil {
			return nil, errors.UnknownError.Wrap(err)
		}

	case errors.Is(err, storage.ErrNotFound):
		// Database is uninitialized
		// m.logger.Debug("Loaded", "height", 0, "hash", logging.AsHex(batch.BptRoot()).Slice(0, 4))

	default:
		return nil, errors.UnknownError.WithFormat("load ledger: %w", err)
	}

	return m, nil
}

func (m *Executor) EnableTimers() {
	m.BlockTimers.Initialize(&m.executors)
}

func (m *Executor) StoreBlockTimers(ds *logging.DataSet) {
	m.BlockTimers.Store(ds)
}

func (m *Executor) ActiveGlobals_TESTONLY() *core.GlobalValues {
	return &m.globals().Active
}

func (x *Executor) SetExecutor_TESTONLY(y chain.TransactionExecutor) {
	x.executors[y.Type()] = y
}

func (x *Executor) LastBlock() (*execute.BlockParams, [32]byte, error) {
	batch := x.Database.Begin(false)
	defer batch.Discard()

	c, err := batch.Account(x.Describe.Ledger()).RootChain().Index().Get()
	if err != nil {
		return nil, [32]byte{}, errors.FatalError.WithFormat("load root index chain: %w", err)
	}
	if c.Height() == 0 {
		// Fallback: try to read the SystemLedger directly
		// This handles backup databases where the root chain index is empty
		ledger := batch.Account(x.Describe.NodeUrl(protocol.Ledger))
		var ledgerState *protocol.SystemLedger
		err := ledger.Main().GetAs(&ledgerState)
		if err != nil {
			return nil, [32]byte{}, errors.NotFound
		}
		if ledgerState.Index == 0 {
			return nil, [32]byte{}, errors.NotFound
		}
		b := new(execute.BlockParams)
		b.Index = ledgerState.Index
		b.Time = ledgerState.Timestamp
		h, err := batch.GetBptRootHash()
		return b, h, err
	}

	entry := new(protocol.IndexEntry)
	err = c.EntryAs(c.Height()-1, entry)
	if err != nil {
		return nil, [32]byte{}, errors.FatalError.WithFormat("load root index chain entry 0: %w", err)
	}

	b := new(execute.BlockParams)
	b.Index = entry.BlockIndex
	b.Time = *entry.BlockTime

	h, err := batch.GetBptRootHash()
	return b, h, err
}

func (x *Executor) Init(validators []*execute.ValidatorUpdate) (additional []*execute.ValidatorUpdate, err error) {
	err = x.loadGlobals(x.Database.View)
	if err != nil {
		return nil, errors.InternalError.WithFormat("failed to load globals: %w", err)
	}

	// Verify the initial keys are ED25519 and build a map
	initValMap := map[[32]byte]bool{}
	for _, val := range validators {
		if val.Type != protocol.SignatureTypeED25519 {
			return nil, errors.BadRequest.WithFormat("validator key type %T is not supported", val.Type)
		}
		if len(val.PublicKey) != ed25519.PublicKeySize {
			return nil, errors.BadRequest.WithFormat("invalid ED25519 key: want length %d, got %d", ed25519.PublicKeySize, len(val.PublicKey))
		}
		initValMap[*(*[32]byte)(val.PublicKey)] = true
	}

	// Capture any validators missing from the initial set
	for _, val := range x.globals().Active.Network.Validators {
		if !val.IsActiveOn(x.Describe.PartitionId) {
			continue
		}

		if initValMap[*(*[32]byte)(val.PublicKey)] {
			delete(initValMap, *(*[32]byte)(val.PublicKey))
		} else {
			additional = append(additional, &execute.ValidatorUpdate{
				Type:      protocol.SignatureTypeED25519,
				PublicKey: val.PublicKey,
				Power:     1,
			})
		}
	}

	// Verify no additional validators were introduced
	if len(initValMap) > 0 {
		return nil, errors.BadRequest.WithFormat("InitChain request includes %d validator(s) not present in genesis", len(initValMap))
	}

	return additional, nil
}

// globals returns the current snapshot. Callers may hold what they get for as
// long as they like: it is never written again.
func (x *Executor) globals() *Globals { return x.globalsPtr.Load() }
