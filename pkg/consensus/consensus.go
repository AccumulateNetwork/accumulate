// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

// Package consensus provides a complete DAG-based consensus node that
// orchestrates workers, primary, and Bullshark components.
package consensus

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/host"
	"gitlab.com/accumulatenetwork/accumulate/pkg/consensus/bullshark"
	"gitlab.com/accumulatenetwork/accumulate/pkg/consensus/dag"
	"gitlab.com/accumulatenetwork/accumulate/pkg/consensus/genesis"
	"gitlab.com/accumulatenetwork/accumulate/pkg/consensus/gossip"
	"gitlab.com/accumulatenetwork/accumulate/pkg/consensus/metrics"
	"gitlab.com/accumulatenetwork/accumulate/pkg/consensus/persist"
	"gitlab.com/accumulatenetwork/accumulate/pkg/consensus/primary"
	"gitlab.com/accumulatenetwork/accumulate/pkg/consensus/types"
	"gitlab.com/accumulatenetwork/accumulate/pkg/consensus/worker"
)

// Default configuration values.
const (
	DefaultNumWorkers = 1
	// DefaultDAGGCDepth is how many rounds of DAG history are retained past
	// the last commit. This is also the round catch-up window (#4057): a
	// node that falls further behind than this cannot recover round-by-round
	// because its peers have pruned the certificates it needs. The old value
	// of 50 retained seconds of history and wedged nodes; 10,000 was sized
	// by a 25MB estimate that measured ~700MB in practice (#4164: ~72KB per
	// round of headers+certificates across a 12-validator dual topology) —
	// the DAG drifted upward for the first hours of EVERY run and was a
	// third of the OOM stack. At the current round cadence (>=500ms), 2,000
	// rounds is a 16+ minute catch-up window — far beyond any transient, and
	// a node further behind than that needs state-sync regardless — for
	// ~140MB.
	DefaultDAGGCDepth       = 2_000
	DefaultCommitBufferSize = 5000 // Increased from 1000 for high throughput
)

// ErrNodeClosed is returned when operations are attempted on a closed node.
var ErrNodeClosed = errors.New("node is closed")

// ErrNodeNotStarted is returned when operations require the node to be started.
var ErrNodeNotStarted = errors.New("node not started")

// NodeConfig holds the configuration for a consensus Node.
type NodeConfig struct {
	// Partition is the network partition this node operates on.
	Partition string

	// KeyPair is the ed25519 private key for this validator.
	KeyPair ed25519.PrivateKey

	// NumWorkers is the number of workers to run. Defaults to DefaultNumWorkers.
	NumWorkers int

	// WorkerConfig is the configuration for each worker.
	WorkerConfig worker.Config

	// DAGGCDepth is the garbage collection depth for the DAG.
	// Defaults to DefaultDAGGCDepth.
	DAGGCDepth types.Round

	// CommitBufferSize is the size of the committed certificates channel.
	// Defaults to DefaultCommitBufferSize.
	CommitBufferSize int

	// MaxExecutionLag is how many committed leader groups the executor may
	// fall behind before headers carry no batches and user work is refused
	// (consensus spec, invariant 9). Zero means primary.DefaultMaxExecutionLag.
	MaxExecutionLag int

	// MaxHeaderBytes bounds the batches one header carries, so a backlog that
	// built while headers were empty comes back a header at a time
	// (consensus spec, invariant 9). Zero means primary.DefaultMaxHeaderBytes.
	MaxHeaderBytes int

	// MaxBlockBytes bounds the batches one block carries whatever the number
	// of validators; each header gets its share (#4230). Zero means
	// primary.DefaultMaxBlockBytes.
	MaxBlockBytes int

	// StateDir, when set, is where the node keeps what a restart needs to
	// continue consensus (#4448): the DAG's tail and the batches it names,
	// written with each checkpoint, and the header this node last authored,
	// written before it is broadcast. Empty keeps nothing: a partition that
	// then restarts as a whole has no parent certificate anywhere.
	StateDir string

	// MinRoundInterval paces round advancement, and therefore block cadence:
	// Bullshark commits a leader every other round, so blocks arrive at
	// roughly twice this interval. Zero falls back to
	// primary.DefaultMinRoundInterval (100ms) — which, unwired, is what ran
	// the Directory at ~21 blocks/sec under load and flooded anchor delivery
	// at block rate (#4098). Callers honouring config.Timing should set this
	// to BlockInterval/2.
	MinRoundInterval time.Duration

	// BatchCollectTimeout bounds how long CollectBatches waits for a committed
	// certificate's batches before declaring them unrecoverable (#4159).
	// CollectBatches never returns a partial set — executing without a batch
	// diverges state — so historically it waited forever, on the premise that
	// the certificate proves the data exists. LRU eviction broke that premise
	// (every holder can evict a not-yet-committed batch); worker.performEviction
	// no longer evicts a worker's OWN uncommitted batches, which restores it for
	// the common case, but if the sole holder is gone the wait is still endless.
	// After this timeout WITH no batch ever fetched from any peer, CollectBatches
	// returns ErrBatchesUnrecoverable so the node can halt cleanly (state-sync to
	// recover) instead of spinning silently. Generous by default so transient
	// absences and peer catch-up self-heal. Zero uses the default; negative
	// restores the old wait-forever behaviour.
	BatchCollectTimeout time.Duration
}

// DefaultBatchCollectTimeout is how long CollectBatches waits for a committed
// certificate's batches, with zero peer hits, before declaring them
// unrecoverable (#4159). Long enough that no healthy fetch or catch-up is cut
// short; short enough that a genuinely stranded partition stops in minutes
// instead of never.
const DefaultBatchCollectTimeout = 10 * time.Minute

