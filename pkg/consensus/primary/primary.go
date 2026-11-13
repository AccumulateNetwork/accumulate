// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

// Package primary implements the Primary component for DAG-based consensus.
// The Primary is responsible for creating headers that reference available batches,
// collecting votes from other validators, aggregating votes into certificates,
// and broadcasting certificates to build the DAG.
package primary

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"gitlab.com/accumulatenetwork/accumulate/pkg/consensus/dag"
	"gitlab.com/accumulatenetwork/accumulate/pkg/consensus/gossip"
	"gitlab.com/accumulatenetwork/accumulate/pkg/consensus/metrics"
	"gitlab.com/accumulatenetwork/accumulate/pkg/consensus/types"
	"gitlab.com/accumulatenetwork/accumulate/pkg/consensus/worker"
)

// Default configuration values.
const (
	// DefaultRoundAdvanceInterval is the default interval for checking round advancement.
	DefaultRoundAdvanceInterval = 50 * time.Millisecond

	// DefaultNewCertsChannelSize is the default buffer size for the new certificates channel.
	DefaultNewCertsChannelSize = 1000

	// DefaultMaxPendingHeaders is the maximum number of headers we track for vote collection.
	DefaultMaxPendingHeaders = 100

	// DefaultMinRoundInterval is the minimum time between round advancements.
	// This prevents consensus from advancing faster than the execution layer can handle.
	DefaultMinRoundInterval = 100 * time.Millisecond

	// VotesPerHeaderMultiplier is the multiplier for maximum votes per header.
	// Maximum votes = quorum_threshold × multiplier.
	// This provides spam protection while allowing a safety margin above the consensus threshold.
	// With 2x multiplier: for n=4 validators, quorum=3, max_votes=6
	VotesPerHeaderMultiplier = 2
)

// ErrPrimaryClosed is returned when operations are attempted on a closed primary.
var ErrPrimaryClosed = errors.New("primary is closed")

// ErrNotEnoughParents is returned when there aren't enough parent certificates.
var ErrNotEnoughParents = errors.New("not enough parent certificates")

// ErrInvalidVote is returned when a vote fails validation.
var ErrInvalidVote = errors.New("invalid vote")

// ErrInvalidHeader is returned when a header fails validation.
var ErrInvalidHeader = errors.New("invalid header")

// ErrInvalidCertificate is returned when a certificate fails validation.
var ErrInvalidCertificate = errors.New("invalid certificate")

// Config holds the configuration for a Primary.
type Config struct {
	// Partition is the network partition this primary operates on.
	Partition string

	// KeyPair is the ed25519 private key for this validator.
	KeyPair ed25519.PrivateKey

	// RoundAdvanceInterval is the interval for checking round advancement.
	// Defaults to DefaultRoundAdvanceInterval.
	RoundAdvanceInterval time.Duration

	// NewCertsChannelSize is the buffer size for the new certificates channel.
	// Defaults to DefaultNewCertsChannelSize.
	NewCertsChannelSize int

	// MinRoundInterval is the minimum time between round advancements.
	// This prevents consensus from racing ahead of the execution layer.
	// Defaults to DefaultMinRoundInterval.
	MinRoundInterval time.Duration

	// ExecutionLag reports how many committed leader groups the executor has
	// not yet executed; MaxExecutionLag is how many it may fall behind before
	// headers carry no batches and the workers refuse user work (consensus
	// spec, invariant 9). Zero means DefaultMaxExecutionLag. Nil ExecutionLag
	// disables the bound.
	ExecutionLag    func() int
	MaxExecutionLag int

	// MaxHeaderBytes bounds the batches one header carries, so a backlog
	// that built while the primary was not proposing (execution lag) is
	// metered back in over several headers instead of becoming one block
	// the executor takes many seconds over. Zero means
	// DefaultMaxHeaderBytes.
	MaxHeaderBytes int

	// MaxBlockBytes bounds the batches one block carries. A block executes
	// every validator's header over roundsPerBlock rounds, so each header's
	// budget is its share, MaxBlockBytes / (roundsPerBlock x validators),
	// capped by MaxHeaderBytes: N validators cannot each fill a header
	// (#4230). Zero means DefaultMaxBlockBytes.
	MaxBlockBytes int
}

// roundsPerBlock is the rounds of headers one committed leader group spans:
// Bullshark commits a leader every other round, and the leader's uncommitted
// causal history is its own round and the one before.
const roundsPerBlock = 2

// DefaultMaxBlockBytes is the bound on the batches one block carries, whatever
// the number of validators. It is a few block intervals of the executor's
// capacity: with eight validators each header gets 64 KiB, with four 128 KiB,
// and a single validator's header is still capped by DefaultMaxHeaderBytes.
const DefaultMaxBlockBytes = 1 << 20

// debugEnabled gates the construction of per-message log arguments -- hex
// digests and the like -- on the level, so a line that is not emitted costs
// nothing (#4231).
func debugEnabled() bool {
	return slog.Default().Enabled(context.Background(), slog.LevelDebug)
}

// DefaultMaxExecutionLag is the bound, in blocks, on how far execution may
// lag the DAG's commits before proposal stops carrying batches: a few seconds
// of traffic, not a buffer.
const DefaultMaxExecutionLag = 8

