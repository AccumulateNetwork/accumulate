// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package join

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/bootstrap/anchorsrc"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/bootstrap/nodestate"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/bootstrap/pull"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/pkg/api/v3"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// How a scriptPeer answers its partition's ledger.
const (
	serves = iota
	joins
	joinsNamingNoBlock
	timesOut
)

// scriptPeer is a named peer whose answer a test changes between rounds.
type scriptPeer struct {
	pull.Source
	name  string
	block uint64
	mode  int
}

func (p *scriptPeer) String() string { return "peer " + p.name }

func (p *scriptPeer) QueryAccount(_ context.Context, u *url.URL, _ *api.DefaultQuery) (*api.AccountRecord, error) {
	switch p.mode {
	case joins:
		return nil, nodestate.RefuseJoiningAt("BVN0", p.block)
	case joinsNamingNoBlock:
		return nil, nodestate.RefuseJoining("BVN0")
	case timesOut:
		return nil, errors.UnknownError.WithFormat("read %v: %w", u, context.DeadlineExceeded)
	}
	return &api.AccountRecord{Account: &protocol.SystemLedger{Url: u, Index: p.block}}, nil
}

// scriptPeers is the partition's discovery: the peers it lists, or, gone,
// none but this node.
type scriptPeers struct {
	noValidators
	peers []*scriptPeer
	gone  bool
}

func (p *scriptPeers) For(context.Context, *url.URL) ([]pull.Source, *url.URL, error) {
	if p.gone {
		return nil, nil, errors.NotReady.With("no peer other than this node serves BVN0; this node cannot pull its state")
	}
	out := make([]pull.Source, len(p.peers))
	for i, q := range p.peers {
		out[i] = q
	}
	return out, protocol.PartitionUrl("BVN0"), nil
}

func (*scriptPeers) Querier(*url.URL) api.Querier { return nil }

func soleOn(t *testing.T, peers *scriptPeers) (*PulledState, *database.Database) {
	t.Helper()
	db, keys := soleStore(t, 1)
	return stateOn(t, db, keyHashOf(keys[0]), peers), db
}

const farAhead = soleBlock + ResumeSlack + 100

