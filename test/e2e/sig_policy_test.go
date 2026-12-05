// Copyright 2025 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package e2e

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/execute/v2/chain"
	"gitlab.com/accumulatenetwork/accumulate/pkg/build"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/address"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	. "gitlab.com/accumulatenetwork/accumulate/protocol"
	. "gitlab.com/accumulatenetwork/accumulate/test/harness"
	. "gitlab.com/accumulatenetwork/accumulate/test/helpers"
)

// AIP-058 (#4662): signature-type policy on key books.

func burn(u *url.URL) build.TransactionBuilder {
	return build.Transaction().For(u.JoinPath("tokens")).BurnTokens(1, 0).FinishTransaction()
}

func setPolicy(page *url.URL, accepted, required []SignatureFamily) build.UpdateKeyPageBuilder {
	return build.Transaction().For(page).UpdateKeyPage().SetSignaturePolicy(accepted, required)
}

// Setting the policy: AIP-058 section 3.
func TestSigPolicySet(t *testing.T) {
	type fixture struct {
		*policyT
		alice  *url.URL
		page1  *url.URL
		e1, e2 *address.PrivateKey
		m1     *address.PrivateKey
	}
	setup := func(t *testing.T) *fixture {
		p := newPolicySim(t, ExecutorVersionV2Wallops, 1)
		f := &fixture{policyT: p, e1: p.edKey("e1"), e2: p.edKey("e2"), m1: p.mlKey("m1")}
		f.alice = p.identity("alice", f.e1, f.m1)
		f.page1 = f.alice.JoinPath("book", "1")
		return f
	}

	t.Run("Principal page 2", func(t *testing.T) {
		f := setup(t)
		page2 := f.page(f.alice, f.e2)
		f.submitErr(f.signAs(setPolicy(page2, fams(famE), nil).FinishTransaction(), page2, f.e2),
			errors.BadRequest, "can only be applied by page 1")
	})

	t.Run("Page 2 cannot sign for page 1", func(t *testing.T) {
		f := setup(t)
		page2 := f.page(f.alice, f.e2)
		f.submitErr(f.signAs(setPolicy(f.page1, fams(famE), nil).FinishTransaction(), page2, f.e2),
			errors.Unauthorized, "lower priority")
	})

	t.Run("Required not a subset of Accepted", func(t *testing.T) {
		f := setup(t)
		f.submitErr(f.signAs(setPolicy(f.page1, fams(famM), fams(famE, famM)).FinishTransaction(), f.page1, f.e1),
			errors.BadRequest, "not a subset")
	})

	t.Run("Family not enabled", func(t *testing.T) {
		f := setup(t)
		defer chain.DisableSignatureFamilyForTest(famM)()
		f.submitErr(f.signAs(setPolicy(f.page1, fams(famM), nil).FinishTransaction(), f.page1, f.e1),
			errors.BadRequest, "signature family mldsa is not enabled")
	})

	t.Run("Sets not canonical", func(t *testing.T) {
		f := setup(t)
		for _, c := range []struct {
			set []SignatureFamily
			msg string
		}{
			{fams(famM, famE), "ascending"},
			{fams(famE, famE), "duplicate"},
			{fams(SignatureFamilyUnknown, famE), "cannot contain unknown"},
		} {
			f.submitErr(f.signAs(setPolicy(f.page1, c.set, nil).FinishTransaction(), f.page1, f.e1), errors.BadRequest, c.msg)
			f.submitErr(f.signAs(setPolicy(f.page1, nil, c.set).FinishTransaction(), f.page1, f.e1), errors.BadRequest, c.msg)
		}
	})

	t.Run("Two operations", func(t *testing.T) {
		f := setup(t)
		f.submitErr(f.signAs(setPolicy(f.page1, fams(famE), nil).SetSignaturePolicy(nil, nil).FinishTransaction(), f.page1, f.e1),
			errors.BadRequest, "more than one setSignaturePolicy")
	})

	t.Run("Families of the vote do not cover Required", func(t *testing.T) {
		f := setup(t)
		txn := f.submitOK(f.signAs(setPolicy(f.page1, nil, fams(famM)).FinishTransaction(), f.page1, f.e1))
		f.requireFailed(txn, errors.Unauthorized, "do not cover the new required families")
		require.False(f, f.bookOf(f.alice.JoinPath("book")).HasSignaturePolicy())
	})

	t.Run("Families of the vote outside the new Accepted", func(t *testing.T) {
		// Example 1, E1 alone
		f := setup(t)
		txn := f.submitOK(f.signAs(setPolicy(f.page1, fams(famM), nil).FinishTransaction(), f.page1, f.e1))
		f.requireFailed(txn, errors.Unauthorized, "has no family in the new accepted families")
	})

	t.Run("No Accept vote of the book itself", func(t *testing.T) {
		// Alice's book is governed by Bob's book alone
		f := setup(t)
		eb := f.edKey("bob")
		bob := f.identity("bob", eb)
		UpdateAccount(f, f.sim.DatabaseFor(f.alice), f.alice.JoinPath("book"), func(b *KeyBook) {
			b.Authorities = []AuthorityEntry{{Url: bob.JoinPath("book")}}
		})
		txn := f.submitOK(f.signAs(setPolicy(f.page1, fams(famE), nil).FinishTransaction(), bob.JoinPath("book", "1"), eb))
		f.requireFailed(txn, errors.Unauthorized, "requires the accept vote of acc://alice.acme/book")
	})

	t.Run("Ed25519 to mldsa fails, ML-DSA succeeds, back to empty needs ML-DSA", func(t *testing.T) {
		f := setup(t)
		book := f.alice.JoinPath("book")

		txn := f.submitOK(f.signAs(setPolicy(f.page1, fams(famM), nil).FinishTransaction(), f.page1, f.e1))
		f.requireFailed(txn, errors.Unauthorized)

		txn = f.submitOK(f.signAs(setPolicy(f.page1, fams(famM), nil).FinishTransaction(), f.page1, f.m1))
		f.requireExecuted(txn)
		require.Equal(f, fams(famM), f.bookOf(book).AcceptedFamilies)
		require.Empty(f, f.bookOf(book).RequiredFamilies)

		// Ed25519 can no longer sign
		f.submitErr(f.signAs(setPolicy(f.page1, nil, nil).FinishTransaction(), f.page1, f.e1),
			errors.Unauthorized, "acc://alice.acme/book/1", "ed25519")

		txn = f.submitOK(f.signAs(setPolicy(f.page1, nil, nil).FinishTransaction(), f.page1, f.m1))
		f.requireExecuted(txn)
		require.False(f, f.bookOf(book).HasSignaturePolicy())
	})

	t.Run("Mixed delegate vote passes rule 6 and is then refused", func(t *testing.T) {
		f := setup(t)
		eb, mb := f.edKey("bob"), f.mlKey("bob")
		bob := f.identity("bob", eb, mb)
		bobPage := bob.JoinPath("book", "1")
		f.threshold(bobPage, 2)
		f.addDelegate(f.page1, bob.JoinPath("book"))

		// Bob's vote has {ed25519, mldsa}; restricted to {mldsa} it is not
		// empty and covers the empty required set
		txn, sts := f.submit(f.signAs(setPolicy(f.page1, fams(famM), nil).FinishTransaction(), bobPage, eb).Delegator(f.page1))
		require.NoError(f, sts[0].AsError())
		f.settle()
		f.submitOK(f.sign(txn, bobPage, mb).Delegator(f.page1))
		f.requireExecuted(txn)
		f.requireVote(txn, f.alice.JoinPath("book"), VoteTypeAccept, fams(famE, famM))
		require.Equal(f, fams(famM), f.bookOf(f.alice.JoinPath("book")).AcceptedFamilies)

		// The same delegate vote is now refused as a whole
		txn, sts = f.submit(f.signAs(burn(f.alice), bobPage, eb).Delegator(f.page1))
		require.NoError(f, sts[0].AsError())
		f.settle()
		_, sts2 := f.submit(f.sign(txn, bobPage, mb).Delegator(f.page1))
		f.settle()
		f.requirePending(txn)
		requireContainsAll(f, f.failedProduced(sts2), "acc://alice.acme/book/1", "acc://bob.acme/book", "ed25519")
	})
}