// DefaultMaxHeaderBytes is the bound on the batches one header carries. It is
// sized to about one block interval of the executor's capacity -- some 500
// transactions at ~250 bytes -- so a backlog of several blocks is spread over
// several headers and no single block takes many seconds to execute. A full
// default batch (500 KiB) is already ~2,000 transactions, seconds of
// execution; two of them per header was not a cap.
const DefaultMaxHeaderBytes = 256 << 10

// applyDefaults fills in default values for unset configuration fields.
func (c *Config) applyDefaults() {
	if c.MaxExecutionLag <= 0 {
		c.MaxExecutionLag = DefaultMaxExecutionLag
	}
	if c.MaxHeaderBytes <= 0 {
		c.MaxHeaderBytes = DefaultMaxHeaderBytes
	}
	if c.MaxBlockBytes <= 0 {
		c.MaxBlockBytes = DefaultMaxBlockBytes
	}
	if c.RoundAdvanceInterval <= 0 {
		c.RoundAdvanceInterval = DefaultRoundAdvanceInterval
	}
	if c.NewCertsChannelSize <= 0 {
		c.NewCertsChannelSize = DefaultNewCertsChannelSize
	}
	if c.MinRoundInterval <= 0 {
		c.MinRoundInterval = DefaultMinRoundInterval
	}
}

// Primary creates headers, collects votes, and produces certificates for DAG consensus.
// It implements the "header proposal" layer in the Narwhal/Bullshark architecture.
type Primary struct {
	// lagging is whether the last header carried no batches because execution
	// lagged consensus by more than the bound (consensus spec, invariant 9).
	lagging atomic.Bool
	config  Config
	gossip  *gossip.GossipLayer
	// broadcastHeader sends a header this primary authored to the network:
	// gossip's BroadcastHeader, or a test's. Nil without gossip.
	broadcastHeader func(context.Context, *types.Header) error
	dag             *dag.DAG
	workers         []*worker.Worker

	// committees is the committee of each round: a header, vote or
	// certificate is checked against the committee of its own round, and a
	// round's quorum is counted in it (#4593).
	committees *types.CommitteeSchedule

	// roundLimit, when set and reporting true, is the highest round this
	// primary may advance to, author or vote at: the rounds whose committee
	// it is sure of (Node.ReportExecuted).
	roundLimit func() (types.Round, bool)

	// Current round state (protected by roundMu)
	roundMu          sync.Mutex
	currentRound     types.Round
	lastRoundAdvance time.Time
	// roundHeldSince is when this process began holding a round it has not
	// advanced from (Start). recoverFromStall measures the stall from it
	// while lastRoundAdvance is zero, so a round restored at a restart
	// (SetRound, RestoreAuthored) is recovered too.
	roundHeldSince time.Time
	// stallLoggedAtStart is set once recoverFromStall has logged at Info
	// while lastRoundAdvance was zero; later such lines go to Debug, once
	// per process. Read and written under roundMu, like roundHeldSince.
	stallLoggedAtStart bool
	// seed is the round Node.Rejoin seeded this node at, if seeded: its
	// DAG holds nothing below it (catchUpRequests).
	seed   types.Round
	seeded bool

	// Vote collection and certificate tracking (protected by pendingMu)
	pendingMu sync.Mutex
	// Vote collection for our headers
	pendingVotes map[types.HeaderDigest][]*types.Vote
	// Our created headers (needed to build certificates)
	ourHeaders map[types.HeaderDigest]*types.Header
	// Certificates we've created
	ourCerts map[types.Round]*types.Certificate

	// Batches of ours already counted as certified, and the round they were
	// counted at, so a re-proposed batch is not counted twice (#4366; see
	// certified_own.go).
	certifiedMu        sync.Mutex
	certifiedBatches   map[types.BatchDigest]types.Round
	certifiedHighRound types.Round
	certifiedNextSweep types.Round
	// Set of headers we've already voted on (to avoid duplicate votes)
	// Maps header digest to the round it was for (enables round-based cleanup)
	votedHeaders map[types.HeaderDigest]types.Round
	sentVotes    map[types.HeaderDigest]*types.Vote

	// votedRounds is, per author and round, the header this primary voted
	// for (#4590). A validator signs one header per author and round, the
	// first it votes for (Narwhal 4.1): two headers from one author for one
	// round otherwise both reached a quorum of honest votes, and the
	// partition split on which certificate was real. The record is made
	// before the vote is signed and persisted through onVoted; a restarted
	// primary gets it back through RestoreVoted. Nil onVoted persists
	// nothing.
	votedRounds map[authorRound]types.HeaderDigest
	onVoted     func(author ed25519.PublicKey, round types.Round, digest types.HeaderDigest) error
	// votedFloor is the round below which votedRounds has been pruned, in
	// memory here or on disk by the checkpoints before a restart
	// (RestoreVotedFloor): no header below it is voted, as the record of
	// what was voted there is gone. A rejoin that lowers the round
	// (Node.Rejoin) otherwise reopened pruned rounds with no record. It
	// only rises.
	votedFloor types.Round

	// deferredPins records, per header whose vote is deferred, the batches
	// pinned in the workers on its behalf, and the round it was for so the
	// same round-based cleanup that drops votedHeaders releases these.
	//
	// Without it the pins leak, and a pin that is never released is a batch
	// that can never be evicted -- the memory bound failing open.
	deferredPins   map[types.HeaderDigest][]types.BatchDigest
	deferredRounds map[types.HeaderDigest]types.Round

	// deferred records what each deferred vote lacks, and retests carries
	// the headers whose last missing piece has landed back to the loop, so
	// the vote goes out then and not on the next rebroadcast (#4611).
	deferred *deferredVotes
	retests  chan *types.Header

	// Round-sync pacing (#4057)
	roundSyncMu       sync.Mutex
	lastRoundPull     time.Time
	lastRoundPush     time.Time
	lastStallRecovery time.Time
	lastStrandedWarn  time.Time

	// pendingCerts buffers certificates that cannot be inserted due to missing parents
	pendingCerts *PendingCertificates
	// lastReleaseScan paces the held-certificate release backstop; the round
	// loop's goroutine alone reads and writes it.
	lastReleaseScan time.Time

	// certSyncer handles requesting missing certificates from peers
	certSyncer *CertSyncer

	// verifications counts received certificates verified against the
	// committee (#4469)
	verifications atomic.Uint64

	// headerSeen is, per committee member, the highest round it has been seen
	// to author a header at (RoundStatus.Authors; #4512).
	seenMu     sync.Mutex
	headerSeen map[string]seenAt

	// Channel to signal new certificates (for Bullshark)
	newCerts   chan *types.Certificate
	newCertsMu sync.Mutex

	// Missing-batch pull for the vote-time availability gate (#4159): the
	// Node wires onMissingBatch to a peer fetch; missingBatchAsked
	// deduplicates asks per digest so the 1s header rebroadcast does not
	// re-fetch on every re-receipt.
	missingBatchMu    sync.Mutex
	missingBatchAsked map[types.BatchDigest]time.Time
	onMissingBatch    func(types.BatchDigest)

	// requestParents asks for certificates a header names that we do not
	// hold. It is the certificate syncer's RequestMissing in production and
	// a recorder in tests; nil means no syncer, as in a unit test that never
	// starts one (#4182).
	requestParents func([]types.CertificateDigest)

	// lastAuthoredRound is the highest round this primary has EVER authored
	// a header for, valid only when hasAuthored is true (guarded by
	// pendingMu). An author must never author one round twice: the resulting
	// second certificate is self-equivocation, which splits the network on
	// which version is real (#4159 stall #3). hasAuthored exists because
	// round 0 is a REAL authored round in the production genesis flow —
	// initializing the watermark to zero silently vetoed the very first
	// header and wedged fresh networks at round 0 (consim missed it: its
	// genesis pre-seeds certificates instead of authoring them).
	hasAuthored       bool
	lastAuthoredRound types.Round

	// onAuthored persists a header this primary authored before any peer
	// sees it (#4448): a restarted node must rebroadcast that header, never
	// author another for its round. Nil means nothing is persisted.
	onAuthored func(*types.Header) error

	// Lifecycle management
	// lifecycleMu guards ctx/cancel: Start runs in a goroutine spawned by
	// Node.Start, so an early Stop raced the write (caught by -race once the
	// root package finally ran under it, #4116).
	lifecycleMu sync.Mutex
	ctx         context.Context
	cancel      context.CancelFunc
	wg          sync.WaitGroup
	// wgMu orders every wg.Add against Stop closing admission. Stop sets closed
	// under it before wg.Wait, and spawn checks closed under it before wg.Add,
	// so no Add can race with, or follow, the Wait (#4640, #4616).
	wgMu   sync.Mutex
	closed atomic.Bool

	// Metrics
	headersCreated      atomic.Uint64
	certificatesCreated atomic.Uint64
	votesReceived       atomic.Uint64
	votesSent           atomic.Uint64
}