// TestASoleValidatorsClaimStandsUntilThatPeerAnswersWithinSlack: a claim of a
// state ahead of a sole validator's own is per peer and lasts for the
// process: a timeout, the peer leaving discovery, or another peer's answer
// does not end it. Only that peer naming a block within the slack does,
// served or joining. Nothing is written: a restart clears it.
func TestASoleValidatorsClaimStandsUntilThatPeerAnswersWithinSlack(t *testing.T) {
	t.Run("ahead, then a timeout, then gone from discovery", func(t *testing.T) {
		a := &scriptPeer{name: "a", block: farAhead}
		peers := &scriptPeers{peers: []*scriptPeer{a}}
		s, db := soleOn(t, peers)
		for i := 0; i < 3; i++ {
			require.False(t, resumesAfterARound(t, s), "round %d", i)
		}
		a.mode = timesOut
		require.False(t, resumesAfterARound(t, s), "a timed-out read ended the claim")
		peers.gone = true
		require.False(t, resumesAfterARound(t, s), "the peer leaving discovery ended the claim")
		require.Zero(t, pullStarted(t, db))

		// A restart is the operator's override: nothing was written.
		next := stateOn(t, db, s.selfKey, &scriptPeers{gone: true})
		require.True(t, resumesAfterARound(t, next), "a restart with no peer did not resume")
		require.Zero(t, pullStarted(t, db))
	})

	t.Run("joining ahead, then the same peer within the slack", func(t *testing.T) {
		a := &scriptPeer{name: "a", block: farAhead, mode: joins}
		peers := &scriptPeers{peers: []*scriptPeer{a}}
		s, db := soleOn(t, peers)
		require.False(t, resumesAfterARound(t, s), "a joining peer's claim did not hold")
		a.block = soleBlock
		require.True(t, resumesAfterARound(t, s), "the peer answering within the slack did not end its claim")
		require.Zero(t, pullStarted(t, db))
	})

	t.Run("served ahead, then the same peer served within the slack", func(t *testing.T) {
		a := &scriptPeer{name: "a", block: farAhead}
		s, db := soleOn(t, &scriptPeers{peers: []*scriptPeer{a}})
		require.False(t, resumesAfterARound(t, s))
		a.block = soleBlock + ResumeSlack
		require.True(t, resumesAfterARound(t, s))
		require.Zero(t, pullStarted(t, db))
	})

	t.Run("another peer within the slack does not end the claim", func(t *testing.T) {
		a := &scriptPeer{name: "a", block: farAhead}
		b := &scriptPeer{name: "b", block: soleBlock}
		peers := &scriptPeers{peers: []*scriptPeer{a, b}}
		s, db := soleOn(t, peers)
		require.False(t, resumesAfterARound(t, s))
		a.mode = timesOut
		require.False(t, resumesAfterARound(t, s), "b's answer ended a's claim")
		peers.peers = []*scriptPeer{b}
		require.False(t, resumesAfterARound(t, s), "b's answer ended a's claim once a left")
		require.Zero(t, pullStarted(t, db))
	})

	t.Run("a joining reply that names no block does not end the claim", func(t *testing.T) {
		a := &scriptPeer{name: "a", block: farAhead}
		s, _ := soleOn(t, &scriptPeers{peers: []*scriptPeer{a}})
		require.False(t, resumesAfterARound(t, s))
		a.mode = joinsNamingNoBlock
		require.False(t, resumesAfterARound(t, s))
	})

	t.Run("the claims kept are bounded; a claim is never evicted", func(t *testing.T) {
		var list []*scriptPeer
		for i := 0; i < 3*maxSoleClaims; i++ {
			list = append(list, &scriptPeer{name: fmt.Sprint(i), block: farAhead + uint64(i)})
		}
		s, _ := soleOn(t, &scriptPeers{peers: list})
		require.False(t, resumesAfterARound(t, s))
		require.Len(t, s.soleClaims, maxSoleClaims)
		for _, p := range list[:maxSoleClaims] {
			require.Contains(t, s.soleClaims, p.String(), "a claim already held was evicted")
		}
		require.True(t, s.soleOverflow)
	})
}

// TestASoleValidatorsFullClaimTableHoldsUntilRestart: a claim
// is never evicted. A claim the full table cannot take holds the node for
// the process, whatever the table then holds; a restart clears it.
func TestASoleValidatorsFullClaimTableHoldsUntilRestart(t *testing.T) {
	many := func(n int, block uint64) []*scriptPeer {
		var out []*scriptPeer
		for i := 0; i < n; i++ {
			out = append(out, &scriptPeer{name: fmt.Sprint("x", i), block: block})
		}
		return out
	}

	t.Run("a follower, then eight peers far beyond it that withdraw", func(t *testing.T) {
		// A follower F claims a block ahead, then eight other peers claim
		// far beyond it and withdraw. F's claim must not be pushed out by
		// eight higher claims that are then withdrawn.
		f := &scriptPeer{name: "f", block: farAhead}
		others := many(maxSoleClaims, farAhead+1000)
		peers := &scriptPeers{peers: append([]*scriptPeer{f}, others...)}
		s, db := soleOn(t, peers)
		require.False(t, resumesAfterARound(t, s))
		for _, o := range others {
			o.block = soleBlock
		}
		require.False(t, resumesAfterARound(t, s), "the follower's claim was lost to peers that withdrew")
		require.False(t, resumesAfterARound(t, s))
		require.Zero(t, pullStarted(t, db))
	})

	t.Run("nine claimants, then all nine within the slack", func(t *testing.T) {
		list := many(maxSoleClaims+1, farAhead)
		s, db := soleOn(t, &scriptPeers{peers: list})
		require.False(t, resumesAfterARound(t, s))
		for _, p := range list {
			p.block = soleBlock
		}
		require.False(t, resumesAfterARound(t, s), "a claim the table refused was forgotten")
		require.Zero(t, pullStarted(t, db))

		next := stateOn(t, db, s.selfKey, &scriptPeers{peers: list})
		require.True(t, resumesAfterARound(t, next), "a restart did not clear the hold")
	})

	t.Run("eight claimants, then all eight within the slack", func(t *testing.T) {
		list := many(maxSoleClaims, farAhead)
		s, _ := soleOn(t, &scriptPeers{peers: list})
		require.False(t, resumesAfterARound(t, s))
		for _, p := range list {
			p.block = soleBlock
		}
		require.True(t, resumesAfterARound(t, s), "the table never overflowed, yet the node is held")
	})

	t.Run("a held peer may raise its own claim when the table is full", func(t *testing.T) {
		list := many(maxSoleClaims, farAhead)
		s, _ := soleOn(t, &scriptPeers{peers: list})
		require.False(t, resumesAfterARound(t, s))
		list[0].block = farAhead + 5
		require.False(t, resumesAfterARound(t, s))
		require.Equal(t, uint64(farAhead+5), s.soleClaims[list[0].String()])
		require.False(t, s.soleOverflow, "a peer in the table raising its claim is no overflow")
	})
}

