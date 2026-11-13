// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package simulator

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"sort"
	"sync"

	"github.com/libp2p/go-libp2p/core/peer"
	"gitlab.com/accumulatenetwork/accumulate/internal/api/private"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/bootstrap/pull"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/crosschain"
	coreexec "gitlab.com/accumulatenetwork/accumulate/internal/core/execute"
	execute "gitlab.com/accumulatenetwork/accumulate/internal/core/execute/multi"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/synthcache"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/internal/database/snapshot"
	"gitlab.com/accumulatenetwork/accumulate/internal/logging"
	"gitlab.com/accumulatenetwork/accumulate/internal/node/config"
	"gitlab.com/accumulatenetwork/accumulate/internal/node/join"
	ioutil2 "gitlab.com/accumulatenetwork/accumulate/internal/util/io"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/record"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
	"gitlab.com/accumulatenetwork/accumulate/test/simulator/consensus"
)

type Partition struct {
	protocol.PartitionInfo
	sim        *Simulator
	logger     logging.Logger
	mu         *sync.Mutex
	nodes      []*Node
	submitHook SubmitHookFunc

	// genesis is the partition's genesis snapshot.
	genesis []byte
}

type SubmitHookFunc = func([]messaging.Message) (drop, keepHook bool)
type BlockHookFunc = func(execute.BlockParams, []*messaging.Envelope) (_ []*messaging.Envelope, keepHook bool)
type NodeBlockHookFunc = func(int, execute.BlockParams, []*messaging.Envelope) (_ []*messaging.Envelope, keepHook bool)

func (p *Partition) View(fn func(*database.Batch) error) error { return p.nodes[0].database.View(fn) }

// Staging is the partition's staging as its first node holds it: what has been
// received on each stream and not yet executed (executor spec, "Sync").
func (p *Partition) Staging() *coreexec.Staging { return p.nodes[0].staging }

// NodeCount is how many nodes the partition runs.
func (p *Partition) NodeCount() int { return len(p.nodes) }

// NodeDatabase is node i's database, for a test that compares nodes.
func (p *Partition) NodeDatabase(i int) *database.Database { return p.nodes[i].database }

// RestartNode stands node i where a restarted validator stands, and starts its
// join: its staging is empty — staging is memory, and a restart loses it — and
// from here it collects the blocks it is handed instead of executing them
// (executor spec, "Sync", step 1). It executes nothing until the join
// completes; a restart IS a join (#4205, #4294).
//
// The simulator has no process to restart: every node is handed every block,
// and the node's join state (NodeJoin) keeps them as the DAG service's buffer
// does. What the daemon does at startup for a joining node it does here, as
// cmd/accumulated/run/dagbft.go does it: the join's state is built by
// join.NewState over join.QueryPeers — named peers, this node's own ID
// excluded (#4303) — from the block join.LastExecutedBlock reads, the
// daemon's own read, and
// that state's machine is what the node's querier refuses by (#4295, #4363).
// So from here a read addressed to this node answers NotReady until the join
// promotes it to ACTIVE, by the production querier's own gate.
//
// From here the join is the production loop's — join.Run, with this node's
// buffer, its executor's stage, and NodeJoinState — and it executes from the
// block after the state it proved. The simulator has no clock, so the test
// runs that loop; it must run it over NodeJoinState, because a state it builds
// itself is a machine this node's services never see.
func (p *Partition) RestartNode(i int) {
	n := p.nodes[i]
	n.staging.Reset()
	n.join.leave()

	// A new process's executor has not seeded its cache, so the first block
	// it opens reads the store the join left: the anchor pool's entries and
	// the messages behind them. The executor here outlives the restart, and
	// without this it never read them again (#4421). What else of the
	// executor's memory survives is in DIFFERENCES.
	if f, ok := n.executor.(interface{ ForgetSeed() }); ok {
		f.ForgetSeed()
	}

	// The producer cache is memory: a new process starts with it empty and
	// the seed rebuilds it from the store (#4464). Kept, it held what the
	// seed would not, and a restart test proved the cache and not the seed.
	n.synthCache.Reset()

	// The daemon's own read: the record no pull writes (#4344), not the
	// ledger the pull overwrites.
	last, err := join.LastExecutedBlock(n.database, p.ID)
	if err != nil {
		panic(fmt.Errorf("restart node %d of %s: read its executed block: %w", i, p.ID, err))
	}
	state, err := join.NewState(join.StateOptions{
		Partition: protocol.PartitionUrl(p.ID),
		Database:  n.database,
		Sources: &movingSources{
			QueryPeers: &join.QueryPeers{
				Client:  p.sim.services.Client,
				Network: p.sim.networkId,
				Router:  p.sim.router,
				Self:    n.peerID,
			},
			node: n,
		},
		ExecutedBlock:    last,
		ValidatorKeyHash: sha256.Sum256(n.privValKey[32:]),
	})
	if err != nil {
		panic(fmt.Errorf("restart node %d of %s: prepare the join: %w", i, p.ID, err))
	}
	n.joinState = state
	n.nodeState.machine.Store(state.Machine())
}