// parentQuorum reports whether authors carry a stake quorum of the committee
// of round (#4591): the rule a header's parents of the round before must
// meet, for the headers this primary votes for, the certificates its DAG
// takes in and the headers it builds. round is the parents' round.
func (p *Primary) parentQuorum(round types.Round, authors []ed25519.PublicKey) bool {
	committee := p.committeeAt(round)
	var stake uint64
	for _, a := range authors {
		stake += committee.StakeOf(a)
	}
	return committee.HasQuorum(stake)
}

// authorRound keys votedRounds.
type authorRound struct {
	author string
	round  types.Round
}

// DefaultPendingCertsGCDepth is the gc_depth for sizing the pending certificates buffer.
const DefaultPendingCertsGCDepth = 10

// New creates a new Primary with the given configuration.
// SetExecutionLagSource wires the bound on execution lag after construction:
// lag reports committed-but-unexecuted leader groups, max is the bound in
// blocks (zero for the default).
func (p *Primary) SetExecutionLagSource(lag func() int, max int) {
	p.config.ExecutionLag = lag
	if max > 0 {
		p.config.MaxExecutionLag = max
	}
}

// executionLagging decides, once per header, whether the executor is more
// than MaxExecutionLag blocks behind the DAG's commits. Reported and logged
// on transition; the workers are told so they refuse user work meanwhile.
func (p *Primary) executionLagging() bool {
	if p.config.ExecutionLag == nil {
		return false
	}
	lag := p.config.ExecutionLag()
	metrics.ExecutionLagBlocks.WithLabelValues(p.config.Partition).Set(float64(lag))
	on := lag > p.config.MaxExecutionLag
	if p.lagging.Swap(on) != on {
		if on {
			metrics.ExecutionLagging.WithLabelValues(p.config.Partition).Set(1)
			slog.Warn("Execution lags consensus: proposing headers without batches until it catches up",
				"lag", lag, "max", p.config.MaxExecutionLag, "partition", p.config.Partition)
		} else {
			metrics.ExecutionLagging.WithLabelValues(p.config.Partition).Set(0)
			slog.Info("Execution has caught up: proposing batches again",
				"lag", lag, "max", p.config.MaxExecutionLag, "partition", p.config.Partition)
		}
		for _, w := range p.workers {
			w.SetExecutionLagging(on)
		}
	}
	return on
}