// applyDefaults fills in default values for unset configuration fields.
func (c *NodeConfig) applyDefaults() {
	if c.BatchCollectTimeout == 0 {
		c.BatchCollectTimeout = DefaultBatchCollectTimeout
	}
	if c.NumWorkers <= 0 {
		c.NumWorkers = DefaultNumWorkers
	}
	// A power-of-two worker count lets the routing key be masked,
	// which is uniform and cheap; anything else falls back to modulo, which
	// works but gives uneven buckets. This network was
	// configured with 100 (#4133), which is neither a power of two nor a
	// number anyone chose for a reason. Warn rather than refuse: a running
	// deployment should not fail to start over it.
	if !IsPowerOfTwo(c.NumWorkers) {
		slog.Warn("Worker count is not a power of two — routing falls back to modulo and buckets are uneven",
			"numWorkers", c.NumWorkers,
			"suggestion", "use a power of two (e.g. 64 or 128)")
	}
	if c.DAGGCDepth == 0 {
		c.DAGGCDepth = DefaultDAGGCDepth
	}
	if c.CommitBufferSize <= 0 {
		c.CommitBufferSize = DefaultCommitBufferSize
	}
}

// Node represents a complete consensus node with all components.
// It orchestrates workers, primary, and Bullshark for DAG-based consensus.
type Node struct {
	config NodeConfig
	// committees is the committee of each round, shared by the primary and
	// Bullshark (#4593; committee-change.go).
	committees *types.CommitteeSchedule
	host       host.Host
	pubsub     *pubsub.PubSub

	// Components
	dag       *dag.DAG
	gossip    *gossip.GossipLayer
	workers   []*worker.Worker
	primary   *primary.Primary
	bullshark *bullshark.Bullshark
	protocols *gossip.ProtocolHandler

	// Restart state (#4448); see restart.go.
	dagStore      *persist.DAGStore
	orderMu       sync.Mutex    // held across ordering and recording what was handed over
	handed        []handedGroup // groups handed to the executor not yet checkpointed
	handedDropped types.Round   // newest leader dropped from handed past DAGGCDepth (#4624)
	lagWarned     bool          // the missing checkpoint of this lag was logged (#4624)
	leadWake      chan struct{} // closed when handed shrinks (awaitLead)
	noLeadWait    bool          // tests of the trim: ordering never waits for the executor
	prevTail      map[string]bool
	restored      []*types.Certificate // replayed through Bullshark at start
	orphans       []*types.Certificate // dropped by Restore, taken in again at start
	// prevFloor is the tail floor of the last checkpoint saved: the vote
	// records (#4590) are kept from there, as that checkpoint may be the one
	// resumed. A checkpoint computed and not saved does not move it.
	prevFloor types.Round

	// Committed certificates channel
	committed chan []*types.Certificate

	// Lifecycle management
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	mu     sync.RWMutex
	closed atomic.Bool

	// holdOrdering: the node takes certificates into its DAG and orders none
	// of them, until Rejoin names the round to order from (#4405).
	holdOrdering atomic.Bool

	// stateRound is the leader round of the newest committed state this
	// node holds, once stateKnown: the node orders, authors and votes up to
	// CommitteeActivationMargin rounds above it, and deferred records that
	// ordering stopped there. limitRaised wakes the ordering loop when the
	// limit rises (committee-change.go).
	stateRound  atomic.Uint64
	stateKnown  atomic.Bool
	deferred    atomic.Bool
	limitRaised chan struct{}

	// Metrics
	transactionsSubmitted atomic.Uint64
	certificatesCommitted atomic.Uint64

	// committedGroups counts leader groups handed to the executor's channel;
	// executedGroups counts the blocks the executor has produced from them.
	// Their difference is the execution lag (consensus spec, invariant 9).
	committedGroups atomic.Uint64
	executedGroups  atomic.Uint64
}