// redirectCheck is the submit service's redirect (#4485): node self's check
// read a section of its state tree it has not loaded. The envelope is
// validated at a node that holds every section and is not joining, and that
// node's answer is self's; that node validates locally, so the redirect is
// one hop. A submission no node can validate is refused.
func (p *Partition) redirectCheck(self int, env *messaging.Envelope) ([]*protocol.TransactionStatus, error) {
	refused := errors.NotReady.WithFormat("no node of %s that holds every section can validate this", p.ID)
	for i, n := range p.nodes {
		if i == self || n.stopped || n.executor == nil || n.join.Joining() {
			continue
		}
		if n.joinState != nil && n.joinState.SectionsNotLoaded() > 0 {
			continue
		}
		res, err := n.executor.Validate(env.Copy(), false)
		if err == nil {
			return res, nil
		}
		if _, notLoaded := database.NotLoadedOf(err); !notLoaded {
			return nil, err
		}
	}
	return nil, refused
}

// ReinstallNode stands node i where a new install stands: its store is
// emptied -- every key deleted -- and the partition's genesis snapshot loaded
// into it, as the daemon does for an empty database (loadGenesisIfNeeded,
// cmd/accumulated/run/dagbft.go). It holds genesis's oracle, routing table
// and network definition and nothing the network wrote since. Call
// RestartNode after it. A node merely restarted from genesis still holds
// whatever the test wrote into every node's store (#4485 review, finding 1).
func (p *Partition) ReinstallNode(i int) {
	n := p.nodes[i]
	cs := n.store.Begin(nil, true)
	defer cs.Discard()
	var keys []*record.Key
	err := cs.ForEach(func(k *record.Key, _ []byte) error {
		keys = append(keys, k)
		return nil
	})
	if err != nil {
		panic(fmt.Errorf("reinstall node %d of %s: list its keys: %w", i, p.ID, err))
	}
	for _, k := range keys {
		if err := cs.Delete(k); err != nil {
			panic(fmt.Errorf("reinstall node %d of %s: delete %v: %w", i, p.ID, k, err))
		}
	}
	if err := cs.Commit(); err != nil {
		panic(fmt.Errorf("reinstall node %d of %s: %w", i, p.ID, err))
	}
	err = snapshot.FullRestore(n.database, ioutil2.NewBuffer(p.genesis), p.logger, config.NetworkUrl{URL: protocol.PartitionUrl(p.ID)})
	if err != nil {
		panic(fmt.Errorf("reinstall node %d of %s: load genesis: %w", i, p.ID, err))
	}
}

// NodeJoinState is the join state RestartNode built for node i, as the daemon
// builds it: what join.Run must be handed, and whose machine the node's
// services refuse by. Nil for a node that has not restarted.
func (p *Partition) NodeJoinState(i int) *join.PulledState { return p.nodes[i].joinState }

// SetPullHook calls hook each time node i's join asks for the peers of an
// account, which is once per account it pulls. The simulator has no clock and
// advances only when something steps it, so a pull round otherwise runs against
// a network standing still; a hook that steps the network is how a test makes
// the partition move WHILE the node pulls, as a real one does (#4411). The
// hook runs on the goroutine that runs the join, between two reads.
func (p *Partition) SetPullHook(i int, hook func()) { p.nodes[i].pullHook = hook }

