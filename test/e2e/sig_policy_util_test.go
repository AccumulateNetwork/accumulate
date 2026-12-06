// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package e2e

import (
	"math/big"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/pkg/build"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/address"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	. "gitlab.com/accumulatenetwork/accumulate/protocol"
	. "gitlab.com/accumulatenetwork/accumulate/test/harness"
	. "gitlab.com/accumulatenetwork/accumulate/test/helpers"
	"gitlab.com/accumulatenetwork/accumulate/test/simulator"
)

// Helpers for the AIP-058 (#4662) signature policy tests.

var (
	famE = SignatureFamilyEd25519
	famM = SignatureFamilyMLDSA
	famS = SignatureFamilySLHDSA
)

func fams(f ...SignatureFamily) []SignatureFamily { return f }

type policyT struct {
	*testing.T
	sim *Sim
	ts  uint64
}

// newPolicySim returns a simulator at the given executor version with the
// given number of BVNs, one node each.
func newPolicySim(t *testing.T, version ExecutorVersion, bvns int) *policyT {
	g := new(core.GlobalValues)
	g.ExecutorVersion = version
	g.Globals = new(NetworkGlobals)
	g.Globals.OperatorAcceptThreshold.Set(1, 100)
	sim := NewSim(t,
		simulator.SimpleNetwork(t.Name(), bvns, 1),
		simulator.GenesisWith(GenesisTime, g),
	)
	return &policyT{T: t, sim: sim}
}

func (p *policyT) next() uint64 { p.ts++; return p.ts }

// edKey, btcKey and mlKey return deterministic keys.
func (p *policyT) edKey(name string) *address.PrivateKey {
	return build.Identity("keys").Book("book").Page(1).GenerateKey(SignatureTypeED25519, p.Name(), name).(*address.PrivateKey)
}

func (p *policyT) ethKey(name string) *address.PrivateKey {
	return build.Identity("keys").Book("book").Page(1).GenerateKey(SignatureTypeETH, p.Name(), name).(*address.PrivateKey)
}

func (p *policyT) mlKey(name string) *address.PrivateKey {
	return mldsa87Key(p, p.Name()+"/"+name)
}

func (p *policyT) slhKey(name string) *address.PrivateKey {
	return slhdsaKey(p, p.Name()+"/"+name)
}

func keySpec(k *address.PrivateKey) *KeySpec {
	h, ok := k.GetPublicKeyHash()
	if !ok {
		panic("no key hash")
	}
	return &KeySpec{PublicKeyHash: h}
}

// identity creates an ADI with a book whose page 1 holds the keys, a funded
// page and a token account.
func (p *policyT) identity(name string, keys ...*address.PrivateKey) *url.URL {
	u := AccountUrl(name)
	book := &KeyBook{Url: u.JoinPath("book"), PageCount: 1}
	book.AddAuthority(book.Url)
	page := &KeyPage{Url: book.Url.JoinPath("1"), AcceptThreshold: 1, Version: 1, CreditBalance: 1e12}
	for _, k := range keys {
		page.AddKeySpec(keySpec(k))
	}
	adi := &ADI{Url: u}
	adi.AddAuthority(book.Url)
	tokens := &TokenAccount{Url: u.JoinPath("tokens"), TokenUrl: AcmeUrl(), Balance: *big.NewInt(1e15)}
	tokens.AddAuthority(book.Url)
	MakeAccount(p, p.sim.DatabaseFor(u), adi, book, page, tokens)
	return u
}

// page creates another page of the identity's book holding the keys.
func (p *policyT) page(u *url.URL, keys ...*address.PrivateKey) *url.URL {
	var n uint64
	UpdateAccount(p, p.sim.DatabaseFor(u), u.JoinPath("book"), func(b *KeyBook) { b.PageCount++; n = b.PageCount })
	page := &KeyPage{Url: u.JoinPath("book").JoinPath(itoa(n)), AcceptThreshold: 1, Version: 1, CreditBalance: 1e12}
	for _, k := range keys {
		page.AddKeySpec(keySpec(k))
	}
	MakeAccount(p, p.sim.DatabaseFor(u), page)
	return page.Url
}