// NewNode creates a new consensus Node with the given configuration.
func NewNode(config NodeConfig, committee *types.Committee, h host.Host, ps *pubsub.PubSub) (*Node, error) {
	if committee == nil {
		return nil, errors.New("committee is nil")
	}
	if len(config.KeyPair) != ed25519.PrivateKeySize {
		return nil, errors.New("invalid key pair size")
	}
	if config.Partition == "" {
		return nil, errors.New("partition is required")
	}

	config.applyDefaults()
	if config.DAGGCDepth < types.MinDAGGCDepth {
		return nil, fmt.Errorf("DAG GC depth %d is below the minimum of %d", config.DAGGCDepth, types.MinDAGGCDepth)
	}

	// Create DAG
	d := dag.NewDAG(config.DAGGCDepth)
	d.SetPartition(config.Partition)

	// Create gossip layer (may be nil for testing)
	var g *gossip.GossipLayer
	var err error
	if h != nil && ps != nil {
		g, err = gossip.NewGossipLayer(h, ps, config.Partition)
		if err != nil {
			return nil, fmt.Errorf("create gossip layer: %w", err)
		}
		g.SetHeldCertificate(d.GetByDigest)
	}

	// Create workers.
	//
	// The batch-store byte budgets are PER PARTITION and divided among the
	// workers, not applied to each one. They used to be per-worker, so
	// num-workers silently multiplied resident memory: at 4 workers the two
	// stores permitted 4 x (32MB + 32MB) = 256MB per partition, 512MB on a
	// dual validator — the single largest consumer after the block cache, and
	// the bytes behind the pubsub Message.Unmarshal line in heap profiles
	// (stored batches alias the wire buffer). Scaling workers is a
	// parallelism decision; it should not be a memory decision.
	//
	// Each worker keeps a floor of a few batches so that a high worker count
	// cannot starve any single worker below what one round needs.
	storedPerWorker := perWorkerBytes(config.WorkerConfig.MaxStoredBatchBytes,
		worker.DefaultMaxStoredBatchBytes, config.NumWorkers, config.WorkerConfig.MaxBatchBytes)
	retainedPerWorker := perWorkerBytes(config.WorkerConfig.MaxRetainedBatchBytes,
		worker.DefaultMaxRetainedBatchBytes, config.NumWorkers, config.WorkerConfig.MaxBatchBytes)

	workers := make([]*worker.Worker, config.NumWorkers)
	for i := 0; i < config.NumWorkers; i++ {
		wcfg := config.WorkerConfig
		wcfg.ID = types.WorkerID(i)
		wcfg.Partition = config.Partition
		wcfg.MaxStoredBatchBytes = storedPerWorker
		wcfg.MaxRetainedBatchBytes = retainedPerWorker
		wcfg.Certified = d.HasCertifiedBatch
		workers[i] = worker.New(wcfg, g)
	}

	// Create primary
	pcfg := primary.Config{
		Partition:        config.Partition,
		KeyPair:          config.KeyPair,
		MinRoundInterval: config.MinRoundInterval,
		MaxHeaderBytes:   config.MaxHeaderBytes,
		MaxBlockBytes:    config.MaxBlockBytes,
	}
	p := primary.New(pcfg, committee, g, d, workers)

	// Create Bullshark
	bs := bullshark.New(committee, d)
	bs.SetPartition(config.Partition)

	// NOTE: We intentionally do NOT set an onCommit callback for batch pruning here.
	// The consumer of the committed channel (e.g., main.go or test code) is responsible
	// for pruning batches AFTER reading them. Pruning in onCommit would cause a race
	// condition where batches are pruned before the consumer can read them, resulting
	// in "Missing batch for certificate" errors.

	n := &Node{
		config:      config,
		committees:  types.NewCommitteeSchedule(committee),
		host:        h,
		pubsub:      ps,
		dag:         d,
		gossip:      g,
		workers:     workers,
		primary:     p,
		bullshark:   bs,
		committed:   make(chan []*types.Certificate, config.CommitBufferSize),
		limitRaised: make(chan struct{}, 1),
		leadWake:    make(chan struct{}),
	}
	p.SetCommittees(n.committees)
	bs.SetCommittees(n.committees)
	if g != nil {
		g.SetCommittees(n.committees)
	}
	p.SetRoundLimit(n.RoundLimit)
	p.SetExecutionLagSource(n.ExecutionLag, config.MaxExecutionLag)
	if config.StateDir != "" {
		n.dagStore, err = persist.OpenDAGStore(config.StateDir)
		if err != nil {
			return nil, err
		}
		p.SetOnAuthored(n.persistAuthored)
		// The round of the header this node last authored is read back as
		// soon as the node exists, checkpoint or not (#4592): a start that
		// resumes no checkpoint — none for the executor's last block, or a
		// store at genesis — otherwise knew nothing of that round and signed
		// a second header for it. Only the round: the DAG is empty here, so
		// whether the header certified cannot be told, and a header put back
		// into vote collection now stays there after Restore finds its
		// certificate in the tail, to be rebroadcast and its batches
		// proposed again. Restore rejoins vote collection once the DAG is
		// back (restoreTail); a start without a checkpoint deliberately does
		// not: the round is burnt, not resumed.
		authored, err := n.dagStore.Authored()
		if err != nil {
			return nil, fmt.Errorf("reading the last authored header: %w", err)
		}
		p.RestoreAuthoredRound(authored)
		// The headers this node voted for come back on every start,
		// checkpoint or not (#4590): the record otherwise started empty,
		// and a restarted validator could sign a second header from an
		// author for a round it had already voted in. With them the floor
		// the checkpoints dropped the records to: a start that rejoins
		// below it otherwise reopened rounds it had voted in with no
		// record left of what it voted.
		for _, v := range n.dagStore.Voted() {
			p.RestoreVoted(v.Author, v.Round, v.Header)
		}
		p.RestoreVotedFloor(n.dagStore.VotedFloor())
		p.SetOnVoted(n.dagStore.PutVoted)
		n.dag.SetOnInsert(n.persistInserted)
	}

	// The batch-fetch protocol backs CollectBatches and the vote gate's
	// missing-batch pull: a committed certificate proves 2f+1 validators
	// stored its batches, so a node that lacks one pulls it from a peer
	// instead of executing without it. Partition-scoped: several partitions'
	// Nodes share one host, and an unscoped handler ID meant the last-started
	// partition served every fetch (#4159).
	if h != nil {
		ph, err := gossip.NewProtocolHandler(h, config.Partition, multiWorkerBatchStore{workers}, nil)
		if err != nil {
			return nil, fmt.Errorf("create protocol handler: %w", err)
		}
		n.protocols = ph
	}

	// The vote gate defers voting on a header until this node holds its
	// batches (#4159). Deferring alone would wedge — batch bytes are
	// broadcast once and the author's header rebroadcast does not re-send
	// them — so a deferring voter actively pulls the batch from peers (the
	// author certainly holds it: own batches are un-evictable). Async and
	// deduplicated by the primary; the next header rebroadcast finds the
	// batch present and the vote goes out.
	p.SetMissingBatchHandler(func(d types.BatchDigest) {
		go func() {
			if n.closed.Load() || n.protocols == nil || n.host == nil {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			for _, peerID := range n.host.Network().Peers() {
				fctx, fcancel := context.WithTimeout(ctx, 2*time.Second)
				b, err := n.protocols.FetchBatch(fctx, peerID, d)
				fcancel()
				if err == nil && b != nil && b.Digest() == d {
					_ = n.workers[workerFor(d[:], len(n.workers))].StoreBatch(b)
					return
				}
				if ctx.Err() != nil {
					return
				}
			}
		}()
	})

	return n, nil
}

// multiWorkerBatchStore serves batch fetches from any of the node's workers.
type multiWorkerBatchStore struct{ workers []*worker.Worker }

func (s multiWorkerBatchStore) GetBatch(digest types.BatchDigest) (*types.Batch, error) {
	for _, w := range s.workers {
		if b, err := w.GetBatch(digest); err == nil && b != nil {
			return b, nil
		}
	}
	return nil, nil
}

func (s multiWorkerBatchStore) StoreBatch(batch *types.Batch) error {
	if len(s.workers) == 0 {
		return errors.New("no workers")
	}
	// Spread by digest rather than always worker 0.
	//
	// Both intake paths — gossip and peer fetch — used to store every batch
	// this node did not create into worker 0, while MaxStoredBatches is
	// enforced PER worker. With many workers that made worker 0 fill and evict
	// far sooner than any other, and what it evicts is exactly the batches
	// peers come asking for, which is the failure #4128 is about (#4133).
	d := batch.Digest()
	return s.workers[workerFor(d[:], len(s.workers))].StoreBatch(batch)
}

// ErrAlreadyExecuted reports that a committed certificate has already been
// executed by this node, so there is nothing left to collect.
//
// It is returned when a batch the certificate names is missing AND this node's
// tombstone says that same certificate is what committed it. That combination
// can only mean one thing: this node executed the certificate, retired its
// batches, and is being handed it a second time. Waiting is then not a
// liveness cost but a permanent halt — the Directory died exactly this way in
// run 20260822T015342Z, spinning at 5,500 peer requests a minute for a batch
// its own commit had retired (#4125).
//
// Skipping is safe ONLY in this exact case, because the work was already done.
// A batch missing for any other reason is still waited on: skipping there
// would execute a certificate without its transactions and diverge this node
// from every peer that had them.
var ErrAlreadyExecuted = errors.New("certificate already executed by this node")

// ErrBatchesUnrecoverable reports that a committed certificate's batches could
// not be collected within BatchCollectTimeout and no peer ever served one, so
// they are gone from the network (#4159). CollectBatches never returns a
// partial set — executing without a batch diverges state — so the caller must
// treat this as a clean HALT (state-sync to recover), never as a skip.
var ErrBatchesUnrecoverable = errors.New("committed certificate's batches are unrecoverable")

// executedBefore reports whether a missing batch proves this certificate has
// already been executed here.
func (n *Node) executedBefore(digest types.BatchDigest, cert *types.Certificate) bool {
	certDigest := cert.Digest().String()
	for _, w := range n.workers {
		g, ok := w.BatchGone(digest)
		if !ok {
			continue
		}
		if g.Reason == worker.GonePruned && g.Cert != "" && g.Cert == certDigest {
			return true
		}
	}
	return false
}

// batchAbsence explains, as far as this node can tell, why it does not hold a
// batch. Every removal from a worker's store leaves a tombstone, so the answer
// is usually "pruned after block N" or "evicted": the difference matters, since
// a batch pruned by an EARLIER commit means the same digest reached two
// certificates, while an eviction means the store was simply too small. When no
// worker has a tombstone the batch was never stored here at all, and the
// question is why the author never delivered it.
// absenceReason is batchAbsence reduced to a metric label.
func (n *Node) absenceReason(digest types.BatchDigest) string {
	for _, w := range n.workers {
		if g, ok := w.BatchGone(digest); ok {
			switch g.Reason {
			case worker.GonePruned:
				return "pruned"
			case worker.GoneEvicted:
				return "evicted"
			case worker.GoneRetentionExpired:
				return "retention_expired"
			}
			return "other"
		}
	}
	return "no_record"
}

func (n *Node) batchAbsence(digest types.BatchDigest) string {
	for _, w := range n.workers {
		if g, ok := w.BatchGone(digest); ok {
			return g.String()
		}
	}
	return worker.GoneUnknown
}

// AwaitExecution marks the batches a committed certificate names as needed
// by the executor, on the worker each is stored in, until PruneCommitted
// retires them (consensus spec, invariant 3).
func (n *Node) AwaitExecution(cert *types.Certificate) {
	n.eachPayloadWorker(cert, (*worker.Worker).AwaitExecution)
}

// ReleaseExecution drops AwaitExecution's marks for a certificate the
// executor skips: delivered again after it was executed.
func (n *Node) ReleaseExecution(cert *types.Certificate) {
	n.eachPayloadWorker(cert, (*worker.Worker).ReleaseExecution)
}

func (n *Node) eachPayloadWorker(cert *types.Certificate, fn func(*worker.Worker, []types.BatchDigest)) {
	if len(n.workers) == 0 || len(cert.Header.Payload) == 0 {
		return
	}
	by := map[int][]types.BatchDigest{}
	for _, e := range cert.Header.Payload {
		i := workerFor(e.Digest[:], len(n.workers))
		by[i] = append(by[i], e.Digest)
	}
	for i, ds := range by {
		fn(n.workers[i], ds)
	}
}

// CollectBatches returns the batches named by the certificate's payload, in
// canonical payload order. Local workers are consulted first; a batch this
// node does not hold is fetched from connected peers, retrying until the
// context expires. It never returns a partial set: executing a certificate
// without some of its batches makes this node's state diverge from every
// node that had them — six nodes at the same block index produced six
// different state hashes in TestStress_MultiNodeNetworkUnderLoad before this
// existed. Skipping is a safety violation; waiting is only a liveness cost,
// and the certificate itself is proof the data exists.
func (n *Node) CollectBatches(ctx context.Context, cert *types.Certificate) ([]*types.Batch, error) {
	batches := make([]*types.Batch, len(cert.Header.Payload))

	retry := time.NewTicker(50 * time.Millisecond)
	defer retry.Stop()

	// Diagnostics for a wait that does not end. The 2026-08-21 Directory halt
	// (#4125) produced 190,500 identical "missing=1" lines in twelve minutes,
	// naming neither the batch nor a reason — the log drowned the very fact it
	// was meant to flag, the same defect #4123 fixed for the stall report. Log
	// the first pass immediately and then at most one line per stallLogEvery,
	// carrying the digest, why this node thinks the batch is gone, and how the
	// peers answered.
	const stallLogEvery = 10 * time.Second
	var (
		waited     int
		lastLogged time.Time
		peerAsks   int
		peerHits   int
		started    = time.Now()
	)

	for {
		missing := 0
		var firstMissing types.BatchDigest
		for i, entry := range cert.Header.Payload {
			if batches[i] != nil {
				continue
			}
			// Local first — the common case.
			for _, w := range n.workers {
				if b, err := w.GetBatch(entry.Digest); err == nil && b != nil {
					batches[i] = b
					break
				}
			}
			if batches[i] != nil {
				continue
			}
			// Fetch from peers.
			if n.protocols != nil && n.host != nil {
				for _, peerID := range n.host.Network().Peers() {
					fctx, cancel := context.WithTimeout(ctx, 2*time.Second)
					peerAsks++
					b, err := n.protocols.FetchBatch(fctx, peerID, entry.Digest)
					cancel()
					if err == nil && b != nil && b.Digest() == entry.Digest {
						peerHits++
						// Store it so pruning-on-commit finds it and so this
						// node can serve it onward. Same worker the gossip
						// path would have chosen, so a fetched batch and a
						// gossiped one land in the same place (#4133).
						_ = n.workers[workerFor(entry.Digest[:], len(n.workers))].StoreBatch(b)
						batches[i] = b
						break
					}
				}
			}
			if batches[i] == nil {
				// A batch this certificate itself committed means the
				// certificate is being delivered twice. Say so instead of
				// waiting for something this node deliberately retired.
				if n.executedBefore(entry.Digest, cert) {
					metrics.CertificatesRedeliveredTotal.Inc()
					if slog.Default().Enabled(ctx, slog.LevelDebug) {
						slog.Debug("Skipping re-delivered certificate: already executed here",
							"partition", n.config.Partition,
							"round", cert.Header.Round,
							"cert", cert.Digest().String()[:16],
							"digest", entry.Digest.String()[:16])
					}
					return nil, ErrAlreadyExecuted
				}
				if missing == 0 {
					firstMissing = entry.Digest
				}
				missing++
			}
		}
		if missing == 0 {
			return batches, nil
		}

		waited++
		if waited == 1 {
			metrics.BatchWaitsTotal.WithLabelValues(n.absenceReason(firstMissing)).Inc()
		}
		if now := time.Now(); lastLogged.IsZero() || now.Sub(lastLogged) >= stallLogEvery {
			lastLogged = now
			slog.Warn("Waiting for batches of committed certificate",
				"partition", n.config.Partition,
				"round", cert.Header.Round,
				"cert", cert.Digest().String()[:16],
				"author", fmt.Sprintf("%x", cert.Header.Author[:4]),
				"missing", missing,
				"payload", len(cert.Header.Payload),
				"digest", firstMissing.String(),
				"absence", n.batchAbsence(firstMissing),
				"peerAsks", peerAsks,
				"peerHits", peerHits,
				"attempts", waited)
		}

		// Bound the wait (#4159). The old contract — wait forever, the
		// certificate proves the data exists — held only while some node
		// retained the batch; LRU eviction could delete it everywhere. Fix 1
		// (workers keep their own uncommitted batches) restores that for the
		// common case, so a healthy fetch always makes progress. But if the
		// sole holder is gone the wait never ends. Give up ONLY when both are
		// true: the timeout elapsed, AND not a single missing batch was ever
		// fetched from a peer (peerHits==0) — i.e. no holder answered at all.
		// A run with any peer hits is making progress and keeps waiting. This
		// never returns a partial set; the caller halts cleanly so the node
		// can state-sync instead of spinning silently.
		if to := n.config.BatchCollectTimeout; to > 0 && peerHits == 0 && time.Since(started) > to {
			return nil, fmt.Errorf("%w: round %d cert %s: %d batch(es) still missing after %s (firstMissing=%s absence=%s peerAsks=%d peerHits=%d)",
				ErrBatchesUnrecoverable, cert.Header.Round, cert.Digest().String()[:16],
				missing, to, firstMissing.String(), n.batchAbsence(firstMissing), peerAsks, peerHits)
		}

		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("collect batches for round %d: %d still missing: %w",
				cert.Header.Round, missing, ctx.Err())
		case <-retry.C:
		}
	}
}

