// Copyright 2025 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package block

import (
	"sort"
	"strconv"
	"strings"
	"time"

	"gitlab.com/accumulatenetwork/accumulate/internal/core"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/events"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/execute"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/internal/database/indexing"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/network"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/record"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// Close ends the block and returns the block state.
func (block *Block) Close() (execute.BlockState, error) {
	m := block.Executor
	ledgerUrl := m.Describe.NodeUrl(protocol.Ledger)
	ledger := block.Batch.Account(ledgerUrl)

	r := m.BlockTimers.Start(BlockTimerTypeEndBlock)
	defer m.BlockTimers.Stop(r)

	// Is it time for a major block?
	err := block.shouldOpenMajorBlock()
	if err != nil {
		return nil, errors.UnknownError.Wrap(err)
	}

	// Process events such as expiring transactions. Depends on
	// shouldOpenMajorBlock.
	err = block.processEvents()
	if err != nil {
		return nil, errors.UnknownError.WithFormat("process event backlog: %w", err)
	}

	// Check for missing synthetic transactions. Load the ledger synchronously,
	// request transactions asynchronously.
	var synthLedger *protocol.SyntheticLedger
	err = block.Batch.Account(m.Describe.Synthetic()).Main().GetAs(&synthLedger)
	if err != nil {
		return nil, errors.UnknownError.WithFormat("load synthetic ledger: %w", err)
	}
	// Synthetic and anchor recovery is owned by the crosschain conductor
	// (internal/core/crosschain), not by the executor. The executor-side pull
	// that used to run here was the same mechanism — walk the pending window
	// for nil entries, ask the source sequencer, resubmit locally — but without
	// the conductor's jittered per-node claim, per-sequence suppression, or
	// batch cap. Running both meant every validator also fired an unthrottled
	// scan on every gap, which is the heal storm #4067 closed. The conductor's
	// version is the one validated by the 20h chaos soak, so it is the only one.

	// List all of the chains that have been modified. shouldPrepareAnchor
	// relies on this list so this must be done first.
	err = m.enumerateModifiedChains(block)
	if err != nil {
		return nil, errors.UnknownError.Wrap(err)
	}

	// Should we send an anchor?
	if block.shouldSendAnchor() {
		block.State.Anchor = &BlockAnchorState{}
	}

	// Send messages produced by the block. Depends on shouldPrepareAnchor.
	err = block.produceBlockMessages()
	if err != nil {
		return nil, errors.UnknownError.WithFormat("produce block messages: %w", err)
	}

	// Do nothing if the block is empty
	if block.State.Empty() {
		return &closedBlock{*block, nil}, nil
	}

	// Record the previous block's state hash it on the BPT chain
	if block.Executor.globals.Active.ExecutorVersion.V2BaikonurEnabled() {
		err := ledger.BptChain().Inner().AddEntry(block.State.PreviousStateHash[:], false)
		if err != nil {
			return nil, err
		}
	}

	// Once the network turns on KourouPatch1, record the hash of every block
	// that changes state on the block hash chain, so a past block can be
	// proven from a later state root. The chain is anchored into the root
	// chain below, beside the bpt chain.
	//
	// A block without a 32-byte hash is refused rather than skipped: skipping
	// would leave this node's chain one entry short of every node that had the
	// hash, and the state roots would diverge with nothing to say why.
	recordBlockHash := block.Executor.globals.Active.KourouPatchEnabled(network.KourouPatch1)
	if recordBlockHash {
		hash := block.Params().Hash
		if len(hash) != 32 {
			return nil, errors.InternalError.WithFormat("block %d has a %d-byte consensus hash, want 32", block.Index, len(hash))
		}
		err := ledger.BlockHashChain().Inner().AddEntry(hash, false)
		if err != nil {
			return nil, errors.UnknownError.WithFormat("record block hash: %w", err)
		}
	}

	m.logger.Debug("Committing",
		"module", "block",
		"height", block.Index,
		"delivered", block.State.Delivered,
		"signed", block.State.Signed,
		"updated", len(block.State.ChainUpdates.Entries),
		"produced", block.State.Produced)
	t := time.Now()

	// Record pending transactions
	err = block.recordTransactionExpiration()
	if err != nil {
		return nil, errors.UnknownError.Wrap(err)
	}

	// Load the main chain of the minor root
	rootChain, err := ledger.RootChain().Get()
	if err != nil {
		return nil, errors.UnknownError.WithFormat("load root chain: %w", err)
	}

	// Process chain updates
	type chainUpdate struct {
		*protocol.BlockEntry
		DidIndex   bool
		IndexIndex uint64
		Txns       [][]byte
	}
	chains := map[string]*chainUpdate{}
	for _, entry := range block.State.ChainUpdates.Entries {
		// Do not create root chain or BPT entries for the ledger
		if ledgerUrl.Equal(entry.Account) {
			continue
		}

		key := strings.ToLower(entry.Account.String()) + ";" + entry.Chain
		u, anchored := chains[key]
		if !anchored {
			u = new(chainUpdate)
			u.BlockEntry = entry
			chains[key] = u
		}

		account := block.Batch.Account(entry.Account)
		chain, err := account.ChainByName(entry.Chain)
		if err != nil {
			return nil, errors.UnknownError.WithFormat("resolve chain %v of %v: %w", entry.Chain, entry.Account, err)
		}
		chain2, err := chain.Get()
		if err != nil {
			return nil, errors.UnknownError.WithFormat("load chain %v of %v: %w", entry.Chain, entry.Account, err)
		}
		hash, err := chain2.Entry(int64(entry.Index))
		if err != nil {
			return nil, errors.UnknownError.WithFormat("load entry %d of chain %v of %v: %w", entry.Index, entry.Chain, entry.Account, err)
		}
		u.Txns = append(u.Txns, hash)

		// Only anchor each chain once
		if anchored {
			continue
		}

		// Anchor and index the chain
		u.IndexIndex, u.DidIndex, err = addChainAnchor(rootChain, chain, block.Index)
		if err != nil {
			return nil, errors.UnknownError.WithFormat("add anchor to root chain: %w", err)
		}
	}

	// Record the block entries
	if block.Executor.globals.Active.ExecutorVersion.V2JiuquanEnabled() {
		bl := new(database.BlockLedger)
		bl.Index = block.Index
		bl.Time = block.Time
		bl.Entries = block.State.ChainUpdates.Entries
		err = ledger.BlockLedger().Append(record.NewKey(block.Index), bl)
	} else {
		bl := new(protocol.BlockLedger)
		bl.Url = m.Describe.Ledger().JoinPath(strconv.FormatUint(block.Index, 10))
		bl.Index = block.Index
		bl.Time = block.Time
		bl.Entries = block.State.ChainUpdates.Entries
		err = block.Batch.Account(bl.Url).Main().Put(bl)
	}
	if err != nil {
		return nil, errors.UnknownError.WithFormat("store block ledger: %w", err)
	}

	// Anchor the BPT chain into the root chain (#4272).
	//
	// It cannot go through the loop above: that skips the ledger account
	// outright, because the ledger owns the root chain and a chain cannot be
	// anchored into itself. The bpt chain lives on the ledger, so it needs an
	// explicit anchor here -- the same treatment the synthetic chain gets
	// below, and for the same reason.
	//
	// Without this the chain is written every block and never anchored, so it
	// has no index chain, and a BPT root can be proven no further than the node
	// asserting it. With it, any root the network has ever produced is provable
	// into a root-chain anchor, which is what makes the second call of an
	// account proof always answerable (#4276).
	if block.Executor.globals.Active.ExecutorVersion.V2KourouEnabled() {
		head, err := ledger.BptChain().Inner().Head().Get()
		if err != nil {
			return nil, errors.UnknownError.WithFormat("load bpt chain head: %w", err)
		}
		if head.Count > 0 {
			_, _, err = addChainAnchor(rootChain, ledger.BptChain(), block.Index)
			if err != nil {
				return nil, errors.UnknownError.WithFormat("anchor the bpt chain: %w", err)
			}
		}
	}

	// Anchor the outcome chain into the root chain, as the bpt chain is above
	// and for the same reason: the loop over changed chains skips the ledger,
	// which owns both. Without the anchor an outcome would be provable only
	// through the ledger's state hash, and never by a root-chain receipt.
	if block.Executor.globals.Active.KourouPatchEnabled(network.KourouPatch1) {
		err = anchorOutcomeChain(rootChain, ledger.OutcomeChain(), block.Index)
		if err != nil {
			return nil, errors.UnknownError.WithFormat("anchor the outcome chain: %w", err)
		}
	}

	// Anchor the block hash chain into the root chain, as the bpt chain is
	// above and for the same reason: the loop over changed chains skips the
	// ledger, which owns both. Without the anchor an entry would be provable
	// only through the ledger's state hash, and never by a root-chain receipt.
	if recordBlockHash {
		_, _, err = addChainAnchor(rootChain, ledger.BlockHashChain(), block.Index)
		if err != nil {
			return nil, errors.UnknownError.WithFormat("anchor the block hash chain: %w", err)
		}
	}

	// Add the synthetic transaction chain to the root chain
	var synthIndexIndex uint64
	if block.State.Produced > 0 {
		synthIndexIndex, err = m.anchorSynthChain(block, rootChain)
		if err != nil {
			return nil, errors.UnknownError.Wrap(err)
		}
	}

	// Index the root chain. Once KourouPatch1 is on the entry records the
	// version the block was executed under, so it can be proven after the
	// ledger moves on.
	// Active changes only after the block is committed, so this is the version
	// this block ran under, even if it contains an activation.
	rootIndexEntry := &protocol.IndexEntry{
		Source:     uint64(rootChain.Height() - 1),
		BlockIndex: block.Index,
		BlockTime:  &block.Time,
	}
	if m.globals.Active.KourouPatchEnabled(network.KourouPatch1) {
		rootIndexEntry.ExecutorVersion = m.globals.Active.ExecutorVersion
	}
	rootIndexIndex, err := addIndexChainEntry(ledger.RootChain().Index(), rootIndexEntry)
	if err != nil {
		return nil, errors.UnknownError.WithFormat("add root index chain entry: %w", err)
	}

	// Update the transaction-chain index
	for _, c := range chains {
		if !c.DidIndex {
			continue
		}
		for _, hash := range c.Txns {
			e := new(database.TransactionChainEntry)
			e.Account = c.Account
			e.Chain = c.Chain
			e.ChainIndex = c.IndexIndex
			e.AnchorIndex = rootIndexIndex
			err = indexing.TransactionChain(block.Batch, hash).Add(e)
			if err != nil {
				return nil, errors.UnknownError.WithFormat("store transaction chain index: %w", err)
			}
		}
	}

	// Add transaction-chain index entries for synthetic transactions
	for _, e := range block.State.ChainUpdates.SynthEntries {
		err = indexing.TransactionChain(block.Batch, e.Transaction).Add(&database.TransactionChainEntry{
			Account:     m.Describe.Synthetic(),
			Chain:       protocol.MainChain,
			ChainIndex:  synthIndexIndex,
			AnchorIndex: rootIndexIndex,
		})
		if err != nil {
			return nil, errors.UnknownError.WithFormat("store transaction chain index: %w", err)
		}
	}

	// Update major index chains if it's a major block
	err = m.recordMajorBlock(block, rootIndexIndex)
	if err != nil {
		return nil, errors.UnknownError.Wrap(err)
	}

	// Check if an anchor needs to be sent
	err = m.prepareAnchor(block)
	if err != nil {
		return nil, errors.UnknownError.Wrap(err)
	}

	// Execute post-update actions
	err = block.executePostUpdateActions()
	if err != nil {
		return nil, errors.UnknownError.Wrap(err)
	}

	// Record an executor version or KourouPatch level that takes effect with
	// the next block
	err = block.recordActivation()
	if err != nil {
		return nil, errors.UnknownError.Wrap(err)
	}

	// Retain what this block's BPT update is about to overwrite. A no-op at
	// the default depth of zero, and it never changes the BPT root, so it
	// needs no executor-version gate.
	block.Batch.SetBPTHistory(block.Index, m.BPTHistoryDepth)

	// If retention was off for a state-changing block since the last one it
	// ran at, the history before that block is gone and the horizon must say
	// so. The last state-changing block is the ledger's, not this block's
	// index: a partition does not execute a block at every height, so height
	// arithmetic cannot tell idleness from a gap in retention.
	if m.BPTHistoryDepth > 0 && block.Index > 1 {
		prev, _, err := indexing.ResolveBlockAtOrBefore(m.Describe.PartitionUrl(), block.Batch, block.Index-1)
		if err != nil && !errors.Is(err, errors.NotFound) {
			return nil, errors.UnknownError.WithFormat("resolve the previous state-changing block: %w", err)
		}
		err = block.Batch.NoteBPTBlock(block.Index, m.BPTHistoryDepth, prev)
		if err != nil {
			return nil, errors.UnknownError.Wrap(err)
		}
	}

	// Update the BPT
	err = block.Batch.UpdateBPT()
	if err != nil {
		return nil, errors.UnknownError.Wrap(err)
	}

	// Update active globals, after everything else is done (don't change logic
	// in the middle of a block)
	var valUp []*execute.ValidatorUpdate
	if !m.isGenesis && !m.globals.Active.Equal(&m.globals.Pending) {
		valUp = execute.DiffValidators(&m.globals.Active, &m.globals.Pending, m.Describe.PartitionId)

		err = m.EventBus.Publish(events.WillChangeGlobals{
			New: &m.globals.Pending,
			Old: &m.globals.Active,
		})
		if err != nil {
			return nil, errors.UnknownError.WithFormat("publish globals update: %w", err)
		}
		m.globals.Active = *m.globals.Pending.Copy()
	}

	m.logger.Debug("Committed", "module", "block", "height", block.Index, "duration", time.Since(t))
	return &closedBlock{*block, valUp}, nil
}

// recordActivation appends to the system ledger the executor version and
// KourouPatch level that take effect with the next block, if either changes,
// so the ledger says from which block each change applies. It does so once
// KourouPatch1 is on, and in the block that turns it on. Under v2-kourou
// without the patch nothing else is recorded, so blocks executed before the
// patch replay as they did.
func (b *Block) recordActivation() error {
	pending, active := &b.Executor.globals.Pending, &b.Executor.globals.Active
	turnsOn := pending.ExecutorVersion == active.ExecutorVersion && pending.KourouPatchEnabled(network.KourouPatch1)
	if !active.KourouPatchEnabled(network.KourouPatch1) && !turnsOn {
		return nil
	}
	if pending.ExecutorVersion == active.ExecutorVersion && kourouPatchLevel(pending) == kourouPatchLevel(active) {
		return nil
	}

	record := b.Batch.Account(b.Executor.Describe.Ledger()).Main()
	var ledger *protocol.SystemLedger
	err := record.GetAs(&ledger)
	if err != nil {
		return errors.UnknownError.WithFormat("load system ledger: %w", err)
	}
	ledger.Activations = append(ledger.Activations, &protocol.ExecutorActivation{
		Version:     pending.ExecutorVersion,
		KourouPatch: kourouPatchLevel(pending),
		BlockIndex:  b.Index + 1,
	})
	err = record.Put(ledger)
	if err != nil {
		return errors.UnknownError.WithFormat("store system ledger: %w", err)
	}
	return nil
}

func kourouPatchLevel(g *network.GlobalValues) uint64 {
	if g.Globals == nil {
		return 0
	}
	return g.Globals.KourouPatch
}

func (b *Block) executePostUpdateActions() error {
	version := b.Executor.globals.Pending.ExecutorVersion
	if b.Executor.globals.Active.ExecutorVersion == version {
		return nil
	}

	switch version {
	case protocol.ExecutorVersionV2Jiuquan:
		// For each previously recorded block, add a placeholder to the new
		// block ledger and delete the BPT entry for the old block ledger
		// account
		acct := b.Batch.Account(b.Executor.Describe.Ledger())
		chain := acct.RootChain().Index()
		head, err := chain.Head().Get()
		if err != nil {
			return errors.UnknownError.WithFormat("load root index chain head: %w", err)
		}

		var entry protocol.IndexEntry
		for i := 0; i < int(head.Count); i += 256 {
			entries, err := chain.Inner().Entries(int64(i), int64(i+256))
			if err != nil {
				return errors.UnknownError.WithFormat("load root index chain entries (%d, %d): %w", i, i+255, err)
			}

			for j, data := range entries {
				entry = protocol.IndexEntry{}
				err = entry.UnmarshalBinary(data)
				if err != nil {
					return errors.UnknownError.WithFormat("decode root index chain entry %d: %w", i+j, err)
				}
				err = acct.BlockLedger().Append(record.NewKey(entry.BlockIndex), &database.BlockLedger{})
				if err != nil {
					return errors.UnknownError.WithFormat("add ledger entry for block %d: %w", i+j, err)
				}
				blockLedgerAccount := b.Batch.Account(b.Executor.Describe.BlockLedger(entry.BlockIndex))
				err = b.Batch.BPT().Delete(blockLedgerAccount.Key())
				if err != nil {
					return errors.UnknownError.WithFormat("delete BPT entry for block ledger %d: %w", i+j, err)
				}
			}
		}
	}
	return nil
}

func (block *Block) recordTransactionExpiration() error {
	if len(block.State.PendingTxns) == 0 && len(block.State.PendingSigs) == 0 {
		return nil
	}

	// Get the currentMajor block height
	currentMajor, err := getMajorHeight(block.Executor.Describe, block.Batch)
	if err != nil {
		return errors.UnknownError.Wrap(err)
	}

	// Set the expiration height
	var max uint64
	if block.Executor.globals.Active.Globals.Limits.PendingMajorBlocks == 0 {
		max = 14 // default to 2 weeks
	} else {
		max = block.Executor.globals.Active.Globals.Limits.PendingMajorBlocks
	}

	// Parse the schedule
	schedule, err := core.Cron.Parse(block.Executor.globals.Active.Globals.MajorBlockSchedule)
	if err != nil && block.Executor.globals.Active.ExecutorVersion.V2BaikonurEnabled() {
		return errors.UnknownError.Wrap(err)
	}

	// Determine which major block each transaction should expire on
	shouldExpireOn := func(txn *protocol.Transaction) uint64 {
		var count uint64
		switch {
		case !block.Executor.globals.Active.ExecutorVersion.V2BaikonurEnabled():
			// Old logic
			count = max

		case txn.Header.Expire == nil || txn.Header.Expire.AtTime == nil:
			// No expiration specified, use the default
			count = max

		default:
			// Always at least the next major block
			count = 1

			// Increment until the expire time is after the expected major block time
			now := block.Time
			for count < max && txn.Header.Expire.AtTime.After(schedule.Next(now)) {
				now = schedule.Next(now)
				count++
			}
		}

		if count <= 0 || count > max {
			count = max
		}

		return currentMajor + count
	}

	// Expire transactions
	pending := map[uint64][]*url.TxID{}
	for _, txn := range block.State.GetPendingTxns() {
		major := shouldExpireOn(txn)
		pending[major] = append(pending[major], txn.ID())
	}

	// Expire signature sets
	for _, s := range block.State.GetPendingSigs() {
		major := shouldExpireOn(s.Transaction)
		for _, auth := range s.GetAuthorities() {
			pending[major] = append(pending[major], auth.WithTxID(s.Transaction.Hash()))
		}
	}

	// Record the IDs
	ledger := block.Batch.Account(block.Executor.Describe.NodeUrl(protocol.Ledger))
	for major, ids := range pending {
		err = ledger.Events().Major().Pending(major).Add(ids...)
		if err != nil {
			return errors.UnknownError.WithFormat("store pending expirations: %w", err)
		}
	}
	return nil
}

func getMajorHeight(desc execute.DescribeShim, batch *database.Batch) (uint64, error) {
	c := batch.Account(desc.AnchorPool()).MajorBlockChain()
	head, err := c.Head().Get()
	if err != nil {
		return 0, errors.UnknownError.WithFormat("load major block chain head: %w", err)
	}
	if head.Count == 0 {
		return 0, nil
	}

	hash, err := c.Entry(head.Count - 1)
	if err != nil {
		return 0, errors.UnknownError.WithFormat("load major block chain latest entry: %w", err)
	}

	entry := new(protocol.IndexEntry)
	err = entry.UnmarshalBinary(hash)
	if err != nil {
		return 0, errors.EncodingError.WithFormat("decode major block chain entry: %w", err)
	}

	return entry.BlockIndex, nil
}

// anchorOutcomeChain anchors the outcome chain into the root chain, if it has
// grown since it was last anchored. Unlike the bpt chain, which gains an entry
// in every block that changes state, the outcome chain gains one only for a
// block that executes a transaction, so it is anchored only when it has new
// entries: the last entry of its index chain says how far the previous anchor
// reached.
func anchorOutcomeChain(rootChain *database.Chain, chain *database.Chain2, blockIndex uint64) error {
	head, err := chain.Head().Get()
	if err != nil {
		return errors.UnknownError.WithFormat("load outcome chain head: %w", err)
	}
	if head.Count == 0 {
		return nil
	}

	index, err := chain.Index().Head().Get()
	if err != nil {
		return errors.UnknownError.WithFormat("load outcome index chain head: %w", err)
	}
	if index.Count > 0 {
		last := new(protocol.IndexEntry)
		err = chain.Index().EntryAs(index.Count-1, last)
		if err != nil {
			return errors.UnknownError.WithFormat("load outcome index chain entry %d: %w", index.Count-1, err)
		}
		if last.Source == uint64(head.Count-1) {
			return nil
		}
	}

	_, _, err = addChainAnchor(rootChain, chain, blockIndex)
	return err
}

// anchorSynthChain anchors the synthetic transaction chain.
func (m *Executor) anchorSynthChain(block *Block, rootChain *database.Chain) (indexIndex uint64, err error) {
	url := m.Describe.Synthetic()
	indexIndex, _, err = addChainAnchor(rootChain, block.Batch.Account(url).MainChain(), block.Index)
	if err != nil {
		return 0, errors.UnknownError.Wrap(err)
	}

	err = block.Batch.SystemData(m.Describe.PartitionId).SyntheticIndexIndex(block.Index).Put(indexIndex)
	if err != nil {
		return 0, errors.UnknownError.WithFormat("store synthetic transaction index index for block: %w", err)
	}

	block.State.ChainUpdates.DidUpdateChain(&protocol.BlockEntry{
		Account: url,
		Chain:   protocol.MainChain,
	})

	return indexIndex, nil
}

func (b *Block) shouldSendAnchor() bool {
	// Did we make a major block?
	if b.State.MakeMajorBlock > 0 || b.State.MajorBlock != nil {
		return true
	}

	// Did we produce synthetic transactions?
	if b.State.Produced > 0 {
		return true
	}

	var didUpdateOther, didAnchorPartition, didAnchorDirectory bool
	anchor := b.Batch.Account(b.Executor.Describe.AnchorPool())
	for _, c := range b.State.ChainUpdates.Entries {
		// The system ledger is always updated
		if c.Account.Equal(b.Executor.Describe.Ledger()) {
			continue
		}

		// Was some other account updated?
		if !c.Account.Equal(b.Executor.Describe.AnchorPool()) {
			didUpdateOther = true
			continue
		}

		// Check if a partition anchor was received
		chain, err := anchor.ChainByName(c.Chain)
		if err != nil {
			b.Executor.logger.Error("Failed to get chain by name", "error", err, "name", c.Chain)
			continue
		}

		partition, ok := chain.Key().Get(3).(string)
		if chain.Key().Get(2) != "AnchorChain" || !ok {
			continue
		}

		if strings.EqualFold(partition, protocol.Directory) {
			didAnchorDirectory = true
		} else {
			didAnchorPartition = true
		}
	}

	// Send an anchor if any account was updated (other than the system and
	// anchor ledgers) or a partition anchor was received
	if didUpdateOther || didAnchorPartition {
		return true
	}

	// Send an anchor if a directory anchor was received and the flag is set
	return didAnchorDirectory && b.Executor.globals.Active.Globals.AnchorEmptyBlocks
}

func (x *Executor) prepareAnchor(block *Block) error {
	// Determine if an anchor should be sent
	if block.State.Anchor == nil {
		return nil
	}

	// Update the anchor ledger
	anchorLedger, err := database.UpdateAccount(block.Batch, x.Describe.AnchorPool(), func(ledger *protocol.AnchorLedger) error {
		ledger.MinorBlockSequenceNumber++
		if block.State.MajorBlock == nil {
			return nil
		}

		ledger.MajorBlockIndex = block.State.MajorBlock.Index
		ledger.MajorBlockTime = block.State.MajorBlock.Time

		if x.globals.Active.ExecutorVersion.V2VandenbergEnabled() {
			return nil
		}

		bvns := x.globals.Active.BvnNames()
		if x.globals.Active.ExecutorVersion.V2BaikonurEnabled() {
			// From Baikonur forward, sort this list so changes in the
			// implementation of BvnNames don't break it
			sort.Strings(bvns)

		} else {
			// Use the ordering of routes to sort the BVN list since that preserves
			// the order used prior to 1.3
			routes := map[string]int{}
			for i, r := range x.globals.Active.Routing.Routes {
				id := strings.ToLower(r.Partition)
				if _, ok := routes[id]; ok {
					continue
				}
				routes[id] = i
			}
			sort.Slice(bvns, func(i, j int) bool {
				return routes[strings.ToLower(bvns[i])] < routes[strings.ToLower(bvns[j])]
			})
		}

		ledger.PendingMajorBlockAnchors = make([]*url.URL, len(bvns))
		for i, bvn := range bvns {
			ledger.PendingMajorBlockAnchors[i] = protocol.PartitionUrl(bvn)
		}
		return nil
	})
	if err != nil {
		return errors.UnknownError.Wrap(err)
	}

	// Update the system ledger
	_, err = database.UpdateAccount(block.Batch, x.Describe.Ledger(), func(ledger *protocol.SystemLedger) error {
		switch x.Describe.NetworkType {
		case protocol.PartitionTypeDirectory:
			ledger.Anchor, err = x.buildDirectoryAnchor(block, ledger, anchorLedger)
		case protocol.PartitionTypeBlockValidator:
			ledger.Anchor, err = x.buildPartitionAnchor(block, ledger)
		}
		return errors.UnknownError.Wrap(err)
	})
	if err != nil {
		return errors.UnknownError.Wrap(err)
	}

	return errors.UnknownError.Wrap(err)
}

func (x *Executor) buildDirectoryAnchor(block *Block, systemLedger *protocol.SystemLedger, anchorLedger *protocol.AnchorLedger) (*protocol.DirectoryAnchor, error) {
	// Do not populate the root chain index, root chain anchor, or state tree
	// anchor. Those cannot be populated until the block is complete, thus they
	// cannot be populated until the next block starts.
	anchor := new(protocol.DirectoryAnchor)
	anchor.Source = x.Describe.NodeUrl()
	anchor.MinorBlockIndex = block.Index
	anchor.MajorBlockIndex = block.State.MakeMajorBlock
	anchor.ExecutorVersion = x.anchorExecutorVersion()

	if !x.globals.Active.BvnExecutorVersion().V2VandenbergEnabled() {
		anchor.Updates = systemLedger.PendingUpdates
	}

	if block.State.MajorBlock != nil && !x.globals.Active.BvnExecutorVersion().V2VandenbergEnabled() {
		anchor.MakeMajorBlock = anchorLedger.MajorBlockIndex
		anchor.MakeMajorBlockTime = anchorLedger.MajorBlockTime
	}

	// Load the root chain
	rootChain, err := block.Batch.Account(x.Describe.Ledger()).RootChain().Get()
	if err != nil {
		return nil, errors.UnknownError.WithFormat("load root chain: %w", err)
	}

	// TODO This is pretty inefficient; we're constructing a receipt for every
	// anchor. If we were more intelligent about it, we could send just the
	// Merkle state and a list of transactions, though we would need that for
	// the root chain and each anchor chain.

	anchorUrl := x.Describe.NodeUrl(protocol.AnchorPool)
	record := block.Batch.Account(anchorUrl)

	for _, received := range block.State.ReceivedAnchors {
		entry, err := indexing.LoadIndexEntryFromEnd(record.AnchorChain(received.Partition).Root().Index(), 1)
		if err != nil {
			return nil, errors.UnknownError.WithFormat("load last entry of %s intermediate anchor index chain: %w", received.Partition, err)
		}

		anchorChain, err := record.AnchorChain(received.Partition).Root().Get()
		if err != nil {
			return nil, errors.UnknownError.WithFormat("load %s intermediate anchor chain: %w", received.Partition, err)
		}

		rootReceipt, err := rootChain.Receipt(int64(entry.Anchor), rootChain.Height()-1)
		if err != nil {
			return nil, errors.UnknownError.WithFormat("build receipt for entry %d (to %d) of the root chain: %w", entry.Anchor, rootChain.Height()-1, err)
		}

		anchorReceipt, err := anchorChain.Receipt(received.Index, int64(entry.Source))
		if err != nil {
			return nil, errors.UnknownError.WithFormat("build receipt for entry %d (to %d) of %s intermediate anchor chain: %w", received.Index, entry.Source, received.Partition, err)
		}

		receipt := new(protocol.PartitionAnchorReceipt)
		receipt.Anchor = received.Body.GetPartitionAnchor()
		receipt.RootChainReceipt, err = anchorReceipt.Combine(rootReceipt)
		if err != nil {
			return nil, errors.UnknownError.WithFormat("combine receipt for entry %d of %s intermediate anchor chain: %w", received.Index, received.Partition, err)
		}

		anchor.Receipts = append(anchor.Receipts, receipt)
	}

	return anchor, nil
}

func (b *Block) produceBlockMessages() error {
	// This is likely unnecessarily cautious, but better safe than sorry. This
	// will prevent any variation in order from causing a consensus failure.
	bvns := b.Executor.globals.Active.BvnNames()
	sort.Strings(bvns)

	/* ***** ACME burn (for credits) ***** */

	// If the active version is Vandenberg and ACME has been burnt
	if b.Executor.globals.Active.ExecutorVersion.V2VandenbergEnabled() &&
		b.State.AcmeBurnt.Sign() > 0 {
		body := new(protocol.SyntheticBurnTokens)
		body.Amount = b.State.AcmeBurnt
		txn := new(protocol.Transaction)
		txn.Header.Principal = protocol.AcmeUrl()
		txn.Body = body
		msg := new(messaging.TransactionMessage)
		msg.Transaction = txn

		b.State.Produced++

		err := b.Executor.produceSynthetic(b.Batch, []*ProducedMessage{{
			Destination: protocol.AcmeUrl(),
			Message:     msg,
		}}, b.Index)
		if err != nil {
			return errors.UnknownError.WithFormat("queue ACME burn: %w", err)
		}
	}

	/* ***** Network account updates (DN) ***** */

	// If the active version is Vandenberg, we're on the DN, and there's a
	// network update
	if b.Executor.globals.Active.ExecutorVersion.V2VandenbergEnabled() &&
		b.Executor.Describe.NetworkType == protocol.PartitionTypeDirectory &&
		len(b.State.NetworkUpdate) > 0 {
		for _, bvn := range bvns {
			b.State.Produced++
			err := b.Executor.produceSynthetic(b.Batch, []*ProducedMessage{{
				Destination: protocol.PartitionUrl(bvn),
				Message: &messaging.NetworkUpdate{
					Accounts: b.State.NetworkUpdate,
				},
			}}, b.Index)
			if err != nil {
				return errors.UnknownError.WithFormat("queue network update: %w", err)
			}
		}
	}

	/* ***** Major block notification ***** */

	// If the active version is Vandenberg, we're on the DN, and there's a major
	// block
	if b.Executor.globals.Active.ExecutorVersion.V2VandenbergEnabled() &&
		b.Executor.Describe.NetworkType == protocol.PartitionTypeDirectory &&
		b.State.MajorBlock != nil {
		for _, bvn := range bvns {
			b.State.Produced++
			err := b.Executor.produceSynthetic(b.Batch, []*ProducedMessage{{
				Destination: protocol.PartitionUrl(bvn),
				Message: &messaging.MakeMajorBlock{
					MajorBlockIndex: b.State.MajorBlock.Index,
					MajorBlockTime:  b.State.MajorBlock.Time,
					MinorBlockIndex: b.Index,
				},
			}}, b.Index)
			if err != nil {
				return errors.UnknownError.WithFormat("queue network update: %w", err)
			}
		}
	}

	/* ***** Did update version (BVN) ***** */

	// If the **pending** version is Vandenberg, we're on a BVN, and the version
	// is changing
	if b.Executor.globals.Pending.ExecutorVersion.V2VandenbergEnabled() &&
		b.Executor.Describe.NetworkType != protocol.PartitionTypeDirectory &&
		b.Executor.globals.Pending.ExecutorVersion != b.Executor.globals.Active.ExecutorVersion {
		b.State.Produced++
		err := b.Executor.produceSynthetic(b.Batch, []*ProducedMessage{{
			Destination: protocol.DnUrl(),
			Message: &messaging.DidUpdateExecutorVersion{
				Partition: b.Executor.Describe.PartitionId,
				Version:   b.Executor.globals.Pending.ExecutorVersion,
			},
		}}, b.Index)
		if err != nil {
			return errors.UnknownError.WithFormat("queue update notification: %w", err)
		}
	}

	return nil
}

// anchorExecutorVersion returns the executor version an anchor records: once
// KourouPatch1 is on, the version the block ran under, which is still the
// active version when the anchor is built, since the pending version takes
// effect only after the block is committed. Until then it records none.
func (x *Executor) anchorExecutorVersion() protocol.ExecutorVersion {
	if !x.globals.Active.KourouPatchEnabled(network.KourouPatch1) {
		return 0
	}
	return x.globals.Active.ExecutorVersion
}

func (x *Executor) buildPartitionAnchor(block *Block, ledger *protocol.SystemLedger) (*protocol.BlockValidatorAnchor, error) {
	// Do not populate the root chain index, root chain anchor, or state tree
	// anchor. Those cannot be populated until the block is complete, thus they
	// cannot be populated until the next block starts.
	anchor := new(protocol.BlockValidatorAnchor)
	anchor.Source = x.Describe.NodeUrl()
	anchor.MinorBlockIndex = block.Index
	anchor.MajorBlockIndex = block.State.MakeMajorBlock
	anchor.ExecutorVersion = x.anchorExecutorVersion()

	if !x.globals.Active.ExecutorVersion.V2VandenbergEnabled() {
		anchor.AcmeBurnt = ledger.AcmeBurnt
	}

	return anchor, nil
}

func (x *Executor) enumerateModifiedChains(block *Block) error {
	block.State.ChainUpdates.Entries = nil

	// For each modified account
	for _, account := range block.Batch.UpdatedAccounts() {
		chains, err := account.UpdatedChains()
		if err != nil {
			return errors.UnknownError.WithFormat("get updated chains of %v: %w", account.Url(), err)
		}

		// For each modified chain
		for _, e := range chains {
			// Anchoring the synthetic transaction ledger causes sadness and
			// despair (it breaks things but I don't know why)
			_, ok := protocol.ParsePartitionUrl(e.Account)
			if ok && e.Account.PathEqual(protocol.Synthetic) {
				continue
			}

			// Add a block entry
			block.State.ChainUpdates.Entries = append(block.State.ChainUpdates.Entries, e)
		}
	}

	// [database.Batch.UpdatedAccounts] iterates over a map and thus returns
	// the accounts in a random order. Since randomness and distributed
	// consensus do not mix, the entries are sorted to ensure a consistent
	// ordering.
	//
	// Modified chains are anchored into the root chain later in this
	// function. This combined with the fact that the entries are sorted
	// here means that the anchors in the root chain and entries in the
	// block ledger will be recorded in a well-defined sort order.
	//
	// Another side effect of sorting is that information about the ordering
	// of transactions is lost. That could be viewed as a problem; however,
	// we intend on parallelizing transaction processing in the future.
	// Declaring that the protocol does not preserve transaction ordering
	// will make it easier to parallelize transaction processing.
	e := block.State.ChainUpdates.Entries
	sort.Slice(e, func(i, j int) bool { return e[i].Compare(e[j]) < 0 })

	return nil
}
