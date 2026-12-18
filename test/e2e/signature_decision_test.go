// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package e2e

import (
	"crypto/ed25519"
	"crypto/sha256"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core"
	"gitlab.com/accumulatenetwork/accumulate/pkg/build"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/network"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	. "gitlab.com/accumulatenetwork/accumulate/protocol"
	. "gitlab.com/accumulatenetwork/accumulate/test/harness"
	. "gitlab.com/accumulatenetwork/accumulate/test/helpers"
	"gitlab.com/accumulatenetwork/accumulate/test/simulator"
	acctesting "gitlab.com/accumulatenetwork/accumulate/test/testing"
)

// signedDecisionCase is a 2-of-2 page, alice/book/1, with a transaction that
// the first key has initiated. The second signature is made by each subtest.
type signedDecisionCase struct {
	sim  *Sim
	txn  *Transaction
	key2 ed25519.PrivateKey
	bob  *url.URL
	bobK ed25519.PrivateKey
}

func newSignedDecisionCase(t *testing.T, patch uint64) *signedDecisionCase {
	c := new(signedDecisionCase)
	alice := url.MustParse("alice")
	c.bob = url.MustParse("bob")
	key1 := acctesting.GenerateKey(alice)
	c.key2 = acctesting.GenerateKey(alice, 2)
	c.bobK = acctesting.GenerateKey(c.bob)

	c.sim = NewSim(t,
		simulator.SimpleNetwork(t.Name(), 1, 1),
		simulator.GenesisWith(GenesisTime, &core.GlobalValues{
			ExecutorVersion: ExecutorVersionV2Kourou,
			Globals:         &NetworkGlobals{KourouPatch: patch},
		}),
	)
	sim := c.sim

	MakeIdentity(t, sim.DatabaseFor(alice), alice, key1[32:])
	MakeIdentity(t, sim.DatabaseFor(c.bob), c.bob, c.bobK[32:])
	CreditCredits(t, sim.DatabaseFor(c.bob), c.bob.JoinPath("book", "1"), 1e9)
	h := sha256.Sum256(c.key2[32:])
	UpdateAccount(t, sim.DatabaseFor(alice), alice.JoinPath("book", "1"), func(page *KeyPage) {
		page.CreditBalance = 1e9
		page.AddKeySpec(&KeySpec{PublicKeyHash: h[:]})
		page.AddKeySpec(&KeySpec{Delegate: c.bob.JoinPath("book")})
		page.AcceptThreshold = 2
	})
	MakeAccount(t, sim.DatabaseFor(alice), &TokenAccount{Url: alice.JoinPath("tokens"), TokenUrl: AcmeUrl()})

	env := MustBuild(t,
		build.Transaction().For(alice).
			CreateDataAccount(alice, "data").
			SignWith(alice, "book", "1").Version(1).Timestamp(1).PrivateKey(key1))
	c.txn = env.Transaction[0]
	sim.SubmitTxnSuccessfully(env)
	sim.StepUntil(Txn(c.txn.ID()).IsPending())
	return c
}

// keySig makes the second key's signature. If merkle is true it signs the
// Merkle initiator hash of outer (the signature itself if outer is nil), and
// otherwise the full metadata.
func (c *signedDecisionCase) keySig(t *testing.T, key ed25519.PrivateKey, signer *url.URL, vote VoteType, memo string, merkle bool, wrap func(*ED25519Signature) UserSignature) UserSignature {
	sig := &ED25519Signature{
		PublicKey:     key[32:],
		Signer:        signer,
		SignerVersion: 1,
		Timestamp:     2,
		Vote:          vote,
		Memo:          memo,
	}
	var outer UserSignature = sig
	if wrap != nil {
		outer = wrap(sig)
	}
	var md []byte
	if merkle {
		h, err := outer.Initiator()
		require.NoError(t, err)
		md = h.MerkleHash()
	} else {
		md = outer.Metadata().Hash()
	}
	SignED25519(sig, key, md, c.txn.GetHash())
	require.True(t, outer.Verify(outer, c.txn), "the signature must be valid")
	return outer
}