// Start begins all node components and processes consensus.
// This method blocks until the context is canceled or Stop is called.
func (n *Node) Start(ctx context.Context) error {
	if n.closed.Load() {
		return ErrNodeClosed
	}

	n.mu.Lock()
	if n.ctx != nil {
		n.mu.Unlock()
		return errors.New("node already started")
	}
	n.ctx, n.cancel = context.WithCancel(ctx)
	nodeCtx := n.ctx
	n.mu.Unlock()

	pubKey := n.config.KeyPair.Public().(ed25519.PublicKey)
	slog.Info("Starting consensus node",
		"partition", n.config.Partition,
		"numWorkers", n.config.NumWorkers,
		"validatorKey", types.HeaderDigest(pubKey).String()[:16])

	// Start gossip layer (if available)
	if n.gossip != nil {
		if err := n.gossip.Start(nodeCtx); err != nil {
			return fmt.Errorf("start gossip: %w", err)
		}
		// Give gossip mesh time to form before starting primary
		time.Sleep(100 * time.Millisecond)
	}

	// Start workers
	for _, w := range n.workers {
		w := w // capture
		n.wg.Add(1)
		go func() {
			defer n.wg.Done()
			_ = w.Start(nodeCtx)
		}()
	}

	// Start primary
	n.wg.Add(1)
	go func() {
		defer n.wg.Done()
		_ = n.primary.Start(nodeCtx)
	}()

	// Start Bullshark processor
	n.wg.Add(1)
	go n.processBullshark()

	n.takeInOrphans()

	// Serve batch fetches: CollectBatches on other nodes depends on peers
	// answering, and a certificate is only as good as the availability of
	// its batches.
	if n.protocols != nil {
		if err := n.protocols.RegisterHandlers(); err != nil {
			return fmt.Errorf("register protocol handlers: %w", err)
		}
	}

	slog.Info("Consensus node started")

	return nil
}

