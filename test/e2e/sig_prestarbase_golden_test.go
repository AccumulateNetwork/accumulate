// Copyright 2026 The Accumulate Authors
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
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	. "gitlab.com/accumulatenetwork/accumulate/protocol"
	. "gitlab.com/accumulatenetwork/accumulate/test/harness"
	. "gitlab.com/accumulatenetwork/accumulate/test/helpers"
	"gitlab.com/accumulatenetwork/accumulate/test/simulator"
	acctesting "gitlab.com/accumulatenetwork/accumulate/test/testing"
)

// preStarbaseGolden is the outcome of the workload of
// TestPreStarbaseResultsUnchanged at each version before V2Starbase on this
// line, recorded with the release before V2Starbase (7942501af): the status
// and credit cost of each transaction and the hash of each account's state at
// the end.
var preStarbaseGolden = map[ExecutorVersion]string{
	ExecutorVersionV2Kourou: `
send tokens: submit="" status=delivered fee=300
burn tokens: submit="" status=delivered fee=10
create data account: submit="" status=delivered fee=2500
write data: submit="" status=delivered fee=20
memo 700: submit="" status=delivered fee=13
memo 1100: submit="badRequest signature size exceeds 1024 byte entry limit" status=Status:0 fee=0
Merkle initiator: submit="" status=delivered fee=10
create key page: submit="" status=delivered fee=10000
delegated: submit="" status=delivered fee=301
add key: submit="" status=delivered fee=300
acc://alice.acme/book/1: b5c9f175032d601c419f162480ea2145f561052ae58f7743e6e5fbe9686e714d
acc://alice.acme/book/2: 61d925b3db24e2156733d1790870ca16f1173b157885e016cd1a2f6022a21505
acc://alice.acme/tokens: 37fef13ff3a0ac87e44c4c954905ce4fdff6d04721cbedd0a41fee09d849b8fc
acc://alice.acme/data: e1276be9abbee9d932b95a8a8e492137b9c9f4478f1f245f5f41f1dec36a5c62
acc://bob.acme/book/1: 126704ccf3a2163702ff6cc6236cfe347e603a42d3d916875d32bb3fa11802fb
acc://bob.acme/tokens: b0f50fb095e759c3f6c9daeff33ebd692f66b7a230c252181902afcc851f9368
`,
	ExecutorVersionV2Canaveral: `
send tokens: submit="" status=delivered fee=300
burn tokens: submit="" status=delivered fee=10
create data account: submit="" status=delivered fee=2500
write data: submit="" status=delivered fee=20
memo 700: submit="" status=delivered fee=13
memo 1100: submit="badRequest signature size exceeds 1024 byte entry limit" status=Status:0 fee=0
Merkle initiator: submit="" status=delivered fee=10
create key page: submit="" status=delivered fee=10000
delegated: submit="" status=delivered fee=301
add key: submit="" status=delivered fee=300
acc://alice.acme/book/1: b5c9f175032d601c419f162480ea2145f561052ae58f7743e6e5fbe9686e714d
acc://alice.acme/book/2: 61d925b3db24e2156733d1790870ca16f1173b157885e016cd1a2f6022a21505
acc://alice.acme/tokens: 37fef13ff3a0ac87e44c4c954905ce4fdff6d04721cbedd0a41fee09d849b8fc
acc://alice.acme/data: e1276be9abbee9d932b95a8a8e492137b9c9f4478f1f245f5f41f1dec36a5c62
acc://bob.acme/book/1: 126704ccf3a2163702ff6cc6236cfe347e603a42d3d916875d32bb3fa11802fb
acc://bob.acme/tokens: b0f50fb095e759c3f6c9daeff33ebd692f66b7a230c252181902afcc851f9368
`,
}

// A fixed classical workload at V2Kourou and at V2Canaveral gives the same
// statuses, fees and account states as the release before V2Starbase. Set PRESTARBASE_GOLDEN=print
// to print the outcome instead of comparing it.
func TestPreStarbaseResultsUnchanged(t *testing.T) {
	for _, version := range []ExecutorVersion{ExecutorVersionV2Kourou, ExecutorVersionV2Canaveral} {
		t.Run(version.String(), func(t *testing.T) { testPreStarbaseResultsUnchanged(t, version) })
	}
}

