// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package block

import (
	"crypto/sha256"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/execute/v2/chain"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// AIP-058 section 5: the voting rule, computed directly from a page's
// signature set.

var (
	famE = protocol.SignatureFamilyEd25519
	famK = protocol.SignatureFamilySecp256k1
	famM = protocol.SignatureFamilyMLDSA
)

func fams(f ...protocol.SignatureFamily) []protocol.SignatureFamily { return f }

type voteFixture struct {
	t     *testing.T
	ctx   *MessageContext
	batch *database.Batch
	book  *protocol.KeyBook
	page  *protocol.KeyPage
	txn   *protocol.Transaction
	n     int
}

func newVoteFixture(t *testing.T, version protocol.ExecutorVersion, keys int) *voteFixture {
	globals := new(Globals)
	globals.Active.ExecutorVersion = version
	x := new(Executor)
	x.globalsPtr.Store(globals)
	ctx := &MessageContext{bundle: &bundle{Block: &Block{Executor: x}}}
	db := database.OpenInMemory(nil)
	batch := db.Begin(true)
	t.Cleanup(batch.Discard)

	f := &voteFixture{t: t, ctx: ctx, batch: batch}
	f.book = &protocol.KeyBook{Url: protocol.AccountUrl("alice", "book"), PageCount: 1}
	f.book.AddAuthority(f.book.Url)
	f.page = &protocol.KeyPage{Url: f.book.Url.JoinPath("1"), AcceptThreshold: 1, Version: 1}
	for i := 0; i < keys; i++ {
		h := sha256.Sum256([]byte(fmt.Sprint(i)))
		f.page.AddKeySpec(&protocol.KeySpec{PublicKeyHash: h[:]})
	}
	f.txn = &protocol.Transaction{
		Header: protocol.TransactionHeader{Principal: protocol.AccountUrl("alice", "tokens")},
		Body:   &protocol.BurnTokens{},
	}
	f.save()
	return f
}

func (f *voteFixture) save() {
	require.NoError(f.t, f.batch.Account(f.book.Url).Main().Put(f.book))
	require.NoError(f.t, f.batch.Account(f.page.Url).Main().Put(f.page))
}

func (f *voteFixture) policy(accepted, required []protocol.SignatureFamily) *voteFixture {
	f.book.AcceptedFamilies, f.book.RequiredFamilies = accepted, required
	f.save()
	return f
}

func (f *voteFixture) thresholds(accept, reject, response uint64) *voteFixture {
	f.page.AcceptThreshold, f.page.RejectThreshold, f.page.ResponseThreshold = accept, reject, response
	f.save()
	return f
}

// key records a key signature of the given type and vote on the given path.
func (f *voteFixture) key(typ protocol.SignatureType, vote protocol.VoteType, path ...*url.URL) {
	sig, err := protocol.NewSignature(typ)
	require.NoError(f.t, err)
	f.n++
	switch sig := sig.(type) {
	case *protocol.ED25519Signature:
		sig.PublicKey, sig.Vote = []byte(fmt.Sprint("ed", f.n)), vote
	case *protocol.BTCSignature:
		sig.PublicKey, sig.Vote = []byte(fmt.Sprint("btc", f.n)), vote
	case *protocol.MLDSA87Signature:
		sig.PublicKey, sig.Vote = []byte(fmt.Sprint("ml", f.n)), vote
	case *protocol.RCD1Signature:
		sig.PublicKey, sig.Vote = []byte(fmt.Sprint("rcd", f.n)), vote
	default:
		f.t.Fatalf("unsupported %v", typ)
	}
	f.record(sig, path)
}

// vote records a delegated authority vote with the given families.
func (f *voteFixture) vote(vote protocol.VoteType, families []protocol.SignatureFamily, path ...*url.URL) {
	f.n++
	sig := &protocol.AuthoritySignature{
		Origin:    protocol.AccountUrl(fmt.Sprint("delegate", f.n), "book", "1"),
		Authority: protocol.AccountUrl(fmt.Sprint("delegate", f.n), "book"),
		Vote:      vote,
		Families:  families,
	}
	f.record(sig, path)
}

func (f *voteFixture) record(sig protocol.Signature, path []*url.URL) {
	msg := &messaging.SignatureMessage{Signature: sig, TxID: f.txn.ID()}
	require.NoError(f.t, f.batch.Message(msg.Hash()).Main().Put(msg))
	require.NoError(f.t, f.batch.Account(f.page.Url).Transaction(f.txn.ID().Hash()).Signatures().Add(&database.SignatureSetEntry{
		KeyIndex: uint64(f.n),
		Version:  f.page.Version,
		Hash:     msg.Hash(),
		Path:     path,
	}))
}

func (f *voteFixture) result() *chain.AuthVote {
	f.t.Helper()
	v, err := f.ctx.signerWillVote(f.batch, f.txn, f.page.Url, nil)
	require.NoError(f.t, err)
	return v
}

func (f *voteFixture) requireVote(vote protocol.VoteType, families []protocol.SignatureFamily) {
	f.t.Helper()
	v := f.result()
	require.NotNil(f.t, v, "want %v", vote)
	require.Equal(f.t, vote, v.Vote)
	require.Equal(f.t, families, v.Families)
}

func (f *voteFixture) requireNoVote() {
	f.t.Helper()
	require.Nil(f.t, f.result())
}

const (
	accept  = protocol.VoteTypeAccept
	reject  = protocol.VoteTypeReject
	abstain = protocol.VoteTypeAbstain
)

var (
	ed = protocol.SignatureTypeED25519
	ml = protocol.SignatureTypeMLDSA87
	bt = protocol.SignatureTypeBTC
)

func TestSigPolicyVoteCoverage(t *testing.T) {
	v := protocol.ExecutorVersionV2Wallops
	EM := fams(famE, famM)

	t.Run("{E, M} accepts", func(t *testing.T) {
		f := newVoteFixture(t, v, 3).policy(nil, EM).thresholds(2, 0, 0)
		f.key(ed, accept)
		f.requireNoVote()
		f.key(ml, accept)
		f.requireVote(accept, EM)
	})

	t.Run("{M, M'} does not vote", func(t *testing.T) {
		f := newVoteFixture(t, v, 3).policy(nil, EM).thresholds(2, 0, 0)
		f.key(ml, accept)
		f.key(ml, accept)
		f.requireNoVote()
	})

	t.Run("{E, E'} does not vote", func(t *testing.T) {
		f := newVoteFixture(t, v, 3).policy(nil, EM).thresholds(2, 0, 0)
		f.key(ed, accept)
		f.key(ed, accept)
		f.requireNoVote()
	})

	t.Run("{E, M, M'} with t = 3 accepts", func(t *testing.T) {
		f := newVoteFixture(t, v, 4).policy(nil, EM).thresholds(3, 0, 0)
		f.key(ml, accept)
		f.key(ml, accept)
		f.requireNoVote()
		f.key(ed, accept)
		f.requireVote(accept, EM)
	})

	t.Run("{E reject, M accept} with t = 1 produces no vote", func(t *testing.T) {
		f := newVoteFixture(t, v, 2).policy(nil, EM).thresholds(1, 0, 0)
		f.key(ml, accept)
		f.key(ed, reject)
		f.requireNoVote()
	})

	t.Run("{E reject, M reject} rejects", func(t *testing.T) {
		f := newVoteFixture(t, v, 3).policy(nil, EM).thresholds(1, 0, 0)
		f.key(ml, accept)
		f.key(ed, reject)
		f.requireNoVote()
		f.key(ml, reject)
		f.requireVote(reject, EM)
	})

	t.Run("Reject threshold zero uses the accept threshold", func(t *testing.T) {
		f := newVoteFixture(t, v, 3).policy(fams(famE), nil).thresholds(2, 0, 0)
		f.key(ed, accept)
		f.key(ed, reject)
		f.requireNoVote()
		f.key(ed, reject)
		f.requireVote(reject, fams(famE))
	})

	t.Run("A delegated vote with two families counts as one entry", func(t *testing.T) {
		f := newVoteFixture(t, v, 3).policy(EM, EM).thresholds(2, 0, 0)
		f.vote(accept, EM)
		f.requireNoVote()
		f.vote(accept, fams(famM))
		f.requireVote(accept, EM)
	})
}

func TestSigPolicyVoteCounting(t *testing.T) {
	v := protocol.ExecutorVersionV2Wallops

	t.Run("Accepted excludes other families", func(t *testing.T) {
		f := newVoteFixture(t, v, 2).policy(fams(famM), nil)
		f.key(ed, accept)
		f.requireNoVote()
		f.key(ml, accept)
		f.requireVote(accept, fams(famM))
	})

	t.Run("A vote with a family outside Accepted is not counted", func(t *testing.T) {
		f := newVoteFixture(t, v, 2).policy(fams(famM), nil)
		f.vote(accept, fams(famE, famM))
		f.requireNoVote()
	})

	t.Run("A vote with empty families is not counted with a policy", func(t *testing.T) {
		f := newVoteFixture(t, v, 2).policy(nil, fams(famM))
		f.vote(accept, nil)
		f.requireNoVote()
	})

	t.Run("A vote with empty families is counted without a policy", func(t *testing.T) {
		f := newVoteFixture(t, v, 2)
		f.vote(accept, nil)
		f.requireVote(accept, nil)
	})

	t.Run("Narrowing excludes a recorded signature", func(t *testing.T) {
		f := newVoteFixture(t, v, 3).thresholds(2, 0, 0)
		f.key(ed, accept)
		f.policy(fams(famM), nil)
		f.key(ml, accept)
		f.requireNoVote()
		f.policy(nil, nil)
		f.requireVote(accept, fams(famE, famM))
	})

	t.Run("A type without a family is not counted", func(t *testing.T) {
		f := newVoteFixture(t, v, 3).policy(nil, fams(famM)).thresholds(2, 0, 0)
		f.key(ed, accept)
		f.key(ml, accept)
		f.requireVote(accept, fams(famE, famM))

		defer chain.RemoveSignatureTypeFamilyForTest(ed)()
		f.requireNoVote()
	})

	t.Run("A disabled family is not counted and leaves the required set", func(t *testing.T) {
		f := newVoteFixture(t, v, 3).policy(nil, fams(famE, famM)).thresholds(1, 0, 0)
		f.key(ml, accept)
		f.requireNoVote()

		restore := chain.DisableSignatureFamilyForTest(famE)
		f.requireVote(accept, fams(famM))
		restore()

		// A recorded signature of the disabled family is not counted
		g := newVoteFixture(t, v, 3).policy(nil, fams(famM)).thresholds(2, 0, 0)
		g.key(ed, accept)
		g.key(ml, accept)
		g.requireVote(accept, fams(famE, famM))
		defer chain.DisableSignatureFamilyForTest(famE)()
		g.requireNoVote()
	})

	t.Run("A book that accepts only disabled families cannot vote", func(t *testing.T) {
		f := newVoteFixture(t, v, 2).policy(fams(famE), nil)
		f.key(ed, accept)
		f.requireVote(accept, fams(famE))
		defer chain.DisableSignatureFamilyForTest(famE)()
		f.requireNoVote()
	})
}

func TestSigPolicyVoteFamilies(t *testing.T) {
	v := protocol.ExecutorVersionV2Wallops

	t.Run("Without a policy every entry is counted", func(t *testing.T) {
		f := newVoteFixture(t, v, 3).thresholds(3, 0, 0)
		f.key(ed, accept)
		f.key(bt, accept)
		f.requireNoVote()
		f.vote(accept, fams(famM))
		f.requireVote(accept, fams(famE, famK, famM))
	})

	t.Run("Families are those of the vote produced", func(t *testing.T) {
		f := newVoteFixture(t, v, 3).thresholds(1, 2, 0)
		f.key(ed, reject)
		f.requireNoVote()
		f.key(ml, accept)
		f.requireVote(accept, fams(famM))
	})

	t.Run("Abstain carries the families of abstaining entries", func(t *testing.T) {
		f := newVoteFixture(t, v, 3).thresholds(2, 2, 0)
		f.key(ml, abstain)
		f.requireNoVote()
		f.vote(abstain, fams(famE, famK))
		f.requireVote(abstain, fams(famE, famK, famM))
	})

	t.Run("Abstain on counts alone with a policy", func(t *testing.T) {
		f := newVoteFixture(t, v, 2).policy(nil, fams(famE, famM)).thresholds(2, 2, 0)
		f.key(ml, accept)
		f.requireNoVote()
		f.key(ml, reject)
		f.requireVote(abstain, nil)
	})

	t.Run("Response threshold", func(t *testing.T) {
		for _, policy := range [][]protocol.SignatureFamily{nil, {famE, famM}} {
			f := newVoteFixture(t, v, 3).policy(policy, nil).thresholds(1, 0, 2)
			f.key(ml, accept)
			f.requireNoVote()
			f.key(ed, reject)
			f.requireVote(accept, fams(famM))
		}
	})

	t.Run("Nested delegated votes accumulate", func(t *testing.T) {
		f := newVoteFixture(t, v, 3).thresholds(2, 0, 0)
		f.vote(accept, fams(famE))
		f.vote(accept, fams(famK, famM))
		f.requireVote(accept, fams(famE, famK, famM))
	})
}

func TestSigPolicyPathOrder(t *testing.T) {
	v := protocol.ExecutorVersionV2Wallops
	a := []*url.URL{protocol.AccountUrl("a", "book", "1")}
	b := []*url.URL{protocol.AccountUrl("b", "book", "1")}
	c := []*url.URL{protocol.AccountUrl("c", "book", "1")}

	// The path that sorts first by path hash
	first := func() string {
		hash := func(p []*url.URL) [32]byte { return (&database.SignatureSetEntry{Path: p}).PathHash() }
		ha, hb, hc := hash(a), hash(b), hash(c)
		switch {
		case string(ha[:]) < string(hb[:]) && string(ha[:]) < string(hc[:]):
			return "a"
		case string(hb[:]) < string(hc[:]):
			return "b"
		}
		return "c"
	}()

	record := map[string]func(f *voteFixture){
		"a": func(f *voteFixture) { f.key(ed, accept, a...) },
		"b": func(f *voteFixture) { f.key(ml, reject, b...) },
		"c": func(f *voteFixture) { f.vote(accept, fams(famK, famM), c...) },
	}
	want := map[string]*chain.AuthVote{
		"a": {Vote: accept, Families: fams(famE)},
		"b": {Vote: reject, Families: fams(famM)},
		"c": {Vote: accept, Families: fams(famK, famM)},
	}

	for _, order := range [][]string{{"a", "b", "c"}, {"c", "b", "a"}, {"b", "c", "a"}, {"b", "a", "c"}} {
		t.Run(fmt.Sprint(order), func(t *testing.T) {
			// Every path qualifies on its own; the first by path hash wins
			// whatever the order of recording
			for i := 0; i < 5; i++ {
				f := newVoteFixture(t, v, 3)
				for _, p := range order {
					record[p](f)
				}
				f.requireVote(want[first].Vote, want[first].Families)
			}
		})
	}
}

// With a route (from V2Wallops), only the entries of that delegation route are
// counted, and families are not borrowed from another route.
func TestSigPolicyVoteForRoute(t *testing.T) {
	route := func(p ...*url.URL) *[32]byte {
		h := (&database.SignatureSetEntry{Path: p}).PathHash()
		return &h
	}
	voteFor := func(f *voteFixture, r *[32]byte) *chain.AuthVote {
		t.Helper()
		v, err := f.ctx.signerWillVote(f.batch, f.txn, f.page.Url, r)
		require.NoError(t, err)
		return v
	}
	x1 := protocol.AccountUrl("x1", "book", "1")
	EM := fams(famE, famM)

	t.Run("A route does not borrow another route's signatures", func(t *testing.T) {
		f := newVoteFixture(t, protocol.ExecutorVersionV2Wallops, 2).policy(nil, EM).thresholds(2, 0, 0)
		f.key(ed, accept)
		f.key(ml, accept)
		f.key(ed, accept, x1)

		require.Nil(t, voteFor(f, route(x1)))
		v := voteFor(f, route())
		require.NotNil(t, v)
		require.Equal(t, accept, v.Vote)
		require.Equal(t, EM, v.Families)

		// Without a route the first path that votes gives the vote
		f.requireVote(accept, EM)
	})

	t.Run("Each route gives its own vote and families", func(t *testing.T) {
		a := []*url.URL{protocol.AccountUrl("a", "book", "1")}
		b := []*url.URL{protocol.AccountUrl("b", "book", "1")}
		f := newVoteFixture(t, protocol.ExecutorVersionV2Wallops, 3)
		f.key(ed, accept, a...)
		f.key(ml, reject, b...)

		v := voteFor(f, route(a...))
		require.NotNil(t, v)
		require.Equal(t, accept, v.Vote)
		require.Equal(t, fams(famE), v.Families)

		v = voteFor(f, route(b...))
		require.NotNil(t, v)
		require.Equal(t, reject, v.Vote)
		require.Equal(t, fams(famM), v.Families)

		require.Nil(t, voteFor(f, route(x1)))
	})

	t.Run("Before V2Wallops a route is counted on its own", func(t *testing.T) {
		f := newVoteFixture(t, protocol.ExecutorVersionV2Starbase, 2).thresholds(2, 0, 0)
		f.key(ed, accept)
		f.key(ml, accept)
		f.key(ed, accept, x1)

		require.Nil(t, voteFor(f, route(x1)))
		v := voteFor(f, route())
		require.NotNil(t, v)
		require.Equal(t, accept, v.Vote)
		require.Nil(t, v.Families)
	})
}

func TestSigPolicyVoteBeforeWallops(t *testing.T) {
	// AIP-058 section 12: below V2Wallops the vote does not read the policy
	// fields and carries no families
	f := newVoteFixture(t, protocol.ExecutorVersionV2Starbase, 2).policy(fams(famM), fams(famM))
	f.key(ed, accept)
	f.requireVote(accept, nil)

	ok, vote, err := f.ctx.SignerWillVote(f.batch, 0, f.txn, f.page.Url)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, accept, vote)
}