// Stop stops the node gracefully.
func (n *Node) Stop() {
	if n.closed.Swap(true) {
		return // Already closed
	}

	n.mu.Lock()
	cancelFn := n.cancel
	n.mu.Unlock()

	if cancelFn != nil {
		cancelFn()
	}

	// Stop components in reverse order
	n.primary.Stop()

	for _, w := range n.workers {
		_ = w.Close()
	}

	if n.gossip != nil {
		_ = n.gossip.Close()
	}
	if n.protocols != nil {
		n.protocols.UnregisterHandlers()
	}

	// Wait for goroutines to finish
	n.wg.Wait()

	// Close committed channel
	close(n.committed)

	slog.Info("Consensus node stopped",
		"partition", n.config.Partition,
		"transactionsSubmitted", n.transactionsSubmitted.Load(),
		"certificatesCommitted", n.certificatesCommitted.Load())
}

// SubmitTransaction submits a transaction to a worker for batching.
// The transaction will be included in a batch and eventually ordered by consensus.
func (n *Node) SubmitTransaction(tx []byte) error {
	if n.closed.Load() {
		return ErrNodeClosed
	}

	n.mu.RLock()
	if n.ctx == nil {
		n.mu.RUnlock()
		return ErrNodeNotStarted
	}
	n.mu.RUnlock()

	if len(n.workers) == 0 {
		return errors.New("no workers available")
	}

	// No routing key: round-robin. This spreads a single sender's transactions
	// across workers, so they are batched independently and can commit out of
	// order — which used to cost all but an increasing subsequence to replay
	// protection (#4132). Ordering across batches is now the executor's job
	// (windowed replay, 0e2ea8966), not routing's; keying on the signer was
	// tried for it and reverted, because it serialises a hot signer onto one
	// worker and does not fix ordering anyway. Callers that know the sender
	// should still use SubmitTransactionFor — it keeps a sender together, which
	// is cheaper than making the executor tolerate the reordering.
	idx := int(n.transactionsSubmitted.Add(1)-1) % len(n.workers)
	return n.workers[idx].Submit(tx)
}