// SetSourceWrap hands the peers node i's join names for each account through
// wrap, which may replace them: how a test makes the peers refuse what the
// join asks of them for a while. Nil restores them.
func (p *Partition) SetSourceWrap(i int, wrap func([]pull.Source) []pull.Source) {
	p.nodes[i].sourceWrap = wrap
}

// movingSources is the join's QueryPeers with the node's pull hook called
// before each account's peers are named. Everything else is QueryPeers's.
// The backfill runs on a goroutine beside the join (join.Backfilling), and
// the hook steps the network, so the backfill does not call it.
type movingSources struct {
	*join.QueryPeers
	node *Node
}

func (m *movingSources) For(ctx context.Context, account *url.URL) ([]pull.Source, *url.URL, error) {
	if h := m.node.pullHook; h != nil && !join.Backfilling(ctx) {
		h()
	}
	srcs, partition, err := m.QueryPeers.For(ctx, account)
	if w := m.node.sourceWrap; w != nil && err == nil {
		srcs = w(srcs)
	}
	return srcs, partition, err
}

// StopNode stops node i as stopping its process would: from here it is handed
// no block and no submission, casts no vote, and answers nothing — every
// service it registered is withdrawn, so a call addressed to it finds no peer
// and a routed call finds only the nodes still running (#4363). Its store is
// left as it stood. A stopped node does not start again.
func (p *Partition) StopNode(i int) {
	n := p.nodes[i]
	if n.stopped {
		return
	}
	n.stopped = true
	p.sim.hub.Unregister(n.consensus)
	n.withdrawn = p.sim.services.Services.Unregister(n.peerID)
}

// RestoreNode brings back a node StopNode stopped, with its store and keys
// as they stood, as an operator restores a lost validator (executor spec, "A
// partition that loses a quorum of its validators' states"): it registers
// with consensus and the services again and restarts as RestartNode does, so
// it is joining until its join hands off.
func (p *Partition) RestoreNode(i int) {
	n := p.nodes[i]
	if !n.stopped {
		return
	}
	n.stopped = false
	p.sim.hub.Register(n.consensus)
	p.sim.services.Services.Restore(n.peerID, n.withdrawn)
	n.withdrawn = nil
	p.RestartNode(i)
}

// Joining reports whether node i is collecting rather than executing.
func (p *Partition) Joining(i int) bool { return p.nodes[i].join.Joining() }

// NodeJoin is node i's join buffer: what join.Run collects into and hands off
// through, as cmd/accumulated/run/dagbft.go hands it the DAG service.
func (p *Partition) NodeJoin(i int) join.Buffer { return p.nodes[i].join }

// NodeExecutor is node i's executor: what a join settles staging through.
func (p *Partition) NodeExecutor(i int) execute.Executor { return p.nodes[i].executor }

// NodeStaging is node i's staging, for a test that compares nodes.
func (p *Partition) NodeStaging(i int) *coreexec.Staging { return p.nodes[i].staging }

// NodePeerID is node i's peer ID. A joining node must never pull from itself
// (#4303), and join.QueryPeers drops its own ID from every list; a test that
// stands a node where a restarted one stands needs that ID to do the same.
func (p *Partition) NodePeerID(i int) peer.ID { return p.nodes[i].peerID }

// NodePrivate is the private API as node i serves it, addressed to that node.
func (p *Partition) NodePrivate(i int) private.Sequencer {
	addr := private.ServiceTypeSequencer.AddressFor(p.ID).Multiaddr()
	return p.sim.services.ForPeer(p.nodes[i].peerID).ForAddress(addr).Private()
}

// Heals is the partition's healing counters as its first node's conductor
// keeps them: entries pulled by the requester, requests, misses.
func (p *Partition) Heals() *crosschain.HealCounters { return p.nodes[0].heals }

// NodeHeals is node i's healing counters. Per node, because whether a
// particular node asks for its own gaps is the question, and the Prometheus
// counters are the whole process's (#4367).
func (p *Partition) NodeHeals(i int) *crosschain.HealCounters { return p.nodes[i].heals }

// NodeConductor is node i's conductor, as the simulator wired it: its key,
// its globals, its store.
func (p *Partition) NodeConductor(i int) *crosschain.Conductor { return p.nodes[i].conductor }

// SynthCache is the partition's producer cache (node 0's).
func (p *Partition) SynthCache() *synthcache.Cache { return p.nodes[0].synthCache }