// Worked example 1: an ML-DSA-only book.
func TestSigPolicyExample1(t *testing.T) {
	p := newPolicySim(t, ExecutorVersionV2Wallops, 1)
	e1, m1, e2 := p.edKey("e1"), p.mlKey("m1"), p.edKey("e2")
	alice := p.identity("alice", e1)
	book := alice.JoinPath("book")
	page1 := book.JoinPath("1")

	// 1. AddKey M1, signed by E1
	txn := p.submitOK(p.signAs(build.Transaction().For(page1).UpdateKeyPage().
		Add().Entry().Hash(keySpec(m1).PublicKeyHash).FinishEntry().FinishOperation().FinishTransaction(), page1, e1))
	p.requireExecuted(txn)
	require.Len(t, p.keyPage(page1).Keys, 2)

	// 2. SetSignaturePolicy Accepted = {mldsa} and RemoveKey E1, signed by M1
	txn = p.submitOK(p.signAs(setPolicy(page1, fams(famM), nil).
		Remove().Entry().Hash(keySpec(e1).PublicKeyHash).FinishEntry().FinishOperation().FinishTransaction(), page1, m1))
	p.requireExecuted(txn)
	p.requireVote(txn, book, VoteTypeAccept, fams(famM))
	require.Equal(t, fams(famM), p.bookOf(book).AcceptedFamilies)
	require.Len(t, p.keyPage(page1).Keys, 1)

	// A key of a non-accepted family can be added but cannot sign
	txn = p.submitOK(p.signAs(build.Transaction().For(page1).UpdateKeyPage().
		Add().Entry().Hash(keySpec(e2).PublicKeyHash).FinishEntry().FinishOperation().FinishTransaction(), page1, m1))
	p.requireExecuted(txn)
	_, _, ok := p.keyPage(page1).EntryByKeyHash(keySpec(e2).PublicKeyHash)
	require.True(t, ok)
	p.submitErr(p.signAs(burn(alice), page1, e2), errors.Unauthorized, "acc://alice.acme/book/1", "family ed25519")

	// Bob's book has no policy and is a delegate of page 1
	eb, mb := p.edKey("bob"), p.mlKey("bob")
	bob := p.identity("bob", eb, mb)
	bobPage := bob.JoinPath("book", "1")
	p.addDelegate(page1, bob.JoinPath("book"))

	// Bob signs with an Ed25519 key: Alice's page refuses the vote
	txn, sts := p.submit(p.signAs(burn(alice), bobPage, eb).Delegator(page1))
	require.NoError(t, sts[0].AsError())
	p.settle()
	p.requirePending(txn)
	requireContainsAll(t, p.failedProduced(sts), "acc://alice.acme/book/1", "acc://bob.acme/book", "family ed25519")

	// Bob signs with an ML-DSA-87 key: the vote counts
	txn = p.submitOK(p.signAs(burn(alice), bobPage, mb).Delegator(page1))
	p.requireExecuted(txn)
	p.requireVote(txn, book, VoteTypeAccept, fams(famM))

	// Bob's page with t = 2, signed with Ed25519 and ML-DSA-87: refused as a
	// whole
	p.threshold(bobPage, 2)
	txn, sts = p.submit(p.signAs(burn(alice), bobPage, eb).Delegator(page1))
	require.NoError(t, sts[0].AsError())
	p.settle()
	_, sts = p.submit(p.sign(txn, bobPage, mb).Delegator(page1))
	p.settle()
	p.requirePending(txn)
	requireContainsAll(t, p.failedProduced(sts), "acc://alice.acme/book/1", "acc://bob.acme/book", "family ed25519")
}