func itoa(n uint64) string { return big.NewInt(int64(n)).String() }

func bigInt(v int64) *big.Int { return big.NewInt(v) }

func (p *policyT) updatePage(page *url.URL, fn func(*KeyPage)) {
	UpdateAccount(p, p.sim.DatabaseFor(page), page, fn)
}

func (p *policyT) addDelegate(page, delegate *url.URL) {
	p.updatePage(page, func(pg *KeyPage) { pg.AddKeySpec(&KeySpec{Delegate: delegate}) })
}

func (p *policyT) threshold(page *url.URL, t uint64) {
	p.updatePage(page, func(pg *KeyPage) { pg.AcceptThreshold = t })
}

// policy sets a book's policy directly (a test fixture).
func (p *policyT) policy(book *url.URL, accepted, required []SignatureFamily) {
	UpdateAccount(p, p.sim.DatabaseFor(book), book, func(b *KeyBook) {
		b.AcceptedFamilies, b.RequiredFamilies = accepted, required
	})
}

func (p *policyT) bookOf(u *url.URL) *KeyBook {
	return GetAccount[*KeyBook](p, p.sim.DatabaseFor(u), u)
}

func (p *policyT) keyPage(u *url.URL) *KeyPage {
	return GetAccount[*KeyPage](p, p.sim.DatabaseFor(u), u)
}

func (p *policyT) ver(page *url.URL) uint64 {
	return p.keyPage(page).Version
}

// sign builds a signature for an existing transaction.
func (p *policyT) sign(txn *Transaction, page *url.URL, key *address.PrivateKey) build.SignatureBuilder {
	return build.SignatureForTransaction(txn).Url(page).Version(p.ver(page)).Timestamp(p.next()).PrivateKey(key)
}

// signID builds a signature for an existing transaction without including
// the transaction in the envelope.
func (p *policyT) signID(txn *Transaction, page *url.URL, key *address.PrivateKey) build.SignatureBuilder {
	return build.SignatureForTxID(txn.ID()).Url(page).Version(p.ver(page)).Timestamp(p.next()).PrivateKey(key)
}

// signAs builds a signature for a transaction initiated by the builder.
func (p *policyT) signAs(b build.TransactionBuilder, page *url.URL, key *address.PrivateKey) build.SignatureBuilder {
	return b.SignWith(page).Version(p.ver(page)).Timestamp(p.next()).PrivateKey(key)
}

// submit submits the envelope and returns the transaction (if any) and the
// statuses.
func (p *policyT) submit(b build.SignatureBuilder) (*Transaction, []*TransactionStatus) {
	p.Helper()
	env := MustBuild(p, b)
	var txn *Transaction
	if len(env.Transaction) > 0 {
		txn = env.Transaction[0]
	}
	return txn, p.sim.Submit(env)
}

// submitOK submits the envelope, requires it to be accepted, and steps the
// simulator until it settles.
func (p *policyT) submitOK(b build.SignatureBuilder) *Transaction {
	p.Helper()
	txn, sts := p.submit(b)
	for _, st := range sts {
		require.NoError(p, st.AsError(), "submit")
	}
	p.settle()
	return txn
}

// submitErr submits the envelope and requires it to be refused with an error
// that contains each of the given strings.
func (p *policyT) submitErr(b build.SignatureBuilder, code errors.Status, contains ...string) {
	p.Helper()
	_, sts := p.submit(b)
	for _, st := range sts {
		if st.Error == nil {
			continue
		}
		require.Equal(p, code, st.Code, "%v", st.Error)
		for _, s := range contains {
			require.Contains(p, st.Error.Message, s)
		}
		return
	}
	p.Fatalf("the submission was not refused, want %q", contains)
}

func (p *policyT) settle() { p.sim.StepN(30) }

func (p *policyT) status(txn *Transaction) *TransactionStatus {
	p.Helper()
	var st *TransactionStatus
	View(p, p.sim.DatabaseFor(txn.Header.Principal), func(batch *database.Batch) {
		var err error
		st, err = batch.Transaction(txn.GetHash()).Status().Get()
		require.NoError(p, err)
	})
	return st
}