// failingOwnSet fails every other read of the node's own validator set.
type failingOwnSet struct{ n int }

func (f *failingOwnSet) read(s *PulledState) func() (*anchorsrc.Authority, error) {
	return func() (*anchorsrc.Authority, error) {
		f.n++
		if f.n%2 == 0 {
			return nil, errors.UnknownError.With("injected: the store could not be read")
		}
		return anchorsrc.FromStore(s.db, s.partition)
	}
}

// TestASoleValidatorThatCannotReadItsSetNeitherPullsNorResumes: sole is
// decided once per round, and a read that fails is not "not sole": the round
// neither pulls nor resumes.
func TestASoleValidatorThatCannotReadItsSetNeitherPullsNorResumes(t *testing.T) {
	t.Run("a read failing every other call, with a claim standing", func(t *testing.T) {
		a := &scriptPeer{name: "a", block: farAhead}
		s, db := soleOn(t, &scriptPeers{peers: []*scriptPeer{a}})
		s.readOwnSet = (&failingOwnSet{}).read(s)
		for i := 0; i < 6; i++ {
			require.False(t, resumesAfterARound(t, s), "round %d", i)
		}
		require.Zero(t, pullStarted(t, db), "a failed read let the node pull")
		require.False(t, s.pulled)
		require.Nil(t, s.sync)
	})

	t.Run("a read that always fails, with no claim", func(t *testing.T) {
		s, db := soleOn(t, &scriptPeers{gone: true})
		s.readOwnSet = func() (*anchorsrc.Authority, error) {
			return nil, errors.UnknownError.With("injected: the store could not be read")
		}
		for i := 0; i < 3; i++ {
			require.False(t, resumesAfterARound(t, s), "a node that cannot read its set resumed")
		}
		require.Zero(t, pullStarted(t, db))
	})

	t.Run("a claim made in a round that could not read is kept", func(t *testing.T) {
		a := &scriptPeer{name: "a", block: farAhead}
		peers := &scriptPeers{peers: []*scriptPeer{a}}
		s, db := soleOn(t, peers)
		fail := true
		s.readOwnSet = func() (*anchorsrc.Authority, error) {
			if fail {
				return nil, errors.UnknownError.With("injected: the store could not be read")
			}
			return anchorsrc.FromStore(s.db, s.partition)
		}
		require.False(t, resumesAfterARound(t, s))
		fail, peers.gone = false, true
		require.False(t, resumesAfterARound(t, s), "a claim made while the set could not be read was dropped")
		require.Zero(t, pullStarted(t, db))
	})

	t.Run("no key: no read, not sole", func(t *testing.T) {
		db, _ := soleStore(t, 1)
		s := stateOn(t, db, [32]byte{}, &scriptPeers{gone: true})
		s.readOwnSet = func() (*anchorsrc.Authority, error) {
			t.Fatal("a node with no key read its set")
			return nil, nil
		}
		require.False(t, s.soleValidator())
	})
}

// countingHandler counts the records whose message starts with a prefix.
type countingHandler struct {
	mu     sync.Mutex
	prefix string
	n      int
	last   string
}