// Worked example 2: Ed25519 AND ML-DSA-87 during migration.
func TestSigPolicyExample2(t *testing.T) {
	type fixture struct {
		*policyT
		carol, book, page1 *url.URL
		e1, m1, m2         *address.PrivateKey
	}
	setup := func(t *testing.T) *fixture {
		p := newPolicySim(t, ExecutorVersionV2Wallops, 1)
		f := &fixture{policyT: p, e1: p.edKey("e1"), m1: p.mlKey("m1"), m2: p.mlKey("m2")}
		f.carol = p.identity("carol", f.e1)
		f.book = f.carol.JoinPath("book")
		f.page1 = f.book.JoinPath("1")

		// 1. AddKey M1, signed by E1
		txn := p.submitOK(p.signAs(build.Transaction().For(f.page1).UpdateKeyPage().
			Add().Entry().Hash(keySpec(f.m1).PublicKeyHash).FinishEntry().FinishOperation().FinishTransaction(), f.page1, f.e1))
		p.requireExecuted(txn)
		return f
	}
	both := fams(famE, famM)

	// steps 2 and 3
	migrate := func(f *fixture) {
		txn := f.submitOK(f.signAs(build.Transaction().For(f.page1).UpdateKeyPage().SetThreshold(2).FinishTransaction(), f.page1, f.e1))
		f.requireExecuted(txn)

		txn = f.submitOK(f.signAs(setPolicy(f.page1, both, both).FinishTransaction(), f.page1, f.e1))
		f.requirePending(txn)
		f.submitOK(f.sign(txn, f.page1, f.m1))
		f.requireExecuted(txn)
		f.requireVote(txn, f.book, VoteTypeAccept, both)
		require.Equal(f, both, f.bookOf(f.book).AcceptedFamilies)
		require.Equal(f, both, f.bookOf(f.book).RequiredFamilies)
	}

	t.Run("Step 3 at t = 1 fails", func(t *testing.T) {
		f := setup(t)
		txn := f.submitOK(f.signAs(setPolicy(f.page1, both, both).FinishTransaction(), f.page1, f.e1))
		f.requireFailed(txn, errors.Unauthorized, "do not cover")
	})

	t.Run("Steps", func(t *testing.T) {
		f := setup(t)
		migrate(f)

		// Two accepting entries including both families are needed
		txn := f.submitOK(f.signAs(burn(f.carol), f.page1, f.m1))
		f.requirePending(txn)
		f.submitOK(f.sign(txn, f.page1, f.e1))
		f.requireExecuted(txn)
		f.requireVote(txn, f.book, VoteTypeAccept, both)

		// UpdateKey signed by M1 is rejected (section 7.1)
		pk, _ := f.m2.GetPublicKey()
		f.submitErr(f.signAs(build.Transaction().For(f.page1).UpdateKey(pk, SignatureTypeMLDSA87).FinishTransaction(), f.page1, f.m1),
			errors.NotAllowed, "updateKey is not allowed on acc://carol.acme/book/1")

		// 4. Update M1 to M2: one family is not enough, both are
		upd := build.Transaction().For(f.page1).UpdateKeyPage().
			Update().Entry().Hash(keySpec(f.m1).PublicKeyHash).FinishEntry().
			To().Hash(keySpec(f.m2).PublicKeyHash).FinishEntry().FinishOperation().FinishTransaction()
		txn = f.submitOK(f.signAs(upd, f.page1, f.m1))
		f.requirePending(txn)
		require.Nil(f, f.vote(txn, f.book))
		f.submitOK(f.sign(txn, f.page1, f.e1))
		f.requireExecuted(txn)
		_, _, ok := f.keyPage(f.page1).EntryByKeyHash(keySpec(f.m2).PublicKeyHash)
		require.True(f, ok)

		// 5. Retire Ed25519
		txn = f.submitOK(f.signAs(setPolicy(f.page1, fams(famM), fams(famM)).
			Remove().Entry().Hash(keySpec(f.e1).PublicKeyHash).FinishEntry().FinishOperation().FinishTransaction(), f.page1, f.e1))
		f.requirePending(txn)
		f.submitOK(f.sign(txn, f.page1, f.m2))
		f.requireExecuted(txn)
		require.Equal(f, fams(famM), f.bookOf(f.book).AcceptedFamilies)
		require.Equal(f, uint64(1), f.keyPage(f.page1).AcceptThreshold)

		txn = f.submitOK(f.signAs(burn(f.carol), f.page1, f.m2))
		f.requireExecuted(txn)
	})

	t.Run("Ed25519 disabled before step 5", func(t *testing.T) {
		f := setup(t)
		migrate(f)
		defer chain.DisableSignatureFamilyForTest(famE)()

		// t stays 2: M1 alone cannot authorize, and E1 is not counted
		txn := f.submitOK(f.signAs(setPolicy(f.page1, fams(famM), fams(famM)).
			Remove().Entry().Hash(keySpec(f.e1).PublicKeyHash).FinishEntry().FinishOperation().FinishTransaction(), f.page1, f.m1))
		f.requirePending(txn)
		f.submitOK(f.sign(txn, f.page1, f.e1))
		f.requirePending(txn)
		require.Nil(f, f.vote(txn, f.book))
	})
}