// SubmitTransactionFor submits a transaction on behalf of a named sender.
//
// The key decides the worker, so everything from one sender is batched by one
// worker and keeps its order, while distinct senders still spread across
// workers — which is the parallelism worth having. Pass the signer's URL.
//
// An empty key means there is no sender to keep together, so it round-robins
// like SubmitTransaction. It used to route deterministically on the theory that
// unattributable traffic should be stable — but "deterministic" for a constant
// key means a constant worker, and one caller passing "" pinned every
// transaction in the network to worker 1, into 1/N of the batch-store budget
// (#4179). Stability is worth nothing here; nothing about an unattributed
// transaction needs to share a worker with the next one.
// SubmitUserTransaction submits a user's transaction from the API. Unlike
// SubmitTransaction it is refused with worker.ErrStoreFull while the worker's
// own uncommitted batches fill its share (consensus spec, invariant 4).
func (n *Node) SubmitUserTransaction(tx []byte) error {
	if n.closed.Load() {
		return ErrNodeClosed
	}
	n.mu.RLock()
	started := n.ctx != nil
	n.mu.RUnlock()
	if !started {
		return ErrNodeNotStarted
	}
	if len(n.workers) == 0 {
		return errors.New("no workers available")
	}
	idx := int(n.transactionsSubmitted.Add(1)-1) % len(n.workers)
	return n.workers[idx].SubmitUser(tx)
}

func (n *Node) SubmitTransactionFor(key string, tx []byte) error {
	if n.closed.Load() {
		return ErrNodeClosed
	}

	n.mu.RLock()
	started := n.ctx != nil
	n.mu.RUnlock()
	if !started {
		return ErrNodeNotStarted
	}

	if len(n.workers) == 0 {
		return errors.New("no workers available")
	}

	seq := n.transactionsSubmitted.Add(1)
	var idx int
	if key == "" {
		idx = int(seq-1) % len(n.workers)
	} else {
		idx = workerFor(routingKeyBytes(key), len(n.workers))
	}
	return n.workers[idx].Submit(tx)
}

// WorkerFor reports which worker a key routes to. Exported for tests and for
// operators diagnosing where a sender's traffic lands.
func (n *Node) WorkerFor(key string) int {
	return workerFor(routingKeyBytes(key), len(n.workers))
}

// Committed returns a channel that receives committed certificate groups.
// Each group is one committed LEADER's sub-DAG in canonical order (leader
// last) — the deterministic unit of commitment, and therefore the unit the
// executor turns into ONE block. Grouping any other way (per certificate, per
// ProcessCertificate trigger) either multiplies end-of-block cost by the
// committee size (#4164) or depends on per-node arrival timing and diverges.
func (n *Node) Committed() <-chan []*types.Certificate {
	return n.committed
}

// ReportExecuted records that the executor produced the block of the group
// committed at leader round leader, or holds it in a pulled state. The
// primary reads the lag between commits and executions from this
// (consensus spec, invariant 9), and the round is the newest state this node
// holds (StateAt).
func (n *Node) ReportExecuted(leader types.Round) {
	n.executedGroups.Add(1)
	n.StateAt(leader)
}

// ExecutedGroups is how many committed groups the executor has reported
// executed, or held already in a pulled state.
func (n *Node) ExecutedGroups() uint64 { return n.executedGroups.Load() }

// ExecutionLag is how many committed leader groups the executor has not yet
// executed.
func (n *Node) ExecutionLag() int {
	c, e := n.committedGroups.Load(), n.executedGroups.Load()
	if e >= c {
		return 0
	}
	return int(c - e)
}

// MaxExecutionLag is how many committed leader groups the executor may fall
// behind before execution is lagging consensus (consensus spec, invariant 9):
// the configured value, or primary.DefaultMaxExecutionLag. The healing
// requester compares against the same number the primary does (#4284).
func (n *Node) MaxExecutionLag() int {
	if n.config.MaxExecutionLag > 0 {
		return n.config.MaxExecutionLag
	}
	return primary.DefaultMaxExecutionLag
}