func New(config Config, committee *types.Committee, g *gossip.GossipLayer, d *dag.DAG, workers []*worker.Worker) *Primary {
	config.applyDefaults()

	// Calculate pending certs buffer size: gc_depth × committee_size × 2
	pendingCertsMaxSize := DefaultPendingCertsGCDepth * committee.Len() * 2
	pendingCerts := NewPendingCertificates(pendingCertsMaxSize)

	p := &Primary{
		config:         config,
		committees:     types.NewCommitteeSchedule(committee),
		gossip:         g,
		dag:            d,
		workers:        workers,
		currentRound:   0,
		pendingVotes:   make(map[types.HeaderDigest][]*types.Vote),
		ourHeaders:     make(map[types.HeaderDigest]*types.Header),
		ourCerts:       make(map[types.Round]*types.Certificate),
		votedHeaders:   make(map[types.HeaderDigest]types.Round),
		deferredPins:   make(map[types.HeaderDigest][]types.BatchDigest),
		deferredRounds: make(map[types.HeaderDigest]types.Round),
		sentVotes:      make(map[types.HeaderDigest]*types.Vote),
		votedRounds:    make(map[authorRound]types.HeaderDigest),
		pendingCerts:   pendingCerts,
		newCerts:       make(chan *types.Certificate, config.NewCertsChannelSize),
		deferred:       newDeferredVotes(),
		retests:        make(chan *types.Header, 256),
	}
	for _, w := range workers {
		w.SetOnStored(p.BatchStored)
	}
	d.SetParentQuorum(p.parentQuorum)

	// Initialize CertSyncer if gossip is available
	if g != nil {
		p.broadcastHeader = g.BroadcastHeader
		syncerConfig := CertSyncerConfig{
			PublicKey: config.KeyPair.Public().(ed25519.PublicKey),
			Partition: config.Partition,
		}
		p.certSyncer = NewCertSyncer(syncerConfig, d, g, pendingCerts)
		// Set callback to process received certificates
		p.certSyncer.SetCertReceivedCallback(func(cert *types.Certificate) CertOutcome {
			return p.receiveCertificate(cert, false)
		})
		p.requestParents = p.certSyncer.RequestMissing
	}

	return p
}

// Start begins the primary's main loop, processing headers, votes, and certificates.
// This method blocks until the context is canceled or Close is called.
func (p *Primary) Start(ctx context.Context) error {
	if p.closed.Load() {
		return ErrPrimaryClosed
	}

	p.lifecycleMu.Lock()
	p.ctx, p.cancel = context.WithCancel(ctx)
	p.lifecycleMu.Unlock()

	// Start CertSyncer if available
	if p.certSyncer != nil {
		if err := p.certSyncer.Start(ctx); err != nil {
			return fmt.Errorf("start cert syncer: %w", err)
		}
	}

	// Subscribe to gossip channels (if gossip layer is available)
	var headers <-chan *types.Header
	var votes <-chan *types.Vote
	var certs <-chan *types.Certificate

	if p.gossip != nil {
		headers = p.gossip.SubscribeHeaders()
		votes = p.gossip.SubscribeVotes()
		certs = p.gossip.SubscribeCertificates()
	}

	// Round advancement ticker
	ticker := time.NewTicker(p.config.RoundAdvanceInterval)
	defer ticker.Stop()

	// Pacing for header rebroadcast — see the ticker case below.
	var lastRebroadcast time.Time

	// Get current round/epoch for logging (thread-safe)
	p.roundMu.Lock()
	startRound := p.currentRound
	p.roundHeldSince = time.Now()
	p.roundMu.Unlock()
	startEpoch := p.committeeAt(startRound).Epoch

	slog.Info("Primary started",
		"partition", p.config.Partition,
		"epoch", startEpoch,
		"round", startRound)

	// A header restored with this primary's own vote (RestoreAuthored)
	// waits for votes; where that vote alone is a quorum -- a committee of
	// one -- no vote will ever come, so certify it now, as authoring does.
	// The certificate is of the header and vote the node already signed;
	// in a larger committee one vote is no quorum and nothing happens.
	p.certifyRestoredHeaders()

	// Try to create initial header if we can
	p.tryCreateAndBroadcastHeader()

	for {
		select {
		case <-p.ctx.Done():
			return p.ctx.Err()

		// The gossip channels carry what the topic validators accepted:
		// authored and signed by a member of the committee of its epoch
		// (#4596). The handlers do not verify those signatures again.
		case header := <-headers:
			if header != nil {
				p.handleHeader(header, true)
			}

		case vote := <-votes:
			if vote != nil {
				p.handleVote(vote, true)
			}

		case cert := <-certs:
			if cert != nil {
				p.receiveCertificate(cert, true)
			}

		case header := <-p.retests:
			p.handleHeader(header, true)

		case <-ticker.C:
			p.tryAdvanceRound()
			// Periodically prune old pending certificates
			p.prunePendingCerts()
			// Re-broadcast pending headers that haven't achieved quorum.
			// This is a recovery mechanism for lost deliveries, so pace it
			// at 1s rather than the ticker's 50ms: every rebroadcast makes
			// every validator that already voted resend its vote, and at
			// ticker frequency that vote storm trips the per-peer rate
			// limiter and permanently stalls large committees (#4054).
			if time.Since(lastRebroadcast) >= time.Second {
				lastRebroadcast = time.Now()
				p.rebroadcastPendingHeaders()
				p.pruneDeferredVotes()
			}
			// Recover from a silent stall (#4057): after an outage all
			// validators can end up with their OWN header certified but
			// missing each other's certificates — nothing is pending (so
			// nothing rebroadcasts), the round cannot advance (no quorum
			// of certificates), and with no traffic nothing triggers
			// round sync. Re-share the current round's certificates and
			// pull for what we are missing.
			p.recoverFromStall()
		}
	}
}