// Worked example 3: a two-family 2-of-3 committee across three partitions,
// with ML-DSA-87 and SLH-DSA (AIP-061) member keys.
func TestSigPolicyExample3(t *testing.T) {
	p := newPolicySim(t, ExecutorVersionV2Wallops, 3)
	both := fams(famM, famS)

	committee := AccountUrl("committee")
	p.sim.SetRoute(committee, "BVN0")
	members := make([]*url.URL, 3)
	mlKeys := make([]*address.PrivateKey, 3)
	slhKeys := make([]*address.PrivateKey, 3)
	for i := range members[:2] {
		members[i] = AccountUrl("op-" + itoa(uint64(i+1)))
		p.sim.SetRoute(members[i], "BVN"+itoa(uint64(i)))
		mlKeys[i], slhKeys[i] = p.mlKey(members[i].String()), p.slhKey(members[i].String())
	}
	members[2] = AccountUrl("op-3")
	p.sim.SetRoute(members[2], "BVN2")
	cp := p.identity("committee")
	cpage := cp.JoinPath("book", "1")
	p.threshold(cpage, 2)
	p.policy(cp.JoinPath("book"), both, both)

	for i, m := range members[:2] {
		p.identity("op-"+itoa(uint64(i+1)), mlKeys[i], slhKeys[i])
		p.threshold(m.JoinPath("book", "1"), 2)
		p.policy(m.JoinPath("book"), both, both)
		p.addDelegate(cpage, m.JoinPath("book"))
	}

	// Member 3 has no policy and a secp256k1 key
	k3 := p.ethKey("op-3")
	p.identity("op-3", k3)
	p.addDelegate(cpage, members[2].JoinPath("book"))

	// Each member is on its own partition
	for i, m := range members {
		part, err := p.sim.Router().RouteAccount(m)
		require.NoError(t, err)
		require.Equal(t, "BVN"+itoa(uint64(i)), part)
	}

	// Member 1 signs with both keys: one entry on the committee page
	m1page := members[0].JoinPath("book", "1")
	txn, sts := p.submit(p.signAs(burn(committee), m1page, mlKeys[0]).Delegator(cpage))
	require.NoError(t, sts[0].AsError())
	p.settle()
	p.submitOK(p.sign(txn, m1page, slhKeys[0]).Delegator(cpage))
	p.requirePending(txn)
	require.Equal(t, 1, p.signatureSet(txn, cpage))
	require.Nil(t, p.vote(txn, cp.JoinPath("book")))

	// Member 3's secp256k1 vote is refused by the committee page
	m3page := members[2].JoinPath("book", "1")
	_, sts = p.submit(p.sign(txn, m3page, k3).Delegator(cpage))
	p.settle()
	requireContainsAll(t, p.failedProduced(sts), "acc://committee.acme/book/1", "acc://op-3.acme/book", "family secp256k1")
	require.Equal(t, 1, p.signatureSet(txn, cpage))
	p.requirePending(txn)

	// Member 2 signs with both keys: the committee votes
	m2page := members[1].JoinPath("book", "1")
	p.submitOK(p.sign(txn, m2page, slhKeys[1]).Delegator(cpage))
	p.submitOK(p.sign(txn, m2page, mlKeys[1]).Delegator(cpage))
	p.requireExecuted(txn)
	p.requireVote(txn, cp.JoinPath("book"), VoteTypeAccept, both)
}

// Local enforcement: AIP-058 section 4.
func TestSigPolicyLocal(t *testing.T) {
	type fixture struct {
		*policyT
		alice, book, page1 *url.URL
		e1, m1, m2         *address.PrivateKey
	}
	setup := func(t *testing.T) *fixture {
		p := newPolicySim(t, ExecutorVersionV2Wallops, 1)
		f := &fixture{policyT: p, e1: p.edKey("e1"), m1: p.mlKey("m1"), m2: p.mlKey("m2")}
		f.alice = p.identity("alice", f.e1, f.m1, f.m2)
		f.book = f.alice.JoinPath("book")
		f.page1 = f.book.JoinPath("1")
		p.policy(f.book, fams(famM), nil)
		return f
	}
	refused := []string{"acc://alice.acme/book/1", "family ed25519"}

	t.Run("Initiator", func(t *testing.T) {
		f := setup(t)
		f.submitErr(f.signAs(burn(f.alice), f.page1, f.e1), errors.Unauthorized, refused...)
	})

	t.Run("Initiator suggestion", func(t *testing.T) {
		f := setup(t)
		f.submitErr(f.signAs(burn(f.alice), f.page1, f.e1).Suggest(), errors.Unauthorized, refused...)
	})

	t.Run("Secondary accept and reject", func(t *testing.T) {
		f := setup(t)
		f.threshold(f.page1, 2)
		txn := f.submitOK(f.signAs(burn(f.alice), f.page1, f.m1))
		f.requirePending(txn)
		f.submitErr(f.sign(txn, f.page1, f.e1), errors.Unauthorized, refused...)
		f.submitErr(f.sign(txn, f.page1, f.e1).Reject(), errors.Unauthorized, refused...)
		require.Equal(f, 1, f.signatureSet(txn, f.page1))
		f.submitOK(f.sign(txn, f.page1, f.m2))
		f.requireExecuted(txn)
	})

	t.Run("Inner signature of a delegated signature", func(t *testing.T) {
		f := setup(t)
		ec := f.edKey("carol")
		carol := f.identity("carol", ec)
		cpage := carol.JoinPath("book", "1")
		f.addDelegate(cpage, f.book)
		f.submitErr(f.signAs(burn(carol), f.page1, f.e1).Delegator(cpage), errors.Unauthorized, refused...)

		txn := f.submitOK(f.signAs(burn(carol), f.page1, f.m1).Delegator(cpage))
		f.requireExecuted(txn)
	})

	t.Run("A page created by CreateKeyPage", func(t *testing.T) {
		f := setup(t)
		e3 := f.edKey("e3")
		txn := f.submitOK(f.signAs(build.Transaction().For(f.book).CreateKeyPage().
			WithEntry().Hash(keySpec(e3).PublicKeyHash).FinishEntry().FinishTransaction(), f.page1, f.m1))
		f.requireExecuted(txn)
		page2 := f.book.JoinPath("2")
		f.updatePage(page2, func(pg *KeyPage) { pg.CreditBalance = 1e12 })
		f.submitErr(f.signAs(burn(f.alice), page2, e3), errors.Unauthorized, "acc://alice.acme/book/2", "family ed25519")
	})

	t.Run("A type without a family", func(t *testing.T) {
		f := setup(t)
		f.policy(f.book, nil, fams(famM))
		f.threshold(f.page1, 2)

		// E1's signature is recorded while ED25519 has a family
		txn := f.submitOK(f.signAs(burn(f.alice), f.page1, f.e1))
		f.requirePending(txn)

		defer chain.RemoveSignatureTypeFamilyForTest(SignatureTypeED25519)()
		e2 := f.edKey("e2")
		f.updatePage(f.page1, func(pg *KeyPage) { pg.AddKeySpec(keySpec(e2)) })
		f.submitErr(f.sign(txn, f.page1, e2), errors.Unauthorized, "acc://alice.acme/book/1", "has no family")

		// The recorded signature is no longer counted
		f.submitOK(f.sign(txn, f.page1, f.m1))
		f.requirePending(txn)
		f.submitOK(f.sign(txn, f.page1, f.m2))
		f.requireExecuted(txn)
		f.requireVote(txn, f.book, VoteTypeAccept, fams(famM))
	})
}

