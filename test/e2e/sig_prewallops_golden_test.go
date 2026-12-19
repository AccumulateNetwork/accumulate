// Copyright 2025 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package e2e

import (
	"crypto/sha256"
	"fmt"
	"math/big"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/pkg/build"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	. "gitlab.com/accumulatenetwork/accumulate/protocol"
	. "gitlab.com/accumulatenetwork/accumulate/test/harness"
	. "gitlab.com/accumulatenetwork/accumulate/test/helpers"
	"gitlab.com/accumulatenetwork/accumulate/test/simulator"
	acctesting "gitlab.com/accumulatenetwork/accumulate/test/testing"
)

// preWallopsGolden is the outcome of the workload of
// TestPreWallopsResultsUnchanged at V2Starbase, recorded at 7541d2bc2 (ML-DSA-87
// merged with main, before AIP-058): the status and credit cost of each
// transaction, the hash of each authority vote
// and the hash of each account's state. State roots are not compared: the
// simulator does not reproduce them from run to run.
const preWallopsGolden = `
send tokens: submit="" status=delivered fee=300
  vote acc://alice.acme/book accept f1b1daa78c597899b3584db7c39d8aac080f4921f1316d6239c6e7adc56ab621
set threshold: submit="" status=delivered fee=300
  vote acc://alice.acme/book accept ae48b8437917f6777b46e7e00c9e5f080004f39a3c401fcc28d015bfbfcd4a90
multisig: submit="" status=delivered fee=11
  vote acc://alice.acme/book accept 5f3bd377944e1e24909c36b977a1dd26dfb63a358c7726e3288482a679f03fe2
accept and reject: submit="" status=pending fee=11
delegated: submit="" status=delivered fee=11
  vote acc://alice.acme/book accept 5e7ed9045ae423004355f834aa5ddf2a02cccc338b5f173c72a10964868d0260
nested delegated: submit="" status=delivered fee=12
  vote acc://alice.acme/book accept ebf5dc429d5678772099146c027bf83b0fa2f7addbd851381799f10d9643d342
update key: submit="" status=delivered fee=300
  vote acc://bob.acme/book accept a80a0033cf89337305a80a0378829b0581073b6606d6648a3fc5b9832c39c9ca
create key page: submit="" status=delivered fee=10001
  vote acc://alice.acme/book accept 4e5789f201a539fecc0b2bd3bb4f065e251f2ddaa6fab8c2bd379ae0a12a3a3c
acc://alice.acme/book/1: a2c48d8677ae7c954b44889e237d7166a18d64d0f278c05a0f10f82c42d07032
acc://alice.acme/book: cb1a6124e4566303adf8d31adfa03755c67aaac3cc432bfe48c6c499284d6d8b
acc://alice.acme/book/2: 82c33fb24060833795f9075561450029ec01ff235a5a15fd7534e54cba130b60
acc://alice.acme/tokens: cd9c3e1345e1a072296bc3891b501e153767593cb3df8f493e0679052c9a7707
acc://bob.acme/book/1: 655864716058db4cd1b4008091b5bd9578a2d5baadf801fc2c490d4a4aa5dba9
acc://bob.acme/tokens: 15b9d6efbd5ffe7a8764283cc0e1bf46f83e615144acf911dc3f4c31f344c712
acc://carol.acme/book/1: 4746081f474c53e95796c1bbb514b5d2b1a85a5f758b9cc33fdd7ff5647b2901
`