// spawn runs fn on a goroutine that Stop waits for. It starts nothing and
// returns false once Stop has closed admission, so the Start loop (which is not
// tracked by wg and can still run a handler after Stop cancels) can never call
// wg.Add concurrently with, or after, Stop's wg.Wait.
func (p *Primary) spawn(fn func()) bool {
	p.wgMu.Lock()
	if p.closed.Load() {
		p.wgMu.Unlock()
		return false
	}
	p.wg.Add(1)
	p.wgMu.Unlock()
	go func() {
		defer p.wg.Done()
		fn()
	}()
	return true
}

// Stop stops the primary gracefully.
func (p *Primary) Stop() {
	// Close admission under wgMu: any spawn that already did its wg.Add is
	// ordered before this and is waited for below; any later spawn sees closed
	// and starts nothing.
	p.wgMu.Lock()
	already := p.closed.Swap(true)
	p.wgMu.Unlock()
	if already {
		return // Already closed
	}

	// Stop CertSyncer first
	if p.certSyncer != nil {
		p.certSyncer.Stop()
	}

	p.lifecycleMu.Lock()
	cancel := p.cancel
	p.lifecycleMu.Unlock()
	if cancel != nil {
		cancel()
	}

	// Wait for goroutines to finish
	p.wg.Wait()

	// Close the new certs channel with lock
	p.newCertsMu.Lock()
	close(p.newCerts)
	p.newCertsMu.Unlock()

	slog.Info("Primary stopped",
		"partition", p.config.Partition,
		"headersCreated", p.headersCreated.Load(),
		"certificatesCreated", p.certificatesCreated.Load())
}

// CurrentRound returns the current consensus round.
func (p *Primary) CurrentRound() types.Round {
	p.roundMu.Lock()
	defer p.roundMu.Unlock()
	return p.currentRound
}

// CurrentEpoch returns the epoch of the committee of the current round.
func (p *Primary) CurrentEpoch() uint64 {
	return p.committeeAt(p.CurrentRound()).Epoch
}

// committeeAt is the committee of a round.
func (p *Primary) committeeAt(round types.Round) *types.Committee {
	return p.committees.At(round)
}

// SetRoundLimit wires the highest round this primary may advance to, author
// or vote at; limit reports false while there is none.
func (p *Primary) SetRoundLimit(limit func() (types.Round, bool)) {
	p.roundLimit = limit
}

// beyondLimit is whether round is above the round limit.
func (p *Primary) beyondLimit(round types.Round) bool {
	if p.roundLimit == nil {
		return false
	}
	limit, ok := p.roundLimit()
	return ok && round > limit
}

// NewCertificates returns a channel that receives new certificates.
// This is used by Bullshark to process committed certificates.
func (p *Primary) NewCertificates() <-chan *types.Certificate {
	return p.newCerts
}

// Metrics returns the primary's metrics.
func (p *Primary) Metrics() (headersCreated, certificatesCreated, votesReceived, votesSent uint64) {
	return p.headersCreated.Load(), p.certificatesCreated.Load(),
		p.votesReceived.Load(), p.votesSent.Load()
}

// PublicKey returns the validator's public key.
func (p *Primary) PublicKey() ed25519.PublicKey {
	return p.config.KeyPair.Public().(ed25519.PublicKey)
}