// NodeSynthCache is node i's producer cache.
func (p *Partition) NodeSynthCache(i int) *synthcache.Cache { return p.nodes[i].synthCache }

func (p *Partition) Update(fn func(*database.Batch) error) error {
	for i, n := range p.nodes {
		err := n.database.Update(fn)
		if err != nil {
			if i > 0 {
				panic("update succeeded on one node and failed on another")
			}
			return err
		}
	}
	return nil
}

// Begin will panic if called to create a writable batch if the partition has
// more than one node.
func (p *Partition) Begin(writable bool) *database.Batch {
	if !writable {
		return p.nodes[0].database.Begin(false)
	}
	if len(p.nodes) > 1 {
		panic("cannot create a writeable batch when running with multiple nodes")
	}
	return p.nodes[0].database.Begin(true)
}

func (p *Partition) SetObserver(observer database.Observer) {
	for _, n := range p.nodes {
		//nolint:staticcheck // SA1019: SetObserver is deprecated but still needed for simulator
		n.database.SetObserver(observer)
	}
}

func (p *Partition) SetSubmitHook(fn SubmitHookFunc) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.submitHook = fn
}

// SetBlockHook sets a general block hook. SetBlockHook is mutually exclusive
// with SetNodeBlockHook.
func (p *Partition) SetBlockHook(fn BlockHookFunc) {
	for _, n := range p.nodes {
		n.consensus.SetExecuteHook(func(_ *consensus.Node, block execute.BlockParams, envelopes []*messaging.Envelope) (_ []*messaging.Envelope, keepHook bool) {
			return fn(block, envelopes)
		})
	}
}

// SetNodeBlockHook sets a node-specific block hook. SetNodeBlockHook is
// mutually exclusive with SetBlockHook.
func (p *Partition) SetNodeBlockHook(fn NodeBlockHookFunc) {
	lup := map[*consensus.Node]int{}
	for _, n := range p.nodes {
		lup[n.consensus] = n.id
		n.consensus.SetExecuteHook(func(n *consensus.Node, block execute.BlockParams, envelopes []*messaging.Envelope) (_ []*messaging.Envelope, keepHook bool) {
			return fn(lup[n], block, envelopes)
		})
	}
}

// isValidatorOn reports whether this node runs as a validator on the
// partition, from the node's OWN configuration — the same field
// BuildGenesisDocs turns into the definition's active flag
// (internal/node/daemon/init.go:213-214). A node configured as a follower is
// in the definition and active on nothing, and the two readings must agree:
// a simulator node that is a follower in genesis and a validator in consensus
// is a node no operator can deploy.
//
// It settles who LEADS (state_block.go, the leader is drawn over
// n.validators) and not who votes. A follower here still votes and still
// counts its own vote: newVotes seeds the tracker with n.self
// unconditionally and reachedThreshold counts it (consensus/voting.go:24-29,
// 46-50), so a follower logs `Vote by non-validator` on its peers -- 1,021
// of them in one run of TestAFollowerDispatchesNoAnchor -- while its own
// node reaches the threshold one vote early. Harmless in lockstep, where
// every node executes the same block anyway, but it means **this simulator
// cannot show that a follower does not vote**: that is consensus, it is the
// same shape as #4371, and a test asserting it here would be asserting it of
// a node that does.
func (n *Node) isValidatorOn(typ protocol.PartitionType) bool {
	switch typ {
	case protocol.PartitionTypeDirectory:
		return n.network.DnnType == config.Validator
	case protocol.PartitionTypeBlockSummary:
		return n.network.BsnnType == config.Validator
	default:
		return n.network.BvnnType == config.Validator
	}
}