func (h *countingHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *countingHandler) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h *countingHandler) WithGroup(string) slog.Handler            { return h }
func (h *countingHandler) Handle(_ context.Context, r slog.Record) error {
	if !strings.HasPrefix(r.Message, h.prefix) {
		return nil
	}
	if h.prefix == "" && r.Level < slog.LevelWarn {
		// No prefix counts every warning.
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.n++
	var b strings.Builder
	b.WriteString(r.Message)
	r.Attrs(func(a slog.Attr) bool { fmt.Fprintf(&b, " %s=%v", a.Key, a.Value); return true })
	h.last = b.String()
	return nil
}

func (h *countingHandler) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.n
}

func soleLogged(t *testing.T, sources Sources, prefix string, prepare func(*database.Database)) (*PulledState, *countingHandler, *time.Time) {
	t.Helper()
	db, keys := soleStore(t, 1)
	if prepare != nil {
		prepare(db)
	}
	h := &countingHandler{prefix: prefix}
	s, err := NewState(StateOptions{Partition: protocol.PartitionUrl("BVN0"), Database: db, Sources: sources,
		ExecutedBlock: soleBlock, ValidatorKeyHash: keyHashOf(keys[0]), Logger: slog.New(h)})
	require.NoError(t, err)
	now := time.Unix(1e9, 0)
	s.now = func() time.Time { return now }
	return s, h, &now
}

// TestASoleValidatorsClaimIsSaidAtTheStallPace: the warning is
// said at once, then once per stallSayEvery, and at once when the claim
// changes.
func TestASoleValidatorsClaimIsSaidAtTheStallPace(t *testing.T) {
	a := &scriptPeer{name: "a", block: farAhead}
	s, h, now := soleLogged(t, &scriptPeers{peers: []*scriptPeer{a}}, "A peer claims a state ahead", nil)
	for i := 0; i < 5; i++ {
		require.False(t, resumesAfterARound(t, s))
		*now = now.Add(2 * time.Second)
	}
	require.Equal(t, 1, h.count(), "said every round")
	require.Contains(t, h.last, "restart this node", "the warning does not name the override")
	*now = now.Add(stallSayEvery)
	require.False(t, resumesAfterARound(t, s))
	require.Equal(t, 2, h.count(), "not said again after stallSayEvery")
	a.block++
	require.False(t, resumesAfterARound(t, s))
	require.Equal(t, 2, h.count(), "the same peer moving its block was said at once")
	// Another peer claiming higher, not named before, is said at once and
	// named; the claim then stands at the stall pace.
	b := &scriptPeer{name: "b", block: farAhead + 50}
	s.sources = &scriptPeers{peers: []*scriptPeer{a, b}}
	require.False(t, resumesAfterARound(t, s))
	require.Equal(t, 3, h.count(), "a claimant not named before was not said at once")
	require.Contains(t, h.last, "peer=peer b", "the highest claimant is not named")
	*now = now.Add(2 * time.Second)
	require.False(t, resumesAfterARound(t, s))
	require.Equal(t, 3, h.count())
}

// TestASoleValidatorsNewClaimantIsNamedAtOnce: one peer's claim ends and
// another's starts in the same round. The new claimant, not named before,
// is said at once, so the last line does not point the operator at the
// peer whose claim ended.
func TestASoleValidatorsNewClaimantIsNamedAtOnce(t *testing.T) {
	a := &scriptPeer{name: "a", block: farAhead}
	b := &scriptPeer{name: "b", block: soleBlock}
	s, h, now := soleLogged(t, &scriptPeers{peers: []*scriptPeer{a, b}}, "A peer claims a state ahead", nil)
	require.False(t, resumesAfterARound(t, s))
	require.Equal(t, 1, h.count())
	require.Contains(t, h.last, "peer=peer a")
	a.block, b.block = soleBlock, farAhead+7
	*now = now.Add(2 * time.Second)
	require.False(t, resumesAfterARound(t, s))
	require.Equal(t, 2, h.count(), "the new claimant was not said at once")
	require.Contains(t, h.last, "peer=peer b", "the last line names the peer whose claim ended")
}