// tryCreateAndBroadcastHeader attempts to create a header for the current round
// and broadcast it for vote collection.
func (p *Primary) tryCreateAndBroadcastHeader() {
	// Wait for additional parent certificates before creating header.
	// This helps ensure late-arriving certificates are included as parents,
	// which is critical for commit rate: if a leader's certificate isn't
	// referenced by any header, it can never be committed.
	p.waitForAllParents()

	// Get current round (needs roundMu)
	p.roundMu.Lock()
	currentRound := p.currentRound
	p.roundMu.Unlock()
	// A round above the limit may belong to a committee this node has not
	// executed the change to yet; its header would carry the wrong epoch.
	if p.beyondLimit(currentRound) {
		return
	}
	currentEpoch := p.committeeAt(currentRound).Epoch

	// Check pending state and create header (needs pendingMu)
	p.pendingMu.Lock()

	// NEVER author the same round twice (#4159 stall #3). The old guard
	// scanned ourHeaders only — but certification DELETES the header, so a
	// second round-advance goroutine racing through here after the first
	// header certified re-authored the SAME round. The second certificate is
	// self-equivocation: peers keep whichever version arrived first, each
	// side permanently rejects the other, and every later certificate
	// referencing the losing version can never insert on the other side —
	// certificate dissemination deadlocks and the round freezes network-wide
	// (observed as 10 equivocation rejections and a total freeze at round
	// ~206 / DN 529). A monotone watermark makes re-authoring structurally
	// impossible; the ourHeaders scan stays as the pre-certification check.
	if p.hasAuthored && currentRound <= p.lastAuthoredRound {
		p.pendingMu.Unlock()
		return
	}
	for _, h := range p.ourHeaders {
		if h.Round == currentRound {
			p.pendingMu.Unlock()
			return // Already have a header for this round
		}
	}

	// Create header (needs roundMu for createHeaderLocked, but we already have the round)
	header, err := p.createHeaderLockedWithRound(currentRound, currentEpoch)
	if err != nil {
		p.pendingMu.Unlock()
		slog.Debug("Cannot create header",
			"partition", p.config.Partition,
			"error", err,
			"round", currentRound)
		return
	}

	// The round is claimed here, before the header is persisted: the
	// watermark is what a second attempt at the round sees while the
	// persist runs below with no lock held. It stays claimed if the persist
	// fails — the round is burnt, never authored again.
	p.hasAuthored = true
	p.lastAuthoredRound = currentRound
	p.headersCreated.Add(1)
	metrics.HeadersCreatedTotal.WithLabelValues(p.config.Partition).Inc()
	p.pendingMu.Unlock()

	// Durable before anyone can see it: a crash after the broadcast must
	// not let the restarted node author this round again (#4448), so the
	// header is persisted and synced before it is broadcast (#4592). No
	// primary lock is held meanwhile — the sync is two device flushes, and
	// votes, certificates and the round go on — and the header is not yet
	// in ourHeaders, so the rebroadcast path cannot send it before it is
	// durable.
	if p.onAuthored != nil {
		if err := p.onAuthored(header); err != nil {
			p.pendingMu.Lock()
			p.requeueHeaderBatches(header)
			p.pendingMu.Unlock()
			slog.Error("Cannot persist authored header; not broadcasting it",
				"partition", p.config.Partition, "round", currentRound, "error", err)
			return
		}
	}

	// Store for vote collection
	digest := header.Digest()
	p.pendingMu.Lock()
	p.ourHeaders[digest] = header
	p.pendingVotes[digest] = nil

	if debugEnabled() {
		slog.Debug("Created header",
			"digest", digest.String(),
			"round", header.Round,
			"payload", len(header.Payload),
			"parents", len(header.Parents))
	}

	// Add our own vote (self-vote)
	pubKey := p.config.KeyPair.Public().(ed25519.PublicKey)
	selfVote := types.NewVote(digest, header.Round, header.Epoch, pubKey)
	if err := selfVote.Sign(p.config.KeyPair); err != nil {
		slog.Warn("Failed to sign self-vote", "error", err)
	} else {
		p.pendingVotes[digest] = append(p.pendingVotes[digest], selfVote)
		p.votesSent.Add(1)
		metrics.VotesSentTotal.WithLabelValues(p.config.Partition).Inc()

		// Check if we already have quorum (possible in single-node case)
		p.tryCreateCertificateLocked(digest)
	}

	p.pendingMu.Unlock()

	// Broadcast header (outside lock)
	p.spawn(func() {

		// Check if context is cancelled
		if p.ctx != nil {
			select {
			case <-p.ctx.Done():
				return
			default:
			}
		}
		if p.broadcastHeader == nil {
			return
		}
		if err := p.broadcastHeader(p.ctx, header); err != nil {
			slog.Warn("Failed to broadcast header",
				"error", err,
				"digest", digest.String())
		}
	})
}

// cleanupOldHeaders removes headers, votes, and certificates for old rounds.
// cleanupOldHeaders drops per-header state that has aged past the certificate
// cutoff. It returns the headers whose pins the caller must release: the pins
// cannot be released here because pendingMu is held and a Go mutex is not
// reentrant.
func (p *Primary) cleanupOldHeaders() {
	p.releaseExpiredPins(p.cleanupOldHeadersLocked())
}