// Delegation: AIP-058 section 6.
func TestSigPolicyDelegation(t *testing.T) {
	t.Run("Lite identity is not checked and votes with its family", func(t *testing.T) {
		// A lite identity signs only for its own accounts, so it cannot act
		// as a delegate; its vote carries the family of its key
		p := newPolicySim(t, ExecutorVersionV2Wallops, 1)
		key := p.edKey("lite")
		pk, _ := key.GetPublicKey()
		lid := LiteAuthorityForKey(pk, SignatureTypeED25519)
		lta := lid.JoinPath(ACME)
		MakeAccount(p, p.sim.DatabaseFor(lid), &LiteIdentity{Url: lid, CreditBalance: 1e9})
		MakeAccount(p, p.sim.DatabaseFor(lid), &LiteTokenAccount{Url: lta, TokenUrl: AcmeUrl(), Balance: *bigInt(1e12)})
		txn := p.submitOK(build.Transaction().For(lta).BurnTokens(1, 0).
			SignWith(lid).Version(1).Timestamp(p.next()).PrivateKey(key))
		p.requireExecuted(txn)
		p.requireVote(txn, lid, VoteTypeAccept, fams(famE))
	})

	t.Run("Empty families", func(t *testing.T) {
		p := newPolicySim(t, ExecutorVersionV2Wallops, 1)
		eb := p.edKey("bob")
		bob := p.identity("bob", eb)
		bobPage := bob.JoinPath("book", "1")
		alice := p.identity("alice")
		carol := p.identity("carol")
		p.addDelegate(alice.JoinPath("book", "1"), bob.JoinPath("book"))
		p.addDelegate(carol.JoinPath("book", "1"), bob.JoinPath("book"))
		p.policy(alice.JoinPath("book"), fams(famE), nil)

		// Bob's book has no policy, so his vote counts with empty families
		defer chain.RemoveSignatureTypeFamilyForTest(SignatureTypeED25519)()

		txn, sts := p.submit(p.signAs(burn(alice), bobPage, eb).Delegator(alice, "book", "1"))
		require.NoError(t, sts[0].AsError())
		p.settle()
		p.requirePending(txn)
		requireContainsAll(t, p.failedProduced(sts), "acc://alice.acme/book/1", "acc://bob.acme/book", "has no signature families")

		txn = p.submitOK(p.signAs(burn(carol), bobPage, eb).Delegator(carol, "book", "1"))
		p.requireExecuted(txn)
		p.requireVote(txn, carol.JoinPath("book"), VoteTypeAccept, nil)
	})

	t.Run("Nested three deep", func(t *testing.T) {
		p := newPolicySim(t, ExecutorVersionV2Wallops, 1)
		ex, my := p.edKey("x"), p.mlKey("y")
		alice := p.identity("alice")
		x := p.identity("x", ex)
		y := p.identity("y", my)
		apage, xpage, ypage := alice.JoinPath("book", "1"), x.JoinPath("book", "1"), y.JoinPath("book", "1")
		p.addDelegate(apage, x.JoinPath("book"))
		p.addDelegate(xpage, y.JoinPath("book"))
		p.threshold(xpage, 2)
		both := fams(famE, famM)
		p.policy(alice.JoinPath("book"), both, both)

		txn, sts := p.submit(p.signAs(burn(alice), ypage, my).Delegator(xpage).Delegator(apage))
		require.NoError(t, sts[0].AsError())
		p.settle()
		p.requirePending(txn)
		p.submitOK(p.sign(txn, xpage, ex).Delegator(apage))
		p.requireExecuted(txn)
		p.requireVote(txn, alice.JoinPath("book"), VoteTypeAccept, both)

		// The outermost policy applies to the union
		p.policy(alice.JoinPath("book"), fams(famM), nil)
		txn, sts = p.submit(p.signAs(burn(alice), ypage, my).Delegator(xpage).Delegator(apage))
		require.NoError(t, sts[0].AsError())
		p.settle()
		_, sts = p.submit(p.sign(txn, xpage, ex).Delegator(apage))
		p.settle()
		p.requirePending(txn)
		requireContainsAll(t, p.failedProduced(sts), "acc://alice.acme/book/1", "acc://x.acme/book", "family ed25519")
	})

	t.Run("A direct vote is not checked", func(t *testing.T) {
		p := newPolicySim(t, ExecutorVersionV2Wallops, 1)
		m1, eb := p.mlKey("m1"), p.edKey("bob")
		alice := p.identity("alice", m1)
		bob := p.identity("bob", eb)
		p.policy(alice.JoinPath("book"), fams(famM), nil)
		UpdateAccount(p, p.sim.DatabaseFor(alice), alice.JoinPath("tokens"), func(a *TokenAccount) {
			a.AddAuthority(bob.JoinPath("book"))
		})

		txn := p.submitOK(p.signAs(burn(alice), alice.JoinPath("book", "1"), m1))
		p.requirePending(txn)
		p.submitOK(p.sign(txn, bob.JoinPath("book", "1"), eb))
		p.requireExecuted(txn)
		p.requireVote(txn, bob.JoinPath("book"), VoteTypeAccept, fams(famE))
	})

	t.Run("A client cannot submit an authority signature", func(t *testing.T) {
		p := newPolicySim(t, ExecutorVersionV2Wallops, 1)
		e1 := p.edKey("e1")
		alice := p.identity("alice", e1)
		env := MustBuild(t, p.signAs(burn(alice), alice.JoinPath("book", "1"), e1))
		env.Signatures = append(env.Signatures, &AuthoritySignature{
			Origin:    alice.JoinPath("book", "1"),
			Authority: alice.JoinPath("book"),
			TxID:      env.Transaction[0].ID(),
			Cause:     env.Transaction[0].ID(),
			Families:  fams(famE, famM),
		})
		sts := p.sim.Submit(env)
		var refused bool
		for _, st := range sts {
			if st.Error != nil {
				require.Contains(t, st.Error.Message, "a non-synthetic message cannot carry a authority signature")
				refused = true
			}
		}
		require.True(t, refused)
	})
}