// TestASoleValidatorsAlternatingMessagesAreEachPaced: a store that fails a
// resume check, and a peer whose claim ends and comes back every round. The
// claim and the failed check are each said once per stallSayEvery, not
// once per round as they alternate.
func TestASoleValidatorsAlternatingMessagesAreEachPaced(t *testing.T) {
	a := &scriptPeer{name: "a", block: farAhead}
	s, h, now := soleLogged(t, &scriptPeers{peers: []*scriptPeer{a}}, "", func(db *database.Database) {
		batch := db.Begin(true)
		require.NoError(t, batch.SystemData("BVN0").ExecutedBlock().Put(soleBlock-1))
		require.NoError(t, batch.Commit())
	})
	for i := 0; i < 20; i++ {
		require.False(t, resumesAfterARound(t, s))
		if a.block == farAhead {
			a.block = soleBlock
		} else {
			a.block = farAhead
		}
		*now = now.Add(2 * time.Second)
	}
	// 40 s, under stallSayEvery: the claim once, the failed check once.
	require.Equal(t, 2, h.count(), "two alternating messages were said every round")
}

// TestASoleValidatorsLeapfroggingClaimsAreSaidAtTheStallPace: two peers
// taking turns above each other change the highest claimant every
// round; the warning is still said once per stallSayEvery.
func TestASoleValidatorsLeapfroggingClaimsAreSaidAtTheStallPace(t *testing.T) {
	a := &scriptPeer{name: "a", block: farAhead}
	b := &scriptPeer{name: "b", block: farAhead + 1}
	s, h, now := soleLogged(t, &scriptPeers{peers: []*scriptPeer{a, b}}, "A peer claims a state ahead", nil)
	for i := 0; i < 30; i++ {
		require.False(t, resumesAfterARound(t, s))
		// The lower moves above the other.
		if a.block < b.block {
			a.block = b.block + 1
		} else {
			b.block = a.block + 1
		}
		*now = now.Add(2 * time.Second)
	}
	// 60 s of rounds: said at once, and once more at stallSayEvery.
	require.LessOrEqual(t, h.count(), 2, "leapfrogging claims were said every round")
	require.GreaterOrEqual(t, h.count(), 1)
}

// TestASoleValidatorsUnreadSetIsSaidAtTheStallPace: a failed
// read of the node's own set is said once per stallSayEvery, also while it
// alternates with rounds in which a claim stands: neither message resets
// the other's pace.
func TestASoleValidatorsUnreadSetIsSaidAtTheStallPace(t *testing.T) {
	failing := func() (*anchorsrc.Authority, error) {
		return nil, errors.UnknownError.With("injected: the store could not be read")
	}

	t.Run("every read fails", func(t *testing.T) {
		s, h, now := soleLogged(t, &scriptPeers{gone: true}, "This node could not read its own validator set", nil)
		s.readOwnSet = failing
		for i := 0; i < 20; i++ {
			require.False(t, resumesAfterARound(t, s))
			*now = now.Add(2 * time.Second)
		}
		require.Equal(t, 1, h.count(), "a failed read was said every round")
		*now = now.Add(stallSayEvery)
		require.False(t, resumesAfterARound(t, s))
		require.Equal(t, 2, h.count(), "not said again after stallSayEvery")
	})

	t.Run("a failed read alternating with a standing claim", func(t *testing.T) {
		a := &scriptPeer{name: "a", block: farAhead}
		s, h, now := soleLogged(t, &scriptPeers{peers: []*scriptPeer{a}}, "", nil)
		n := 0
		s.readOwnSet = func() (*anchorsrc.Authority, error) {
			n++
			if n%2 == 0 {
				return failing()
			}
			return anchorsrc.FromStore(s.db, s.partition)
		}
		for i := 0; i < 20; i++ {
			require.False(t, resumesAfterARound(t, s))
			*now = now.Add(2 * time.Second)
		}
		// 40 s, under stallSayEvery: each message said once.
		require.Equal(t, 2, h.count(), "the unread and claim messages reset each other's pace")
	})
}

