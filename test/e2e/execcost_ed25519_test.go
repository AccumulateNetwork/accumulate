// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package e2e

// Measures block execution time of N valid Ed25519 signatures. Runs only with
// EXECCOST=1. EXECCOST_COUNT sets N (default 2540). EXECCOST_MULTI=1 puts each
// signature on its own pending transaction instead of one shared transaction.

import (
	"crypto/ed25519"
	"crypto/sha256"
	"fmt"
	"math/big"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core"
	"gitlab.com/accumulatenetwork/accumulate/pkg/build"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/address"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	. "gitlab.com/accumulatenetwork/accumulate/protocol"
	. "gitlab.com/accumulatenetwork/accumulate/test/harness"
	. "gitlab.com/accumulatenetwork/accumulate/test/helpers"
	"gitlab.com/accumulatenetwork/accumulate/test/simulator"
	acctesting "gitlab.com/accumulatenetwork/accumulate/test/testing"
)

func TestExecCostEd25519(t *testing.T) {
	if os.Getenv("EXECCOST") == "" {
		t.Skip("measurement run; set EXECCOST=1")
	}
	n := 2540
	if s := os.Getenv("EXECCOST_COUNT"); s != "" {
		v, err := strconv.Atoi(s)
		require.NoError(t, err)
		n = v
	}
	multi := os.Getenv("EXECCOST_MULTI") != ""
	version := ExecutorVersionV2Kourou
	if s := os.Getenv("EXECCOST_VERSION"); s != "" {
		v, err := strconv.Atoi(s)
		require.NoError(t, err)
		version = ExecutorVersion(v)
	}

	g := new(core.GlobalValues)
	g.ExecutorVersion = version
	g.Globals = new(NetworkGlobals)
	g.Globals.OperatorAcceptThreshold.Set(1, 100)
	sim := NewSim(t, simulator.SimpleNetwork(t.Name(), 1, 1), simulator.GenesisWith(GenesisTime, g))

	alice := AccountUrl("alice")
	edKey := acctesting.GenerateKey(alice)
	MakeIdentity(t, sim.DatabaseFor(alice), alice, edKey[32:])
	MakeAccount(t, sim.DatabaseFor(alice), &TokenAccount{Url: alice.JoinPath("tokens"), TokenUrl: AcmeUrl(), Balance: *big.NewInt(1e15)})
	page := alice.JoinPath("book", "1")
	CreditCredits(t, sim.DatabaseFor(alice), page, 1e12)

	seed := sha256.Sum256([]byte("execcost-ed25519"))
	key := address.FromED25519PrivateKey(ed25519.NewKeyFromSeed(seed[:]))
	pk, _ := key.GetPublicKey()
	UpdateAccount(t, sim.DatabaseFor(page), page, func(p *KeyPage) {
		h := sha256.Sum256(pk)
		p.AddKeySpec(&KeySpec{PublicKeyHash: h[:]})
		h2 := sha256.Sum256([]byte("execcost-absent-key"))
		p.AddKeySpec(&KeySpec{PublicKeyHash: h2[:]})
		p.AcceptThreshold = 3 // never reached: transactions stay pending
	})

	// Transactions
	nt := 1
	if multi {
		nt = n
	}
	var txns []*Transaction
	for i := 0; i < nt; i++ {
		env := MustBuild(t, build.Transaction().For(alice, "tokens").
			BurnTokens(uint64(i+1), AcmePrecisionPower).
			SignWith(page).Version(1).Timestamp(uint64(i+1)).PrivateKey(edKey))
		txns = append(txns, env.Transaction[0])
		sim.SubmitTxnSuccessfully(env)
		if i%50 == 49 {
			sim.StepN(2)
		}
	}
	var conds []Condition
	for _, x := range txns {
		conds = append(conds, Txn(x.ID()).IsPending())
	}
	sim.StepUntilN(500, conds...)

	// Signatures: distinct memo, valid, none completes a transaction
	var envs []*messaging.Envelope
	cur := new(messaging.Envelope)
	for j := 0; j < n; j++ {
		x := txns[0]
		if multi {
			x = txns[j]
		}
		e, err := build.SignatureForTransaction(x).Url(page).Version(1).
			Memo(fmt.Sprintf("%010d", j)).PrivateKey(key).Done()
		require.NoError(t, err)
		cur.Signatures = append(cur.Signatures, e.Signatures[0])
		if len(cur.Signatures) == 1200 {
			envs = append(envs, cur)
			cur = new(messaging.Envelope)
		}
	}
	if len(cur.Signatures) > 0 {
		envs = append(envs, cur)
	}
	var lastIDs []*url.TxID
	if !multi {
		for _, e := range envs {
			last := e.Signatures[len(e.Signatures)-1]
			lastIDs = append(lastIDs, (&messaging.SignatureMessage{Signature: last, TxID: txns[0].ID()}).ID())
		}
	}

	before := GetAccount[*KeyPage](t, sim.DatabaseFor(alice), page).CreditBalance
	t1 := time.Now()
	for _, e := range envs {
		sim.SubmitSuccessfully(e)
	}
	validate := time.Since(t1)
	for k := 0; k < 2; k++ {
		t2 := time.Now()
		require.NoError(t, sim.S.Step())
		t.Logf("EXECCOST block n=%d multi=%v version=%v step=%d validate=%v steptime=%v", n, multi, version, k, validate, time.Since(t2))
	}
	var cs []Condition
	for _, id := range lastIDs {
		cs = append(cs, Msg(id).Succeeds())
	}
	sim.StepUntilN(200, cs...)
	sim.StepN(10)
	after := GetAccount[*KeyPage](t, sim.DatabaseFor(alice), page).CreditBalance
	t.Logf("EXECCOST charged credits=%d sigs=%d", before-after, n)
}