// Key operations: AIP-058 section 7.
func TestSigPolicyKeyOperations(t *testing.T) {
	t.Run("UpdateKey without a policy", func(t *testing.T) {
		p := newPolicySim(t, ExecutorVersionV2Wallops, 1)
		e1, e2 := p.edKey("e1"), p.edKey("e2")
		alice := p.identity("alice", e1)
		page1 := alice.JoinPath("book", "1")
		pk, _ := e2.GetPublicKey()
		txn := p.submitOK(p.signAs(build.Transaction().For(page1).UpdateKey(pk, SignatureTypeED25519).FinishTransaction(), page1, e1))
		p.requireExecuted(txn)
		p.requireVote(txn, alice.JoinPath("book"), VoteTypeAccept, fams(famE))
		_, _, ok := p.keyPage(page1).EntryByKeyHash(keySpec(e2).PublicKeyHash)
		require.True(t, ok)
	})

	t.Run("UpdateKey pending when the policy is set", func(t *testing.T) {
		p := newPolicySim(t, ExecutorVersionV2Wallops, 1)
		e1, e2, eb := p.edKey("e1"), p.edKey("e2"), p.edKey("bob")
		alice := p.identity("alice", e1)
		bob := p.identity("bob", eb)
		page1 := alice.JoinPath("book", "1")
		pk, _ := e2.GetPublicKey()
		txn := p.submitOK(p.signAs(build.Transaction().For(page1).
			AdditionalAuthority(bob, "book").
			UpdateKey(pk, SignatureTypeED25519).FinishTransaction(), page1, e1))
		p.requirePending(txn)

		p.policy(alice.JoinPath("book"), fams(famE), nil)
		p.submitOK(p.signID(txn, bob.JoinPath("book", "1"), eb))
		p.requireFailed(txn, errors.NotAllowed, "has a signature policy")
		_, _, ok := p.keyPage(page1).EntryByKeyHash(keySpec(e2).PublicKeyHash)
		require.False(t, ok)
	})

	t.Run("RemoveKey on a lower page", func(t *testing.T) {
		p := newPolicySim(t, ExecutorVersionV2Wallops, 1)
		e1, m1, e2, m2, m3 := p.edKey("e1"), p.mlKey("m1"), p.edKey("e2"), p.mlKey("m2"), p.mlKey("m3")
		alice := p.identity("alice", e1, m1)
		book := alice.JoinPath("book")
		page1 := book.JoinPath("1")
		page2 := p.page(alice, e2, m2)
		p.threshold(page1, 2)
		p.threshold(page2, 2)
		both := fams(famE, famM)
		p.policy(book, nil, both)

		// Page 1 removes page 2's only ML-DSA-87 key: thresholds are lowered
		rm := build.Transaction().For(page2).UpdateKeyPage().
			Remove().Entry().Hash(keySpec(m2).PublicKeyHash).FinishEntry().FinishOperation().FinishTransaction()
		txn := p.submitOK(p.signAs(rm, page1, e1))
		p.requirePending(txn)
		p.submitOK(p.sign(txn, page1, m1))
		p.requireExecuted(txn)
		require.Equal(t, uint64(1), p.keyPage(page2).AcceptThreshold)

		// Page 2 cannot produce an Accept vote
		txn = p.submitOK(p.signAs(burn(alice), page2, e2))
		p.requirePending(txn)
		require.Nil(t, p.vote(txn, book))

		// Page 1 adds an ML-DSA-87 key to page 2
		add := build.Transaction().For(page2).UpdateKeyPage().
			Add().Entry().Hash(keySpec(m3).PublicKeyHash).FinishEntry().FinishOperation().
			SetThreshold(2).FinishTransaction()
		txn = p.submitOK(p.signAs(add, page1, e1))
		p.submitOK(p.sign(txn, page1, m1))
		p.requireExecuted(txn)

		txn = p.submitOK(p.signAs(burn(alice), page2, e2))
		p.requirePending(txn)
		p.submitOK(p.sign(txn, page2, m3))
		p.requireExecuted(txn)
		p.requireVote(txn, book, VoteTypeAccept, both)
	})

	t.Run("A delegate vote supplies the missing family", func(t *testing.T) {
		p := newPolicySim(t, ExecutorVersionV2Wallops, 1)
		e1, e2, md := p.edKey("e1"), p.edKey("e2"), p.mlKey("d")
		alice := p.identity("alice", e1)
		d := p.identity("d", md)
		book := alice.JoinPath("book")
		page2 := p.page(alice, e2)
		p.addDelegate(page2, d.JoinPath("book"))
		p.threshold(page2, 2)
		both := fams(famE, famM)
		p.policy(book, nil, both)

		txn := p.submitOK(p.signAs(burn(alice), page2, e2))
		p.requirePending(txn)
		p.submitOK(p.sign(txn, d.JoinPath("book", "1"), md).Delegator(page2))
		p.requireExecuted(txn)
		p.requireVote(txn, book, VoteTypeAccept, both)
	})

	t.Run("A higher page editing a lower page needs the policy", func(t *testing.T) {
		p := newPolicySim(t, ExecutorVersionV2Wallops, 1)
		e1, m1, e2 := p.edKey("e1"), p.mlKey("m1"), p.edKey("e2")
		alice := p.identity("alice", e1, m1)
		book := alice.JoinPath("book")
		page1 := book.JoinPath("1")
		page2 := p.page(alice, e2)
		p.policy(book, nil, fams(famE, famM))
		p.threshold(page1, 2)

		txn := p.submitOK(p.signAs(build.Transaction().For(page2).UpdateKeyPage().SetThreshold(1).FinishTransaction(), page1, e1))
		p.requirePending(txn)
		p.submitOK(p.sign(txn, page1, m1))
		p.requireExecuted(txn)
	})

	// Section 7.3: the book's own vote
	for _, c := range []struct {
		name     string
		removed  bool
		build    func(alice *url.URL) build.TransactionBuilder
		disabled bool
	}{
		{"UpdateKeyPage, disabled", false, func(alice *url.URL) build.TransactionBuilder {
			return build.Transaction().For(alice.JoinPath("book", "1")).UpdateKeyPage().SetThreshold(1).FinishTransaction()
		}, true},
		{"UpdateKeyPage, removed", true, func(alice *url.URL) build.TransactionBuilder {
			return build.Transaction().For(alice.JoinPath("book", "1")).UpdateKeyPage().SetThreshold(1).FinishTransaction()
		}, false},
		{"CreateKeyPage, disabled", false, func(alice *url.URL) build.TransactionBuilder {
			return build.Transaction().For(alice.JoinPath("book")).CreateKeyPage().
				WithEntry().Hash(keySpec(newPolicyKey).PublicKeyHash).FinishEntry().FinishTransaction()
		}, true},
		{"UpdateAccountAuth, removed", true, func(alice *url.URL) build.TransactionBuilder {
			return build.Transaction().For(alice.JoinPath("book")).UpdateAccountAuth().
				Add(AccountUrl("carol", "book")).FinishTransaction()
		}, false},
	} {
		t.Run("Book's own vote, "+c.name, func(t *testing.T) {
			for _, withPolicy := range []bool{false, true} {
				p := newPolicySim(t, ExecutorVersionV2Wallops, 1)
				e1, eb := p.edKey("e1"), p.edKey("bob")
				alice := p.identity("alice", e1)
				bob := p.identity("bob", eb)
				ec := p.edKey("carol")
				p.identity("carol", ec)
				book := alice.JoinPath("book")
				UpdateAccount(p, p.sim.DatabaseFor(book), book, func(b *KeyBook) {
					b.Authorities = nil
					b.AddAuthority(bob.JoinPath("book"))
					if !c.removed {
						e, _ := b.AddAuthority(book)
						e.Disabled = c.disabled
					}
				})
				if withPolicy {
					p.policy(book, fams(famE), nil)
				}

				txn := p.submitOK(p.signAs(c.build(alice), bob.JoinPath("book", "1"), eb))
				if c.name == "UpdateAccountAuth, removed" {
					// Carol's book is added and must also sign
					p.submitOK(p.sign(txn, AccountUrl("carol", "book", "1"), ec))
				}
				if !withPolicy {
					p.requireExecuted(txn)
					continue
				}
				p.requirePending(txn)
				p.submitOK(p.sign(txn, alice.JoinPath("book", "1"), e1))
				p.requireExecuted(txn)
				p.requireVote(txn, book, VoteTypeAccept, fams(famE))
			}
		})
	}
}