// submit submits the signature and returns its status once it is processed,
// or when it is refused at submission.
func (c *signedDecisionCase) submit(t *testing.T, sig Signature) *TransactionStatus {
	st := c.sim.Submit(&messaging.Envelope{Messages: []messaging.Message{
		&messaging.SignatureMessage{Signature: sig, TxID: c.txn.ID()},
	}})
	var mine *TransactionStatus
	for _, s := range st {
		h := s.TxID.Hash()
		if string(h[:]) == string(sig.Hash()) {
			mine = s
		}
	}
	require.NotNil(t, mine, "the signature's status")
	if mine.Error != nil {
		return mine
	}
	c.sim.StepUntil(Sig(mine.TxID).Completes())
	r := c.sim.QueryMessage(mine.TxID, nil)
	return &TransactionStatus{Code: r.Status, Error: r.Error}
}

// From KourouPatch1 on, a signature that verifies only in the Merkle form,
// which does not cover the vote, memo or data, counts only as an Accept with
// no memo or data. Under v2-kourou without the patch it counts as before.
func TestSignatureCoversItsDecision(t *testing.T) {
	alicePage := url.MustParse("alice/book/1")
	type tc struct {
		vote   VoteType
		memo   string
		merkle bool
		refuse bool // with the patch
	}
	cases := map[string]tc{
		"MerkleAccept":       {VoteTypeAccept, "", true, false},
		"MerkleReject":       {VoteTypeReject, "", true, true},
		"MerkleAcceptMemo":   {VoteTypeAccept, "memo", true, true},
		"FullReject":         {VoteTypeReject, "", false, false},
		"FullAcceptWithMemo": {VoteTypeAccept, "memo", false, false},
	}
	for name, x := range cases {
		t.Run(name, func(t *testing.T) {
			for _, patch := range []uint64{network.KourouPatch1, 0} {
				c := newSignedDecisionCase(t, patch)
				st := c.submit(t, c.keySig(t, c.key2, alicePage, x.vote, x.memo, x.merkle, nil))
				if patch > 0 && x.refuse {
					require.Equal(t, errors.BadRequest, st.Code, "patched")
					require.Contains(t, st.Error.Message, "Merkle form")
				} else {
					require.Nil(t, st.Error, "patch %d", patch)
				}
			}
		})
	}

	t.Run("DelegatedMerkleReject", func(t *testing.T) {
		for _, patch := range []uint64{network.KourouPatch1, 0} {
			c := newSignedDecisionCase(t, patch)
			sig := c.keySig(t, c.bobK, url.MustParse("bob/book/1"), VoteTypeReject, "", true, func(s *ED25519Signature) UserSignature {
				return &DelegatedSignature{Signature: s, Delegator: alicePage}
			})
			st := c.submit(t, sig)
			if patch > 0 {
				require.Equal(t, errors.BadRequest, st.Code, "patched")
			} else {
				require.Nil(t, st.Error, "kourou")
			}
		}
	})
}

// From KourouPatch1 on, a signature whose TransactionHash is set must name the
// transaction it is processed for. Under v2-kourou without the patch the field
// is not checked.
func TestSignatureNamesItsTransaction(t *testing.T) {
	alicePage := url.MustParse("alice/book/1")
	run := func(t *testing.T, patch uint64, set func(*Transaction) [32]byte) *TransactionStatus {
		c := newSignedDecisionCase(t, patch)
		sig := c.keySig(t, c.key2, alicePage, VoteTypeAccept, "", false, nil).(*ED25519Signature)
		sig.TransactionHash = set(c.txn)
		return c.submit(t, sig)
	}
	other := func(*Transaction) [32]byte { return sha256.Sum256([]byte("another transaction")) }
	same := func(txn *Transaction) [32]byte { return *(*[32]byte)(txn.GetHash()) }
	zero := func(*Transaction) [32]byte { return [32]byte{} }

	t.Run("Patched", func(t *testing.T) {
		st := run(t, network.KourouPatch1, other)
		require.Equal(t, errors.BadRequest, st.Code)
		require.Contains(t, st.Error.Message, "signature names transaction")
		require.Nil(t, run(t, network.KourouPatch1, same).Error)
		require.Nil(t, run(t, network.KourouPatch1, zero).Error)
	})
	t.Run("Kourou", func(t *testing.T) {
		require.Nil(t, run(t, 0, other).Error)
	})
}