// TestASoleValidatorsOverflowIsSaid: the overflow is said at
// once, and says the hold lasts until restart.
func TestASoleValidatorsOverflowIsSaid(t *testing.T) {
	var list []*scriptPeer
	for i := 0; i < maxSoleClaims+1; i++ {
		list = append(list, &scriptPeer{name: fmt.Sprint(i), block: farAhead})
	}
	s, h, _ := soleLogged(t, &scriptPeers{peers: list}, "More peers than this node tracks", nil)
	require.False(t, resumesAfterARound(t, s))
	require.Equal(t, 1, h.count())
	require.Contains(t, h.last, "until it is restarted")

	// A claim said, then the overflow within stallSayEvery: the overflow is
	// a change, said at once.
	top := &scriptPeer{name: "top", block: farAhead + 500}
	rest := []*scriptPeer{top}
	for i := 0; i < maxSoleClaims; i++ {
		rest = append(rest, &scriptPeer{name: fmt.Sprint("r", i), block: farAhead})
	}
	peers := &scriptPeers{peers: rest[:1]}
	s2, h2, _ := soleLogged(t, peers, "", nil)
	require.False(t, resumesAfterARound(t, s2))
	require.Equal(t, 1, h2.count())
	peers.peers = rest
	require.False(t, resumesAfterARound(t, s2))
	require.Equal(t, 2, h2.count(), "the overflow was not said at once")
	require.Contains(t, h2.last, "More peers than this node tracks")
}

// TestASoleValidatorThatCannotResumeSaysWhy: with no claim, a
// sole validator whose store fails one of the resume's checks says which,
// at the stall pace, instead of waiting in silence.
func TestASoleValidatorThatCannotResumeSaysWhy(t *testing.T) {
	s, h, now := soleLogged(t, &scriptPeers{gone: true}, "This sole validator cannot resume", func(db *database.Database) {
		batch := db.Begin(true)
		require.NoError(t, batch.SystemData("BVN0").ExecutedBlock().Put(soleBlock-1))
		require.NoError(t, batch.Commit())
	})
	for i := 0; i < 3; i++ {
		require.False(t, resumesAfterARound(t, s))
		*now = now.Add(2 * time.Second)
	}
	require.Equal(t, 1, h.count())
	require.Contains(t, h.last, "executed block record", "the failed check is not named")
}

// TestATornSoleValidatorSaysWhyItWaits: a store that fails the torn-store
// check is never taken for a sole validator's own, and the node joins as it
// always has. When the set in that store is its own key alone, it says why
// it waits -- its own store failed the check, naming the chain and entry --
// at the stall pace. Nothing else changes: it does not resume.
func TestATornSoleValidatorSaysWhyItWaits(t *testing.T) {
	torn := errors.InvalidRecord.With("store torn: Account.acc://bvn-BVN0.acme/anchors.MainChain: entry 0 of 40 is not held")
	run := func(t *testing.T, validators int) (*PulledState, *countingHandler, *time.Time) {
		db, keys := soleStore(t, validators)
		h := &countingHandler{prefix: "This sole validator cannot resume"}
		s, err := NewState(StateOptions{Partition: protocol.PartitionUrl("BVN0"), Database: db, Sources: &scriptPeers{gone: true},
			ExecutedBlock: soleBlock, ValidatorKeyHash: keyHashOf(keys[0]), Torn: torn, Logger: slog.New(h)})
		require.NoError(t, err)
		now := time.Unix(1e9, 0)
		s.now = func() time.Time { return now }
		return s, h, &now
	}

	t.Run("sole", func(t *testing.T) {
		s, h, now := run(t, 1)
		for i := 0; i < 3; i++ {
			require.False(t, resumesAfterARound(t, s), "a torn store was resumed onto")
			*now = now.Add(2 * time.Second)
		}
		require.Equal(t, 1, h.count())
		require.Contains(t, h.last, "torn-store check")
		require.Contains(t, h.last, "anchors.MainChain: entry 0 of 40")
		*now = now.Add(stallSayEvery)
		require.False(t, resumesAfterARound(t, s))
		require.Equal(t, 2, h.count(), "not said again at the stall pace")
	})

	t.Run("one of several validators", func(t *testing.T) {
		s, h, _ := run(t, 3)
		require.False(t, resumesAfterARound(t, s))
		require.Zero(t, h.count(), "a torn node that is not the sole validator said it was")
	})
}