// Committee returns the committee scheduled last.
func (n *Node) Committee() *types.Committee {
	return n.committees.Latest()
}

// DAG returns the certificate DAG.
func (n *Node) DAG() *dag.DAG {
	return n.dag
}

// Gossip returns the gossip layer (may be nil).
func (n *Node) Gossip() *gossip.GossipLayer {
	return n.gossip
}

// Workers returns the workers.
// BatchStore returns the store that receives batches from other nodes, so a
// test can verify that intake spreads across workers instead of piling into
// one (#4133).
func (n *Node) BatchStore() worker.BatchStore {
	return multiWorkerBatchStore{n.workers}
}

func (n *Node) Workers() []*worker.Worker {
	return n.workers
}

// Primary returns the primary component.
func (n *Node) Primary() *primary.Primary {
	return n.primary
}

// Bullshark returns the Bullshark consensus component.
func (n *Node) Bullshark() *bullshark.Bullshark {
	return n.bullshark
}

// Host returns the libp2p host (may be nil).
func (n *Node) Host() host.Host {
	return n.host
}

// PublicKey returns the validator's public key.
func (n *Node) PublicKey() ed25519.PublicKey {
	return n.config.KeyPair.Public().(ed25519.PublicKey)
}

// Partition returns the partition name.
func (n *Node) Partition() string {
	return n.config.Partition
}

// CurrentRound returns the current consensus round.
func (n *Node) CurrentRound() types.Round {
	return n.primary.CurrentRound()
}

// LastCommitRound returns the last committed leader round.
// Rejoin seeds the consensus position after the join (#4058; executor spec,
// "Sync"). The node's executor state matches a block committed at the given
// round or a little above it (the join seeds below its first proven state,
// #4530), so consensus resumes there: the primary participates from the next
// round and Bullshark orders nothing at or below the seed. The seed must be
// within DAGGCDepth of the network's current round — the joined block is a
// few blocks behind the tip — and the normal certificate-sync catch-up covers
// the remainder.
//
// What the primary held before the seed is forgotten. It was held against a
// floor of zero, waiting for parents: a certificate at the seed or the round
// after it needs none now, and stayed held all the same, every later copy of
// it refused as already held. A node seeded at its state's own round never
// met one -- what it held was older than the seed -- but one seeded below
// its state, on a join that took seconds, held exactly the rounds it was
// seeded at and ordered nothing (the libp2p join test, three runs of four,
// #4530).
//
// The primary is told the seed, so that round catch-up asks for the rounds
// below it that the certificates above it name as weak links (#4610).
func (n *Node) Rejoin(round types.Round) {
	n.StateAt(round)
	n.primary.SetRoundAndSeed(round)
	n.bullshark.SetLastCommitRound(round)
	n.dag.SetLastCommitRound(round)
	forgot := n.primary.ForgetHeld()
	n.holdOrdering.Store(false)
	slog.Info("Rejoined consensus", "partition", n.config.Partition, "round", round, "heldAndForgotten", forgot)
}

// HoldOrdering, called before Start, makes the node order nothing until
// Rejoin: a joining node with no checkpoint does not know where the network
// is, and ordering from round zero orders history whose batches every peer
// has retired, so the first group never arrives (#4405). Certificates still
// reach the DAG; the leaders above the round Rejoin names are ordered from
// the next certificate on.
func (n *Node) HoldOrdering() {
	n.holdOrdering.Store(true)
}

// OrderingHeld reports whether the node is waiting for Rejoin to order.
func (n *Node) OrderingHeld() bool {
	return n.holdOrdering.Load()
}

func (n *Node) LastCommitRound() types.Round {
	return n.bullshark.LastCommitRound()
}

// Checkpoint is this node's consensus position as Bullshark has it now. The
// service uses CheckpointAt, the position of the block it is producing.
func (n *Node) Checkpoint() *persist.Checkpoint {
	return n.CheckpointAt(0)
}

// Restore seeds the consensus position from a checkpoint, before Start: the
// primary participates from the checkpoint's round, Bullshark orders nothing
// at or below its last commit and knows what each author had committed, and
// the DAG accepts certificates up to the round after it without their
// parents until a tail is restored. The checkpoint's tail, if it has one,
// goes back into the DAG, less what lacks a parent (#4595), and
// the batch store, and the header this node last authored back into vote
// collection (#4448): a partition restarted as a whole has its parents in
// memory again and continues from the round it stopped at. Certificate
// catch-up covers the rounds between the checkpoint and the live frontier,
// up to DAGGCDepth. It fails, and the node must not start, if the header
// this node last authored is there but cannot be read (#4592). It does not
// hold the checkpoint's state: the caller calls StateAt once it has
// scheduled the committee that state names (#4593).
func (n *Node) Restore(cp *persist.Checkpoint) error {
	n.restoreCommittees(cp)
	n.primary.SetRound(cp.CurrentRound)
	n.bullshark.SetLastCommitRound(cp.LastCommitRound)
	for author, round := range cp.LastCommitted {
		n.bullshark.SetLastCommittedForAuthor(author, round)
	}
	n.bullshark.SetCommitted(cp.Committed)
	if n.dagStore != nil { // see CheckpointAt
		n.bullshark.SetDedupFloor(cp.LastCommitRound)
	}
	n.dag.SetLastCommitRound(cp.LastCommitRound)
	certs, batches, err := n.restoreTail(cp)
	if err != nil {
		return err
	}
	slog.Info("Restored consensus position", "partition", n.config.Partition,
		"round", n.primary.CurrentRound(), "lastCommit", cp.LastCommitRound, "block", cp.BlockIndex,
		"certificates", certs, "batches", batches)
	return nil
}