func (p *policyT) requireExecuted(txn *Transaction) {
	p.Helper()
	st := p.status(txn)
	require.True(p, st.Delivered(), "want delivered, got %v", st.Code)
	require.NoError(p, st.AsError())
}

func (p *policyT) requirePending(txn *Transaction) {
	p.Helper()
	st := p.status(txn)
	require.Equal(p, errors.Pending, st.Code, "want pending, got %v %v", st.Code, st.Error)
}

func (p *policyT) requireFailed(txn *Transaction, code errors.Status, contains ...string) {
	p.Helper()
	st := p.status(txn)
	require.True(p, st.Failed(), "want failed, got %v", st.Code)
	require.Equal(p, code, st.Code, "%v", st.Error)
	for _, s := range contains {
		require.Contains(p, st.Error.Message, s)
	}
}

// vote returns the last vote of the authority recorded in the principal's
// signature history for the transaction, or nil.
func (p *policyT) vote(txn *Transaction, authority *url.URL) *AuthoritySignature {
	p.Helper()
	var vote *AuthoritySignature
	View(p, p.sim.DatabaseFor(txn.Header.Principal), func(batch *database.Batch) {
		account := batch.Account(txn.Header.Principal)
		history, err := account.Transaction(txn.ID().Hash()).History().Get()
		require.NoError(p, err)
		for _, i := range history {
			h, err := account.SignatureChain().Entry(int64(i))
			require.NoError(p, err)
			msg, err := batch.Message(*(*[32]byte)(h)).Main().Get()
			require.NoError(p, err)
			sig, ok := messaging.UnwrapAs[*messaging.SignatureMessage](msg)
			if !ok {
				continue
			}
			auth, ok := sig.Signature.(*AuthoritySignature)
			if ok && auth.Authority.Equal(authority) && auth.TxID.Hash() == txn.ID().Hash() {
				vote = auth
			}
		}
	})
	return vote
}

func (p *policyT) requireVote(txn *Transaction, authority *url.URL, vote VoteType, families []SignatureFamily) {
	p.Helper()
	v := p.vote(txn, authority)
	require.NotNil(p, v, "no vote from %v", authority)
	require.Equal(p, vote, v.Vote)
	require.Equal(p, families, v.Families)
}

// signatureSet returns the number of entries in the signer's active signature
// set for the transaction.
func (p *policyT) signatureSet(txn *Transaction, signer *url.URL) int {
	p.Helper()
	var n int
	View(p, p.sim.DatabaseFor(signer), func(batch *database.Batch) {
		entries, err := batch.Account(signer).Transaction(txn.ID().Hash()).Signatures().Get()
		require.NoError(p, err)
		n = len(entries)
	})
	return n
}

// failedProduced finds a failed message produced, directly or recursively, by
// the messages of a submission, and returns its error message.
func (p *policyT) failedProduced(sts []*TransactionStatus) string {
	p.Helper()
	seen := map[[32]byte]bool{}
	var queue []*url.TxID
	for _, st := range sts {
		queue = append(queue, st.TxID)
	}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if seen[id.Hash()] {
			continue
		}
		seen[id.Hash()] = true
		for _, part := range p.sim.Partitions() {
			var produced []*url.TxID
			var failure string
			View(p, p.sim.Database(part.ID), func(batch *database.Batch) {
				h := id.Hash()
				st, err := batch.Transaction(h[:]).Status().Get()
				if err == nil && st.Failed() && st.Error != nil {
					failure = st.Error.Message
				}
				produced, _ = batch.Transaction2(h).Produced().Get() // this line records produced messages on the transaction record
			})
			if failure != "" {
				return failure
			}
			queue = append(queue, produced...)
			if os.Getenv("SIGPOLICY_DEBUG") != "" {
				p.Logf("failedProduced: %v on %v produced %v", id, part.ID, produced)
			}
		}
	}
	return ""
}

func requireContainsAll(t testing.TB, s string, contains ...string) {
	t.Helper()
	for _, c := range contains {
		require.True(t, strings.Contains(s, c), "%q does not contain %q", s, c)
	}
}