func (p *Partition) initChain(snapshot ioutil2.SectionReader) error {
	// Only the partition's validators. Every node used to be handed to
	// InitChain as a validator whatever the definition said, so a follower
	// could not be built here at all: the executor refuses a validator
	// genesis does not have (v1/block/executor.go:299, "InitChain request
	// includes N validator(s) not present in genesis"), and before that
	// check a follower would have run as a full voting member of a committee
	// it is not in — the simulator quietly answering the question gate 0
	// asks (#4367).
	var val []*execute.ValidatorUpdate
	for _, n := range p.nodes {
		if !n.isValidatorOn(p.Type) {
			continue
		}
		val = append(val, &execute.ValidatorUpdate{
			Type:      protocol.SignatureTypeED25519,
			PublicKey: n.network.PrivValKey[32:],
			Power:     1,
		})
	}

	// Kept for a node that is installed again (ReinstallNode).
	if _, err := snapshot.Seek(0, io.SeekStart); err != nil {
		return errors.UnknownError.WithFormat("reset snapshot file: %w", err)
	}
	genesis, err := io.ReadAll(snapshot)
	if err != nil {
		return errors.UnknownError.WithFormat("read snapshot file: %w", err)
	}
	p.genesis = genesis

	results := make([][]byte, len(p.nodes))
	for i, n := range p.nodes {
		_, err := snapshot.Seek(0, io.SeekStart)
		if err != nil {
			return errors.UnknownError.WithFormat("reset snapshot file: %w", err)
		}
		res, err := n.consensus.Init(&consensus.InitRequest{Snapshot: snapshot, Validators: val})
		if err != nil {
			return errors.UnknownError.WithFormat("init chain: %w", err)
		}
		results[i] = res.Hash
	}
	for _, v := range results[1:] {
		if !bytes.Equal(results[0], v) {
			return errors.FatalError.WithFormat("consensus failure: init chain: expected %x, got %x", results[0], v)
		}
	}
	return nil
}

func (p *Partition) applySubmitHook(messages []messaging.Message) bool {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.submitHook == nil {
		return false
	}

	drop, keep := p.submitHook(messages)
	if !keep {
		p.submitHook = nil
	}

	return drop
}

// orderMessagesDeterministically reorders messages deterministically,
// preserving certain invariants. Transactions must sort first and user
// transactions must stay in their original order.
func orderMessagesDeterministically(messages []messaging.Message) {
	// Record order of user transactions and sequence of system transactions
	userTxnOrder := map[[32]byte]int{}
	sysTxnOrder := map[[32]byte]int{}
	for i, msg := range messages {
		switch msg := msg.(type) {
		case *messaging.TransactionMessage:
			if msg.Transaction.Body.Type().IsUser() {
				userTxnOrder[msg.Hash()] = i
			}

		case *messaging.SignatureMessage:
			if sig, ok := msg.Signature.(*protocol.PartitionSignature); ok {
				sysTxnOrder[sig.TransactionHash] = int(sig.SequenceNumber)
			}
		}
	}

	sort.SliceStable(messages, func(i, j int) bool {
		// Sort by type - user transactions are sorted first because that is the
		// first message type
		a, b := messages[i], messages[j]
		if a.Type() != b.Type() {
			return a.Type() < b.Type()
		}

		switch a := a.(type) {
		case *messaging.TransactionMessage:
			// Sort user transactions first, then anchors, then synthetic
			b := b.(*messaging.TransactionMessage)
			if x := txnOrder(a) - txnOrder(b); x != 0 {
				return x < 0
			}

			// Sort user transactions by their original order
			if a.Transaction.Body.Type().IsUser() {
				return userTxnOrder[a.Hash()] < userTxnOrder[b.Hash()]
			}

			// Sort system transactions by their sequence number
			if x := sysTxnOrder[a.Hash()] - sysTxnOrder[b.Hash()]; x != 0 {
				return x < 0
			}
			return a.ID().Compare(b.ID()) < 0

		case *messaging.SignatureMessage:
			// Sort partition signatures first
			b := b.(*messaging.SignatureMessage)
			c, d := a.Signature.Type() == protocol.SignatureTypePartition, b.Signature.Type() == protocol.SignatureTypePartition
			switch {
			case c && !d:
				return true
			case !c && d:
				return false
			}

			// Otherwise sort by hash
			return bytes.Compare(a.Signature.Hash(), b.Signature.Hash()) < 0

		default:
			// Sort other messages by ID
			return a.ID().Compare(b.ID()) < 0
		}
	})
}

// txnOrder returns an order parameter for the given user transaction. Sorting
// with this will sort user transactions first, then anchors, then synthetic
// transactions.
func txnOrder(msg *messaging.TransactionMessage) int {
	switch {
	case msg.Transaction.Body.Type().IsUser():
		return 0
	case msg.Transaction.Body.Type().IsAnchor():
		return 1
	default:
		return 2
	}
}