func (p *Primary) cleanupOldHeadersLocked() (expired []types.HeaderDigest) {
	// Get current round
	p.roundMu.Lock()
	currentRound := p.currentRound
	p.roundMu.Unlock()

	// Headers/votes only needed for active vote collection (2 rounds)
	headerCutoff := currentRound
	if headerCutoff > 2 {
		headerCutoff = currentRound - 2
	} else {
		headerCutoff = 0
	}

	// Certs and voted headers can be kept longer (10 rounds)
	certCutoff := currentRound
	if certCutoff > 10 {
		certCutoff = currentRound - 10
	} else {
		certCutoff = 0
	}

	// Clean pending state
	p.pendingMu.Lock()
	defer p.pendingMu.Unlock()

	// Clean pending headers and votes (short retention). A header that never
	// became a certificate carries batches that were consumed from the workers
	// when it was built; discarding it without requeuing them silently loses
	// every transaction inside. Run 20260820T063739Z: roughly half of all
	// anchor-signature submissions vanished this way — the DN's pending-anchor
	// backlog grew without bound and healing's bounded re-drive became the
	// only working delivery path. ourCerts is retained five times longer than
	// ourHeaders, so it is a reliable certified-or-not signal at this cutoff.
	for digest, header := range p.ourHeaders {
		if header.Round < headerCutoff {
			if _, certified := p.ourCerts[header.Round]; !certified {
				p.requeueHeaderBatches(header)
			}
			delete(p.ourHeaders, digest)
			delete(p.pendingVotes, digest)
		}
	}

	// Clean old certificates we created (longer retention)
	for round := range p.ourCerts {
		if round < certCutoff {
			delete(p.ourCerts, round)
		}
	}

	// Clean old voted headers by round (longer retention). sentVotes is
	// written with votedHeaders and only ever read behind a votedHeaders hit
	// (vote_handler.go), so it must be dropped here too — otherwise it is an
	// unbounded map that grows with uptime x round rate, per partition.
	for digest, round := range p.votedHeaders {
		if round < certCutoff {
			delete(p.votedHeaders, digest)
			delete(p.sentVotes, digest)
		}
	}
	for key := range p.votedRounds {
		if key.round < certCutoff {
			delete(p.votedRounds, key)
		}
	}
	if certCutoff > p.votedFloor {
		p.votedFloor = certCutoff
	}

	// A header old enough to be dropped is never going to be voted on, so
	// release whatever it was holding.  This is the path that bounds the pin
	// set when a header is abandoned rather than voted.
	//
	// COLLECTED HERE, RELEASED BY THE CALLER, because pendingMu is already
	// held and a Go mutex is not reentrant: calling releasePins from inside
	// this loop deadlocks the primary on its own cleanup, permanently, and the
	// partition stops advancing rounds while every other surface looks alive.
	// That is what wedged BVN2 in soaks 20260903T035139Z and 20260903T042628Z,
	// and what consim's TestSkewedLoad catches in 18 seconds.
	for digest, round := range p.deferredRounds {
		if round < certCutoff {
			expired = append(expired, digest)
		}
	}
	return expired
}

// releaseExpiredPins drops the pins of headers that aged out. Separate from
// the cleanup that finds them so no lock is held across it.
func (p *Primary) releaseExpiredPins(expired []types.HeaderDigest) {
	for _, digest := range expired {
		p.releasePins(digest)
	}
}

// pinHeaderBatches keeps every batch a deferred header names, so eviction
// cannot take the ones this node already holds while it waits for the one it
// does not.
//
// That is the failure this exists for: a header names several batches, one is
// missing, the vote defers -- and the rest stay evictable even though they are
// needed the moment the missing one lands.  Under load they were evicted
// during the wait, so the next rebroadcast found a different batch missing and
// deferred again.
//
// Idempotent per header. The vote gate re-runs on every rebroadcast, and
// pinning again each time would count the same requirement repeatedly and
// never release.
func (p *Primary) pinHeaderBatches(headerDigest types.HeaderDigest, header *types.Header) {
	p.pendingMu.Lock()
	if _, already := p.deferredPins[headerDigest]; already {
		p.pendingMu.Unlock()
		return
	}
	digests := make([]types.BatchDigest, 0, len(header.Payload))
	for _, entry := range header.Payload {
		digests = append(digests, entry.Digest)
	}
	p.deferredPins[headerDigest] = digests
	p.deferredRounds[headerDigest] = header.Round
	p.pendingMu.Unlock()

	for _, w := range p.workers {
		w.PinBatches(digests)
	}
}

// nameHeaderBatches marks the batches a header names on every worker, so
// eviction takes batches no header names first, and returns the batches no
// worker holds, in the header's order. A gossiped batch is routed to one
// local worker by digest, not by the worker id the payload entry carries, so
// a batch is missing only if every worker says so (#4159).
func (p *Primary) nameHeaderBatches(header *types.Header) (missing []types.BatchDigest) {
	digests := make([]types.BatchDigest, 0, len(header.Payload))
	for _, entry := range header.Payload {
		digests = append(digests, entry.Digest)
	}
	held := make(map[types.BatchDigest]bool, len(digests))
	for _, w := range p.workers {
		notHere := make(map[types.BatchDigest]bool, len(digests))
		for _, d := range w.NameBatches(digests) {
			notHere[d] = true
		}
		for _, d := range digests {
			if !notHere[d] {
				held[d] = true
			}
		}
	}
	for _, d := range digests {
		if !held[d] {
			missing = append(missing, d)
		}
	}
	return missing
}

// releasePins drops the pins a header took: it was voted on, or it aged out.
func (p *Primary) releasePins(headerDigest types.HeaderDigest) {
	p.pendingMu.Lock()
	digests, ok := p.deferredPins[headerDigest]
	delete(p.deferredPins, headerDigest)
	delete(p.deferredRounds, headerDigest)
	p.pendingMu.Unlock()
	if !ok {
		return
	}
	for _, w := range p.workers {
		w.UnpinBatches(digests)
	}
}