// Activation: AIP-058 section 12.
func TestSigPolicyActivation(t *testing.T) {
	t.Run("Before V2Wallops", func(t *testing.T) {
		p := newPolicySim(t, ExecutorVersionV2Starbase, 1)
		e1, e2, eb := p.edKey("e1"), p.edKey("e2"), p.edKey("bob")
		alice := p.identity("alice", e1)
		bob := p.identity("bob", eb)
		book := alice.JoinPath("book")
		page1 := book.JoinPath("1")
		p.addDelegate(page1, bob.JoinPath("book"))

		// The envelope is rejected as a whole, as an envelope d1b91dfc5
		// cannot decode
		_, err := p.sim.S.Submit(MustBuild(p, p.signAs(setPolicy(page1, fams(famE), nil).FinishTransaction(), page1, e1)))
		require.ErrorContains(p, err, "unsupported key page operation setSignaturePolicy")

		// AIP-058 section 12: below V2Wallops a book with the fields set votes
		// without reading them, and its votes carry no families
		p.policy(book, fams(famM), fams(famM))
		txn := p.submitOK(p.signAs(burn(alice), page1, e1))
		p.requireExecuted(txn)
		p.requireVote(txn, book, VoteTypeAccept, nil)

		txn = p.submitOK(p.signAs(burn(alice), bob.JoinPath("book", "1"), eb).Delegator(page1))
		p.requireExecuted(txn)
		p.requireVote(txn, book, VoteTypeAccept, nil)

		// AIP-058 section 12: below V2Wallops UpdateKey does not read the
		// policy
		pk, _ := e2.GetPublicKey()
		txn = p.submitOK(p.signAs(build.Transaction().For(page1).UpdateKey(pk, SignatureTypeED25519).FinishTransaction(), page1, e1))
		p.requireExecuted(txn)
	})

	t.Run("Vote held across activation", func(t *testing.T) {
		p := newPolicySim(t, ExecutorVersionV2Starbase, 1)
		eb := p.edKey("bob")
		bob := p.identity("bob", eb)
		alice := p.identity("alice")
		carol := p.identity("carol")
		p.addDelegate(alice.JoinPath("book", "1"), bob.JoinPath("book"))
		p.addDelegate(carol.JoinPath("book", "1"), bob.JoinPath("book"))
		p.policy(alice.JoinPath("book"), fams(famE), nil)
		p.sim.StepUntil(DnHeight(1).OnPartition("BVN0"))

		hold := p.sim.S.BlockIndex(Directory) + 60
		held := func(u *url.URL) build.TransactionBuilder {
			return build.Transaction().For(u.JoinPath("tokens")).HoldUntil(HoldUntilOptions{MinorBlock: hold}).BurnTokens(1, 0).FinishTransaction()
		}
		ta, stsA := p.submit(p.signAs(held(alice), bob.JoinPath("book", "1"), eb).Delegator(alice, "book", "1"))
		require.NoError(t, stsA[0].AsError())
		tc, stsC := p.submit(p.signAs(held(carol), bob.JoinPath("book", "1"), eb).Delegator(carol, "book", "1"))
		require.NoError(t, stsC[0].AsError())
		p.sim.StepN(5)

		// Activate V2Wallops
		var timestamp uint64
		st := p.sim.SubmitTxnSuccessfully(MustBuild(t,
			build.Transaction().For(DnUrl()).
				ActivateProtocolVersion(ExecutorVersionV2Wallops).
				SignWith(DnUrl(), Operators, "1").Version(1).Timestamp(&timestamp).Signer(p.sim.SignWithNode(Directory, 0))))
		p.sim.StepUntilN(500, Txn(st.TxID).Succeeds(), VersionIs(ExecutorVersionV2Wallops))
		require.Less(t, p.sim.S.BlockIndex(Directory), hold)
		p.requirePending(ta)
		p.requirePending(tc)

		// Release the held votes
		p.sim.StepN(int(hold) - int(p.sim.S.BlockIndex(Directory)) + 2)
		p.submitOK(p.signAs(burn(bob), bob.JoinPath("book", "1"), eb))
		// Carol's page, without a policy, accepts the released vote; Alice's
		// page, with Accepted = {ed25519}, refuses it
		p.requireExecuted(tc)
		p.requireVote(tc, carol.JoinPath("book"), VoteTypeAccept, nil)
		p.requirePending(ta)
		require.Zero(t, p.signatureSet(ta, alice.JoinPath("book", "1")))
		require.Nil(t, p.vote(ta, alice.JoinPath("book")))
	})
}