// AIP-058 section 12: a fixed workload of multisignature, delegated, nested
// delegated, rejected, UpdateKey and key page transactions on one BVN at
// V2Starbase gives the statuses, fees, votes and account states recorded at
// 7541d2bc2. Set PREWALLOPS_GOLDEN=print to print the outcome instead of
// comparing it.
func TestPreWallopsResultsUnchanged(t *testing.T) {
	g := new(core.GlobalValues)
	g.ExecutorVersion = ExecutorVersionV2Starbase
	g.Globals = new(NetworkGlobals)
	g.Globals.OperatorAcceptThreshold.Set(1, 100)
	sim := NewSim(t,
		simulator.SimpleNetwork("PreWallops", 1, 1),
		simulator.GenesisWith(GenesisTime, g),
	)

	alice := AccountUrl("alice")
	bob := AccountUrl("bob")
	carol := AccountUrl("carol")
	alicePage := alice.JoinPath("book", "1")
	bobPage := bob.JoinPath("book", "1")
	carolPage := carol.JoinPath("book", "1")
	a1 := acctesting.GenerateKey(alice, 1)
	a2 := acctesting.GenerateKey(alice, 2)
	bk := acctesting.GenerateKey(bob)
	bk2 := acctesting.GenerateKey(bob, "new")
	ck := acctesting.GenerateKey(carol)
	MakeIdentity(t, sim.DatabaseFor(alice), alice, a1[32:], a2[32:])
	MakeIdentity(t, sim.DatabaseFor(bob), bob, bk[32:])
	MakeIdentity(t, sim.DatabaseFor(carol), carol, ck[32:])
	for _, p := range []*url.URL{alicePage, bobPage, carolPage} {
		CreditCredits(t, sim.DatabaseFor(p), p, 1e9)
	}
	MakeAccount(t, sim.DatabaseFor(alice), &TokenAccount{Url: alice.JoinPath("tokens"), TokenUrl: AcmeUrl(), Balance: *big.NewInt(1e15)})
	MakeAccount(t, sim.DatabaseFor(bob), &TokenAccount{Url: bob.JoinPath("tokens"), TokenUrl: AcmeUrl()})
	UpdateAccount(t, sim.DatabaseFor(alice), alicePage, func(p *KeyPage) {
		p.AddKeySpec(&KeySpec{Delegate: bob.JoinPath("book")})
	})
	UpdateAccount(t, sim.DatabaseFor(bob), bobPage, func(p *KeyPage) {
		p.AddKeySpec(&KeySpec{Delegate: carol.JoinPath("book")})
	})

	credits := func(u *url.URL) uint64 {
		return GetAccount[*KeyPage](t, sim.DatabaseFor(u), u).CreditBalance
	}
	status := func(txid *url.TxID) *TransactionStatus {
		var st *TransactionStatus
		View(t, sim.DatabaseFor(txid.Account()), func(batch *database.Batch) {
			h := txid.Hash()
			var err error
			st, err = batch.Transaction(h[:]).Status().Get()
			require.NoError(t, err)
		})
		return st
	}
	votes := func(txid *url.TxID) []string {
		var out []string
		View(t, sim.DatabaseFor(txid.Account()), func(batch *database.Batch) {
			account := batch.Account(txid.Account())
			history, err := account.Transaction(txid.Hash()).History().Get()
			require.NoError(t, err)
			for _, i := range history {
				h, err := account.SignatureChain().Entry(int64(i))
				require.NoError(t, err)
				msg, err := batch.Message(*(*[32]byte)(h)).Main().Get()
				require.NoError(t, err)
				sig, ok := messaging.UnwrapAs[*messaging.SignatureMessage](msg)
				if !ok {
					continue
				}
				if auth, ok := sig.Signature.(*AuthoritySignature); ok {
					out = append(out, fmt.Sprintf("%v %v %x", auth.Authority, auth.Vote, auth.Hash()))
				}
			}
		})
		return out
	}

	var out []string
	var ts uint64
	next := func() uint64 { ts++; return ts }
	submit := func(b build.SignatureBuilder) (*url.TxID, string) {
		t.Helper()
		env := MustBuild(t, b)
		var errs []string
		for _, st := range sim.Submit(env) {
			if st.Error != nil {
				errs = append(errs, fmt.Sprintf("%v %s", st.Code, st.Error.Message))
			}
		}
		sim.StepN(15)
		return env.Transaction[0].ID(), strings.Join(errs, "; ")
	}
	record := func(name string, payer *url.URL, before uint64, txid *url.TxID, errs string) {
		t.Helper()
		sim.StepN(15)
		st := status(txid)
		out = append(out, fmt.Sprintf("%s: submit=%q status=%v fee=%d", name, errs, st.Code, before-credits(payer)))
		for _, v := range votes(txid) {
			out = append(out, "  vote "+v)
		}
	}
	tokens := func() build.TransactionBuilder {
		return build.Transaction().For(alice, "tokens").BurnTokens(1, AcmePrecisionPower).FinishTransaction()
	}

	// Single signature, then 2-of-2
	before := credits(alicePage)
	txid, errs := submit(build.Transaction().For(alice, "tokens").
		SendTokens(5, AcmePrecisionPower).To(bob, "tokens").
		SignWith(alicePage).Version(1).Timestamp(next()).PrivateKey(a1))
	record("send tokens", alicePage, before, txid, errs)

	before = credits(alicePage)
	txid, errs = submit(build.Transaction().For(alicePage).UpdateKeyPage().SetThreshold(2).
		SignWith(alicePage).Version(1).Timestamp(next()).PrivateKey(a1))
	record("set threshold", alicePage, before, txid, errs)

	before = credits(alicePage)
	txid, errs = submit(tokens().SignWith(alicePage).Version(2).Timestamp(next()).PrivateKey(a1))
	_, errs2 := submit(build.SignatureForTxID(txid).Url(alicePage).Version(2).Timestamp(next()).PrivateKey(a2))
	record("multisig", alicePage, before, txid, errs+errs2)

	// Accept and reject: the page abstains
	before = credits(alicePage)
	txid, errs = submit(tokens().SignWith(alicePage).Version(2).Timestamp(next()).PrivateKey(a1))
	_, errs2 = submit(build.SignatureForTxID(txid).Url(alicePage).Version(2).Timestamp(next()).PrivateKey(a2).Reject())
	record("accept and reject", alicePage, before, txid, errs+errs2)

	// Delegated across partitions, then a key of the page
	before = credits(bobPage)
	txid, errs = submit(tokens().SignWith(bobPage).Delegator(alicePage).Version(1).Timestamp(next()).PrivateKey(bk))
	_, errs2 = submit(build.SignatureForTxID(txid).Url(alicePage).Version(2).Timestamp(next()).PrivateKey(a1))
	record("delegated", bobPage, before, txid, errs+errs2)

	// Nested delegation
	before = credits(carolPage)
	txid, errs = submit(tokens().SignWith(carolPage).Delegator(bobPage).Delegator(alicePage).Version(1).Timestamp(next()).PrivateKey(ck))
	_, errs2 = submit(build.SignatureForTxID(txid).Url(alicePage).Version(2).Timestamp(next()).PrivateKey(a2))
	record("nested delegated", carolPage, before, txid, errs+errs2)

	// UpdateKey
	before = credits(bobPage)
	txid, errs = submit(build.Transaction().For(bobPage).UpdateKey(bk2[32:], SignatureTypeED25519).
		SignWith(bobPage).Version(1).Timestamp(next()).PrivateKey(bk))
	record("update key", bobPage, before, txid, errs)

	// CreateKeyPage, 2-of-2
	before = credits(alicePage)
	txid, errs = submit(build.Transaction().For(alice, "book").
		CreateKeyPage().WithEntry().Key(bk2[32:], SignatureTypeED25519).FinishEntry().
		SignWith(alicePage).Version(2).Timestamp(next()).PrivateKey(a1))
	_, errs2 = submit(build.SignatureForTxID(txid).Url(alicePage).Version(2).Timestamp(next()).PrivateKey(a2))
	record("create key page", alicePage, before, txid, errs+errs2)

	sim.StepN(20)

	for _, u := range []*url.URL{alicePage, alice.JoinPath("book"), alice.JoinPath("book", "2"), alice.JoinPath("tokens"), bobPage, bob.JoinPath("tokens"), carolPage} {
		acct := GetAccount[Account](t, sim.DatabaseFor(u), u)
		b, err := acct.MarshalBinary()
		require.NoError(t, err)
		out = append(out, fmt.Sprintf("%v: %x", u, sha256.Sum256(b)))
	}
	got := "\n" + strings.Join(out, "\n") + "\n"
	if os.Getenv("PREWALLOPS_GOLDEN") == "print" {
		fmt.Printf("PREWALLOPS_GOLDEN_BEGIN%sPREWALLOPS_GOLDEN_END\n", got)
		return
	}
	require.Equal(t, preWallopsGolden, got)
}