// PruneCommitted retires the batches a certificate names once this node has
// executed them: they leave every worker's active store for retention, and
// the DAG stops protecting them (invariant 3). Both, in that order, so a copy
// arriving later is cache and not stored as certified again (#4598).
func (n *Node) PruneCommitted(cert *types.Certificate, info worker.CommitInfo) {
	if cert == nil || cert.Header == nil {
		return
	}
	n.dag.MarkExecuted(cert)
	digests := make([]types.BatchDigest, 0, len(cert.Header.Payload))
	for _, e := range cert.Header.Payload {
		digests = append(digests, e.Digest)
	}
	for _, w := range n.workers {
		w.PruneCommitted(digests, info)
	}
}

// Metrics returns node metrics.
func (n *Node) Metrics() (txSubmitted, certsCommitted uint64) {
	return n.transactionsSubmitted.Load(), n.certificatesCommitted.Load()
}

// processBullshark processes certificates from the primary and orders them.
func (n *Node) processBullshark() {
	defer n.wg.Done()

	// A restored tail is ordered first, lowest round first, as the peers
	// that took these certificates in live ordered them (#4448).
	n.orderMu.Lock()
	replay := n.restored
	n.restored = nil
	n.orderMu.Unlock()
	if n.holdOrdering.Load() {
		replay = nil
	}
	for _, cert := range replay {
		if !n.order(cert) {
			return
		}
	}

	certs := n.primary.NewCertificates()
	for {
		select {
		case <-n.ctx.Done():
			return

		case cert, ok := <-certs:
			if !ok {
				return
			}
			if cert == nil || n.holdOrdering.Load() {
				continue
			}

			if !n.order(cert) {
				return
			}

			// Tell the DAG the commit round — it bounds collection on round
			// advance (#4595) — and collect once the depth is passed.
			lastCommit := n.bullshark.LastCommitRound()
			n.dag.GarbageCollect(lastCommit)
			if lastCommit > n.config.DAGGCDepth {
				n.committees.Prune(lastCommit - n.config.DAGGCDepth)
			}

		case <-n.limitRaised:
			if n.holdOrdering.Load() {
				continue
			}
			if !n.orderDeferred() {
				return
			}
		}
	}
}

// InsertGenesisForAll inserts genesis certificates for all validators.
// This is used for bootstrapping the DAG.
// Deprecated: Use InitGenesis instead for proper genesis initialization.
func (n *Node) InsertGenesisForAll(keys []ed25519.PrivateKey) error {
	n.mu.Lock()
	defer n.mu.Unlock()

	for i, key := range keys {
		pubKey := key.Public().(ed25519.PublicKey)

		// Create genesis header
		header := types.NewHeader(pubKey, 0, n.committees.At(0).Epoch, nil, nil)
		if err := header.Sign(key); err != nil {
			return fmt.Errorf("sign genesis header for validator %d: %w", i, err)
		}

		// Create certificate with signatures from all validators
		sigs := make([][]byte, len(keys))
		authors := make([]uint16, len(keys))
		headerDigest := header.Digest()

		for j, sigKey := range keys {
			sigs[j] = ed25519.Sign(sigKey, headerDigest[:])
			authors[j] = uint16(j)
		}

		cert := types.NewCertificate(header, sigs, authors)

		// Insert into DAG
		if err := n.dag.InsertGenesis(cert); err != nil {
			return fmt.Errorf("insert genesis cert for validator %d: %w", i, err)
		}
	}

	// Set primary to round 1 since genesis is done
	n.primary.SetRound(1)

	return nil
}

// InitGenesis initializes the DAG with genesis certificates from the given
// validators. Each validator provides a private key and stake. All validators
// sign all genesis certificates to establish initial consensus.
// After genesis, the node starts at round 1.
func (n *Node) InitGenesis(validators []genesis.ValidatorInfo) error {
	n.mu.Lock()
	defer n.mu.Unlock()

	// Initialize genesis
	result, err := genesis.InitGenesis(validators)
	if err != nil {
		return fmt.Errorf("init genesis: %w", err)
	}

	// Bootstrap the DAG with genesis certificates
	if err := genesis.BootstrapDAG(n.dag, result.Committee, result.GenesisCerts); err != nil {
		return fmt.Errorf("bootstrap DAG: %w", err)
	}

	// Update committee to match genesis committee
	if err := n.committees.Replace([]*types.Committee{result.Committee}); err != nil {
		return fmt.Errorf("genesis committee: %w", err)
	}

	// Set primary to round 1 since genesis is done
	n.primary.SetRound(result.InitialRound)

	slog.Info("Genesis initialized",
		"validators", len(validators),
		"epoch", result.Committee.Epoch,
		"initialRound", result.InitialRound)

	return nil
}

// WaitForRound waits until the node reaches the specified round.
// Returns an error if the context is canceled or timeout occurs.
func (n *Node) WaitForRound(ctx context.Context, round types.Round) error {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if n.CurrentRound() >= round {
				return nil
			}
		}
	}
}

// WaitForCommits waits until the node has committed at least count certificates.
// Returns an error if the context is canceled or timeout occurs.
func (n *Node) WaitForCommits(ctx context.Context, count uint64) error {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if n.certificatesCommitted.Load() >= count {
				return nil
			}
		}
	}
}

// perWorkerBytes splits a per-partition byte budget across workers.
//
// budget is the configured value (0 means use def). maxBatchBytes sets the
// floor: a worker that cannot hold at least two batches would evict what it
// just stored, so the floor wins over the split when there are many workers —
// deliberately trading the exactness of the partition budget for a store that
// still functions.
func perWorkerBytes(budget, def, numWorkers, maxBatchBytes int) int {
	if budget <= 0 {
		budget = def
	}
	if numWorkers < 1 {
		numWorkers = 1
	}
	if maxBatchBytes <= 0 {
		maxBatchBytes = worker.DefaultMaxBatchBytes
	}

	share := budget / numWorkers
	if floor := 2 * maxBatchBytes; share < floor {
		return floor
	}
	return share
}