// requeueHeaderBatches returns a discarded header's batches to their workers
// so the next header this node authors carries them again.
func (p *Primary) requeueHeaderBatches(header *types.Header) {
	for _, entry := range header.Payload {
		for _, w := range p.workers {
			if w.ID() == entry.Worker {
				w.RequeueBatches([]types.BatchDigest{entry.Digest})
				break
			}
		}
	}
}

// signalNewCertificate sends a certificate to the newCerts channel (non-blocking).
func (p *Primary) signalNewCertificate(cert *types.Certificate) {
	// A vote deferred for this certificate as a parent can go out now (#4611).
	p.retest(p.deferred.parentArrived(cert.Digest()))

	p.newCertsMu.Lock()
	defer p.newCertsMu.Unlock()

	if p.closed.Load() {
		return // Don't send on closed channel
	}

	select {
	case p.newCerts <- cert:
	default:
		slog.Warn("New certificates channel full, dropping notification",
			"digest", cert.Digest().String())
	}
}

// rebroadcastPendingHeaders re-broadcasts headers that haven't achieved quorum.
// This helps with mesh formation issues where initial broadcasts may be lost.
func (p *Primary) rebroadcastPendingHeaders() {
	if p.broadcastHeader == nil {
		return
	}

	p.roundMu.Lock()
	currentRound := p.currentRound
	p.roundMu.Unlock()

	p.pendingMu.Lock()
	// Collect headers that need rebroadcast (those without certificates yet)
	var toRebroadcast []*types.Header
	for digest, header := range p.ourHeaders {
		// Voters accept rounds no older than their current round minus one, so
		// a header two or more rounds behind can never gather votes — drop it
		// here rather than spam the network with it (cleanupOldHeaders only
		// runs when the round advances, which it may not during a stall).
		// Same rule as cleanupOldHeaders: a header that never certified still
		// holds consumed batches — requeue them or their transactions are lost.
		if header.Round+1 < currentRound {
			if _, certified := p.ourCerts[header.Round]; !certified {
				p.requeueHeaderBatches(header)
			}
			delete(p.ourHeaders, digest)
			delete(p.pendingVotes, digest)
			continue
		}
		// Only rebroadcast if we don't have a certificate for this round yet
		if _, hasCert := p.ourCerts[header.Round]; !hasCert {
			toRebroadcast = append(toRebroadcast, header)
		}
	}
	p.pendingMu.Unlock()

	// Rebroadcast outside the lock
	for _, header := range toRebroadcast {
		h := header
		p.spawn(func() {

			// Check if context is cancelled
			if p.ctx != nil {
				select {
				case <-p.ctx.Done():
					return
				default:
				}
			}
			if err := p.broadcastHeader(p.ctx, h); err != nil {
				slog.Debug("Failed to rebroadcast header",
					"error", err,
					"digest", h.Digest().String())
			}
		})
	}
}

// recoverFromStall re-shares the current round's certificates and requests
// the ones we are missing when the round has not advanced for a while. Paced
// internally; a no-op while consensus is healthy.
func (p *Primary) recoverFromStall() {
	p.roundMu.Lock()
	current := p.currentRound
	// A round restored at a restart was never advanced in this process, so
	// lastRoundAdvance is zero; measured from it alone, a whole restart that
	// stopped with each validator holding only its own certificate of the
	// round never recovered.
	since := p.lastRoundAdvance
	if since.IsZero() {
		since = p.roundHeldSince
	}
	stalled := !since.IsZero() && time.Since(since) > 5*time.Second
	// Before any round has advanced the stall is expected at launch and
	// during a join: Info the first time, Debug after.
	quiet := false
	if stalled && p.lastRoundAdvance.IsZero() {
		quiet = p.stallLoggedAtStart
		p.stallLoggedAtStart = true
	}
	p.roundMu.Unlock()
	if !stalled {
		return
	}

	p.roundSyncMu.Lock()
	if time.Since(p.lastStallRecovery) < 2*time.Second {
		p.roundSyncMu.Unlock()
		return
	}
	p.lastStallRecovery = time.Now()
	p.roundSyncMu.Unlock()

	// Re-share every certificate we hold for the current and previous round
	// so peers that missed the one-shot broadcast can assemble quorum
	var shared int
	if p.gossip != nil {
		start := current
		if start > 0 {
			start--
		}
		for r := start; r <= current; r++ {
			for _, cert := range p.dag.GetRound(r) {
				cert := cert
				p.spawn(func() {
					if err := p.gossip.BroadcastCertificate(p.ctx, cert); err != nil {
						slog.Debug("Failed to re-share certificate", "error", err)
					}
				})
				shared++
			}
		}
	}

	// And pull whatever we are missing around the current round
	if p.certSyncer != nil {
		rounds := []types.Round{current, current + 1}
		if current > 0 {
			rounds = append([]types.Round{current - 1}, rounds...)
		}
		p.certSyncer.RequestRounds(rounds)
	}

	level := slog.LevelInfo
	if quiet {
		level = slog.LevelDebug
	}
	slog.Log(p.ctx, level, "Consensus stalled - re-sharing certificates",
		"partition", p.config.Partition,
		"round", current,
		"shared", shared)
}