func testPreStarbaseResultsUnchanged(t *testing.T, version ExecutorVersion) {
	g := new(core.GlobalValues)
	g.ExecutorVersion = version
	g.Globals = new(NetworkGlobals)
	g.Globals.OperatorAcceptThreshold.Set(1, 100)
	sim := NewSim(t,
		simulator.SimpleNetwork("PreStarbase", 1, 1),
		simulator.GenesisWith(GenesisTime, g),
	)

	alice := AccountUrl("alice")
	bob := AccountUrl("bob")
	alicePage := alice.JoinPath("book", "1")
	bobPage := bob.JoinPath("book", "1")
	aliceKey := acctesting.GenerateKey(alice)
	bobKey := acctesting.GenerateKey(bob)
	newKey := acctesting.GenerateKey(alice, "new")
	MakeIdentity(t, sim.DatabaseFor(alice), alice, aliceKey[32:])
	MakeIdentity(t, sim.DatabaseFor(bob), bob, bobKey[32:])
	CreditCredits(t, sim.DatabaseFor(alice), alicePage, 1e9)
	CreditCredits(t, sim.DatabaseFor(bob), bobPage, 1e9)
	MakeAccount(t, sim.DatabaseFor(alice), &TokenAccount{Url: alice.JoinPath("tokens"), TokenUrl: AcmeUrl(), Balance: *big.NewInt(1e15)})
	MakeAccount(t, sim.DatabaseFor(bob), &TokenAccount{Url: bob.JoinPath("tokens"), TokenUrl: AcmeUrl()})
	UpdateAccount(t, sim.DatabaseFor(alice), alicePage, func(p *KeyPage) {
		p.AddKeySpec(&KeySpec{Delegate: bob.JoinPath("book")})
	})

	credits := func(u *url.URL) uint64 {
		return GetAccount[*KeyPage](t, sim.DatabaseFor(u), u).CreditBalance
	}

	var out []string
	var ts uint64
	step := func(name string, payer *url.URL, b build.SignatureBuilder) {
		t.Helper()
		before := credits(payer)
		env := MustBuild(t, b)
		txid := env.Transaction[0].ID()
		sts := sim.Submit(env)
		var errs []string
		for _, st := range sts {
			if st.Error != nil {
				errs = append(errs, fmt.Sprintf("%v %s", st.Code, st.Error.Message))
			}
		}
		status := func() *TransactionStatus {
			var st *TransactionStatus
			View(t, sim.DatabaseFor(txid.Account()), func(batch *database.Batch) {
				h := txid.Hash()
				var err error
				st, err = batch.Transaction(h[:]).Status().Get()
				require.NoError(t, err)
			})
			return st
		}

		// Step until the transaction is delivered or fails, or 50 blocks,
		// then let synthetic messages and refunds settle
		for i := 0; i < 50; i++ {
			sim.Step()
			if st := status(); st.Delivered() || st.Failed() {
				break
			}
		}
		sim.StepN(10)
		st := status()
		out = append(out, fmt.Sprintf("%s: submit=%q status=%v fee=%d", name, strings.Join(errs, "; "), st.Code, before-credits(payer)))
	}
	next := func() uint64 { ts++; return ts }

	step("send tokens", alicePage, build.Transaction().For(alice, "tokens").
		SendTokens(5, AcmePrecisionPower).To(bob, "tokens").
		SignWith(alicePage).Version(1).Timestamp(next()).PrivateKey(aliceKey))

	step("burn tokens", alicePage, build.Transaction().For(alice, "tokens").
		BurnTokens(1, AcmePrecisionPower).
		SignWith(alicePage).Version(1).Timestamp(next()).PrivateKey(aliceKey))

	step("create data account", alicePage, build.Transaction().For(alice).
		CreateDataAccount(alice, "data").
		SignWith(alicePage).Version(1).Timestamp(next()).PrivateKey(aliceKey))

	step("write data", alicePage, build.Transaction().For(alice, "data").
		WriteData().Entry(&DoubleHashDataEntry{Data: [][]byte{[]byte(strings.Repeat("d", 200))}}).
		SignWith(alicePage).Version(1).Timestamp(next()).PrivateKey(aliceKey))

	step("memo 700", alicePage, build.Transaction().For(alice, "tokens").
		BurnTokens(1, AcmePrecisionPower).
		SignWith(alicePage).Version(1).Timestamp(next()).PrivateKey(aliceKey).Memo(strings.Repeat("m", 700)))

	step("memo 1100", alicePage, build.Transaction().For(alice, "tokens").
		BurnTokens(1, AcmePrecisionPower).
		SignWith(alicePage).Version(1).Timestamp(next()).PrivateKey(aliceKey).Memo(strings.Repeat("m", 1100)))

	merkle := build.Transaction().For(alice, "tokens").
		BurnTokens(1, AcmePrecisionPower).
		SignWith(alicePage).Version(1).Timestamp(next()).PrivateKey(aliceKey)
	merkle.InitMerkle = true //nolint:staticcheck // SA1019: deliberately testing the deprecated Merkle initiator before Starbase
	step("Merkle initiator", alicePage, merkle)

	step("create key page", alicePage, build.Transaction().For(alice, "book").
		CreateKeyPage().WithEntry().Key(newKey[32:], SignatureTypeED25519).FinishEntry().
		SignWith(alicePage).Version(1).Timestamp(next()).PrivateKey(aliceKey))

	step("delegated", bobPage, build.Transaction().For(alice, "tokens").
		SendTokens(2, AcmePrecisionPower).To(bob, "tokens").
		SignWith(bobPage).Delegator(alicePage).Version(1).Timestamp(1).PrivateKey(bobKey))

	step("add key", alicePage, build.Transaction().For(alicePage).
		UpdateKeyPage().Add().Entry().Key(newKey[32:], SignatureTypeED25519).FinishEntry().FinishOperation().
		SignWith(alicePage).Version(1).Timestamp(next()).PrivateKey(aliceKey))

	for _, u := range []*url.URL{alicePage, alice.JoinPath("book", "2"), alice.JoinPath("tokens"), alice.JoinPath("data"), bobPage, bob.JoinPath("tokens")} {
		acct := GetAccount[Account](t, sim.DatabaseFor(u), u)
		b, err := acct.MarshalBinary()
		require.NoError(t, err)
		out = append(out, fmt.Sprintf("%v: %x", u, sha256.Sum256(b)))
	}

	got := "\n" + strings.Join(out, "\n") + "\n"
	if os.Getenv("PRESTARBASE_GOLDEN") == "print" {
		fmt.Printf("PRESTARBASE_GOLDEN_BEGIN %v%sPRESTARBASE_GOLDEN_END\n", version, got)
		return
	}
	require.Equal(t, preStarbaseGolden[version], got)
}