// Operators: AIP-058 section 8.
func TestSigPolicyOperators(t *testing.T) {
	p := newPolicySim(t, ExecutorVersionV2Wallops, 2)
	var timestamp uint64
	dnPage := DnUrl().JoinPath(Operators, "1")

	st := p.sim.SubmitTxnSuccessfully(MustBuild(t,
		build.Transaction().For(dnPage).UpdateKeyPage().SetSignaturePolicy(fams(famE), fams(famE)).
			SignWith(dnPage).Version(1).Timestamp(&timestamp).Signer(p.sim.SignWithNode(Directory, 0))))
	p.sim.StepUntil(Txn(st.TxID).Succeeds())
	p.sim.StepN(30)

	for _, part := range p.sim.Partitions() {
		book := PartitionUrl(part.ID).JoinPath(Operators)
		b := GetAccount[*KeyBook](t, p.sim.Database(part.ID), book)
		require.Equal(t, fams(famE), b.AcceptedFamilies, "%v", book)
		require.Equal(t, fams(famE), b.RequiredFamilies, "%v", book)

		pg := GetAccount[*KeyPage](t, p.sim.Database(part.ID), book.JoinPath("1"))
		require.Equal(t, uint64(1), pg.AcceptThreshold)
	}

	// The operators can still act
	st = p.sim.SubmitTxnSuccessfully(MustBuild(t,
		build.Transaction().For(dnPage).UpdateKeyPage().SetSignaturePolicy(nil, nil).
			SignWith(dnPage).Version(2).Timestamp(&timestamp).Signer(p.sim.SignWithNode(Directory, 0))))
	p.sim.StepUntil(Txn(st.TxID).Succeeds())
	p.sim.StepN(30)
	for _, part := range p.sim.Partitions() {
		b := GetAccount[*KeyBook](t, p.sim.Database(part.ID), PartitionUrl(part.ID).JoinPath(Operators))
		require.False(t, b.HasSignaturePolicy())
	}
}

var newPolicyKey = func() *address.PrivateKey {
	return build.Identity("keys").Book("book").Page(1).GenerateKey(SignatureTypeED25519, "new page key").(*address.PrivateKey)
}()
